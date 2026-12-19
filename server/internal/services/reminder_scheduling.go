package services

import (
	"log"
	"time"

	calendarPkg "github.com/naiba/bonds/internal/calendar"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// expiredOneTimeReminderGrace is how far in the past a one-time reminder may
// lie and still be scheduled, so one created after today's preferred time is
// delivered late instead of never.
const expiredOneTimeReminderGrace = 48 * time.Hour

// BackfillImportantDateReminderSchedules reconciles existing notification dates
// before filling missing schedules on linked reminders.
func BackfillImportantDateReminderSchedules(db *gorm.DB) {
	if err := reconcileReminderSchedules(db); err != nil {
		log.Printf("[reminder-backfill] reconcile schedules: %v", err)
	}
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

// Earlier schedulers could pick the next calendar year regardless of
// interval. Correct off-series deliveries in place before cron can advance
// from them. Preserve valid late deliveries, their IDs and all history.
func reconcileReminderSchedules(db *gorm.DB) error {
	var rows []models.ContactReminderScheduled
	return db.Preload("ContactReminder").Preload("UserNotificationChannel.User").
		Where("start_date IS NULL").
		FindInBatches(&rows, 100, func(tx *gorm.DB, _ int) error {
			for i := range rows {
				row := &rows[i]
				ch := &row.UserNotificationChannel
				r := &row.ContactReminder
				if ch.User == nil || r.ID == 0 {
					continue
				}
				loc := userLocation(ch.User)
				local := row.ScheduledAt.In(loc)
				update := tx.Model(&models.ContactReminderScheduled{}).Where("id = ? AND start_date IS NULL", row.ID)
				start, err := ensureReminderStart(tx, r, ch.User, local)
				if err != nil {
					return err
				}
				if row.TriggeredAt != nil {
					day, _ := deliveredReminderDay(r, row, loc)
					if err := update.UpdateColumn("start_date", day.Format(time.DateOnly)).Error; err != nil {
						return err
					}
					continue
				}
				if r.Day == nil || r.Month == nil {
					continue
				}
				update = update.Where("triggered_at IS NULL AND scheduled_at = ?", row.ScheduledAt)
				if r.Type == "one_time" {
					// Older edits could leave a pending row for next year after
					// delivery. Moving it back to the consumed day would resend it.
					delivered, err := occurrenceAlreadyDelivered(tx, r, ch.ID, start, loc)
					if err != nil {
						return err
					}
					if delivered {
						if err := update.Delete(&models.ContactReminderScheduled{}).Error; err != nil {
							return err
						}
						continue
					}
				}
				midnight := atLocalReminderTime(local, 0, 0, loc)
				expected := scheduleFromStart(r, ch.PreferredTime, midnight, start)
				if !civilDay(expected).Equal(civilDay(local)) {
					corrected := scheduleFromStart(r, ch.PreferredTime, time.Now().In(loc), start)
					if err := update.UpdateColumn("scheduled_at", corrected.UTC()).Error; err != nil {
						return err
					}
				}
			}
			return nil
		}).Error
}

// A timezone or preference change can remove every pending row. The
// original local day must outlive those rows and be shared by new channels.
func ensureReminderStart(db *gorm.DB, r *models.ContactReminder, user *models.User, local time.Time) (time.Time, error) {
	if ReminderSourceYear(r) != nil || user == nil || r.Month == nil || r.Day == nil {
		return reminderSeriesStart(r, local), nil
	}
	var saved models.ContactReminderStart
	result := db.Where("contact_reminder_id = ? AND user_id = ?", r.ID, user.ID).Limit(1).Find(&saved)
	if result.Error != nil {
		return time.Time{}, result.Error
	}
	if result.RowsAffected > 0 {
		return storedSeriesStart(r, &saved.StartDate, local), nil
	}
	start := reminderSeriesStart(r, local)
	if r.Type == "one_time" && r.DateChangedAt == nil {
		// Pre-migration edits may have happened years after creation.
		legacy, err := recipientOneTimeDate(db, r, user)
		if err != nil {
			return time.Time{}, err
		}
		if legacy != nil {
			start = storedSeriesStart(r, legacy, local)
		}
	}
	saved = models.ContactReminderStart{ContactReminderID: r.ID, UserID: user.ID, StartDate: start.Format(time.DateOnly)}
	inserted := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&saved)
	if inserted.Error != nil {
		return time.Time{}, inserted.Error
	}
	if inserted.RowsAffected == 0 {
		// Two channels can be enabled together. Use the winning insert.
		var current models.ContactReminderStart
		if err := db.Where("contact_reminder_id = ? AND user_id = ?", r.ID, user.ID).Take(&current).Error; err != nil {
			return time.Time{}, err
		}
		return storedSeriesStart(r, &current.StartDate, local), nil
	}
	return start, nil
}

func deletePendingReminders(db *gorm.DB, condition string, value any) error {
	return db.Where(condition, value).Where("triggered_at IS NULL").Delete(&models.ContactReminderScheduled{}).Error
}

func rescheduleEditedReminder(db *gorm.DB, r *models.ContactReminder, dateChanged bool) error {
	// Only a new date definition invalidates a recipient's original start.
	if dateChanged {
		if err := db.Where("contact_reminder_id = ?", r.ID).Delete(&models.ContactReminderStart{}).Error; err != nil {
			return err
		}
	}
	return reschedulePendingReminder(db, r)
}

func reschedulePendingReminder(db *gorm.DB, reminder *models.ContactReminder) error {
	if err := deletePendingReminders(db, "contact_reminder_id = ?", reminder.ID); err != nil {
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
	var users []models.User
	if err := db.Select("id", "timezone").Preload("NotificationChannels", "active = ?", true).Where("id IN ?", userIDs).Find(&users).Error; err != nil {
		return err
	}
	now := time.Now()
	for i := range users {
		user := &users[i]
		local := now.In(userLocation(user))
		start, err := ensureReminderStart(db, reminder, user, local)
		if err != nil {
			return err
		}
		for j := range user.NotificationChannels {
			channel := &user.NotificationChannels[j]
			pending, err := pendingReminderSchedule(db, reminder, channel, local, start)
			if err != nil {
				return err
			}
			if pending == nil || (reminder.Type == "one_time" && pending.ScheduledAt.Before(now.Add(-expiredOneTimeReminderGrace))) {
				continue
			}
			if err := db.Create(pending).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

func calcInitialSchedule(reminder *models.ContactReminder, preferredTime *string, location *time.Location) time.Time {
	return calcInitialScheduleAt(reminder, preferredTime, location, time.Now().In(location))
}

// Rebuilding a schedule can move a send time past "now" on a day that
// already fired. Deduplicate by recipient channel and occurrence day, not
// the preferred hour or the reminder's aggregate last-triggered timestamp.
func pendingReminderSchedule(db *gorm.DB, r *models.ContactReminder, ch *models.UserNotificationChannel, local, start time.Time) (*models.ContactReminderScheduled, error) {
	instant := scheduleFromStart(r, ch.PreferredTime, local, start)
	delivered, err := occurrenceAlreadyDelivered(db, r, ch.ID, civilDay(instant), local.Location())
	if err != nil {
		return nil, err
	}
	if delivered {
		next, ok := nextScheduleFromStart(r, ch.PreferredTime, instant, local.Location(), start)
		if !ok {
			return nil, nil
		}
		instant = next
	}
	row := models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: instant.UTC()}
	return &row, nil
}

// A new channel shares this recipient's one-off date. Before start_date,
// an edit could be years after creation and preferred hours could split
// the same event across two years. Use the earliest matching occurrence.
func recipientOneTimeDate(db *gorm.DB, r *models.ContactReminder, user *models.User) (*string, error) {
	var rows []models.ContactReminderScheduled
	if err := db.Table("contact_reminder_scheduled AS s").
		Select("s.scheduled_at, s.start_date, s.triggered_at").
		Joins("JOIN user_notification_channels AS c ON c.id = s.user_notification_channel_id").
		Where("s.contact_reminder_id = ? AND c.user_id = ?", r.ID, user.ID).
		Order("s.scheduled_at ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	loc := userLocation(user)
	for i := range rows {
		if day, ok := deliveredReminderDay(r, &rows[i], loc); ok {
			return new(day.Format(time.DateOnly)), nil
		}
	}
	return nil, nil
}

// The original timezone of pre-migration history is unknown. Read
// only instants that could have been on this day in UTC-12..UTC+14.
func occurrenceAlreadyDelivered(db *gorm.DB, r *models.ContactReminder, channelID uint, day time.Time, loc *time.Location) (bool, error) {
	var history []models.ContactReminderScheduled
	if err := db.Select("scheduled_at,start_date,triggered_at").
		Where("user_notification_channel_id = ? AND contact_reminder_id = ? AND triggered_at IS NOT NULL", channelID, r.ID).
		Where("start_date = ? OR (start_date IS NULL AND scheduled_at >= ? AND scheduled_at < ?)", day.Format(time.DateOnly), day.Add(-14*time.Hour), day.Add(36*time.Hour)).
		Find(&history).Error; err != nil {
		return false, err
	}
	for i := range history {
		if delivered, _ := deliveredReminderDay(r, &history[i], loc); delivered.Equal(day) {
			return true, nil
		}
	}
	return false, nil
}

func calcInitialScheduleAt(r *models.ContactReminder, preferredTime *string, location *time.Location, now time.Time) time.Time {
	now = now.In(location)
	return scheduleFromStart(r, preferredTime, now, reminderSeriesStart(r, now))
}

// Some time zones skip midnight. Go can resolve a missing wall time to
// the previous day. Move it forward by the gap, leaving the preference
// unchanged for the next occurrence.
func atLocalReminderTime(day time.Time, hour, minute int, loc *time.Location) time.Time {
	y, m, d := day.Date()
	local := time.Date(y, m, d, hour, minute, 0, 0, loc)
	if local.Hour() == hour && local.Minute() == minute && local.Day() == d {
		return local
	}
	want := time.Date(y, m, d, hour, minute, 0, 0, time.UTC)
	wall := time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), local.Minute(), 0, 0, time.UTC)
	if wall.Before(want) {
		return local.Add(want.Sub(wall))
	}
	return local
}

func scheduleFromStart(r *models.ContactReminder, preferredTime *string, now, start time.Time) time.Time {
	location := now.Location()
	hour, minute := parsePreferredNotificationTime(preferredTime)
	atPreferredTime := func(day time.Time) time.Time {
		return atLocalReminderTime(day, hour, minute, location)
	}
	if r.Type == "one_time" {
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
		if next, ok := nextScheduleFromStart(r, preferredTime, scheduled, location, start); ok {
			return next
		}
	}
	return scheduled
}
