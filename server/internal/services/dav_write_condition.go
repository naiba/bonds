package services

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/google/uuid"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type davConditionKey struct{}
type davWriteCondition struct {
	source       string
	path         string
	etag         string
	sent         bool
	status       int
	cardRejected bool
	confirmed    bool
	withdrawal   davWithdrawalResult
}

func needsDavRevisionLookup(state models.ContactSubscriptionState) bool {
	return state.CardDigest != "" || state.DistantEtag == "" || state.RejectedEtag != "" || state.RejectedDigest != ""
}

// A new href may already be occupied on the server. Existing mappings
// require a strong revision, even for a queued deletion after a move.
func conditionalDavWrite(ctx context.Context, client CardDAVClient, sub *models.AddressBookSubscription, state models.ContactSubscriptionState, uid string, outgoing vcard.Card, create bool) (context.Context, *davWriteCondition, error) {
	condition := &davWriteCondition{path: state.DistantURI}
	if outgoing != nil {
		condition.source = davPublicationSource(sub.VaultID, state.ContactID)
	}
	ctx = context.WithValue(ctx, davConditionKey{}, condition)
	if create {
		return ctx, condition, nil
	}
	if needsDavRevisionLookup(state) {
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

// A pull can replace the birthday and advance its mapping between
// subscriptions. Never pair that newer ETag with an old local edit,
// even if the UID did not change.
var errDavExportOutdated = errors.New("contact edited since vCard export")

func localDavEdit(current, exported *models.Contact) bool {
	return current.LastUpdatedAt != nil && (exported.LastUpdatedAt == nil || !current.LastUpdatedAt.Equal(*exported.LastUpdatedAt))
}

func checkDavExport(current, exported *models.Contact) error {
	if ptrToStr(current.DistantUUID) != ptrToStr(exported.DistantUUID) ||
		ptrToStr(current.DistantEtag) != ptrToStr(exported.DistantEtag) {
		return errDavObjectChanged
	}
	// A committed job edit can change the projection between export
	// and claim, even when it only advances the local edit marker.
	// Allow the same queued mapping to reload it before any PUT.
	if localDavEdit(current, exported) {
		return errDavExportOutdated
	}
	if !current.UpdatedAt.Equal(exported.UpdatedAt) {
		return errDavObjectChanged
	}
	return nil
}

func reserveDavPush(db *gorm.DB, sub *models.AddressBookSubscription, contact *models.Contact, digest string, deadline time.Time) (models.ContactSubscriptionState, bool, error) {
	return claimDavPush(db, sub, contact, func(state models.ContactSubscriptionState) bool {
		return sameDavExport(state.CardDigest, digest)
	}, deadline, 0, false)
}

// A strong receipt can arrive through REPORT while the original HTTP
// request is still outstanding. Its lease still fences withdrawal, but
// an expired lease alone is not evidence that a PUT is missing.
func confirmedDavVersion(state models.ContactSubscriptionState) bool {
	return !state.PendingCreate && state.CardDigest == "" && strongDavRevision(state.DistantEtag)
}

// Publication and withdrawal spend one automatic attempt at the same
// boundary, before any fallible preparation. Only the worker that acquires
// the lease can prepare a client or record a failure for this attempt.
func claimDavLease(tx *gorm.DB, state *models.ContactSubscriptionState, deadline time.Time, scheduled bool) (bool, error) {
	// PostgreSQL stores microseconds. Fence late responses with the
	// same value on both engines, including after a process restart.
	until := deadline.UTC().Truncate(time.Microsecond)
	claim := matchingDavState(tx, *state).
		Where("push_lease_until IS NULL OR push_lease_until <= ?", time.Now().UTC())
	updates := map[string]any{"push_lease_until": until, "push_attempt_id": ""}
	if state.RetiringUID == nil {
		// A crash before staging must not make the previous strong
		// receipt look like an acknowledgement of the new intent.
		updates["push_requested"] = confirmedDavVersion(*state)
	}
	if scheduled {
		claim = claim.Where("scheduled_attempts < ?", maxScheduledDavAttempts)
		updates["scheduled_attempts"] = gorm.Expr("scheduled_attempts + 1")
	}
	result := claim.UpdateColumns(updates)
	if result.Error != nil || result.RowsAffected != 1 {
		return false, result.Error
	}
	state.PushLeaseUntil, state.PushAttemptID = &until, ""
	return true, nil
}

// Before discovery, davCreatePath uses the subscription entry point.
// Only discard an unconfirmed filename directly under that provisional
// collection. A staged digest can still represent a successful PUT.
func provisionalDavReservation(sub *models.AddressBookSubscription, state models.ContactSubscriptionState) bool {
	if sub.AddressBookPath == "" || !unsentDavCreate(state) || state.DistantEtag != "" || state.RetiringUID != nil {
		return false
	}
	path, _, _ := strings.Cut(state.DistantURI, "?")
	slash := strings.LastIndexByte(path, '/')
	if slash < 0 {
		return false
	}
	filename := path[slash+1:]
	return sameDavObjectURI(sub, state.DistantURI, davBookResource(sub, sub.URI, filename)) &&
		!sameDavObjectURI(sub, state.DistantURI, davBookResource(sub, sub.AddressBookPath, filename))
}

// A queued edit belongs to one mapping. Recheck its identity and request
// under the book lock so a competing worker cannot replay it after success.
func claimDavPush(db *gorm.DB, sub *models.AddressBookSubscription, contact *models.Contact, matchesActive func(models.ContactSubscriptionState) bool, deadline time.Time, queuedID uint, scheduled bool) (models.ContactSubscriptionState, bool, error) {
	var state models.ContactSubscriptionState
	var create bool
	err := withPushOwner(db, sub, contact.ID, func(tx *gorm.DB, current *models.Contact) error {
		if err := checkDavExport(current, contact); err != nil {
			return err
		}
		if err := recoverDavRejections(tx, sub.ID, current.ID); err != nil {
			return err
		}
		target, err := davPushMapping(tx, current, sub)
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
			if !target.PushRequested && confirmedDavVersion(target) {
				// This is the last fence of an acknowledged PUT. A different
				// claimant or a new request must not be cleared by a stale scan.
				return matchingDavState(tx, target).Where("push_requested = ?", false).
					UpdateColumns(map[string]any{"push_lease_until": nil, "push_attempt_id": ""}).Error
			}
		}
		state = target
		// The per-service contact lock cannot coordinate different servers.
		// Claim this mapping only for the duration of the bounded request.
		// A second publisher must not replace its digest or release it on 412.
		if active {
			if !state.PushRequested && !matchesActive(state) {
				if err := tx.Exec("UPDATE contact_subscription_states SET push_requested = ?, scheduled_attempts = 0 WHERE id = ?", true, state.ID).Error; err != nil {
					return err
				}
			}
			state = models.ContactSubscriptionState{}
			return nil
		}
		// Keep the prior intent in the claim snapshot. An expired lease
		// may be its only evidence if the first worker stopped before
		// staging. An unsent takeover must not discard that reservation.
		state.PushRequested = state.PushRequested || state.PushLeaseUntil != nil
		if state.ID != 0 {
			// Replace the provisional reservation and restart its budget once,
			// under the same lock as the claim. This also repairs old books
			// where discovery completed after the last scheduled attempt.
			if provisionalDavReservation(sub, state) {
				cleared := matchingDavState(tx, state).UpdateColumns(map[string]any{"distant_uri": "", "dav_filename_key": models.DavFilenameKey(""), "scheduled_attempts": 0})
				if cleared.Error != nil {
					return cleared.Error
				}
				if cleared.RowsAffected != 1 {
					return errDavObjectChanged
				}
				state.DistantURI = ""
				state.ScheduledAttempts = 0
			}
			claimed, err := claimDavLease(tx, &state, deadline, scheduled)
			if !claimed {
				state = models.ContactSubscriptionState{}
			}
			create = unsentDavCreate(state)
			return err
		}
		// Only a one-off call can have no queued mapping.
		path, err := davPushPath(tx, sub, state, contact.ID)
		if err != nil {
			return err
		}
		until := deadline.UTC().Truncate(time.Microsecond)
		state.PushLeaseUntil = &until
		create = state.ContactID == ""
		state.ContactID, state.AddressBookSubscriptionID = contact.ID, sub.ID
		state.DistantURI, state.PendingCreate = path, create
		// Legacy contacts can supply an established version on first claim.
		state.PushRequested = confirmedDavVersion(state)
		return tx.Create(&state).Error
	})
	return state, create, err
}

type davPushOutcome uint8

const (
	davPushFinished davPushOutcome = iota
	davPushRejected
	davPushDeferred
	davPushUnconfirmed
	davPushNotSent
	davPushPreparationFailed
)

// Classify the actual request independently of the worker that sent it.
// Only an unconfirmed write might already exist on the server. Its digest
// must survive until a lookup or REPORT establishes what happened.
func (c davWriteCondition) putFailure() davPushOutcome {
	if !c.sent && c.status == 0 {
		return davPushNotSent
	}
	if c.cardRejected {
		return davPushRejected
	}
	switch c.status {
	case http.StatusBadRequest, http.StatusPreconditionFailed, http.StatusRequestEntityTooLarge,
		http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return davPushRejected
	}
	if c.status < http.StatusBadRequest || c.status >= http.StatusInternalServerError {
		return davPushUnconfirmed
	}
	return davPushDeferred
}

// A contact timestamp alone cannot tell whether the exported card
// changed. For example an anniversary lives only in important dates.
func davExportChanged(tx *gorm.DB, state models.ContactSubscriptionState, vault, digest string) (bool, error) {
	var latest models.Contact
	if err := preloadContactVCardRelations(tx).Take(&latest, "id = ? AND vault_id = ?", state.ContactID, vault).Error; err != nil {
		return false, err
	}
	card := davSubscriptionCard(BuildContactVCard(&latest), &latest, state)
	return !sameDavSubscriptionExport(state, card, digest, davCardDigest(card)), nil
}

type davPushReceipt struct {
	book       *models.AddressBookSubscription
	path, etag string
	recovered  bool
}

// Commit a receipt and release its lease together. A crash between the
// two would turn a confirmed PUT into another write on the next sync.
// A failed attempt can still release its lease after ownership changes.
func finishDavPush(db *gorm.DB, state models.ContactSubscriptionState, outcome davPushOutcome, exported *models.Contact, digest string, receipt *davPushReceipt) (bool, *models.ContactSubscriptionState, error) {
	var requested bool
	var retiring *models.ContactSubscriptionState
	err := CalendarWriteTransaction(db, func(tx *gorm.DB) error {
		if receipt != nil {
			if err := checkPushBook(tx, receipt.book); err != nil {
				return err
			}
		}
		// An unsent one-off reservation has no durable request to retry.
		// A queued edit, however, must survive the same client failure.
		clearAttempt := outcome == davPushRejected || outcome == davPushDeferred || outcome == davPushNotSent
		deferWrite := outcome == davPushDeferred || outcome == davPushNotSent && state.PushRequested
		var owner models.Contact
		found := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthShare}).
			Where("id = ? AND vault_id = ?", state.ContactID, exported.VaultID).Limit(1).Find(&owner)
		if found.Error != nil {
			return found.Error
		}
		owned := found.RowsAffected == 1
		if receipt != nil {
			if !owned {
				return errDavObjectChanged
			}
			if err := receipt.save(tx, state, localDavEdit(&owner, exported)); err != nil {
				return err
			}
		}
		var row models.ContactSubscriptionState
		result := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
			Where("id = ? AND push_lease_until = ? AND push_attempt_id = ?", state.ID, state.PushLeaseUntil, state.PushAttemptID).Limit(1).Find(&row)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		// No outgoing card has been staged. A previous unconfirmed PUT
		// can still own the digest, or REPORT may have just confirmed it.
		// Do not clear either fact or try to export the failing card again.
		if outcome == davPushPreparationFailed {
			pending := row.PushRequested || state.PushRequested && row.CardDigest == state.CardDigest
			if row.RetiringUID != nil {
				row.PushLeaseUntil, row.PushRequested = nil, false
				retiring, pending = &row, false
			}
			return tx.Model(&row).UpdateColumns(map[string]any{"push_lease_until": nil, "push_requested": pending}).Error
		}
		// A lookup failure before staging leaves our own preparation
		// request in the row. Recheck the projection below to distinguish
		// a later edit from this attempt, without immediately retrying it.
		if confirmedDavVersion(state) && state.DistantEtag == row.DistantEtag && row.CardDigest == "" {
			row.PushRequested = false
		}
		var newer bool
		// A post-commit worker may still be waiting for the process lock.
		// Check the actual projection before consuming its predecessor's
		// lease. A remote import changes the profile but not the local
		// edit marker and must not be echoed back as a new edit.
		if owned && row.RetiringUID == nil && (localDavEdit(&owner, exported) || checkDavExport(&owner, exported) == nil) && (!row.PushRequested || receipt != nil) {
			var err error
			newer, err = davExportChanged(tx, row, owner.VaultID, digest)
			if err != nil {
				return err
			}
			// A waiting editor may have saved the same card. Only a
			// confirmed matching export satisfies that request.
			if receipt != nil && digest != "" && !newer {
				row.PushRequested = false
			}
		}
		if outcome == davPushRejected && sameDavAttempt(row, state) {
			row.PushRequested = row.PushRequested || newer
			if err := settleDavRejection(tx, &row, owned); err != nil {
				return err
			}
			if row.RetiringUID != nil {
				retiring = &row
			}
			requested = row.PushRequested
			return nil
		}
		if clearAttempt && state.PendingCreate {
			// The rejection only covers the staged card. Removing its
			// mapping would also discard an edit queued by another server.
			// Leave retries to the next sync, especially after a 429.
			state.RetiringUID = row.RetiringUID
			publish := owned && (newer || row.PushRequested || row.RetiringUID != nil || deferWrite)
			// A deferred create can have reserved an alternative name
			// because the preferred path belongs to another UID.
			var reservation string
			if deferWrite {
				reservation = state.DistantURI
			}
			finished := endDavPublication(tx, state, publish, reservation)
			if finished.Error != nil || finished.RowsAffected == 1 {
				return finished.Error
			}
			// A pull has already advanced this revision. Release just our
			// lease below without resetting the accepted version.
		}
		// A late rejection (including 429) belongs only to the staged
		// update. A REPORT may already have confirmed it. Decide whether
		// to retry before clearing the digest, under the same row lock.
		sameAttempt := row.CardDigest == state.CardDigest
		if sameAttempt && clearAttempt {
			if err := tx.Model(&row).UpdateColumn("card_digest", "").Error; err != nil {
				return err
			}
			row.CardDigest = ""
		}
		requested = row.PushRequested
		if row.RetiringUID != nil {
			// The next claim compares both fences with the committed row.
			// Keeping the old attempt ID would defer withdrawal until a sync.
			row.PushLeaseUntil, row.PushAttemptID, row.PushRequested = nil, "", false
			retiring, requested = &row, false
		}
		// A failed takeover stays queued for the next sync. Only a new
		// edit should cause an immediate export, or an outage loops here.
		// A pull may already have confirmed or superseded this digest
		// before the publisher learns that its response was lost.
		retry := sameAttempt && (deferWrite || outcome == davPushUnconfirmed)
		// Only an explicit request prompts an immediate retry. Also
		// persist changes detected before their notification arrives.
		pending := newer || requested || retiring == nil && retry
		return tx.Exec("UPDATE contact_subscription_states SET push_lease_until = NULL, push_attempt_id = '', push_requested = ? WHERE id = ?", pending, state.ID).Error
	})
	return requested, retiring, err
}

