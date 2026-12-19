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
		Where("EXISTS (SELECT 1 FROM contact_reminders r WHERE r.id = contact_reminder_scheduled.contact_reminder_id AND ((r.type = ? AND (triggered_at IS NOT NULL OR r.year IS NOT NULL)) OR (r.type <> ? AND triggered_at IS NULL)))", "one_time", "one_time").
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
				if row.TriggeredAt != nil {
					day, _ := deliveredReminderDay(r, row, loc)
					if err := update.UpdateColumn("start_date", day.Format(time.DateOnly)).Error; err != nil {
						return err
					}
					continue
				}
				// An explicit lunar year pins a one-off to its converted
				// Gregorian date. A yearless one-off already chose its year.
				if r.Day == nil || r.Month == nil || (r.Type == "one_time" && ReminderSourceYear(r) == nil) {
					continue
				}
				start := reminderSeriesStart(r, local)
				midnight := atLocalReminderTime(local, 0, 0, loc)
				expected := scheduleFromStart(r, ch.PreferredTime, midnight, start)
				changes := map[string]any{}
				if ReminderSourceYear(r) == nil {
					changes["start_date"] = start.Format(time.DateOnly)
				}
				if !civilDay(expected).Equal(civilDay(local)) {
					changes["scheduled_at"] = scheduleFromStart(r, ch.PreferredTime, time.Now().In(loc), start).UTC()
				}
				if len(changes) > 0 {
					if err := update.Where("triggered_at IS NULL AND scheduled_at = ?", row.ScheduledAt).UpdateColumns(changes).Error; err != nil {
						return err
					}
				}
			}
			return nil
		}).Error
}

// Rebuilding pending notifications replaces their UTC instants. Keep the
// recipient's civil anchor independent of changes to timezone or send time.
type reminderChannel struct{ reminderID, channelID uint }
type reminderStarts map[reminderChannel]*string

func takePendingStarts(db *gorm.DB, condition string, value any) (reminderStarts, error) {
	var rows []models.ContactReminderScheduled
	pending := db.Model(&models.ContactReminderScheduled{}).Where(condition, value).Where("triggered_at IS NULL")
	if err := pending.Session(&gorm.Session{}).Select("contact_reminder_id,user_notification_channel_id,start_date").Where("start_date IS NOT NULL").Find(&rows).Error; err != nil {
		return nil, err
	}
	starts := make(reminderStarts, len(rows))
	for _, row := range rows {
		starts[reminderChannel{row.ContactReminderID, row.UserNotificationChannelID}] = row.StartDate
	}
	return starts, pending.Delete(&models.ContactReminderScheduled{}).Error
}

func reschedulePendingReminder(db *gorm.DB, reminder *models.ContactReminder) error {
	starts, err := takePendingStarts(db, "contact_reminder_id = ?", reminder.ID)
	if err != nil {
		return err
	}
	return scheduleReminderWithStarts(db, reminder, starts)
}

func scheduleReminderForVaultUsers(db *gorm.DB, reminder *models.ContactReminder) error {
	return scheduleReminderWithStarts(db, reminder, nil)
}

func scheduleReminderWithStarts(db *gorm.DB, reminder *models.ContactReminder, starts reminderStarts) error {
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
	if err := db.Preload("User").Where("user_id IN ?", userIDs).Find(&channels).Error; err != nil {
		return err
	}
	for index := range channels {
		channel := &channels[index]
		// Keep an existing paused series through edits or moves, but
		// never create new deliveries for inactive channels.
		if !channel.Active && (reminder.Type == "one_time" || ReminderSourceYear(reminder) != nil || starts[reminderChannel{reminder.ID, channel.ID}] == nil) {
			continue
		}
		now := time.Now()
		pending, err := pendingReminderSchedule(db, reminder, channel, now, starts)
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
	return nil
}

func calcInitialSchedule(reminder *models.ContactReminder, preferredTime *string, location *time.Location) time.Time {
	return calcInitialScheduleAt(reminder, preferredTime, location, time.Now().In(location))
}

// Rebuilding a schedule can move a send time past "now" on a day that
// already fired. Deduplicate by recipient channel and occurrence day, not
// the preferred hour or the reminder's aggregate last-triggered timestamp.
func pendingReminderSchedule(db *gorm.DB, r *models.ContactReminder, ch *models.UserNotificationChannel, now time.Time, starts reminderStarts) (*models.ContactReminderScheduled, error) {
	if r.Type == "one_time" {
		delivered, err := oneTimeAlreadyDelivered(db, r, ch)
		if err != nil || delivered {
			return nil, err
		}
	}
	row := newReminderSchedule(r, ch, now, starts)
	if r.Type != "one_time" {
		loc := userLocation(ch.User)
		day := civilDay(row.ScheduledAt.In(loc))
		var count int64
		err := db.Model(&models.ContactReminderScheduled{}).
			Where("user_notification_channel_id = ? AND contact_reminder_id = ? AND triggered_at IS NOT NULL", ch.ID, r.ID).
			Where("start_date = ? OR (start_date IS NULL AND scheduled_at >= ? AND scheduled_at < ?)", day.Format(time.DateOnly),
				atLocalReminderTime(day, 0, 0, loc).UTC(), atLocalReminderTime(day.AddDate(0, 0, 1), 0, 0, loc).UTC()).
			Count(&count).Error
		if err != nil {
			return nil, err
		}
		if count > 0 {
			start := storedSeriesStart(r, row.StartDate, now.In(loc))
			next, ok := nextScheduleFromStart(r, ch.PreferredTime, row.ScheduledAt, loc, start)
			if !ok {
				return nil, nil
			}
			row.ScheduledAt = next.UTC()
		}
	}
	return &row, nil
}

func oneTimeAlreadyDelivered(db *gorm.DB, r *models.ContactReminder, channel *models.UserNotificationChannel) (bool, error) {
	var rows []models.ContactReminderScheduled
	if err := db.Select("scheduled_at,start_date").Where("contact_reminder_id = ? AND user_notification_channel_id = ? AND triggered_at IS NOT NULL", r.ID, channel.ID).Find(&rows).Error; err != nil {
		return false, err
	}
	loc := userLocation(channel.User)
	for _, row := range rows {
		if _, ok := deliveredReminderDay(r, &row, loc); ok {
			return true, nil
		}
	}
	return false, nil
}

func newReminderSchedule(r *models.ContactReminder, ch *models.UserNotificationChannel, now time.Time, starts reminderStarts) models.ContactReminderScheduled {
	loc := userLocation(ch.User)
	now = now.In(loc)
	start := storedSeriesStart(r, starts[reminderChannel{r.ID, ch.ID}], now)
	row := models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: scheduleFromStart(r, ch.PreferredTime, now, start).UTC()}
	if r.Type != "one_time" && ReminderSourceYear(r) == nil {
		row.StartDate = new(start.Format(time.DateOnly))
	}
	return row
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
		if isYearlessLunarReminder(r) {
			if converter, ok := calendarPkg.Get(calendarPkg.Lunar); ok {
				if gd, err := converter.NextOccurrence(calendarPkg.DateInfo{Month: *r.OriginalMonth, Day: *r.OriginalDay}, civilDay(now).AddDate(0, 0, -1)); err == nil {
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
		if next, ok := nextScheduleFromStart(r, preferredTime, scheduled, location, start); ok {
			return next
		}
	}
	return scheduled
}
