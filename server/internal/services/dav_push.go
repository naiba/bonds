package services

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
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
	models.ContactSubscriptionState
	DistantUUID string
	Active      bool
	SyncWay     uint8

	URI             string
	Username        string
	AddressBookPath string
}

// Capture the destination with the mapping. A queued delete must never
// follow a subscription to a different address book after local commit.
// New reservations cannot reach the server before stageDavWrite records
// the digest. A stopped worker may have chosen a path but sent nothing.
func captureDavDeleteTargets(tx *gorm.DB, contactIDs []string, vaultID string) ([]contactRemoteDeletionTarget, error) {
	var targets []contactRemoteDeletionTarget
	err := davPublicationCandidates(tx).
		Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate, Table: clause.Table{Name: "state"}}).
		Select("state.*, contacts.distant_uuid, book.active, book.sync_way, book.uri, book.username, book.address_book_path").
		Joins("JOIN contacts ON contacts.id = state.contact_id").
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

func pushSubscriptions(db *gorm.DB, vaultID string) ([]models.AddressBookSubscription, error) {
	var subs []models.AddressBookSubscription
	err := db.Where("vault_id = ? AND active = ? AND (sync_way & ?) != 0", vaultID, true, SyncWayPush).Find(&subs).Error
	return subs, err
}

func (s *DavPushService) hasPushSubscribers(vaultID string) bool {
	subs, err := pushSubscriptions(s.db, vaultID)
	if err != nil {
		log.Printf("[dav-push] failed to find subscriptions for vault %s: %v", vaultID, err)
		return false
	}
	return len(subs) > 0
}

// Each job and company commit has its own subscriber notification and log.
// Two commits may export the same final card after waiting for the contact.
// Queue each event under the contact lock so one receipt cannot consume
// both. Birthday changes are already durable before this lock is taken.
func (s *DavPushService) notifyEmploymentChanges(ids []string, vaultID string) {
	if len(ids) == 0 || !s.hasPushSubscribers(vaultID) {
		return
	}
	go func() {
		for _, id := range ids {
			release := s.operationLocks.lock(id)
			requests, err := s.requestDavPushes([]string{id}, vaultID)
			if err != nil {
				log.Printf("[dav-push] failed to queue employment change: %v", err)
			} else if len(requests) > 0 {
				s.pushContactRevisions(id, vaultID, requests[0].mappings)
			}
			release()
		}
	}()
}

// PushContactChangesAsync records the work before waiting on an in-process
// lock. Each subscription can then recover independently after a restart.
func (s *DavPushService) PushContactChangesAsync(contactIDs []string, vaultID string) {
	if len(contactIDs) == 0 || !s.hasPushSubscribers(vaultID) {
		return
	}
	requests, err := s.requestDavPushes(contactIDs, vaultID)
	if err != nil {
		log.Printf("[dav-push] failed to queue changes for vault %s: %v", vaultID, err)
		return
	}
	s.publishRequestedAsync(vaultID, requests)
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
	s.pushContactRevisions(contactID, vaultID, nil)
}

func (s *DavPushService) pushContactRevisions(contactID, vaultID string, retry map[string]uint) {
	// Drain one concurrent edit immediately. If editing continues, the
	// durable request is available to the next sync without a busy loop.
	for range 2 {
		retry = s.pushContactRevision(contactID, vaultID, retry)
		if len(retry) == 0 {
			return
		}
	}
}

