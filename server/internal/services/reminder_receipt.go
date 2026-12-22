package services

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

// Only keep what a local retry cannot recover from mutable or deleted
// rows. In particular, never serialize a channel, its URL or its user.
type reminderReceipt struct {
	ScheduleID             uint
	ScheduledAt, CreatedAt time.Time
	DueSince               *time.Time
	Day, SentAt            time.Time
	UserID                 string
	Target                 [32]byte
	Subject, Body          string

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

func (c *reminderDeliveryClaim) confirm(row *models.ContactReminderScheduled, day time.Time, subject, body string, now time.Time) error {
	ch, r := &row.UserNotificationChannel, &row.ContactReminder
	receipt := reminderReceipt{
		ScheduleID: row.ID, ScheduledAt: row.ScheduledAt, CreatedAt: row.CreatedAt, DueSince: row.DueSince,
		Day: day, SentAt: now, UserID: *ch.UserID, Target: reminderTarget(ch), Subject: subject, Body: body,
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
	confirmation := string(payload)
	if err := c.persistReceipt(confirmation); err != nil {
		// A transient failure may affect the confirmation write itself.
		// Try the complete transaction under the same claim before retrying it.
		if err := applyReminderReceipt(c.db, &owner, &receipt); err == nil {
			return nil
		}
		err = c.persistReceipt(confirmation)
		if err != nil {
			c.unsavedReceipt = confirmation
		}
		return err
	}
	return applyReminderReceipt(c.db, &owner, &receipt)
}

func (c *reminderDeliveryClaim) persistReceipt(payload string) error {
	return c.db.Model(&models.ContactReminderDeliveryClaim{}).
		Where("id = ? AND receipt IS NULL", c.id).UpdateColumn("receipt", payload).Error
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
	return db.Transaction(func(tx *gorm.DB) error {
		// This delete selects a single writer even if multiple replicas read
		// the same receipt. On rollback both the receipt and its lock survive.
		result := tx.Delete(&models.ContactReminderDeliveryClaim{}, claim.ID)
		if result.Error != nil {
			return fmt.Errorf("consume delivery claim: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			return nil
		}
		row := models.ContactReminderScheduled{
			ID: receipt.ScheduleID, ContactReminderID: claim.ContactReminderID, UserNotificationChannelID: claim.UserNotificationChannelID,
			ScheduledAt: receipt.ScheduledAt, CreatedAt: receipt.CreatedAt, DueSince: receipt.DueSince, StartDate: new(receipt.Day.Format(time.DateOnly)),
		}
		return recordReminderSuccess(tx, &row, receipt)
	})
}
