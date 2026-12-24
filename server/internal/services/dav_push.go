package services

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type DavPushService struct {
	db             *gorm.DB
	clientService  *DavClientService
	vcardService   *VCardService
	clientFactory  CardDAVClientFactory
	operationLocks contactDAVOperationLockRegistry
}

type contactRemoteDeletionTarget struct {
	ID              uint
	ContactID       string
	SubscriptionID  string
	DistantURI      string
	URI             string
	Username        string
	AddressBookPath string
}

// Capture the destination with the mapping. A queued delete must never
// follow a subscription to a different address book after local commit.
func captureDavDeleteTargets(tx *gorm.DB, contactIDs []string, vaultID string) ([]contactRemoteDeletionTarget, error) {
	var targets []contactRemoteDeletionTarget
	err := tx.Table("contact_subscription_states AS state").
		Select("state.id, state.contact_id, state.distant_uri, book.id AS subscription_id, book.uri, book.username, book.address_book_path").
		Joins("JOIN addressbook_subscriptions AS book ON book.id = state.address_book_subscription_id").
		Where("state.contact_id IN ? AND book.vault_id = ?", contactIDs, vaultID).
		Order("state.contact_id ASC, book.id ASC").Find(&targets).Error
	return targets, err
}

func NewDavPushService(db *gorm.DB, clientService *DavClientService, vcardService *VCardService) *DavPushService {
	return &DavPushService{
		db:            db,
		clientService: clientService,
		vcardService:  vcardService,
		clientFactory: &DefaultCardDAVClientFactory{},
	}
}

func (s *DavPushService) SetClientFactory(factory CardDAVClientFactory) {
	s.clientFactory = factory
}

func (s *DavPushService) findPushSubscriptions(vaultID string) ([]models.AddressBookSubscription, error) {
	var subs []models.AddressBookSubscription
	err := s.db.Where("vault_id = ? AND active = ? AND (sync_way & ?) != 0", vaultID, true, SyncWayPush).Find(&subs).Error
	return subs, err
}

// PushContactChangesAsync starts one best-effort worker only when the vault has
// push subscribers. Check before spawning: unsubscribed writes otherwise leave
// needless database work running after the caller's lifecycle has ended.
// Call after commit; each push reloads current data and rechecks subscriptions.
func (s *DavPushService) PushContactChangesAsync(contactIDs []string, vaultID string) {
	if len(contactIDs) == 0 {
		return
	}
	subscriptions, err := s.findPushSubscriptions(vaultID)
	if err != nil {
		log.Printf("[dav-push] failed to find push subscriptions for vault %s: %v", vaultID, err)
		return
	}
	if len(subscriptions) == 0 {
		return
	}
	go func() {
		for _, id := range contactIDs {
			s.PushContactChange(id, vaultID)
		}
	}()
}

// pushContactDetailChange pushes a contact after a committed change to data
// stored outside the contacts row but exported in its vCard (TEL, EMAIL, ADR,
// BDAY, PHOTO, ...). Without it the remote card keeps the old values and the
// next sync skips the contact because its remote ETag did not change (#322).
func pushContactDetailChange(push *DavPushService, vaultID string, contactIDs ...string) {
	if push != nil {
		push.PushContactChangesAsync(contactIDs, vaultID)
	}
}

func (s *DavPushService) PushContactChange(contactID, vaultID string) {
	release := s.operationLocks.lock(contactID)
	defer release()
	s.pushContactChange(contactID, vaultID)
}

// pushContactChange requires the caller to hold contactID's DAV operation lock.
func (s *DavPushService) pushContactChange(contactID, vaultID string) {
	subs, err := s.findPushSubscriptions(vaultID)
	if err != nil {
		log.Printf("[dav-push] failed to find push subscriptions for vault %s: %v", vaultID, err)
		return
	}
	if len(subs) == 0 {
		return
	}

	var contact models.Contact
	if err := s.db.Where("id = ?", contactID).First(&contact).Error; err != nil {
		log.Printf("[dav-push] contact %s not found: %v", contactID, err)
		return
	}

	card, err := s.vcardService.ExportContactToVCard(contactID, vaultID)
	if err != nil {
		log.Printf("[dav-push] failed to export contact %s to vCard: %v", contactID, err)
		return
	}
	if contact.DistantUUID != nil && strings.TrimSpace(*contact.DistantUUID) != "" {
		// A CardDAV UID is stable even when the object is updated in place.
		card.SetValue("UID", *contact.DistantUUID)
	}

	for _, sub := range subs {
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[dav-push] panic pushing contact %s to subscription %s: %v", contactID, sub.ID, r)
				}
			}()

			password, err := s.clientService.decryptPassword(sub.Password)
			if err != nil {
				s.logPushAction(sub.ID, &contactID, "", "", "error", fmt.Sprintf("decrypt password failed: %v", err))
				return
			}

			client, err := s.clientFactory.NewClient(sub.URI, sub.Username, password, DavTLSConfig{CustomCAPEM: sub.CustomCAPEM, SkipTLSVerify: sub.SkipTLSVerify})
			if err != nil {
				s.logPushAction(sub.ID, &contactID, "", "", "error", fmt.Sprintf("create client failed: %v", err))
				return
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			state, putPath, err := davPushTarget(s.db, &contact, &sub)
			if err != nil {
				s.logPushAction(sub.ID, &contactID, "", "", "error", fmt.Sprintf("load subscription state failed: %v", err))
				return
			}
			result, err := client.PutAddressObject(ctx, putPath, card)
			if err != nil {
				s.logPushAction(sub.ID, &contactID, putPath, "", "error", fmt.Sprintf("PUT failed: %v", err))
				return
			}

			var resultPath string
			var resultEtag string
			if result != nil {
				resultPath = result.Path
				resultEtag = result.ETag
			}
			if resultPath == "" {
				resultPath = putPath
			}

			if err := saveDavPush(s.db, &sub, contactID, state, resultPath, resultEtag); err != nil {
				s.logPushAction(sub.ID, &contactID, resultPath, resultEtag, "error", fmt.Sprintf("save subscription state failed: %v", err))
				return
			}

			s.logPushAction(sub.ID, &contactID, resultPath, resultEtag, "pushed", "")
		}()
	}
}

