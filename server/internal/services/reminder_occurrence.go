package services

import (
	"time"

	calendarPkg "github.com/naiba/bonds/internal/calendar"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

type reminderSchedule struct {
	date        time.Time
	hasDelivery bool
	delivered   bool
}

// A yearless date's stored Gregorian month/day belongs to the projection
// year. Only the schedule identifies when a one-time reminder actually fires.
// Read the viewer's channels in one batch, including delivered one-offs so
// they don't jump to next year after delivery.
func reminderScheduleDates(db *gorm.DB, userID string, reminders []models.ContactReminder) (map[uint]reminderSchedule, error) {
	dates := make(map[uint]reminderSchedule, len(reminders))
	if len(reminders) == 0 {
		return dates, nil
	}
	var user models.User
	if err := db.Select("timezone").Where("id = ?", userID).Take(&user).Error; err != nil {
		return nil, err
	}
	loc := userLocation(&user)
	ids := make([]uint, 0, len(reminders))
	var oneTime []uint
	for _, r := range reminders {
		ids = append(ids, r.ID)
		if r.Type == "one_time" {
			oneTime = append(oneTime, r.ID)
		}
	}
	var rows []models.ContactReminderScheduled
	if err := db.Table("contact_reminder_scheduled AS s").
		Select("s.contact_reminder_id, s.scheduled_at, s.triggered_at").
		Joins("JOIN user_notification_channels AS c ON c.id = s.user_notification_channel_id").
		Where("c.user_id = ? AND s.contact_reminder_id IN ?", userID, ids).
		Where("(s.triggered_at IS NULL AND c.active = ?) OR (s.triggered_at IS NOT NULL AND s.contact_reminder_id IN ?)", true, oneTime).
		Order("s.triggered_at IS NOT NULL, s.triggered_at DESC, s.scheduled_at ASC").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		if _, ok := dates[row.ContactReminderID]; !ok {
			dates[row.ContactReminderID] = reminderSchedule{date: row.ScheduledAt.In(loc), hasDelivery: true, delivered: row.TriggeredAt != nil}
		}
	}
	now := time.Now().In(loc)
	for i := range reminders {
		r := &reminders[i]
		if _, ok := dates[r.ID]; ok {
			continue
		}
		// No active channel (or not a recipient). Resolve the same civil day
		// without consulting another member's notifications.
		from := now
		if r.Type == "one_time" && !r.UpdatedAt.IsZero() {
			from = r.UpdatedAt.In(loc)
		}
		dates[r.ID] = reminderSchedule{date: calcInitialScheduleAt(r, nil, loc, from)}
	}
	return dates, nil
}

func reminderInterval(r *models.ContactReminder) int {
	if r.FrequencyNumber != nil && *r.FrequencyNumber > 1 {
		return *r.FrequencyNumber
	}
	return 1
}

func isYearlessLunarReminder(r *models.ContactReminder) bool {
	return r.CalendarType == string(calendarPkg.Lunar) && r.OriginalYear == nil && r.OriginalMonth != nil && r.OriginalDay != nil
}

// A pending delivery moves whenever the scheduler runs. Anchor the series
// to the source year, or to creation for month/day-only records. Imported
// records can carry a source timestamp earlier than their local insertion.
func reminderSeriesStart(r *models.ContactReminder, fallback time.Time) time.Time {
	origin := r.CreatedAt.UTC()
	if !r.UpdatedAt.IsZero() && (origin.IsZero() || r.UpdatedAt.Before(origin)) {
		origin = r.UpdatedAt.UTC()
	}
	if origin.IsZero() {
		origin = fallback
	}
	if isYearlessLunarReminder(r) {
		if converter, ok := calendarPkg.Get(calendarPkg.Lunar); ok {
			first, err := converter.NextOccurrence(calendarPkg.DateInfo{Month: *r.OriginalMonth, Day: *r.OriginalDay}, origin.AddDate(0, 0, -1))
			if err == nil {
				return calendarDay(first)
			}
		}
	}
	year, month, day := dateParts(r.Year, r.Month, r.Day, origin.Year())
	return gregorianDay(year, month, day)
}