// Only subscriptions that received another edit during this PUT need
// another export. Always reload both the card and the current subscriptions.
func (s *DavPushService) pushContactRevision(contactID, vaultID string, only map[string]uint) (retry map[string]uint) {
	subs, err := pushSubscriptions(s.db, vaultID)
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

	digest := davCardDigest(card)
	requeue := func(book string, id uint) {
		if retry == nil {
			retry = make(map[string]uint)
		}
		retry[book] = id
	}
	for _, sub := range subs {
		if only != nil && only[sub.ID] == 0 {
			continue
		}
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

			deadline, _ := ctx.Deadline()
			state, create, err := claimDavPush(s.db, &sub, &contact, digest, deadline, only[sub.ID])
			if errors.Is(err, errDavExportOutdated) && only[sub.ID] != 0 {
				requeue(sub.ID, only[sub.ID])
				return
			}
			if err != nil {
				s.logPushAction(sub.ID, &contactID, "", "", "error", fmt.Sprintf("load subscription state failed: %v", err))
				return
			}
			if state.ID == 0 {
				return
			}
			outcome := davPushFinished
			if only[sub.ID] != 0 || state.PushRequested {
				outcome = davPushDeferred
				if state.CardDigest != "" && state.CardDigest == digest {
					outcome = davPushUnconfirmed
				}
			}
			var receipt *davPushReceipt
			defer func() {
				queued, retiring, err := finishDavPush(s.db, state, outcome, &contact, digest, receipt)
				if err != nil && receipt != nil {
					// A rolled-back confirmation still needs verification, or
					// withdrawal if the contact left while the PUT was in flight.
					s.logPushAction(sub.ID, &contactID, receipt.path, receipt.etag, "error", fmt.Sprintf("save subscription state failed: %v", err))
					queued, retiring, err = finishDavPush(s.db, state, davPushUnconfirmed, &contact, digest, nil)
				} else if receipt != nil && !receipt.recovered {
					s.logPushAction(sub.ID, &contactID, receipt.path, receipt.etag, "pushed", "")
				}
				if err != nil {
					log.Printf("[dav-push] failed to release publication for mapping %d: %v", state.ID, err)
				} else if retiring != nil {
					s.withdrawPublication(&sub, *retiring)
				} else if queued {
					requeue(sub.ID, state.ID)
				}
			}()
			putPath := state.DistantURI
			ctx, condition, err := conditionalDavWrite(ctx, client, &sub, state, card.Value("UID"), card, create)
			if err == nil && create {
				err = condition.checkCreationPath(ctx, s.db, client, &sub, state, card.Value("UID"))
			}
			// A transient lookup failure says nothing about the latest
			// edit. Keep the earlier digest for verification on the next
			// sync, even when this was the first attempt at the new edit.
			if errors.Is(err, errDavRevisionIncomplete) || err != nil && !errors.Is(err, errDavObjectChanged) &&
				(condition.status < http.StatusBadRequest || condition.status == http.StatusRequestTimeout ||
					condition.status == http.StatusTooManyRequests || condition.status >= http.StatusInternalServerError) {
				outcome = davPushDeferred
			}
			// A takeover may be reading the result of a successful write
			// whose response was lost. A newer export still needs its own PUT.
			if err == nil && only[sub.ID] != 0 && condition.confirmed && state.CardDigest == digest {
				receipt = &davPushReceipt{book: &sub, path: condition.path, etag: condition.etag, recovered: true}
				outcome = davPushFinished
				return
			}
			if err == nil {
				// A client lookup or an earlier subscriber can yield to an
				// administrator changing the destination or withdrawing push.
				// A failure after moving the href or staging the digest rolls
				// both back. Complete the lease against the committed attempt.
				staged := state
				err = withPushOwner(s.db, &sub, contactID, func(tx *gorm.DB, current *models.Contact) error {
					if err := checkDavExport(current, &contact); err != nil {
						return err
					}
					return stageDavWrite(tx, &sub, &staged, condition, digest)
				})
				if err == nil {
					state = staged
				}
			}
			if err != nil {
				if errors.Is(err, errDavExportOutdated) && only[sub.ID] != 0 {
					outcome = davPushDeferred
					requeue(sub.ID, state.ID)
					return
				}
				if errors.Is(err, errDavIndependentRevision) {
					// A verified independent revision ends this attempt just like a 412.
					outcome = davPushFinished
					if create {
						outcome = davCreateRejected
					}
				} else if create {
					outcome = davCreateDeferred
				}
				s.logPushAction(sub.ID, &contactID, putPath, "", "error", err.Error())
				return
			}
			// After staging even a recovered attempt is a new conditional
			// request. Definite rejections follow the normal retry policy.
			if outcome == davPushUnconfirmed {
				outcome = davPushDeferred
			}
			putPath = condition.path
			result, err := client.PutAddressObject(ctx, putPath, card)
			if err != nil {
				// A lost response is not proof of failure. Retain the digest
				// unless this attempt was never sent or definitely rejected.
				if condition.sent && (condition.status < http.StatusBadRequest || condition.status >= http.StatusInternalServerError) {
					// The first attempt can be the only publisher. Leave the
					// staged digest and a durable request for the next sync.
					outcome = davPushUnconfirmed
				} else {
					switch condition.status {
					case http.StatusPreconditionFailed, http.StatusBadRequest, http.StatusRequestEntityTooLarge,
						http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
						// The server definitively rejected this version or
						// representation. Retrying the same card on every
						// sync cannot fix it. A later edit stays queued.
						outcome = davPushFinished
					case http.StatusTooManyRequests:
						outcome = davPushDeferred
					}
					if state.PendingCreate {
						if outcome == davPushDeferred {
							outcome = davCreateDeferred
						} else {
							outcome = davCreateRejected
						}
					} else if outcome == davPushDeferred {
						outcome = davUpdateDeferred
					} else {
						outcome = davUpdateRejected
					}
				}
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

			receipt = &davPushReceipt{book: &sub, path: resultPath, etag: resultEtag}
			outcome = davPushFinished
		}()
	}
	return retry
}