func davPathOccupied(db *gorm.DB, sub *models.AddressBookSubscription, path, contactID string) (bool, error) {
	uris := davObjectURIs(sub, path)
	var owners []string
	if err := db.Model(&models.ContactSubscriptionState{}).
		Where("address_book_subscription_id = ? AND distant_uri IN ?", sub.ID, uris).
		Limit(2).Pluck("contact_id", &owners).Error; err != nil {
		return false, err
	}
	if len(owners) != 0 {
		return len(owners) > 1 || owners[0] != contactID, nil
	}
	// Before the first pull after an upgrade a different card can own this
	// filename without a state row. Protect it on both PUT and queued DELETE.
	legacy, err := resolveLegacyDavObject(db, sub, uris)
	return legacy.ContactID != "" && legacy.ContactID != contactID, err
}

func davPushTarget(db *gorm.DB, contact *models.Contact, sub *models.AddressBookSubscription) (models.ContactSubscriptionState, string, error) {
	var state models.ContactSubscriptionState
	err := db.Where("contact_id = ? AND address_book_subscription_id = ?", contact.ID, sub.ID).Take(&state).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return state, "", err
	}
	if state.ID == 0 && contact.DistantURI != nil && matchesDavBook(*contact.DistantURI, sub) {
		origin, err := resolveLegacyDavObject(db, sub, davObjectURIs(sub, *contact.DistantURI))
		if err != nil {
			return state, "", err
		}
		if origin.ContactID == contact.ID {
			state = origin
		}
	}
	path := state.DistantURI
	base := strings.TrimRight(sub.AddressBookPath, "/")
	if sub.AddressBookPath == "" {
		base = strings.TrimRight(sub.URI, "/")
	}
	if path == "" {
		path = base + "/" + contact.ID + ".vcf"
	}
	occupied, err := davPathOccupied(db, sub, path, contact.ID)
	if occupied {
		if state.ContactID != "" {
			return state, "", errDavObjectChanged
		}
		// A server can already have a different card at our preferred filename.
		path = base + "/" + uuid.NewString() + ".vcf"
	}
	return state, path, err
}

// A response to an in-flight PUT cannot restore a removed mapping, rebind
// a reused href, or advance a different book's revision. No lock spans I/O.
func saveDavPush(db *gorm.DB, sub *models.AddressBookSubscription, contactID string, before models.ContactSubscriptionState, path, etag string) error {
	return CalendarWriteTransaction(db, func(tx *gorm.DB) error {
		var current models.AddressBookSubscription
		if err := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthShare}).Where("id = ? AND vault_id = ?", sub.ID, sub.VaultID).First(&current).Error; err != nil {
			return err
		}
		if !sameDavBook(&current, sub) {
			return errDavObjectChanged
		}
		if taken, err := davPathOccupied(tx, sub, path, contactID); err != nil {
			return err
		} else if taken {
			return errDavObjectChanged
		}
		if before.ID != 0 {
			changed := tx.Model(&models.ContactSubscriptionState{}).Where("id = ? AND distant_uri = ? AND distant_etag = ?", before.ID, before.DistantURI, before.DistantEtag).Updates(map[string]any{"distant_uri": path, "distant_etag": etag})
			if changed.Error != nil {
				return changed.Error
			}
			if changed.RowsAffected == 0 {
				return errDavObjectChanged
			}
			return nil
		}
		var owner models.Contact
		if err := tx.Select("id", "distant_uri").Clauses(clause.Locking{Strength: clause.LockingStrengthShare}).Where("id = ? AND vault_id = ?", contactID, sub.VaultID).Take(&owner).Error; err != nil {
			return err
		}
		if before.ContactID != "" && ptrToStr(owner.DistantURI) != before.DistantURI {
			return errDavObjectChanged
		}
		return tx.Create(&models.ContactSubscriptionState{ContactID: contactID, AddressBookSubscriptionID: sub.ID, DistantURI: path, DistantEtag: etag}).Error
	})
}

