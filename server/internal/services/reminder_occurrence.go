package services

import (
	"time"

	calendarPkg "github.com/naiba/bonds/internal/calendar"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

type reminderSchedule struct {
	date      time.Time
	start     time.Time
	delivered bool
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
	byID := make(map[uint]*models.ContactReminder, len(reminders))
	var oneTime []uint
	for i := range reminders {
		r := &reminders[i]
		byID[r.ID] = r
		ids = append(ids, r.ID)
		if r.Type == "one_time" {
			oneTime = append(oneTime, r.ID)
		}
	}
	var rows []struct {
		models.ContactReminderScheduled
		Active        bool
		PreferredTime *string
	}
	if err := db.Table("contact_reminder_scheduled AS s").
		Select("s.contact_reminder_id, s.scheduled_at, s.triggered_at, s.start_date, c.active, c.preferred_time").
		Joins("JOIN user_notification_channels AS c ON c.id = s.user_notification_channel_id").
		Where("c.user_id = ? AND s.contact_reminder_id IN ?", userID, ids).
		Where("(s.triggered_at IS NULL AND (c.active = ? OR s.start_date IS NOT NULL)) OR (s.triggered_at IS NOT NULL AND s.contact_reminder_id IN ?)", true, oneTime).
		Order("s.triggered_at IS NOT NULL, c.active DESC, s.triggered_at DESC, s.scheduled_at ASC").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	now := time.Now().In(loc)
	for _, row := range rows {
		// Rows are ordered by channel activity and time. A failed
		// morning attempt stays pending but cannot hide a later delivery.
		if prev, ok := dates[row.ContactReminderID]; ok {
			if !prev.date.Before(now) || !row.Active || row.TriggeredAt != nil || row.ScheduledAt.Before(now) {
				continue
			}
		}
		r := byID[row.ContactReminderID]
		local := row.ScheduledAt.In(loc)
		var start time.Time
		if r.Type == "one_time" {
			// A past delivery is history only for its own definition. In
			// particular, turning off a channel must not hide a date edit.
			start = civilDay(local)
			if !row.Active && row.TriggeredAt == nil {
				start = storedSeriesStart(r, row.StartDate, now)
				local = scheduleFromStart(r, row.PreferredTime, now, start)
			}
			if row.TriggeredAt != nil {
				var matches bool
				start, matches = deliveredReminderDay(r, &row.ContactReminderScheduled, loc)
				if !matches {
					continue
				}
			}
		} else {
			start = storedSeriesStart(r, row.StartDate, local)
			if !row.Active {
				// The paused channel's UTC send time can be stale after
				// a timezone change. Only its local start remains valid.
				local = scheduleFromStart(r, row.PreferredTime, now, start)
			}
		}
		dates[row.ContactReminderID] = reminderSchedule{date: local, start: start, delivered: row.TriggeredAt != nil}
	}
	for i := range reminders {
		r := &reminders[i]
		if _, ok := dates[r.ID]; ok {
			continue
		}
		// No active channel (or not a recipient). Resolve the same civil day
		// without consulting another member's notifications.
		start := reminderSeriesStart(r, now)
		date := scheduleFromStart(r, nil, now, start)
		// A missing channel does not turn a one-time date into an anniversary.
		dates[r.ID] = reminderSchedule{date: date, start: start}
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

// Only a change of the source date or conversion to a one-off selects
// a new occurrence. CreatedAt remains the default for unedited dates.
func recordReminderDateChange(r, previous *models.ContactReminder) {
	if r.Type != "one_time" || ReminderSourceYear(r) != nil {
		r.DateChangedAt = nil
		return
	}
	monthDay := func(r *models.ContactReminder) (month, day int) {
		if isYearlessLunarReminder(r) {
			return *r.OriginalMonth, *r.OriginalDay
		}
		if r.Month != nil && r.Day != nil {
			return *r.Month, *r.Day
		}
		return 0, 0
	}
	m, d := monthDay(r)
	oldMonth, oldDay := monthDay(previous)
	if previous.Type != r.Type || ReminderSourceYear(previous) != nil || isYearlessLunarReminder(previous) != isYearlessLunarReminder(r) || m != oldMonth || d != oldDay {
		r.DateChangedAt = new(time.Now().UTC())
	}
}

// A pending delivery moves whenever the scheduler runs. Anchor the series
// to the source year, or to creation for month/day-only records. Imported
// records can carry a source timestamp earlier than their local insertion.
func reminderSeriesStart(r *models.ContactReminder, fallback time.Time) time.Time {
	// UTC midnight can already be tomorrow while this recipient
	// still has time to receive today's reminder.
	origin := r.CreatedAt.In(fallback.Location())
	if !r.UpdatedAt.IsZero() && (origin.IsZero() || r.UpdatedAt.Before(origin)) {
		origin = r.UpdatedAt.In(fallback.Location())
	}
	if r.DateChangedAt != nil && r.Type == "one_time" {
		origin = r.DateChangedAt.In(fallback.Location())
	}
	if origin.IsZero() {
		origin = fallback
	}
	if isYearlessLunarReminder(r) {
		if converter, ok := calendarPkg.Get(calendarPkg.Lunar); ok {
			first, err := converter.NextOccurrence(calendarPkg.DateInfo{Month: *r.OriginalMonth, Day: *r.OriginalDay}, civilDay(origin).AddDate(0, 0, -1))
			if err == nil {
				return calendarDay(first)
			}
		}
	}
	year, month, day := dateParts(r.Year, r.Month, r.Day, origin.Year())
	start := gregorianDay(year, month, day)
	// Choose the day once. A channel whose preferred hour has already
	// passed today must not move the event to the following year.
	if r.Type == "one_time" && ReminderSourceYear(r) == nil && start.Before(civilDay(origin)) {
		return gregorianDay(year+1, month, day)
	}
	return start
}

func reminderMonthDay(r *models.ContactReminder, start time.Time) int {
	if isYearlessLunarReminder(r) || r.Day == nil {
		return start.Day()
	}
	return *r.Day
}

func civilDay(local time.Time) time.Time {
	return gregorianDay(local.Year(), local.Month(), local.Day())
}

// A label or notification preference change keeps the original series.
// Only reuse a stored start if it still matches the source calendar date.
func storedSeriesStart(r *models.ContactReminder, saved *string, fallback time.Time) time.Time {
	if saved != nil && ReminderSourceYear(r) == nil {
		if start, err := time.Parse(time.DateOnly, *saved); err == nil && matchesReminderDate(r, start) {
			return start
		}
	}
	return reminderSeriesStart(r, fallback)
}

func matchesReminderDate(r *models.ContactReminder, day time.Time) bool {
	// A new one-off can reuse an older series' month and day. Reject
	// anchors predating the edit even in the westernmost time zone.
	if r.DateChangedAt != nil && day.Before(civilDay(r.DateChangedAt.UTC().Add(-12*time.Hour))) {
		return false
	}
	if year := ReminderSourceYear(r); year != nil && *year != day.Year() {
		return false
	}
	for _, candidate := range anniversariesInYear(r.CalendarType, r.Day, r.Month, r.OriginalDay, r.OriginalMonth, day.Year()) {
		if candidate.Equal(day) {
			return true
		}
	}
	return false
}

func deliveredReminderDay(r *models.ContactReminder, row *models.ContactReminderScheduled, loc *time.Location) (time.Time, bool) {
	local := row.ScheduledAt.In(loc)
	day := civilDay(local)
	matches := func(candidate time.Time) bool {
		if r.Type == "one_time" {
			if r.DateChangedAt != nil && row.TriggeredAt != nil && row.TriggeredAt.Before(*r.DateChangedAt) {
				return candidate.Equal(reminderSeriesStart(r, local))
			}
			return matchesReminderDate(r, candidate)
		}
		// A birthday's year is the start of its series. Check the actual
		// occurrence, including intervals, instead of requiring that year.
		start := reminderSeriesStart(r, local)
		return civilDay(scheduleFromStart(r, nil, candidate, start)).Equal(candidate)
	}
	if row.StartDate != nil {
		if stored, err := time.Parse(time.DateOnly, *row.StartDate); err == nil {
			return stored, matches(stored)
		}
	}
	// Legacy deliveries lack the original timezone. Only infer a different
	// civil day if the saved date actually falls within the UTC-12..UTC+14
	// range of this instant. A recorded local day always wins over inference.
	if !matches(day) {
		// At 10:00–11:59 UTC the two extremes are on different sides
		// of the UTC date, so all three days are possible.
		for _, offset := range []int{-12, 0, 14} {
			possible := civilDay(row.ScheduledAt.UTC().Add(time.Duration(offset) * time.Hour))
			if matches(possible) {
				return possible, true
			}
		}
		return day, false
	}
	return day, true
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
	// Only an anniversary with no source year extends into the past.
	if interval == 1 && ReminderSourceYear(r) == nil {
		return true
	}
	first, current := start.Year(), occurrence.Year()
	if converter, ok := calendarPkg.Get(calendarPkg.CalendarType(r.CalendarType)); ok && r.OriginalMonth != nil && r.OriginalDay != nil {
		first = calendarYearForGregorianDate(converter, start)
		current = calendarYearForGregorianDate(converter, occurrence)
	}
	return current >= first && (current-first)%interval == 0
}
