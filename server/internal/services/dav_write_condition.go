package services

import (
	"context"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type davConditionKey struct{}
type davWriteCondition struct {
	path      string
	etag      string
	sent      bool
	status    int
	confirmed bool
}

// A new href may already be occupied on the server. Existing mappings
// require a strong revision, even for a queued deletion after a move.
func conditionalDavWrite(ctx context.Context, client CardDAVClient, sub *models.AddressBookSubscription, state models.ContactSubscriptionState, uid string, outgoing vcard.Card, create bool) (context.Context, *davWriteCondition, error) {
	condition := &davWriteCondition{path: state.DistantURI}
	ctx = context.WithValue(ctx, davConditionKey{}, condition)
	if create {
		return ctx, condition, nil
	}
	if state.CardDigest != "" || state.DistantEtag == "" || state.RejectedEtag != "" {
		err := condition.recoverRevision(ctx, client, sub, state, uid, outgoing)
		return ctx, condition, err
	}
	if !strongDavRevision(state.DistantEtag) {
		return ctx, condition, errDavObjectChanged
	}
	condition.etag = state.DistantEtag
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

func reserveDavPush(db *gorm.DB, sub *models.AddressBookSubscription, contact *models.Contact, digest string, deadline time.Time) (models.ContactSubscriptionState, bool, error) {
	return claimDavPush(db, sub, contact, digest, deadline, 0)
}

// A queued edit belongs to one mapping. Recheck its identity and request
// under the book lock so a competing worker cannot replay it after success.
func claimDavPush(db *gorm.DB, sub *models.AddressBookSubscription, contact *models.Contact, digest string, deadline time.Time, queuedID uint) (models.ContactSubscriptionState, bool, error) {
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
		if target.RetiringUID != nil {
			// Withdrawal completion rechecks ownership and queues the
			// current card if the contact has returned to this book.
			return nil
		}
		active := target.PushLeaseUntil != nil && target.PushLeaseUntil.After(time.Now())
		if queuedID != 0 {
			if target.ID != queuedID || active || !target.PushRequested && target.PushLeaseUntil == nil {
				return nil
			}
		}
		state = target
		// The per-service contact lock cannot coordinate different servers.
		// Claim this mapping only for the duration of the bounded request.
		// A second publisher must not replace its digest or release it on 412.
		if active {
			if !state.PushRequested && (state.CardDigest == "" || state.CardDigest != digest) {
				if err := tx.Exec("UPDATE contact_subscription_states SET push_requested = ? WHERE id = ?", true, state.ID).Error; err != nil {
					return err
				}
			}
			state = models.ContactSubscriptionState{}
			return nil
		}
		// PostgreSQL stores microseconds. Use the same value to fence late
		// responses on both engines, including after a process restart.
		until := deadline.UTC().Truncate(time.Microsecond)
		state.PushLeaseUntil = &until
		if state.ID != 0 {
			// Consume the request under the lease. Keep its previous value
			// in the claim so an explicit publisher also retries on failure.
			// A worker can stop between the claim and stageDavWrite.
			// An unsent creation still requires If-None-Match.
			if unsentDavCreate(state) {
				create, state.DistantURI = true, path
			}
			return tx.Exec("UPDATE contact_subscription_states SET push_lease_until = ?, push_requested = ?, distant_uri = ? WHERE id = ?", until, false, state.DistantURI, state.ID).Error
		}
		create = state.ContactID == ""
		state.ContactID, state.AddressBookSubscriptionID = contact.ID, sub.ID
		state.DistantURI, state.PendingCreate = path, create
		return tx.Create(&state).Error
	})
	return state, create, err
}

type davPushOutcome uint8

const (
	davPushFinished davPushOutcome = iota
	davCreateRejected
	davCreateDeferred
	davPushDeferred
	davPushUnconfirmed
)

