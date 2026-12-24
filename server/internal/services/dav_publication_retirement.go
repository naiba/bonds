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
		if target.PushLeaseUntil == nil || target.CardDigest == "" {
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
	}
	return immediate, nil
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
	if uid == "" {
		return false, nil
	}
	var pending []models.ContactSubscriptionState
	if err := tx.Where("address_book_subscription_id = ? AND retiring_uid = ?", sub.ID, uid).Find(&pending).Error; err != nil {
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