func davURIHasBase(rawURI, rawBase string) bool {
	if rawURI == "" || rawBase == "" {
		return false
	}

	parsedURI, uriErr := url.Parse(rawURI)
	parsedBase, baseErr := url.Parse(rawBase)
	if uriErr != nil || baseErr != nil {
		return false
	}
	if parsedURI.Host != "" && parsedBase.Host != "" && !strings.EqualFold(parsedURI.Host, parsedBase.Host) {
		return false
	}

	uriPath := parsedURI.Path
	basePath := parsedBase.Path
	if uriPath == "" {
		if parsedURI.Host != "" {
			uriPath = "/"
		} else {
			uriPath = rawURI
		}
	}
	if basePath == "" {
		if parsedBase.Host != "" {
			basePath = "/"
		} else {
			basePath = rawBase
		}
	}
	basePath = strings.TrimRight(basePath, "/")
	if basePath == "" {
		return strings.HasPrefix(uriPath, "/")
	}
	return uriPath == basePath || strings.HasPrefix(uriPath, basePath+"/")
}

func (s *DavPushService) PushContactDelete(contactID, vaultID string) {
	release := s.operationLocks.lock(contactID)
	defer release()

	targets, err := captureDavDeleteTargets(s.db, []string{contactID}, vaultID)
	if err != nil {
		log.Printf("[dav-push] failed to find delete states for contact %s: %v", contactID, err)
		return
	}
	s.pushContactDeleteTargets(targets, true)
}

func (s *DavPushService) pushCapturedContactDelete(targets []contactRemoteDeletionTarget) {
	s.pushContactDeleteTargets(targets, false)
}

func (s *DavPushService) pushContactDeleteTargets(targets []contactRemoteDeletionTarget, deleteLocalState bool) {
	for _, target := range targets {
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[dav-push] panic deleting contact %s from subscription %s: %v", target.ContactID, target.SubscriptionID, r)
				}
			}()

			var sub models.AddressBookSubscription
			if err := s.db.Where("id = ? AND active = ? AND (sync_way & ?) != 0", target.SubscriptionID, true, SyncWayPush).First(&sub).Error; err != nil {
				if deleteLocalState && errors.Is(err, gorm.ErrRecordNotFound) {
					if err := s.db.Where("id = ? AND distant_uri = ?", target.ID, target.DistantURI).Delete(&models.ContactSubscriptionState{}).Error; err != nil {
						log.Printf("[dav-push] failed to retire state for contact %s: %v", target.ContactID, err)
					}
				}
				return
			}
			if !sameDavBook(&sub, &models.AddressBookSubscription{URI: target.URI, Username: target.Username, AddressBookPath: target.AddressBookPath}) {
				return
			}
			// The old href may already belong to a replacement contact.
			if taken, err := davPathOccupied(s.db, &sub, target.DistantURI, target.ContactID); err != nil || taken {
				return
			}
			if deleteLocalState {
				var count int64
				if err := s.db.Model(&models.ContactSubscriptionState{}).Where("id = ? AND distant_uri = ?", target.ID, target.DistantURI).Count(&count).Error; err != nil || count == 0 {
					return
				}
			}
			password, err := s.clientService.decryptPassword(sub.Password)
			if err != nil {
				s.logPushAction(sub.ID, &target.ContactID, target.DistantURI, "", "error", fmt.Sprintf("decrypt password failed: %v", err))
				return
			}

			client, err := s.clientFactory.NewClient(sub.URI, sub.Username, password, DavTLSConfig{CustomCAPEM: sub.CustomCAPEM, SkipTLSVerify: sub.SkipTLSVerify})
			if err != nil {
				s.logPushAction(sub.ID, &target.ContactID, target.DistantURI, "", "error", fmt.Sprintf("create client failed: %v", err))
				return
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			if err := client.RemoveAll(ctx, target.DistantURI); err != nil {
				s.logPushAction(sub.ID, &target.ContactID, target.DistantURI, "", "error", fmt.Sprintf("DELETE failed: %v", err))
				return
			}

			if deleteLocalState {
				if err := s.db.Where("id = ? AND distant_uri = ?", target.ID, target.DistantURI).Delete(&models.ContactSubscriptionState{}).Error; err != nil {
					log.Printf("[dav-push] failed to delete state for contact %s: %v", target.ContactID, err)
					return
				}
			}
			s.logPushAction(sub.ID, &target.ContactID, target.DistantURI, "", "push_deleted", "")
		}()
	}
}

func (s *DavPushService) logPushAction(subID string, contactID *string, distantURI, distantEtag, action, errMsg string) {
	logEntry := models.DavSyncLog{
		AddressBookSubscriptionID: subID,
		ContactID:                 contactID,
		DistantURI:                distantURI,
		DistantEtag:               distantEtag,
		Action:                    action,
	}
	if errMsg != "" {
		logEntry.ErrorMessage = &errMsg
	}
	if err := s.db.Create(&logEntry).Error; err != nil {
		log.Printf("[dav-push] failed to create sync log: %v", err)
	}
}
