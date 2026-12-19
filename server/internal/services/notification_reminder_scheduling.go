package services

import (
	"fmt"
	"time"

	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func scheduleAllContactReminders(db *gorm.DB, channelID uint, userID string) error {
	var channel models.UserNotificationChannel
	if err := db.Preload("User").Where("id = ? AND user_id = ?", channelID, userID).First(&channel).Error; err != nil {
		return fmt.Errorf("channel load: %w", err)
	}
	if !channel.Active {
		return nil
	}

	ids := reminderRecipients(db).Select("r.id").Where("v.user_id = ?", userID)
	var reminders []models.ContactReminder
	if err := db.Where("id IN (?)", ids).Order("id").Find(&reminders).Error; err != nil {
		return fmt.Errorf("reminder load: %w", err)
	}
	local := time.Now().In(userLocation(channel.User))
	for i := range reminders {
		r := &reminders[i]
		start, err := ensureReminderStart(db, r, channel.User, local)
		if err != nil {
			return err
		}
		if err := ensureFuturePendingReminderSchedule(db, r, &channel, local, start); err != nil {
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
			if err := ensureFuturePendingReminderSchedule(db, r, &user.NotificationChannels[j], local, start); err != nil {
				return err
			}
		}
	}
	return nil
}

func ensureFuturePendingReminderSchedule(db *gorm.DB, reminder *models.ContactReminder, channel *models.UserNotificationChannel, local, start time.Time) error {
	pending, err := pendingReminderSchedule(db, reminder, channel, local, start)
	if err != nil || pending == nil {
		return err
	}
	// Joining after an occurrence became due must not retroactively authorize a catch-up delivery.
	if !pending.ScheduledAt.After(local) {
		return nil
	}
	var existing models.ContactReminderScheduled
	err = db.Where("user_notification_channel_id = ? AND contact_reminder_id = ? AND triggered_at IS NULL", channel.ID, reminder.ID).First(&existing).Error
	if err == nil {
		return nil
	}
	if err != nil && err != gorm.ErrRecordNotFound {
		return fmt.Errorf("pending schedule load: %w", err)
	}
	if err := db.Create(pending).Error; err != nil {
		return fmt.Errorf("pending schedule create: %w", err)
	}
	return nil
}