func reminderMonthDay(r *models.ContactReminder, start time.Time) int {
	if isYearlessLunarReminder(r) || r.Day == nil {
		return start.Day()
	}
	return *r.Day
}

// UTC carries a civil date here, not a delivery instant. Recover a one-off's
// original date even if the member has changed timezones since delivery.
func reminderCalendarStart(r *models.ContactReminder, scheduled time.Time) time.Time {
	if r.Type != "one_time" {
		return reminderSeriesStart(r, scheduled)
	}
	if date, ok := oneTimeOccurrence(r, scheduled); ok {
		return date
	}
	if r.Year != nil && !isYearlessLunarReminder(r) {
		return reminderSeriesStart(r, scheduled)
	}
	return gregorianDay(scheduled.Year(), scheduled.Month(), scheduled.Day())
}

// A scheduled instant can be on either side of UTC midnight. Match the
// source date within that range, including a lunar year boundary.
func oneTimeOccurrence(r *models.ContactReminder, scheduled time.Time) (time.Time, bool) {
	if r.Day == nil || r.Month == nil {
		return time.Time{}, false
	}
	utc := scheduled.UTC()
	first := gregorianDay(utc.Year(), utc.Month(), utc.Day()).AddDate(0, 0, -1)
	last := first.AddDate(0, 0, 2)
	for year := first.Year(); year <= last.Year(); year++ {
		if r.Year != nil && !isYearlessLunarReminder(r) && *r.Year != year {
			continue
		}
		for _, day := range anniversariesInYear(r.CalendarType, r.Day, r.Month, r.OriginalDay, r.OriginalMonth, year) {
			if !day.Before(first) && !day.After(last) {
				return day, true
			}
		}
	}
	return time.Time{}, false
}

// Jump to the requested window rather than scanning from the start of a
// long-running series. All arithmetic here is on UTC-carried calendar dates.
func reminderOccurrencesInPeriod(r *models.ContactReminder, start time.Time, year, month int) []time.Time {
	first := time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC)
	end := first.AddDate(1, 0, 0)
	if month != 0 {
		first = time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC)
		end = first.AddDate(0, 1, 0)
	}
	interval := reminderInterval(r)
	var dates []time.Time
	if r.Type == "recurring_week" {
		if start.Before(first) {
			weeks := (first.Unix() - start.Unix()) / (7 * 86400)
			start = start.AddDate(0, 0, int(weeks)/interval*interval*7)
		}
		for date := start; date.Before(end); {
			if !date.Before(first) {
				dates = append(dates, date)
			}
			next := date.AddDate(0, 0, 7*interval)
			if !next.After(date) {
				break
			}
			date = next
		}
	} else {
		day := reminderMonthDay(r, start)
		for date := first; date.Before(end); date = date.AddDate(0, 1, 0) {
			months := (date.Year()-start.Year())*12 + int(date.Month()-start.Month())
			if months >= 0 && months%interval == 0 {
				dates = append(dates, addMonthsOnAnchorDay(start, months, &day))
			}
		}
	}
	return dates
}

func matchesAnnualInterval(r *models.ContactReminder, start, occurrence time.Time) bool {
	interval := reminderInterval(r)
	if interval == 1 {
		return true
	}
	first, current := start.Year(), occurrence.Year()
	if converter, ok := calendarPkg.Get(calendarPkg.CalendarType(r.CalendarType)); ok && r.OriginalMonth != nil && r.OriginalDay != nil {
		first = calendarYearForGregorianDate(converter, start)
		current = calendarYearForGregorianDate(converter, occurrence)
	}
	return current >= first && (current-first)%interval == 0
}
