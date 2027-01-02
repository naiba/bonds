package services

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Preserve the original RFC3339 receipts. For instants outside its
// four-digit range, store seconds and the fractional part separately:
// a single Unix nanosecond count would already overflow in 2262.
type receiptInstant time.Time

func (i receiptInstant) MarshalJSON() ([]byte, error) {
	t := time.Time(i)
	if t.Year() >= 0 && t.Year() <= 9999 {
		return t.MarshalJSON()
	}
	return json.Marshal([2]int64{t.Unix(), int64(t.Nanosecond())})
}

func (i *receiptInstant) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || data[0] != '[' {
		return (*time.Time)(i).UnmarshalJSON(data)
	}
	var parts []int64
	if err := json.Unmarshal(data, &parts); err != nil {
		return err
	}
	if len(parts) != 2 || parts[1] < 0 || parts[1] >= 1e9 {
		return fmt.Errorf("invalid reminder receipt instant")
	}
	*i = receiptInstant(time.Unix(parts[0], parts[1]).UTC())
	return nil
}

// Only keep what a local retry cannot recover from mutable or deleted
// rows. In particular, never serialize a channel, its URL or its user.
type reminderReceipt struct {
	ScheduleID             uint
	ScheduledAt, CreatedAt receiptInstant
	DueSince               *receiptInstant
	Day                    time.Time
	SentAt                 receiptInstant
	UserID                 string
	Target                 [32]byte
	Subject, Body          string

	// Only the live sender confirms the streak. The durable receipt has
	// already committed that reset, so replay needs no failure boundary.
	lastFailure    reminderFailure
	failureResetAt *time.Time

	// Needed only when a channel disappears before its history is recorded.
	Type, CalendarType                       string
	Year, Month, Date                        *int
	OriginalYear, OriginalMonth, OriginalDay *int
}

func (r *reminderReceipt) originalSeries() *models.ContactReminder {
	return &models.ContactReminder{
		Type: r.Type, CalendarType: r.CalendarType, Year: r.Year, Month: r.Month, Day: r.Date,
		OriginalYear: r.OriginalYear, OriginalMonth: r.OriginalMonth, OriginalDay: r.OriginalDay,
	}
}

func reminderTarget(ch *models.UserNotificationChannel) [32]byte {
	return sha256.Sum256([]byte(ch.Type + "\x00" + ch.Content))
}

func (c *reminderDeliveryClaim) confirm(row *models.ContactReminderScheduled, day time.Time, subject, body string, now time.Time, lastFailure reminderFailure) error {
	ch, r := &row.UserNotificationChannel, &row.ContactReminder
	receipt := reminderReceipt{
		lastFailure: lastFailure, failureResetAt: ch.FailureResetAt,
		ScheduleID: row.ID, ScheduledAt: receiptInstant(row.ScheduledAt), CreatedAt: receiptInstant(row.CreatedAt), DueSince: (*receiptInstant)(row.DueSince),
		Day: day, SentAt: receiptInstant(now), UserID: *ch.UserID, Target: reminderTarget(ch), Subject: subject, Body: body,
		Type: r.Type, CalendarType: r.CalendarType, Year: r.Year, Month: r.Month, Date: r.Day,
		OriginalYear: r.OriginalYear, OriginalMonth: r.OriginalMonth, OriginalDay: r.OriginalDay,
	}
	owner := models.ContactReminderDeliveryClaim{ID: c.id, ContactReminderID: row.ContactReminderID, UserNotificationChannelID: row.UserNotificationChannelID}
	payload, err := json.Marshal(&receipt)
	if err != nil {
		return err
	}
	// Commit confirmation separately. A rollback while writing the log,
	// counters or successor must leave a recoverable claim on every replica.
	owner.Receipt = new(string(payload))
	save := func() error { return persistReminderReceipt(c.db, &owner, &receipt) }
	if err := save(); err != nil {
		// A write may fail even though the full accounting transaction
		// can still commit. Only the live sender may use this fallback.
		if err := consumeReminderReceipt(c.db, &owner, &receipt, true); err == nil {
			return nil
		}
		err = save()
		if err != nil {
			c.retryResult = save
		}
		return err
	}
	return applyReminderReceipt(c.db, &owner, &receipt)
}

func persistReminderReceipt(db *gorm.DB, owner *models.ContactReminderDeliveryClaim, receipt *reminderReceipt) error {
	return db.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&models.ContactReminderDeliveryClaim{}).
			Where("id = ? AND receipt IS NULL", owner.ID).UpdateColumn("receipt", *owner.Receipt)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			// Expiry removes the lease, not the provider acceptance. Reinsert
			// just this confirmation, never overwrite the replacement sender.
			copy := *owner
			insert := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoNothing: true}).Create(&copy)
			if insert.Error != nil || insert.RowsAffected == 0 {
				return insert.Error
			}
			// A commit can succeed even if the sender missed its response.
			// Check after reclaiming this ID so concurrent consumption is visible.
			// Channel deletion also deletes history, even when it happens
			// after consumption. Older deliveries may only have history.
			var accepted int64
			if err := tx.Model(&models.ContactReminderAcceptance{}).Where("delivery_id = ?", owner.ID).Count(&accepted).Error; err != nil {
				return err
			}
			if accepted != 0 {
				return tx.Delete(&copy).Error
			}
			var logged int64
			if err := tx.Model(&models.UserNotificationSent{}).Where("reminder_delivery_id = ?", owner.ID).Count(&logged).Error; err != nil {
				return err
			}
			if logged > 0 {
				return tx.Delete(&copy).Error
			}
		}
		var channel models.UserNotificationChannel
		if err := reminderWrite(tx).Where("id = ?", owner.UserNotificationChannelID).Limit(1).Find(&channel).Error; err != nil {
			return err
		}
		return confirmChannelSuccess(tx, &channel, receipt)
	})
}

