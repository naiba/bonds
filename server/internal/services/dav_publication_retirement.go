package services

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/google/uuid"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var errDavPublicationGone = errors.New("CardDAV publication no longer present")

// The caller owns the contact rows. Lock their mappings against lease
// completion as well: a DELETE sent before an in-flight first PUT commits
// would see a 404 and leave the new birthday in the source book.
func retireDavPublications(tx *gorm.DB, ids []string, vaultID string) ([]contactRemoteDeletionTarget, error) {
	targets, err := captureDavDeleteTargets(tx, ids, vaultID)
	if err != nil {
		return nil, err
	}
	immediate := targets[:0]
	for _, target := range targets {
		// Push-only books need durable retries too.
		if target.PushLeaseUntil == nil && (!target.Active || target.SyncWay&SyncWayPush == 0) {
			continue
		}
		uid := target.DistantUUID
		if uid == "" {
			uid = target.ContactID
		}
		if err := tx.Model(&models.ContactSubscriptionState{}).Where("id = ?", target.ID).UpdateColumn("retiring_uid", uid).Error; err != nil {
			return nil, err
		}
		if target.PushLeaseUntil == nil || !target.PushLeaseUntil.After(time.Now()) {
			target.RetiringUID = &uid
			immediate = append(immediate, target)
		}
	}
	return immediate, nil
}

// Multiple sync workers can see the same withdrawal, including a pull
// started while the original DELETE is still waiting for its response.
func claimDavWithdrawal(db *gorm.DB, state *models.ContactSubscriptionState, deadline time.Time) (bool, error) {
	until := deadline.UTC().Truncate(time.Microsecond)
	result := matchingDavState(db, *state).
		Where("push_lease_until IS NULL OR push_lease_until <= ?", time.Now().UTC()).
		UpdateColumn("push_lease_until", until)
	if result.Error != nil || result.RowsAffected != 1 {
		return false, result.Error
	}
	state.PushLeaseUntil = &until
	return true, nil
}

func (s *DavPushService) withdrawPublication(sub *models.AddressBookSubscription, state models.ContactSubscriptionState) {
	target := contactRemoteDeletionTarget{
		ContactSubscriptionState: state, DistantUUID: *state.RetiringUID,
		URI: sub.URI, Username: sub.Username, AddressBookPath: sub.AddressBookPath,
	}
	s.pushContactDeleteTargets([]contactRemoteDeletionTarget{target}, true)
}

// Recover a stopped publisher or an interrupted DELETE before starting
// the next pull. Push-only books can finish their writes without importing.
func (s *DavSyncService) resumeDavWithdrawals(subID, vaultID string) error {
	var pending []contactRemoteDeletionTarget
	// Capture endpoint and mapping together. A change of address book
	// between this read and a retry must not redirect a queued DELETE.
	err := s.db.Table("contact_subscription_states AS state").
		Select("state.*, state.retiring_uid AS distant_uuid, book.uri, book.username, book.address_book_path").
		Joins("JOIN addressbook_subscriptions AS book ON book.id = state.address_book_subscription_id").
		Where("book.id = ? AND book.vault_id = ? AND book.active = ? AND (book.sync_way & ?) != 0", subID, vaultID, true, SyncWayPush).
		Where("state.retiring_uid IS NOT NULL AND (state.push_lease_until IS NULL OR state.push_lease_until <= ?)", time.Now().UTC()).
		Find(&pending).Error
	if err != nil || len(pending) == 0 {
		return err
	}
	push := NewDavPushService(s.db, s.clientService, s.vcardService)
	push.SetClientFactory(s.clientFactory)
	push.pushContactDeleteTargets(pending, true)
	return nil
}

func retiringDavEcho(tx *gorm.DB, sub *models.AddressBookSubscription, obj carddav.AddressObject) (bool, error) {
	uid := obj.Card.Value(vcard.FieldUID)
	query := tx.Where("address_book_subscription_id = ? AND retiring_uid IS NOT NULL", sub.ID)
	if uid == "" {
		// Legacy cards can lack a UID. Their strong revision is scoped
		// to the original href, never to another object in this book.
		query = query.Where("distant_uri IN ?", davObjectURIs(sub, obj.Path))
	} else {
		query = query.Where("retiring_uid = ?", uid)
	}
	var pending []models.ContactSubscriptionState
	if err := query.Find(&pending).Error; err != nil {
		return false, err
	}
	for _, state := range pending {
		if state.CardDigest != "" && state.CardDigest == davCardDigest(obj.Card) ||
			strongDavRevision(obj.ETag) && state.DistantEtag == obj.ETag && sameDavObjectURI(sub, state.DistantURI, obj.Path) {
			return true, nil
		}
	}
	return false, nil
}

