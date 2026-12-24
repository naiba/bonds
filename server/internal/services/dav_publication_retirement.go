package services

import (
	"errors"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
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
		// A pull may already have confirmed the PUT and cleared its digest.
		// A normal two-way mapping also needs an echo guard until DELETE
		// completes. Push-only books have no concurrent reader to guard.
		if target.PushLeaseUntil == nil && (!target.Active || target.SyncWay != SyncWayBoth) {
			immediate = append(immediate, target)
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

func finishDavWithdrawal(db *gorm.DB, sub *models.AddressBookSubscription, state models.ContactSubscriptionState) error {
	if state.RetiringUID == nil {
		return matchingDavState(db, state).Delete(&models.ContactSubscriptionState{}).Error
	}
	return CalendarWriteTransaction(db, func(tx *gorm.DB) error {
		if err := checkPushBook(tx, sub); err != nil {
			return err
		}
		removed := matchingDavState(tx, state).Delete(&models.ContactSubscriptionState{})
		if removed.Error != nil || removed.RowsAffected == 0 {
			return removed.Error
		}
		// Discard any pull that already read the now-deleted card. Its
		// checkpoint must not advance past unrelated changes in that batch.
		return tx.Model(sub).UpdateColumn("last_batch", nil).Error
	})
}
