package services

import (
	"log"
	"time"

	calendarPkg "github.com/naiba/bonds/internal/calendar"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

// expiredOneTimeReminderGrace is how far in the past a one-time reminder may
// lie and still be scheduled, so one created after today's preferred time is
// delivered late instead of never.
const expiredOneTimeReminderGrace = 48 * time.Hour

func (s *ReminderService) reschedulePendingReminder(reminder *models.ContactReminder) {
	if err := reschedulePendingReminder(s.db, reminder); err != nil {
		log.Printf("[reminder] failed to reschedule reminder %d: %v", reminder.ID, err)
	}
}

// BackfillImportantDateReminderSchedules finds important-date reminders missing schedules.
func BackfillImportantDateReminderSchedules(db *gorm.DB) {
	var reminders []models.ContactReminder
	err := db.Where("important_date_id IS NOT NULL").Where("NOT EXISTS (?)", db.Model(&models.ContactReminderScheduled{}).Select("1").Where("contact_reminder_scheduled.contact_reminder_id = contact_reminders.id")).Find(&reminders).Error
	if err != nil {
		log.Printf("[reminder-backfill] query failed: %v", err)
		return
	}
	if len(reminders) == 0 {
		return
	}
	log.Printf("[reminder-backfill] scheduling %d important-date reminders missing schedules", len(reminders))
	for index := range reminders {
		if err := scheduleReminderForVaultUsers(db, &reminders[index]); err != nil {
			log.Printf("[reminder-backfill] schedule reminder %d: %v", reminders[index].ID, err)
		}
	}
}

func reschedulePendingReminder(db *gorm.DB, reminder *models.ContactReminder) error {
	if err := db.Where("contact_reminder_id = ? AND triggered_at IS NULL", reminder.ID).Delete(&models.ContactReminderScheduled{}).Error; err != nil {
		return err
	}
	return scheduleReminderForVaultUsers(db, reminder)
}

func scheduleReminderForVaultUsers(db *gorm.DB, reminder *models.ContactReminder) error {
	var contact models.Contact
	if err := db.First(&contact, "id = ?", reminder.ContactID).Error; err != nil {
		return err
	}
	userIDs, err := reminderAudienceUserIDs(db, reminder, contact.VaultID)
	if err != nil {
		return err
	}
	if len(userIDs) == 0 {
		return nil
	}
	var channels []models.UserNotificationChannel
	if err := db.Preload("User").Where("user_id IN ? AND active = ?", userIDs, true).Find(&channels).Error; err != nil {
		return err
	}
	for index := range channels {
		channel := &channels[index]
		scheduledAt := calcInitialSchedule(reminder, channel.PreferredTime, userLocation(channel.User)).UTC()
		if reminder.Type == "one_time" {
			// 早已过期的一次性提醒不再排期。导入历史数据、把联系人移到别的 Vault、
			// 改了渠道的偏好时间后再编辑，都会带着过去的日期走到这里；排进去就会被
			// 调度器当成“到点了”立刻发出，等于重发旧提醒。留一天余量，是为了当天
			// 偏好时间已过才创建的提醒仍然能补发。
			if scheduledAt.Before(time.Now().Add(-expiredOneTimeReminderGrace)) {
				continue
			}
			delivered, err := oneTimeAlreadyDelivered(db, reminder, channel)
			if err != nil {
				return err
			}
			if delivered {
				continue
			}
		}
		if err := db.Create(&models.ContactReminderScheduled{UserNotificationChannelID: channel.ID, ContactReminderID: reminder.ID, ScheduledAt: scheduledAt}).Error; err != nil {
			return err
		}
	}
	return nil
}

func calcInitialSchedule(reminder *models.ContactReminder, preferredTime *string, location *time.Location) time.Time {
	return calcInitialScheduleAt(reminder, preferredTime, location, time.Now().In(location))
}

// Rebuilding after a timezone or channel change must not turn a consumed
// one-off into next year's anniversary. Compare civil dates rather than the
// exact UTC delivery time so changing the preferred hour is safe as well.
func oneTimeAlreadyDelivered(db *gorm.DB, reminder *models.ContactReminder, channel *models.UserNotificationChannel) (bool, error) {
	var rows []models.ContactReminderScheduled
	if err := db.Select("scheduled_at, triggered_at").Where("contact_reminder_id = ? AND user_notification_channel_id = ? AND triggered_at IS NOT NULL", reminder.ID, channel.ID).Find(&rows).Error; err != nil {
		return false, err
	}
	hour, minute := parsePreferredNotificationTime(channel.PreferredTime)
	for _, row := range rows {
		// Two timezones can have the same wall clock a full day apart.
		// A delivery since the last edit is conclusive even in that case.
		if !row.TriggeredAt.Before(reminder.UpdatedAt) {
			return true, nil
		}
		delivered := row.ScheduledAt.In(userLocation(channel.User))
		day, ok := oneTimeOccurrence(reminder, delivered)
		if !ok {
			continue
		}
		// If the preferred wall clock still matches, distinguish a real
		// edit to the adjacent day from a timezone-induced date shift.
		if delivered.Hour() == hour && delivered.Minute() == minute && day.Format(time.DateOnly) != delivered.Format(time.DateOnly) {
			continue
		}
		return true, nil
	}
	return false, nil
}

func calcInitialScheduleAt(r *models.ContactReminder, preferredTime *string, location *time.Location, now time.Time) time.Time {
	now = now.In(location)
	hour, minute := parsePreferredNotificationTime(preferredTime)
	atPreferredTime := func(day time.Time) time.Time {
		return time.Date(day.Year(), day.Month(), day.Day(), hour, minute, 0, 0, location)
	}
	start := reminderSeriesStart(r, now)
	if r.Type == "one_time" {
		if isYearlessLunarReminder(r) {
			if converter, ok := calendarPkg.Get(calendarPkg.Lunar); ok {
				if gd, err := converter.NextOccurrence(calendarPkg.DateInfo{Month: *r.OriginalMonth, Day: *r.OriginalDay}, now.AddDate(0, 0, -1)); err == nil {
					return atPreferredTime(calendarDay(gd))
				}
			}
		} else if r.Year == nil {
			day := reminderMonthDay(r, start)
			scheduled := atPreferredTime(gregorianDay(now.Year(), start.Month(), day))
			if scheduled.Before(now) {
				return atPreferredTime(gregorianDay(now.Year()+1, start.Month(), day))
			}
			return scheduled
		}
		return atPreferredTime(start)
	}

	// Jump by whole intervals from the same start used by the calendar
	// and ICS. Using the current year here silently resets the phase.
	interval := reminderInterval(r)
	today := gregorianDay(now.Year(), now.Month(), now.Day())
	candidate := start
	if today.After(start) {
		switch r.Type {
		case "recurring_week":
			weeks := int((today.Unix() - start.Unix()) / (7 * 86400))
			candidate = start.AddDate(0, 0, weeks/interval*interval*7)
		case "recurring_month":
			months := (today.Year()-start.Year())*12 + int(today.Month()-start.Month())
			day := reminderMonthDay(r, start)
			candidate = addMonthsOnAnchorDay(start, months/interval*interval, &day)
		case "recurring_year":
			if converter, ok := calendarPkg.Get(calendarPkg.CalendarType(r.CalendarType)); ok && r.CalendarType != string(calendarPkg.Gregorian) && r.OriginalDay != nil && r.OriginalMonth != nil {
				year := calendarYearForGregorianDate(converter, start)
				years := calendarYearForGregorianDate(converter, today) - year
				projected, err := converter.ToGregorian(calendarPkg.DateInfo{Year: year + years/interval*interval, Month: *r.OriginalMonth, Day: *r.OriginalDay})
				if err == nil {
					candidate = calendarDay(projected)
				}
			} else {
				years := today.Year() - start.Year()
				candidate = addMonthsOnAnchorDay(start, 12*(years/interval*interval), r.Day)
			}
		}
	}
	scheduled := atPreferredTime(candidate)
	if scheduled.Before(now) {
		if next, ok := nextRecurringSchedule(r, preferredTime, scheduled, location); ok {
			return next
		}
	}
	return scheduled
}
