package services

import (
	"time"

	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func legacyLunarProjection(r *models.ContactReminder) bool {
	return lacksLunarSourceYear(r) && r.Year != nil && (*r.Year == 0 || *r.Year == 1) &&
		r.Month != nil && r.Day != nil && isYearlessLunarReminder(r)
}

// An earlier upgrade may have filled start_date using a placeholder
// Gregorian year or an impossible full fallback. The ordinary backfill
// only sees missing dates and linked reminders. Recheck these sources,
// including standalone one-offs, without rebuilding healthy series.
func repairLunarProjections(db *gorm.DB, now time.Time) error {
	var candidates []models.ContactReminder
	return db.Where("calendar_type = ? AND original_month IS NOT NULL AND original_day IS NOT NULL", "lunar").
		Where("original_year IS NULL AND year IS NOT NULL AND month IS NOT NULL AND day IS NOT NULL").
		FindInBatches(&candidates, reminderQueryBatchSize, func(batch *gorm.DB, _ int) error {
			for i := range candidates {
				r := &candidates[i]
				if !legacyLunarProjection(r) && hasReminderDate(r) {
					continue
				}
				if err := CalendarWriteTransaction(batch, func(tx *gorm.DB) error {
					var current models.ContactReminder
					result := reminderWrite(tx).Where("id = ?", r.ID).Limit(1).Find(&current)
					if result.Error != nil || result.RowsAffected == 0 || reminderDateChanged(&current, r) {
						return result.Error
					}
					if err := lockReminderRecipients(tx, current.ID); err != nil {
						return err
					}
					if !hasReminderDate(&current) {
						return deletePendingReminders(tx, "contact_reminder_id = ?", current.ID)
					}
					if !legacyLunarProjection(&current) {
						return nil
					}
					return repairLunarRecipientSchedules(tx, &current, now)
				}); err != nil {
					return err
				}
			}
			return nil
		}).Error
}

func repairLunarRecipientSchedules(tx *gorm.DB, r *models.ContactReminder, now time.Time) error {
	var rows []models.ContactReminderScheduled
	if err := tx.Preload("UserNotificationChannel.User").
		Where("contact_reminder_id = ? AND triggered_at IS NULL AND start_date IS NOT NULL", r.ID).
		Find(&rows).Error; err != nil {
		return err
	}
	for i := range rows {
		row := &rows[i]
		user := row.UserNotificationChannel.User
		if user == nil {
			continue
		}
		loc := userLocation(user)
		start, err := ensureReminderStart(tx, r, user, now.In(loc))
		if err != nil {
			return err
		}
		day := scheduledReminderDay(row, loc)
		// Compare civil occurrences. Retrying a correct delivery must not
		// reset its original instant, even after the preferred hour passes.
		if !scheduleFromStart(r, nil, day, start).day.Equal(day) {
			if err := pendingDelivery(tx, row).Delete(&models.ContactReminderScheduled{}).Error; err != nil {
				return err
			}
		}
	}
	return scheduleReminderRecipients(tx, r, now, nil)
}
