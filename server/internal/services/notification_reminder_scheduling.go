package services

import (
	"fmt"
	"time"

	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func scheduleAllContactReminders(db *gorm.DB, channelID uint, userID string) error {
	return scheduleChannelReminders(db, channelID, userID, false, nil)
}

// Only existing active deliveries can follow a clock change into the
// past. A new or reactivated channel has no such entitlement.
func resetChangedDeliveryTimes(db *gorm.DB, channel *models.UserNotificationChannel, previous *time.Location, local time.Time) (map[uint]time.Time, error) {
	next := local.Location()
	if previous == nil {
		previous = next
	}
	due := make(map[uint]time.Time)
	hour, minute := parsePreferredNotificationTime(channel.PreferredTime)
	var rows []models.ContactReminderScheduled
	if err := db.Where("user_notification_channel_id = ? AND triggered_at IS NULL", channel.ID).
		FindInBatches(&rows, reminderQueryBatchSize, func(tx *gorm.DB, _ int) error {
			var changed []uint
			for _, row := range rows {
				day, err := time.Parse(time.DateOnly, ptrToStr(row.StartDate))
				if err != nil {
					day = civilDay(row.ScheduledAt.In(previous))
				}
				// Compare the resolved wall time, including midnight gaps.
				retimed := atLocalReminderTime(day, hour, minute, next)
				if row.ScheduledAt.Equal(retimed) {
					continue
				}
				// A pending attempt that is still due must survive midnight.
				// Rebuilding from today would skip it, including failed sends.
				if !row.ScheduledAt.After(local) && !retimed.After(local) {
					// Only a zone change that shifts the displayed day needs
					// a new instant for the original occurrence.
					if !civilDay(row.ScheduledAt.In(next)).Equal(day) {
						if err := pendingDelivery(tx, &row).UpdateColumn("scheduled_at", retimed.UTC()).Error; err != nil {
							return err
						}
					}
					continue
				}
				changed = append(changed, row.ID)
				// Crossing the date line can put this occurrence yesterday
				// in the new zone. Keep its own day, not the new local date.
				if !retimed.After(local) {
					due[row.ContactReminderID] = retimed
				}
			}
			if len(changed) > 0 {
				return deletePendingReminders(tx, "id IN ?", changed)
			}
			return nil
		}).Error; err != nil {
		return nil, err
	}
	return due, nil
}

func scheduleChannelReminders(db *gorm.DB, channelID uint, userID string, retime bool, previous *time.Location) error {
	var channel models.UserNotificationChannel
	if err := db.Preload("User").Where("id = ? AND user_id = ?", channelID, userID).First(&channel).Error; err != nil {
		return fmt.Errorf("channel load: %w", err)
	}
	if !channel.Active {
		return nil
	}

	local := time.Now().In(userLocation(channel.User))
	var retimedDue map[uint]time.Time
	if retime {
		var err error
		retimedDue, err = resetChangedDeliveryTimes(db, &channel, previous, local)
		if err != nil {
			return err
		}
	}
	ids := reminderRecipients(db).Select("r.id").Where("v.user_id = ?", userID)
	var reminders []models.ContactReminder
	if err := db.Where("id IN (?)", ids).Order("id").Find(&reminders).Error; err != nil {
		return fmt.Errorf("reminder load: %w", err)
	}
	for i := range reminders {
		r := &reminders[i]
		start, err := ensureReminderStart(db, r, channel.User, local)
		if err != nil {
			return err
		}
		if err := ensurePendingReminderSchedule(db, r, &channel, local, start, retimedDue[r.ID]); err != nil {
			return err
		}
	}
	return nil
}

func scheduleAllVaultUserRemindersForNewMember(db *gorm.DB, vaultID, userID string, now time.Time) error {
	// Also serialize with creators when there is no existing parent to lock.
	if err := lockVaultMemberships(db, vaultID); err != nil {
		return err
	}
	// Deletion cannot see an uncommitted membership. Lock parents in
	// deletion order before the user, then recheck access after waiting.
	contacts := db.Model(&models.Contact{}).Select("id").Where("vault_id = ?", vaultID)
	ids, err := lockReminderIDs(db.Where("contact_id IN (?)", contacts))
	if err != nil || len(ids) == 0 {
		return err
	}
	var user models.User
	if err := reminderWrite(db).Select("id", "timezone").Preload("NotificationChannels", "active = ?", true).First(&user, "id = ?", userID).Error; err != nil {
		return fmt.Errorf("load new member: %w", err)
	}
	eligible := reminderRecipients(db).Select("r.id").Where("v.vault_id = ? AND v.user_id = ?", vaultID, userID)
	var reminders []models.ContactReminder
	if err := db.Where("id IN (?)", eligible).Order("id").Find(&reminders).Error; err != nil {
		return fmt.Errorf("reminder load: %w", err)
	}
	// Rejoining before the next scan must not revive a pending delivery
	// left from a previous membership.
	channels := db.Model(&models.UserNotificationChannel{}).Select("id").Where("user_id = ?", userID)
	previous := db.Where("user_notification_channel_id IN (?)", channels)
	if err := deletePendingReminders(previous, "contact_reminder_id IN (?)", eligible); err != nil {
		return err
	}
	local := now.In(userLocation(&user))
	for i := range reminders {
		r := &reminders[i]
		// Even members without active channels see the series in the calendar.
		start, err := ensureReminderStart(db, r, &user, local)
		if err != nil {
			return err
		}
		for j := range user.NotificationChannels {
			if err := ensurePendingReminderSchedule(db, r, &user.NotificationChannels[j], local, start, time.Time{}); err != nil {
				return err
			}
		}
	}
	return nil
}

func ensurePendingReminderSchedule(db *gorm.DB, reminder *models.ContactReminder, channel *models.UserNotificationChannel, local, start time.Time, retimedDue time.Time) error {
	var pending *models.ContactReminderScheduled
	var err error
	if !retimedDue.IsZero() && hasReminderDate(reminder) {
		pending, err = undeliveredReminderSchedule(db, reminder, channel, retimedDue, start)
	} else {
		// The occurrence search includes its lower bound. A newly eligible
		// recipient needs the first instant strictly after it. Filtering an
		// exact match below would also lose the next recurrence.
		pending, err = pendingReminderSchedule(db, reminder, channel, local.Add(time.Nanosecond), start)
	}
	if err != nil || pending == nil {
		return err
	}
	if retimedDue.IsZero() && !pending.ScheduledAt.After(local) {
		return nil
	}
	// A retained overdue retry belongs to an earlier occurrence. It must
	// not suppress the next delivery on this channel during a rebuild.
	return createPendingReminderOnce(db, pending, local.Location())
}

func createPendingReminderOnce(db *gorm.DB, pending *models.ContactReminderScheduled, loc *time.Location) error {
	day := civilDay(pending.ScheduledAt.In(loc))
	existing, err := pendingOnReminderDay(db, pending.ContactReminderID, pending.UserNotificationChannelID, day, loc)
	if err != nil {
		return fmt.Errorf("pending schedule load: %w", err)
	}
	if existing != nil {
		return nil
	}
	if err := db.Create(pending).Error; err != nil {
		return fmt.Errorf("pending schedule create: %w", err)
	}
	return nil
}