// A contact timestamp alone cannot tell whether the exported card
// changed. For example an anniversary lives only in important dates.
func davExportChanged(tx *gorm.DB, id, vault, uid, digest string) (bool, error) {
	var latest models.Contact
	if err := preloadContactVCardRelations(tx).Take(&latest, "id = ? AND vault_id = ?", id, vault).Error; err != nil {
		return false, err
	}
	card := BuildContactVCard(&latest)
	if uid != "" {
		card.SetValue(vcard.FieldUID, uid)
	}
	return davCardDigest(card) != digest, nil
}

// Free the lease independently of the revision. A pull can confirm a PUT
// before its publisher receives the response. A later lease must survive.
func finishDavPush(db *gorm.DB, state models.ContactSubscriptionState, outcome davPushOutcome, exported *models.Contact, digest string) (bool, *models.ContactSubscriptionState, error) {
	var requested bool
	var retiring *models.ContactSubscriptionState
	err := CalendarWriteTransaction(db, func(tx *gorm.DB) error {
		rejected := outcome == davCreateRejected || outcome == davCreateDeferred
		var owner models.Contact
		found := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthShare}).
			Where("id = ? AND vault_id = ?", state.ContactID, exported.VaultID).Limit(1).Find(&owner)
		if found.Error != nil {
			return found.Error
		}
		owned := found.RowsAffected == 1
		var row models.ContactSubscriptionState
		result := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
			Where("id = ? AND push_lease_until = ?", state.ID, state.PushLeaseUntil).Limit(1).Find(&row)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		var newer bool
		// A post-commit worker may still be waiting for the process lock.
		// Check the actual projection before consuming its predecessor's
		// lease. A remote import changes the profile but not the local
		// edit marker and must not be echoed back as a new edit.
		localEdit := owner.LastUpdatedAt != nil && (exported.LastUpdatedAt == nil || !owner.LastUpdatedAt.Equal(*exported.LastUpdatedAt))
		if owned && row.RetiringUID == nil && !row.PushRequested && (localEdit || sameDavExport(&owner, exported)) {
			var err error
			newer, err = davExportChanged(tx, owner.ID, owner.VaultID, ptrToStr(owner.DistantUUID), digest)
			if err != nil {
				return err
			}
		}
		if rejected {
			// The rejection only covers the staged card. Removing its
			// mapping would also discard an edit queued by another server.
			// Leave retries to the next sync, especially after a 429.
			state.RetiringUID = row.RetiringUID
			publish := owned && (newer || row.PushRequested || row.RetiringUID != nil || outcome == davCreateDeferred)
			finished := endDavPublication(tx, state, publish)
			if finished.Error != nil || finished.RowsAffected == 1 {
				return finished.Error
			}
			// A pull has already advanced this revision. Release just our
			// lease below without resetting the accepted version.
		}
		requested = row.PushRequested
		if row.RetiringUID != nil {
			row.PushLeaseUntil, row.PushRequested = nil, false
			retiring, requested = &row, false
		}
		// A failed takeover stays queued for the next sync. Only a new
		// edit should cause an immediate export, or an outage loops here.
		// A pull may already have confirmed or superseded this digest
		// before the publisher learns that its response was lost.
		retry := outcome == davPushDeferred || outcome == davPushUnconfirmed && row.CardDigest == state.CardDigest
		// A local waiter will acquire the lock next. Persist its work for
		// restart without also sending it from the old worker.
		pending := newer || requested || retiring == nil && retry
		return tx.Exec("UPDATE contact_subscription_states SET push_lease_until = NULL, push_requested = ? WHERE id = ?", pending, state.ID).Error
	})
	return requested, retiring, err
}

// Both revision columns are nullable on legacy mappings. GORM reads an
// absent revision into the same empty Go string as an explicit empty tag.
func matchingDavState(tx *gorm.DB, state models.ContactSubscriptionState) *gorm.DB {
	return matchingDavWrite(tx, state).Where("COALESCE(rejected_etag, '') = ?", state.RejectedEtag)
}

// A delayed REPORT can record a conflict during a PUT. Its rejected
// revision is independent of the lease, base ETag and staged payload.
func matchingDavWrite(tx *gorm.DB, state models.ContactSubscriptionState) *gorm.DB {
	return matchingDavResource(tx, state).
		Where(map[string]any{"push_lease_until": state.PushLeaseUntil, "card_digest": state.CardDigest})
}