func davPathOccupied(db *gorm.DB, sub *models.AddressBookSubscription, path, contactID string) (bool, error) {
	uris := davObjectURIs(sub, path)
	var owners []string
	if err := db.Model(&models.ContactSubscriptionState{}).
		Where("address_book_subscription_id = ? AND distant_uri IN ? AND retiring_uid IS NULL", sub.ID, uris).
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

func davPushMapping(db *gorm.DB, contact *models.Contact, sub *models.AddressBookSubscription) (models.ContactSubscriptionState, error) {
	var state models.ContactSubscriptionState
	err := db.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).Where("contact_id = ? AND address_book_subscription_id = ?", contact.ID, sub.ID).Take(&state).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return state, err
	}
	if state.ID == 0 && contact.DistantURI != nil && matchesDavBook(*contact.DistantURI, sub) {
		origin, err := resolveLegacyDavObject(db, sub, davObjectURIs(sub, *contact.DistantURI))
		if err != nil {
			return state, err
		}
		if origin.ContactID == contact.ID {
			state = origin
		}
	}
	return state, nil
}

func davCreatePath(sub *models.AddressBookSubscription, name string) string {
	base := strings.TrimRight(sub.AddressBookPath, "/")
	if sub.AddressBookPath == "" {
		base = strings.TrimRight(sub.URI, "/")
	}
	return base + "/" + name + ".vcf"
}