// Both revision columns are nullable on legacy mappings. GORM reads an
// absent revision into the same empty Go string as an explicit empty tag.
func matchingDavState(tx *gorm.DB, state models.ContactSubscriptionState) *gorm.DB {
	return matchingDavWrite(tx, state).Where("COALESCE(rejected_etag, '') = ? AND rejected_digest = ?", state.RejectedEtag, state.RejectedDigest)
}

// A delayed REPORT can record a conflict during a PUT. Its rejected
// revision is independent of the lease, base ETag and staged payload.
func matchingDavWrite(tx *gorm.DB, state models.ContactSubscriptionState) *gorm.DB {
	return matchingDavResource(tx, state).
		Where(map[string]any{"push_lease_until": state.PushLeaseUntil, "card_digest": state.CardDigest, "push_attempt_id": state.PushAttemptID})
}

func matchingDavResource(tx *gorm.DB, state models.ContactSubscriptionState) *gorm.DB {
	return tx.Model(&models.ContactSubscriptionState{}).
		Where(map[string]any{"retiring_uid": state.RetiringUID, "assigned_uid": state.AssignedUID, "awaiting_uid": state.AwaitingUID}).
		Where("id = ? AND contact_id = ? AND address_book_subscription_id = ?", state.ID, state.ContactID, state.AddressBookSubscriptionID).
		Where("distant_uri = ? AND COALESCE(distant_etag, '') = ? AND pending_create = ?", state.DistantURI, state.DistantEtag, state.PendingCreate)
}