func matchingDavResource(tx *gorm.DB, state models.ContactSubscriptionState) *gorm.DB {
	return tx.Model(&models.ContactSubscriptionState{}).
		Where(map[string]any{"retiring_uid": state.RetiringUID}).
		Where("id = ? AND contact_id = ? AND address_book_subscription_id = ?", state.ID, state.ContactID, state.AddressBookSubscriptionID).
		Where("distant_uri = ? AND COALESCE(distant_etag, '') = ? AND pending_create = ?", state.DistantURI, state.DistantEtag, state.PendingCreate)
}

func checkPushMapping(tx *gorm.DB, sub *models.AddressBookSubscription, state models.ContactSubscriptionState) error {
	if taken, err := davPathOccupied(tx, sub, state.DistantURI, state.ContactID); err != nil {
		return err
	} else if taken {
		return errDavObjectChanged
	}
	return checkDavRevision(tx, state)
}

func checkDavRevision(tx *gorm.DB, state models.ContactSubscriptionState) error {
	var count int64
	if err := matchingDavState(tx, state).Count(&count).Error; err != nil {
		return err
	}
	if count != 1 {
		return errDavObjectChanged
	}
	return nil
}

// Record the exact outgoing version before doing I/O. In particular a
// restarted publisher must be able to prove that a newer ETag is its own
// lost update. Commit a recovered path and revision in the same operation.
func stageDavWrite(tx *gorm.DB, sub *models.AddressBookSubscription, state *models.ContactSubscriptionState, condition *davWriteCondition, digest string) error {
	if err := checkPushMapping(tx, sub, *state); err != nil {
		return err
	}
	if !sameDavObjectURI(sub, state.DistantURI, condition.path) {
		if taken, err := davPathOccupied(tx, sub, condition.path, state.ContactID); err != nil {
			return err
		} else if taken {
			return errDavObjectChanged
		}
		if err := moveDavMapping(tx, sub, state, condition.path); err != nil {
			return err
		}
	}
	// The ownership transaction holds the subscription and contact locks.
	// Staging is conditional on the version observed before the lookup.
	pending := condition.etag == ""
	changed := tx.Exec("UPDATE contact_subscription_states SET distant_etag = ?, pending_create = ?, card_digest = ? WHERE id IN (?)",
		condition.etag, pending, digest, matchingDavState(tx, *state).Select("id"))
	if changed.Error != nil {
		return changed.Error
	}
	if changed.RowsAffected != 1 {
		return errDavObjectChanged
	}
	state.DistantEtag, state.PendingCreate, state.CardDigest = condition.etag, pending, digest
	// An older delta can arrive before the network write even returns.
	return supersedeDavPull(tx, sub)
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
		digest := before.CardDigest
		if strongDavRevision(etag) {
			digest = ""
		} else {
			etag = ""
		}
		// A server can also assign a new Location on an update. A rejected
		// ETag protects against replay only at its original resource.
		moved := !sameDavObjectURI(sub, before.DistantURI, path)
		updates := map[string]any{
			"distant_uri": path, "distant_etag": etag, "pending_create": false,
			"card_digest": digest,
		}
		if moved {
			updates["rejected_etag"] = ""
			before.RejectedEtag = ""
		}
		changed := matchingDavWrite(tx, before).Updates(updates)
		if changed.Error != nil {
			return changed.Error
		}
		if changed.RowsAffected == 1 {
			// A new pull may have started during the PUT. Its response
			// cannot supersede this receipt, even for a tagless server.
			if err := supersedeDavPull(tx, sub); err != nil {
				return err
			}
			if moved {
				return moveLegacyDavPath(tx, sub, &before, path)
			}
			return nil
		}
		before.DistantURI, before.DistantEtag, before.PendingCreate = path, etag, false
		before.CardDigest = digest
		return checkPushMapping(tx, sub, before)
	})
}