func reminderFailures(db *gorm.DB, channelID uint) *gorm.DB {
	return db.Model(&models.UserNotificationSent{}).
		Where("user_notification_channel_id = ? AND reminder_delivery_id IS NOT NULL AND error IS NOT NULL", channelID).
		Where("excluded_from_streak = ?", false)
}

type reminderFailure struct {
	ID, ReminderDeliveryID uint
}

func lastReminderFailure(db *gorm.DB, channelID uint) (reminderFailure, error) {
	var last reminderFailure
	err := reminderFailures(db, channelID).Select("id, reminder_delivery_id").Order("id DESC").Limit(1).Find(&last).Error
	return last, err
}

// Update the streak in the confirmation transaction. History may remain
// unavailable across later attempts, and replay must never reset them.
func confirmChannelSuccess(tx *gorm.DB, channel *models.UserNotificationChannel, receipt *reminderReceipt) error {
	if channel.UserID == nil || *channel.UserID != receipt.UserID || reminderTarget(channel) != receipt.Target {
		return nil
	}
	if !sameFailurePeriod(channel.FailureResetAt, receipt.failureResetAt) {
		return nil
	}
	// Storage may have been down even for the confirmation itself. Only
	// reminder failures after this acceptance belong to the current streak.
	var later int64
	if channel.Fails == 0 && !channel.DisabledByFailures {
		// Success orders rejections by provider return. Moving the manual
		// reset marker here would also exclude later in-flight failures.
		return nil
	}
	// A failed commit can roll back or merely lose its reply. SQLite
	// can reuse a rolled-back history ID, so exclude only the observed
	// delivery itself at that boundary. Its claim ID is already durable.
	last := receipt.lastFailure
	if err := reminderFailures(tx, channel.ID).
		Where("id >= ? AND reminder_delivery_id <> ?", last.ID, last.ReminderDeliveryID).
		Count(&later).Error; err != nil {
		return err
	}
	// A newer success or manual reset may already have cleared part of
	// that suffix. A late confirmation can only shorten the current streak.
	later = min(later, int64(channel.Fails))
	updates := map[string]any{"fails": later}
	// Auto-paused channels keep their schedules through edits. Resume
	// those rows in place, including attempts already due before recovery.
	if channel.DisabledByFailures && later < maxChannelFails {
		updates["active"] = true
		updates["disabled_by_failures"] = false
	}
	return tx.Model(channel).Updates(updates).Error
}

func recoverReminderReceipts(db *gorm.DB) error {
	var claims []models.ContactReminderDeliveryClaim
	return db.Where("receipt IS NOT NULL").FindInBatches(&claims, reminderQueryBatchSize, func(tx *gorm.DB, _ int) error {
		for i := range claims {
			claim := &claims[i]
			var receipt reminderReceipt
			err := json.Unmarshal([]byte(*claim.Receipt), &receipt)
			if err == nil {
				err = applyReminderReceipt(tx, claim, &receipt)
			}
			if err != nil {
				log.Printf("[reminder-scheduler] Recover confirmation %d: %v", claim.ID, err)
			}
		}
		return nil
	}).Error
}

func applyReminderReceipt(db *gorm.DB, claim *models.ContactReminderDeliveryClaim, receipt *reminderReceipt) error {
	return consumeReminderReceipt(db, claim, receipt, false)
}

func consumeReminderReceipt(db *gorm.DB, claim *models.ContactReminderDeliveryClaim, receipt *reminderReceipt, confirm bool) error {
	return db.Transaction(func(tx *gorm.DB) error {
		// This delete selects a single writer even if multiple replicas read
		// the same receipt. On rollback both the receipt and its lock survive.
		scope := tx.Where("receipt IS NOT NULL")
		if confirm {
			scope = tx.Where("receipt IS NULL")
		}
		result := scope.Delete(&models.ContactReminderDeliveryClaim{}, claim.ID)
		if result.Error != nil {
			return fmt.Errorf("consume delivery claim: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			if confirm {
				// We have no durable receipt yet. Retry the confirmation
				// even if the original lease disappeared during the outage.
				return fmt.Errorf("unconfirmed claim %d unavailable", claim.ID)
			}
			return nil
		}
		row := models.ContactReminderScheduled{
			ID: receipt.ScheduleID, ContactReminderID: claim.ContactReminderID, UserNotificationChannelID: claim.UserNotificationChannelID,
			ScheduledAt: time.Time(receipt.ScheduledAt), CreatedAt: time.Time(receipt.CreatedAt), DueSince: (*time.Time)(receipt.DueSince), StartDate: new(receipt.Day.Format(time.DateOnly)),
		}
		return recordReminderSuccess(tx, claim.ID, &row, receipt, confirm)
	})
}