func davPushTarget(db *gorm.DB, contact *models.Contact, sub *models.AddressBookSubscription) (models.ContactSubscriptionState, string, error) {
	state, err := davPushMapping(db, contact, sub)
	if err != nil {
		return state, "", err
	}
	path := state.DistantURI
	if path == "" {
		path = davCreatePath(sub, contact.ID)
	}
	occupied, err := davPathOccupied(db, sub, path, contact.ID)
	if occupied {
		if state.DistantURI != "" && !unsentDavCreate(state) {
			return state, "", errDavObjectChanged
		}
		// A server can already have a different card at our preferred filename.
		path = davCreatePath(sub, uuid.NewString())
	}
	return state, path, err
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
					log.Printf("[dav-push] panic deleting contact %s from subscription %s: %v", target.ContactID, target.AddressBookSubscriptionID, r)
				}
			}()

			tracked := deleteLocalState || target.RetiringUID != nil
			var sub models.AddressBookSubscription
			if err := s.db.Where("id = ? AND active = ? AND (sync_way & ?) != 0", target.AddressBookSubscriptionID, true, SyncWayPush).First(&sub).Error; err != nil {
				if deleteLocalState && target.RetiringUID == nil && errors.Is(err, gorm.ErrRecordNotFound) {
					if err := matchingDavState(s.db, target.ContactSubscriptionState).Delete(&models.ContactSubscriptionState{}).Error; err != nil {
						log.Printf("[dav-push] failed to retire state for contact %s: %v", target.ContactID, err)
					}
				}
				return
			}
			if !sameDavBook(&sub, &models.AddressBookSubscription{URI: target.URI, Username: target.Username, AddressBookPath: target.AddressBookPath}) {
				return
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

			if target.RetiringUID != nil {
				deadline, _ := ctx.Deadline()
				claimed, err := claimDavWithdrawal(s.db, &target.ContactSubscriptionState, deadline)
				if err != nil {
					log.Printf("[dav-push] cannot claim withdrawal %d: %v", target.ID, err)
				}
				if !claimed {
					return
				}
				defer func() {
					// Release failures for the next sync. A completed or superseded
					// withdrawal no longer matches this specific lease.
					if err := matchingDavState(s.db, target.ContactSubscriptionState).UpdateColumn("push_lease_until", nil).Error; err != nil {
						log.Printf("[dav-push] cannot release withdrawal %d: %v", target.ID, err)
					}
				}()
			}
			uid := target.DistantUUID
			if uid == "" {
				uid = target.ContactID
			}
			ctx, condition, err := conditionalDavWrite(ctx, client, &sub, target.ContactSubscriptionState, uid, nil, false)
			if err == nil {
				err = CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
					if err := checkPushBook(tx, &sub); err != nil {
						return err
					}
					if tracked {
						if sameDavObjectURI(&sub, condition.path, target.DistantURI) {
							return checkPushMapping(tx, &sub, target.ContactSubscriptionState)
						}
						// The old href may already belong to another UID.
						// Verify the queued revision and only the new target.
						if err := checkDavRevision(tx, target.ContactSubscriptionState); err != nil {
							return err
						}
					}
					// Captured deletions have already retired the old mapping.
					// Even a re-created mapping of the same contact supersedes it.
					if taken, err := davPathOccupied(tx, &sub, condition.path, ""); err != nil {
						return err
					} else if taken {
						return errDavObjectChanged
					}
					return nil
				})
			}
			if errors.Is(err, errDavPathOccupied) && target.RetiringUID != nil && !needsDavRevisionLookup(target.ContactSubscriptionState) {
				// A pull may have imported another card during a DELETE outage.
				// Local occupancy forbids deletion but is not a remote receipt.
				// Verify once outside the transaction. Even a matching GET
				// cannot lift the other contact's ownership of this path.
				if proof := condition.recoverRevision(ctx, client, &sub, target.ContactSubscriptionState, uid, nil); proof != nil {
					err = proof
				}
			}
			if target.RetiringUID != nil && errors.Is(err, errDavPublicationGone) {
				// A prior DELETE may itself have lost its receipt.
				err = finishDavWithdrawal(s.db, &sub, target.ContactSubscriptionState, condition.withdrawal)
				if err == nil {
					return
				}
			}
			if err == nil {
				err = client.RemoveAll(ctx, condition.path)
				if err != nil && target.RetiringUID != nil && (condition.status == http.StatusNotFound || condition.status == http.StatusPreconditionFailed) {
					// Our exact revision has disappeared. Never retry against a
					// replacement or report that we deleted it.
					if condition.status == http.StatusPreconditionFailed && condition.withdrawal != davPathReused {
						condition.withdrawal = davPathNeedsCheck
					}
					if cleanupErr := finishDavWithdrawal(s.db, &sub, target.ContactSubscriptionState, condition.withdrawal); cleanupErr != nil {
						log.Printf("[dav-push] cannot forget withdrawal %d: %v", target.ID, cleanupErr)
					}
				}
			}
			if err != nil {
				s.logPushAction(sub.ID, &target.ContactID, target.DistantURI, "", "error", fmt.Sprintf("DELETE failed: %v", err))
				return
			}

			if tracked {
				if err := finishDavWithdrawal(s.db, &sub, target.ContactSubscriptionState, condition.withdrawal); err != nil {
					log.Printf("[dav-push] failed to delete state for contact %s: %v", target.ContactID, err)
					return
				}
			}
			s.logPushAction(sub.ID, &target.ContactID, condition.path, "", "push_deleted", "")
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