// Lock the contact before the mapping, in the same order as move and
// deletion. A contact can return to this book while a request is in flight.
func ownsDavPublication(tx *gorm.DB, state models.ContactSubscriptionState) (bool, error) {
	var owner struct{ Current bool }
	err := tx.Model(&models.Contact{}).
		Clauses(clause.Locking{Strength: clause.LockingStrengthShare, Table: clause.Table{Name: "contacts"}}).
		Select("contacts.vault_id = book.vault_id AS current").
		Joins("JOIN addressbook_subscriptions AS book ON book.id = ?", state.AddressBookSubscriptionID).
		Where("contacts.id = ?", state.ContactID).Find(&owner).Error
	return owner.Current, err
}

// The previous resource is gone or was never created. Retain the queue
// identity if the current owner needs a fresh export, but no old href or
// revision that a pull or a later DELETE could mistake for a publication.
func endDavPublication(tx *gorm.DB, state models.ContactSubscriptionState, publish bool, reservation string) *gorm.DB {
	mapping := matchingDavState(tx, state)
	if !publish {
		return mapping.Delete(&models.ContactSubscriptionState{})
	}
	return mapping.UpdateColumns(map[string]any{
		"retiring_uid": nil, "push_lease_until": nil, "push_requested": true, "pending_create": true,
		"distant_uri": reservation, "distant_etag": "", "rejected_etag": "", "card_digest": "",
	})
}

type davWithdrawalResult uint8

const (
	davWithdrawn davWithdrawalResult = iota
	davPathReused
	davPathNeedsCheck
)

func finishDavWithdrawal(db *gorm.DB, sub *models.AddressBookSubscription, state models.ContactSubscriptionState, result davWithdrawalResult) error {
	if state.RetiringUID == nil {
		return matchingDavState(db, state).Delete(&models.ContactSubscriptionState{}).Error
	}
	return CalendarWriteTransaction(db, func(tx *gorm.DB) error {
		if err := checkPushBook(tx, sub); err != nil {
			return err
		}
		returned, err := ownsDavPublication(tx, state)
		if err != nil {
			return err
		}
		// The replacement can occupy our preferred creation path even
		// in a push-only book where there is no local mapping for it.
		// Reserve a fresh name before the next worker claims the card.
		var reservation string
		preferred := sameDavObjectURI(sub, state.DistantURI, davCreatePath(sub, state.ContactID))
		if preferred && returned && result == davPathReused {
			reservation = davCreatePath(sub, uuid.NewString())
		}
		finished := endDavPublication(tx, state, returned, reservation)
		if finished.Error != nil || finished.RowsAffected == 0 {
			return finished.Error
		}
		// The name belongs to the book. A later move purges contact logs
		// even if the preferred name is still occupied. Record the unlink
		// against the href alone, without either person's contact data.
		if preferred && result != davWithdrawn {
			if err := tx.Create(&models.DavSyncLog{
				AddressBookSubscriptionID: sub.ID,
				Action:                    "unlinked",
				DistantURI:                state.DistantURI,
				DistantEtag:               state.DistantEtag,
			}).Error; err != nil {
				return err
			}
		}
		return invalidateDavPull(tx, sub)
	})
}

// An unlink is only a hint to recheck the name, never authority to write
// an existing card. A later edit may arrive after the old mapping is gone.
// Stage a fresh path only for a verified different UID. Incomplete lookups
// leave the unsent creation queued without replaying the old DELETE.
func (c *davWriteCondition) checkUnlinkedPath(ctx context.Context, db *gorm.DB, client CardDAVClient, sub *models.AddressBookSubscription, state models.ContactSubscriptionState, uid string) error {
	if !sameDavObjectURI(sub, c.path, davCreatePath(sub, state.ContactID)) {
		return nil
	}
	var previous models.DavSyncLog
	found := db.Select("distant_etag").Where("address_book_subscription_id = ? AND action = ? AND distant_uri IN ?",
		sub.ID, "unlinked", davObjectURIs(sub, c.path)).
		Where("contact_id IS NULL OR contact_id = ?", state.ContactID).Order("id DESC").Limit(1).Find(&previous)
	if found.Error != nil || found.RowsAffected == 0 {
		return found.Error
	}
	obj, err := client.GetAddressObject(ctx, c.path)
	if err != nil {
		if c.status == http.StatusNotFound {
			return nil
		}
		return err
	}
	if obj == nil || !sameDavObjectURI(sub, c.path, obj.Path) || !strongDavRevision(obj.ETag) || obj.ETag == previous.DistantEtag || obj.Card.Value(vcard.FieldUID) == "" {
		return errDavRevisionIncomplete
	}
	if obj.Card.Value(vcard.FieldUID) == uid {
		return errDavIndependentRevision
	}
	c.path = davCreatePath(sub, uuid.NewString())
	return nil
}