var errDavPathOccupied = fmt.Errorf("%w: path occupied", errDavObjectChanged)

// Return the live request along with the revision check. A local edit
// can be queued while this lease is preparing its export.
func checkPushMapping(tx *gorm.DB, sub *models.AddressBookSubscription, state models.ContactSubscriptionState) (bool, error) {
	if taken, err := davPathOccupied(tx, sub, state.DistantURI, state.ContactID); err != nil {
		return false, err
	} else if taken {
		return false, errDavPathOccupied
	}
	return checkDavRevision(tx, state)
}

func checkDavRevision(tx *gorm.DB, state models.ContactSubscriptionState) (bool, error) {
	var current models.ContactSubscriptionState
	result := matchingDavState(tx, state).Select("push_requested").Limit(1).Find(&current)
	if result.Error != nil {
		return false, result.Error
	}
	if result.RowsAffected != 1 {
		return false, errDavObjectChanged
	}
	return current.PushRequested, nil
}

// Record the exact outgoing version before doing I/O. In particular a
// restarted publisher must be able to prove that a newer ETag is its own
// lost update. Commit a recovered path and revision in the same operation.
func stageDavWrite(tx *gorm.DB, sub *models.AddressBookSubscription, state *models.ContactSubscriptionState, condition *davWriteCondition, digest string) error {
	moving := !sameDavObjectURI(sub, state.DistantURI, condition.path)
	var requested bool
	var err error
	if moving && unsentDavCreate(*state) {
		// A queued contact can still have no name, or a reservation
		// that is now occupied. Only the selected destination must be free.
		requested, err = checkDavRevision(tx, *state)
	} else {
		requested, err = checkPushMapping(tx, sub, *state)
	}
	if err != nil {
		return err
	}
	if moving {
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
	attemptID := uuid.NewString()
	updates := map[string]any{"distant_etag": condition.etag, "pending_create": pending, "card_digest": digest, "push_attempt_id": attemptID}
	if requested {
		// Even a first PUT may already include a second edit, such as
		// an anniversary added before export. Consume it at staging or
		// rejecting the combined card would leave it queued for replay.
		newer, err := davExportChanged(tx, *state, sub.VaultID, digest)
		if err != nil {
			return err
		}
		updates["push_requested"] = newer
	}
	changed := matchingDavState(tx, *state).UpdateColumns(updates)
	if changed.Error != nil {
		return changed.Error
	}
	if changed.RowsAffected != 1 {
		return errDavObjectChanged
	}
	state.PushAttemptID = attemptID
	state.DistantEtag, state.PendingCreate, state.CardDigest = condition.etag, pending, digest
	// An older delta can arrive before the network write even returns.
	return supersedeDavPull(tx, sub)
}

// Only a receipt matching the current export confirms its date identity.
func confirmDavProperties(tx *gorm.DB, contactID string, updates map[string]any) error {
	anniversary, err := currentDavAnniversaryID(tx, contactID)
	if err != nil {
		return err
	}
	updates["anniversary_id"] = anniversary
	updates["unpublished_properties"] = 0
	updates["rejected_local_at"] = nil
	updates["rejected_birthday_digest"] = ""
	return nil
}

// A response can race with a pull of the exact same revision, an unlink,
// or a change to the subscription. Only the first case is idempotent.
func (r *davPushReceipt) save(tx *gorm.DB, before models.ContactSubscriptionState, editedDuringPut bool) error {
	sub, path, etag := r.book, r.path, r.etag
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
		"distant_uri": path, "dav_filename_key": models.DavFilenameKey(path), "distant_etag": etag, "pending_create": false,
		"card_digest": digest,
	}
	// The new ETag is valid for the next conditional write, but a late
	// receipt cannot confirm another edit committed during this PUT.
	if editedDuringPut {
		updates["updated_at"] = before.UpdatedAt
	} else {
		if err := confirmDavProperties(tx, before.ContactID, updates); err != nil {
			return err
		}
	}
	if before.PendingCreate && etag != "" && !r.recovered {
		updates["awaiting_uid"] = true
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
			return recordDavPathChange(tx, sub, &before, path)
		}
		return nil
	}
	before.DistantURI, before.DistantEtag, before.PendingCreate = path, etag, false
	before.CardDigest = digest
	_, err := checkPushMapping(tx, sub, before)
	return err
}
