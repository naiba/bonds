package services

import (
	"context"
	"net/http"
	"strings"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type davConditionKey struct{}
type davWriteCondition struct {
	etag   string
	sent   bool
	status int
}

// A new href may already be occupied on the server. Existing mappings
// require a strong revision, even for a queued deletion after a move.
func conditionalDavWrite(ctx context.Context, client CardDAVClient, path, uid, tag string, create, recovering bool) (context.Context, *davWriteCondition, error) {
	condition := &davWriteCondition{}
	ctx = context.WithValue(ctx, davConditionKey{}, condition)
	if create {
		return ctx, condition, nil
	}
	if tag == "" {
		// Older mappings and interrupted first writes lack a revision. Only
		// the matching remote UID may supply it. A missing pending resource
		// can be created again, with the same no-overwrite precondition.
		obj, err := client.GetAddressObject(ctx, path)
		if err != nil {
			if recovering && condition.status == http.StatusNotFound {
				return ctx, condition, nil
			}
			return ctx, condition, err
		}
		if obj == nil || uid == "" || obj.Card.Value(vcard.FieldUID) != uid {
			return ctx, condition, errDavObjectChanged
		}
		tag = obj.ETag
	}
	if !isBareDAVETag(tag) || strings.ContainsAny(tag, "\x00\x7f") {
		return ctx, condition, errDavObjectChanged
	}
	condition.etag = tag
	return ctx, condition, nil
}

func checkPushBook(tx *gorm.DB, sub *models.AddressBookSubscription) error {
	var current models.AddressBookSubscription
	if err := lockDavBook(tx, sub.ID, sub.VaultID, &current); err != nil {
		return err
	}
	if !current.Active || current.SyncWay&SyncWayPush == 0 || !sameDavBook(&current, sub) ||
		sub.Password != current.Password || sub.CustomCAPEM != current.CustomCAPEM || sub.SkipTLSVerify != current.SkipTLSVerify {
		return errDavObjectChanged
	}
	return nil
}

// Serialize local ownership decisions with pulls and subscription edits.
// Never keep a transaction open during a network request.
func withPushOwner(db *gorm.DB, sub *models.AddressBookSubscription, id string, fn func(*gorm.DB, *models.Contact) error) error {
	return CalendarWriteTransaction(db, func(tx *gorm.DB) error {
		if err := checkPushBook(tx, sub); err != nil {
			return err
		}
		var contact models.Contact
		if err := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthShare}).
			Where("id = ? AND vault_id = ?", id, sub.VaultID).Take(&contact).Error; err != nil {
			return err
		}
		return fn(tx, &contact)
	})
}

// The card is exported once for all subscribers. While another PUT is
// in flight a pull can replace the birthday and advance its mapping. Never
// pair that newer ETag with the old export, even if the UID did not change.
func sameDavExport(current, exported *models.Contact) bool {
	return current.UpdatedAt.Equal(exported.UpdatedAt) &&
		ptrToStr(current.DistantUUID) == ptrToStr(exported.DistantUUID) &&
		ptrToStr(current.DistantEtag) == ptrToStr(exported.DistantEtag)
}

func reserveDavPush(db *gorm.DB, sub *models.AddressBookSubscription, contact *models.Contact) (models.ContactSubscriptionState, bool, error) {
	var state models.ContactSubscriptionState
	var create bool
	err := withPushOwner(db, sub, contact.ID, func(tx *gorm.DB, current *models.Contact) error {
		if !sameDavExport(current, contact) {
			return errDavObjectChanged
		}
		target, path, err := davPushTarget(tx, current, sub)
		if err != nil {
			return err
		}
		state = target
		if state.ID != 0 {
			return nil
		}
		create = state.ContactID == ""
		state.ContactID, state.AddressBookSubscriptionID = contact.ID, sub.ID
		state.DistantURI, state.PendingCreate = path, create
		return tx.Create(&state).Error
	})
	return state, create, err
}

func matchingDavState(tx *gorm.DB, state models.ContactSubscriptionState) *gorm.DB {
	return tx.Model(&models.ContactSubscriptionState{}).
		Where("id = ? AND contact_id = ? AND address_book_subscription_id = ?", state.ID, state.ContactID, state.AddressBookSubscriptionID).
		Where("distant_uri = ? AND distant_etag = ? AND pending_create = ?", state.DistantURI, state.DistantEtag, state.PendingCreate)
}

func checkPushMapping(tx *gorm.DB, sub *models.AddressBookSubscription, state models.ContactSubscriptionState) error {
	if taken, err := davPathOccupied(tx, sub, state.DistantURI, state.ContactID); err != nil {
		return err
	} else if taken {
		return errDavObjectChanged
	}
	var count int64
	if err := matchingDavState(tx, state).Count(&count).Error; err != nil {
		return err
	}
	if count != 1 {
		return errDavObjectChanged
	}
	return nil
}

// A response can race with a pull of the exact same revision, an unlink,
// or a change to the subscription. Only the first case is idempotent.
func saveDavPush(db *gorm.DB, sub *models.AddressBookSubscription, before models.ContactSubscriptionState, path, etag string) error {
	return withPushOwner(db, sub, before.ContactID, func(tx *gorm.DB, _ *models.Contact) error {
		if taken, err := davPathOccupied(tx, sub, path, before.ContactID); err != nil {
			return err
		} else if taken {
			return errDavObjectChanged
		}
		changed := matchingDavState(tx, before).Updates(map[string]any{"distant_uri": path, "distant_etag": etag, "pending_create": false})
		if changed.Error != nil || changed.RowsAffected == 1 {
			return changed.Error
		}
		before.DistantURI, before.DistantEtag, before.PendingCreate = path, etag, false
		return checkPushMapping(tx, sub, before)
	})
}
