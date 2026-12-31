package services

import (
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Persist separately from mapping settlement. A rolled-back UPDATE or
// DELETE must not turn a known refusal into a lost HTTP response. Movement
// may have requested withdrawal in the meantime, without changing the PUT.
func recordDavRejection(db *gorm.DB, staged models.ContactSubscriptionState) error {
	return CalendarWriteTransaction(db, func(tx *gorm.DB) error {
		// Exclude new claims, imports and unlinking while we lock the
		// staged mapping. An independent pull conflict can finish in
		// either order and only needs a shared view of the same book.
		var book models.AddressBookSubscription
		locked := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthShare}).
			Select("id").Where("id = ?", staged.AddressBookSubscriptionID).Limit(1).Find(&book)
		if locked.Error != nil || locked.RowsAffected == 0 {
			return locked.Error
		}
		var current models.ContactSubscriptionState
		res := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
			Where("id = ? AND push_attempt_id = ? AND push_lease_until = ?", staged.ID, staged.PushAttemptID, staged.PushLeaseUntil).
			Limit(1).Find(&current)
		if res.Error != nil || res.RowsAffected == 0 || !sameDavAttempt(current, staged) {
			return res.Error
		}
		// A commit can succeed even if the sender loses its acknowledgement.
		// The locked mapping identifies the only attempt still eligible for
		// settlement. Never treat a conflicting receipt as this attempt's.
		var saved models.DavPutRejection
		found := tx.Where("state_id = ?", current.ID).Limit(1).Find(&saved)
		if found.Error != nil || saved.AttemptID == current.PushAttemptID {
			return found.Error
		}
		if found.RowsAffected != 0 {
			return tx.Model(&saved).UpdateColumn("attempt_id", current.PushAttemptID).Error
		}
		return tx.Create(&models.DavPutRejection{
			StateID: current.ID, AttemptID: current.PushAttemptID,
		}).Error
	})
}

func sameDavAttempt(row, staged models.ContactSubscriptionState) bool {
	return staged.PushAttemptID != "" && staged.PushAttemptID == row.PushAttemptID &&
		row.AddressBookSubscriptionID == staged.AddressBookSubscriptionID && row.ContactID == staged.ContactID &&
		row.PendingCreate == staged.PendingCreate && row.DistantURI == staged.DistantURI &&
		row.DistantEtag == staged.DistantEtag && row.CardDigest == staged.CardDigest
}

// The sender and a restarting worker settle under the same mapping lock.
// A rejected update still owns its old revision. A rejected create has
// nothing to withdraw. Only a later edit or return to this book can ask
// for a new reservation. Never spend a network attempt on settlement.
func settleDavRejection(tx *gorm.DB, row *models.ContactSubscriptionState, owned bool) error {
	id, attempt := row.ID, row.PushAttemptID
	if row.PendingCreate {
		publish := owned && (row.PushRequested || row.RetiringUID != nil)
		result := endDavPublication(tx, *row, publish, "")
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errDavObjectChanged
		}
		if publish {
			row.DistantURI, row.DistantEtag, row.RejectedEtag, row.RejectedDigest = "", "", "", ""
			row.RetiringUID, row.PushRequested = nil, true
		} else {
			*row = models.ContactSubscriptionState{}
		}
	} else {
		row.PushRequested = owned && row.RetiringUID == nil && row.PushRequested
		if err := tx.Model(row).UpdateColumns(map[string]any{
			"push_attempt_id": "", "card_digest": "", "push_lease_until": nil, "push_requested": row.PushRequested,
		}).Error; err != nil {
			return err
		}
	}
	row.PushAttemptID, row.CardDigest, row.PushLeaseUntil = "", "", nil
	return tx.Where("state_id = ? AND attempt_id = ?", id, attempt).Delete(&models.DavPutRejection{}).Error
}

// Hold the book lock before resolving ownership, then re-read the mapping
// for update. A receipt found before locking may already be consumed.
func recoverDavRejections(tx *gorm.DB, book, contact string) error {
	var pending []models.ContactSubscriptionState
	query := tx.Table("dav_put_rejections AS r").Select("s.*").
		// Scan the small set of outstanding refusals first. SQLite would
		// otherwise scan the whole book for each member of a REPORT.
		Joins("CROSS JOIN contact_subscription_states AS s").
		Where("s.id = r.state_id AND s.push_attempt_id = r.attempt_id").
		Where("s.address_book_subscription_id = ?", book)
	if contact != "" {
		query = query.Where("s.contact_id = ?", contact)
	}
	if err := query.Order("s.contact_id").Find(&pending).Error; err != nil {
		return err
	}
	for i := range pending {
		if err := recoverDavRejection(tx, &pending[i]); err != nil {
			return err
		}
	}
	return nil
}

// A move may be the first operation after a rejected update. Hand the
// withdrawal worker the settled revision, never the old PUT lease or a
// different attempt which happens to own the same contact.
func recoverDavRejection(tx *gorm.DB, state *models.ContactSubscriptionState) error {
	owned, err := ownsDavPublication(tx, *state)
	if err != nil {
		return err
	}
	refusal := tx.Model(&models.DavPutRejection{}).Select("1").
		Where("state_id = ? AND attempt_id = ?", state.ID, state.PushAttemptID)
	var current models.ContactSubscriptionState
	res := matchingDavState(tx, *state).Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
		Where("EXISTS (?)", refusal).Limit(1).Find(&current)
	if res.Error != nil || res.RowsAffected == 0 {
		return res.Error
	}
	if err := settleDavRejection(tx, &current, owned); err != nil {
		return err
	}
	*state = current
	return nil
}

// Bulk deletions also run on upgrades without foreign-key cascades.
func removeDavMappings(tx, mappings *gorm.DB) error {
	ids := mappings.Session(&gorm.Session{}).Model(&models.ContactSubscriptionState{}).Select("id")
	if err := tx.Where("state_id IN (?)", ids).Delete(&models.DavPutRejection{}).Error; err != nil {
		return err
	}
	return mappings.Delete(&models.ContactSubscriptionState{}).Error
}
