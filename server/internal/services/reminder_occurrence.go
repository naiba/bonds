package services

import (
	"encoding/json"
	"slices"
	"time"

	calendarPkg "github.com/naiba/bonds/internal/calendar"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

// A missing wall time can resolve to the next civil day. Keep the
// occurrence for calendar math and the instant for ordering and dispatch.
type reminderOccurrence struct {
	day     time.Time
	instant time.Time
	// Both times can equal Go's zero time on 0001-01-01. Only an
	// absent occurrence means that the series has no next delivery.
	valid bool
}

func occurrenceAt(day, instant time.Time) reminderOccurrence {
	return reminderOccurrence{day: day, instant: instant, valid: true}
}

func (o reminderOccurrence) on(day time.Time) bool {
	return o.valid && o.day.Equal(day)
}

func scheduledReminderDay(row *models.ContactReminderScheduled, loc *time.Location) time.Time {
	local := civilDay(row.ScheduledAt.In(loc))
	if row.StartDate == nil {
		return local
	}
	day, err := time.Parse(time.DateOnly, *row.StartDate)
	if err != nil {
		return local
	}
	// A legacy writer may have moved only the pending instant. A different
	// day is credible only within the gap at the end of that occurrence.
	// A delivered date remains authoritative across later timezone changes.
	if row.TriggeredAt != nil || day.Equal(local) || (day.Before(local) && !row.ScheduledAt.After(atLocalReminderTime(day, 23, 59, loc))) {
		return day
	}
	return local
}

type reminderSchedule struct {
	reminderOccurrence
	start     time.Time
	delivered bool
}

// Read the viewer's starts separately from their pending notifications.
// The start still defines the calendar and ICS when no channel can send.
func (v *CalendarViewer) reminderScheduleDates(db *gorm.DB, reminders []models.ContactReminder) (map[uint]reminderSchedule, error) {
	dates := make(map[uint]reminderSchedule, len(reminders))
	// A one-off binds its ID in both the pending and history filters.
	// Bound both lists, and use one clock reading across all batches.
	for batch := range slices.Chunk(reminders, reminderQueryBatchSize) {
		if err := loadReminderScheduleDates(db, &v.User, batch, v.Now, dates); err != nil {
			return nil, err
		}
	}
	return dates, nil
}

func loadReminderScheduleDates(db *gorm.DB, user *models.User, reminders []models.ContactReminder, now time.Time, dates map[uint]reminderSchedule) error {
	loc := now.Location()
	ids := make([]uint, 0, len(reminders))
	byID := make(map[uint]*models.ContactReminder, len(reminders))
	var oneTime []uint
	for i := range reminders {
		r := &reminders[i]
		if !hasReminderDate(r) {
			continue
		}
		byID[r.ID] = r
		ids = append(ids, r.ID)
		if r.Type == "one_time" {
			oneTime = append(oneTime, r.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	// Read durable confirmations first. If the scheduler consumes one
	// during this read, the later history query sees the committed result.
	// A disabled or deleted channel may no longer have a joined schedule.
	var claims []models.ContactReminderDeliveryClaim
	if err := db.Select("contact_reminder_id", "user_notification_channel_id", "receipt").
		Where("contact_reminder_id IN ? AND receipt IS NOT NULL", ids).Find(&claims).Error; err != nil {
		return err
	}
	var saved []models.ContactReminderStart
	if err := db.Where("user_id = ? AND contact_reminder_id IN ?", user.ID, ids).Find(&saved).Error; err != nil {
		return err
	}
	starts := make(map[uint]*string, len(saved))
	for i := range saved {
		starts[saved[i].ContactReminderID] = &saved[i].StartDate
	}
	// Project the channel fields needed to interpret legacy schedules
	// from the existing recipient join, without loading each channel.
	// A disabled channel can already have delivered today's occurrence
	// before the default hour. Older recurring history cannot affect a
	// future projection. Include the earliest possible legacy UTC instant.
	today := civilDay(now)
	var rows []models.ContactReminderScheduled
	if err := db.Table("contact_reminder_scheduled AS s").
		Select(`s.contact_reminder_id, s.user_notification_channel_id, s.scheduled_at, s.triggered_at, s.start_date, s.created_at,
			c.active AS "UserNotificationChannel__active", c.preferred_time AS "UserNotificationChannel__preferred_time",
			c.updated_at AS "UserNotificationChannel__updated_at"`).
		Joins("JOIN user_notification_channels AS c ON c.id = s.user_notification_channel_id").
		Where("c.user_id = ? AND s.contact_reminder_id IN ?", user.ID, ids).
		Where(`s.contact_reminder_id IN ? OR (s.triggered_at IS NULL AND c.active = ?) OR
			(s.triggered_at IS NOT NULL AND (s.start_date >= ?
				OR (s.start_date IS NULL AND s.scheduled_at >= ?)))`, oneTime, true, today.Format(time.DateOnly), today.Add(-14*time.Hour)).
		Order("s.contact_reminder_id, " + recipientScheduleOrder).
		Find(&rows).Error; err != nil {
		return err
	}
	// Only inferred occurrences are consumed across this viewer's channels.
	// An actual pending notification on a different channel still wins.
	type occurrence struct {
		id  uint
		day time.Time
	}
	delivered := make(map[occurrence]bool)
	type channelDay struct {
		occurrence
		channel uint
	}
	confirmed := make(map[channelDay]time.Time)
	for _, claim := range claims {
		var receipt reminderReceipt
		if err := json.Unmarshal([]byte(*claim.Receipt), &receipt); err != nil {
			return err
		}
		r := byID[claim.ContactReminderID]
		if receipt.UserID != user.ID || reminderDateChanged(r, receipt.originalSeries()) || receipt.Day.IsZero() {
			continue
		}
		key := occurrence{r.ID, civilDay(receipt.Day)}
		delivered[key] = true
		confirmed[channelDay{key, claim.UserNotificationChannelID}] = time.Time(receipt.SentAt)
	}
	// Channel deletion removes the joined rows above. The personal date
	// only suppresses fallback projection, never another real delivery.
	for _, series := range saved {
		if series.LastDeliveredDate != nil {
			if day, err := time.Parse(time.DateOnly, *series.LastDeliveredDate); err == nil {
				delivered[occurrence{series.ContactReminderID, day}] = true
			}
		}
	}
	for first := 0; first < len(rows); {
		r := byID[rows[first].ContactReminderID]
		end := first
		for end < len(rows) && rows[end].ContactReminderID == r.ID {
			row := &rows[end]
			row.UserNotificationChannel.User = user
			// The original row can still look pending, including after
			// a rebuild. Never consume a different channel's real delivery.
			if row.TriggeredAt == nil && len(confirmed) > 0 {
				day := scheduledReminderDay(row, loc)
				if sent, ok := confirmed[channelDay{occurrence{r.ID, day}, row.UserNotificationChannelID}]; ok {
					row.TriggeredAt = &sent
				}
			}
			if r.Type != "one_time" && row.TriggeredAt != nil {
				day, _ := deliveredReminderDay(r, row, loc)
				delivered[occurrence{r.ID, day}] = true
			}
			end++
		}
		if r.Type == "one_time" {
			channels := rows[first:end]
			// Match ensureReminderStart before backfill, without writing on
			// read. Even a disabled channel can establish the original year.
			if starts[r.ID] == nil && reminderSeriesYear(r) == nil && r.DateChangedAt == nil {
				starts[r.ID] = legacyOneTimeDate(r, channels, loc)
			}
			if next, ok := oneTimeChannelSchedule(r, starts[r.ID], channels, now); ok {
				dates[r.ID] = next
			}
		}
		first = end
	}
	project := func(r *models.ContactReminder, preferredTime *string, start time.Time) reminderOccurrence {
		next := scheduleFromStart(r, preferredTime, now, start)
		for next.valid && delivered[occurrence{r.ID, next.day}] {
			later := nextScheduleFromStart(r, preferredTime, next.day, loc, start)
			if !later.valid || !later.instant.After(next.instant) {
				return reminderOccurrence{}
			}
			next = later
		}
		return next
	}
	// An overdue attempt may be the only pending row until the scheduler
	// succeeds. Keep projections separate so an actual upcoming delivery
	// always wins, even when another channel is still retrying.
	projected := make(map[uint]reminderSchedule)
	for _, row := range rows {
		r := byID[row.ContactReminderID]
		if row.TriggeredAt != nil || r.Type == "one_time" {
			continue
		}
		local := row.ScheduledAt.In(loc)
		// Confirmed upcoming rows are already ordered by send time.
		if _, ok := dates[r.ID]; ok {
			continue
		}
		start := storedSeriesStart(r, starts[r.ID], local)
		if row.StartDate == nil || local.Before(now) {
			next := project(r, row.UserNotificationChannel.PreferredTime, start)
			// Keep the series start for calendar history even after its last delivery.
			if prev := projected[r.ID]; !prev.valid || (next.valid && next.instant.Before(prev.instant)) {
				projected[r.ID] = reminderSchedule{reminderOccurrence: next, start: start}
			}
			continue
		}
		dates[r.ID] = reminderSchedule{reminderOccurrence: occurrenceAt(scheduledReminderDay(&row, loc), local), start: start}
	}
	for i := range reminders {
		r := &reminders[i]
		if _, ok := dates[r.ID]; ok || !hasReminderDate(r) {
			continue
		}
		if next, ok := projected[r.ID]; ok {
			dates[r.ID] = next
			continue
		}
		// No active channel (or not a recipient). Resolve the same civil day
		// without consulting another member's notifications.
		start := storedSeriesStart(r, starts[r.ID], now)
		date := project(r, nil, start)
		// A missing channel does not turn a one-time date into an anniversary.
		dates[r.ID] = reminderSchedule{reminderOccurrence: date, start: start}
	}
	return nil
}

// A morning receipt or retry cannot consume another channel's evening
// delivery. Resolve receipts and confirmed rows per channel before using
// an unconverted row, whose old send time may no longer be trustworthy.
func oneTimeChannelSchedule(r *models.ContactReminder, saved *string, rows []models.ContactReminderScheduled, now time.Time) (reminderSchedule, bool) {
	loc := now.Location()
	start := storedSeriesStart(r, saved, now)
	resolved := make(map[uint]bool)
	var best reminderSchedule
	consider := func(next reminderOccurrence) {
		if !next.valid {
			return
		}
		// Keep a past day for the calendar, but prefer the earliest
		// pending delivery at or after now, regardless of SQL order.
		if best.valid && !best.delivered && (next.instant.Before(now) ||
			(!best.instant.Before(now) && !next.instant.Before(best.instant))) {
			return
		}
		best = reminderSchedule{reminderOccurrence: next, start: next.day}
	}
	for i := range rows {
		row := &rows[i]
		id := row.UserNotificationChannelID
		if row.TriggeredAt != nil {
			day, matches := deliveredReminderDay(r, row, loc)
			// A previous series can share the same month and day.
			if !matches || (saved != nil && !day.Equal(start)) {
				continue
			}
			resolved[id] = true
			if !best.valid {
				best = reminderSchedule{reminderOccurrence: occurrenceAt(day, row.ScheduledAt.In(loc)), start: day, delivered: true}
			}
		} else if row.UserNotificationChannel.Active && row.StartDate != nil && !resolved[id] {
			resolved[id] = true
			consider(occurrenceAt(scheduledReminderDay(row, loc), row.ScheduledAt.In(loc)))
		}
	}
	for i := range rows {
		row := &rows[i]
		if row.TriggeredAt == nil && row.UserNotificationChannel.Active && !resolved[row.UserNotificationChannelID] {
			consider(scheduleFromStart(r, row.UserNotificationChannel.PreferredTime, now, start))
		}
	}
	return best, best.valid
}

// An import can retain a reminder without an initial date. Calendar
// defaults such as January 1 must never turn that record into an event.
func hasReminderDate(r *models.ContactReminder) bool {
	if !hasLunarReminderSource(r) {
		// Validate the original date before any month-end adjustment,
		// including for historical copies on linked reminders.
		return r.Month != nil && r.Day != nil && validCalendarParts(r.Year, r.Month, r.Day)
	}
	return validLunarCalendarDay(r.Year, r.Month, r.Day, r.OriginalYear, r.OriginalMonth, r.OriginalDay)
}

func reminderInterval(r *models.ContactReminder) int {
	if r.FrequencyNumber != nil && *r.FrequencyNumber > 1 {
		return *r.FrequencyNumber
	}
	return 1
}

func hasLunarReminderSource(r *models.ContactReminder) bool {
	return r.CalendarType == string(calendarPkg.Lunar) && r.OriginalMonth != nil && r.OriginalDay != nil
}

// A missing original year permits an existing recipient start or delivery
// to determine the series. It does not imply the stored date is yearless.
func lacksLunarSourceYear(r *models.ContactReminder) bool {
	return hasLunarReminderSource(r) && r.OriginalYear == nil
}

func isYearlessLunarReminder(r *models.ContactReminder) bool {
	return lacksLunarSourceYear(r) && ReminderSourceYear(r) == nil
}

// A complete lunar source fixes the series even if an older row lacks its
// Gregorian projection. Only the latter belongs in the API's Gregorian year.
func reminderSeriesYear(r *models.ContactReminder) *int {
	if hasLunarReminderSource(r) {
		return r.OriginalYear
	}
	return r.Year
}

// Changing units starts a new series even when the month/day stays
// unchanged. A previous year's anniversary can fall on another weekday.
func reminderDateChanged(r, previous *models.ContactReminder) bool {
	same := func(a, b *int) bool { return a == b || a != nil && b != nil && *a == *b }
	if r.Type != previous.Type || r.CalendarType != previous.CalendarType ||
		!same(reminderSeriesYear(r), reminderSeriesYear(previous)) {
		return true
	}
	// Explicitly clearing a legacy full date's year must reach its linked
	// reminder even though neither record has an original lunar year.
	if lacksLunarSourceYear(r) && !same(ReminderSourceYear(r), ReminderSourceYear(previous)) {
		return true
	}
	// Restoring a projection during a rename must not overwrite a separate
	// reminder day. Legacy rows without a lunar month/day use Gregorian fields.
	if hasLunarReminderSource(r) || hasLunarReminderSource(previous) {
		return !same(r.OriginalMonth, previous.OriginalMonth) || !same(r.OriginalDay, previous.OriginalDay)
	}
	return !same(r.Month, previous.Month) || !same(r.Day, previous.Day)
}

func recordReminderDateChange(r, previous *models.ContactReminder) bool {
	changed := reminderDateChanged(r, previous)
	// An edited week must start on the weekday of the newly chosen
	// date, which can differ from that date in the creation year.
	if reminderSeriesYear(r) != nil {
		r.DateChangedAt = nil
	} else if changed {
		r.DateChangedAt = new(time.Now().UTC())
	}
	return changed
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
	if r.DateChangedAt != nil {
		origin = r.DateChangedAt.In(fallback.Location())
	}
	if origin.IsZero() {
		origin = fallback
	}
	if !hasReminderDate(r) {
		return time.Time{}
	}
	if date, ok := projectedLunarReminderDate(r); ok {
		return calendarDay(date)
	}
	if lacksLunarSourceYear(r) {
		// Before original_year was saved, the Gregorian date could be
		// the only complete start. Re-projecting it from creation can
		// consume a future one-off years early when a channel is restored.
		if year := ReminderSourceYear(r); year != nil {
			return gregorianDay(*year, time.Month(*r.Month), *r.Day)
		}
		if converter, ok := calendarPkg.Get(calendarPkg.Lunar); ok {
			first, err := converter.NextOccurrence(calendarPkg.DateInfo{Month: *r.OriginalMonth, Day: *r.OriginalDay}, civilDay(origin).AddDate(0, 0, -1))
			if err == nil {
				return calendarDay(first)
			}
		}
		return time.Time{}
	}
	year, month, day := dateParts(r.Year, r.Month, r.Day, origin.Year())
	start := gregorianDay(year, month, day)
	// Choose the day once. A channel whose preferred hour has already
	// passed today must not move the event to the following year.
	if r.Type == "one_time" && reminderSeriesYear(r) == nil && start.Before(civilDay(origin)) {
		return gregorianDay(year+1, month, day)
	}
	return start
}

func reminderMonthDay(r *models.ContactReminder, start time.Time) int {
	// Lunar monthly reminders repeat on the converted start day, even if
	// a birthday edit left a stale day. Keep the requested Gregorian day
	// so it returns after a short month.
	if hasLunarReminderSource(r) || r.Day == nil {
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
	if saved != nil && reminderSeriesYear(r) == nil && hasReminderDate(r) {
		if start, err := time.Parse(time.DateOnly, *saved); err == nil && matchesReminderDate(r, start) {
			return start
		}
	}
	return reminderSeriesStart(r, fallback)
}

func matchesReminderDate(r *models.ContactReminder, day time.Time) bool {
	if !ValidCalendarYear(day.Year()) {
		return false
	}
	// A partial upgrade may already have saved the old year-zero
	// projection (including a late lunar month in Gregorian year 1).
	if day.Year() == 1 && r.Year != nil && *r.Year == 1 && isYearlessLunarReminder(r) &&
		r.Month != nil && r.Day != nil && int(day.Month()) == *r.Month && day.Day() == *r.Day {
		return false
	}
	// A new one-off can reuse an older series' month and day. Reject
	// anchors predating the edit even in the westernmost time zone.
	if r.Type == "one_time" && r.DateChangedAt != nil && day.Before(civilDay(r.DateChangedAt.UTC().Add(-12*time.Hour))) {
		return false
	}
	// A dated one-off matches its exact projection, even when a different
	// lunar year has another anniversary in the same Gregorian year.
	if reminderSeriesYear(r) != nil {
		return day.Equal(reminderSeriesStart(r, day))
	}
	// A legacy one-off can have an exact Gregorian start which differs
	// from the projected anniversary. Keep recognizing actual deliveries
	// on older anniversaries too, just as before start dates were stored.
	if r.Type == "one_time" && lacksLunarSourceYear(r) && ReminderSourceYear(r) != nil && day.Equal(reminderSeriesStart(r, day)) {
		return true
	}
	for _, candidate := range anniversariesInYear(r.CalendarType, r.Day, r.Month, r.OriginalDay, r.OriginalMonth, day.Year()) {
		if candidate.Equal(day) {
			return true
		}
	}
	return false
}

// Before start_date, a pending row could be projected from creation even
// for a fully dated lunar one-off. Without a recipient start, only an
// actual delivery can justify using a different anniversary.
func staleLunarOneTimeSchedule(r *models.ContactReminder, row *models.ContactReminderScheduled, loc *time.Location) bool {
	if row.TriggeredAt != nil || row.StartDate != nil || !lacksLunarSourceYear(r) || ReminderSourceYear(r) == nil {
		return false
	}
	local := row.ScheduledAt.In(loc)
	return !civilDay(local).Equal(reminderSeriesStart(r, local))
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
		return scheduleFromStart(r, nil, candidate, start).on(candidate)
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
		// A shifted delivery can be explained exactly even without start_date.
		previous := day.AddDate(0, 0, -1)
		hour, minute := parsePreferredNotificationTime(row.UserNotificationChannel.PreferredTime)
		if atLocalReminderTime(previous, hour, minute, loc).Equal(local) && matches(previous) {
			return previous, true
		}
		// Profile writes (including locale) cannot establish a timezone
		// change. Do not move history onto a newly edited date based
		// solely on the range of possible UTC offsets.
		ch := &row.UserNotificationChannel
		if row.TriggeredAt == nil || (ch.User != nil && !ch.User.UpdatedAt.IsZero() && ch.User.UpdatedAt.Before(row.CreatedAt)) {
			return day, false
		}
		// At 10:00–11:59 UTC the two extremes are on different sides
		// of the UTC date, so all three days are possible.
		for _, offset := range []int{-12, 0, 14} {
			possible := civilDay(row.ScheduledAt.UTC().Add(time.Duration(offset) * time.Hour))
			if !matches(possible) {
				continue
			}
			// A later channel edit makes its hour uncertain. When the
			// reminder was edited too, keep the known local delivery.
			if ch.UpdatedAt.After(*row.TriggeredAt) && r.UpdatedAt.After(*row.TriggeredAt) {
				return day, false
			}
			// Tomorrow can be in range too. Require a feasible offset
			// at the preferred hour, including a +14 to -10 move.
			h, m := parsePreferredNotificationTime(ch.PreferredTime)
			wall := atLocalReminderTime(possible, h, m, time.UTC)
			if delta := wall.Sub(row.ScheduledAt); delta < -12*time.Hour || delta > 14*time.Hour {
				continue
			}
			return possible, true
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
			// Check the window before multiplying an imported interval.
			if interval > int((end.Unix()-date.Unix())/(7*86400)) {
				break
			}
			date = date.AddDate(0, 0, 7*interval)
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
	if interval == 1 && reminderSeriesYear(r) == nil && ReminderSourceYear(r) == nil {
		return true
	}
	// An anniversary can precede a stored civil start in the same
	// lunar year. Comparing year numbers alone would admit it.
	if occurrence.Before(start) {
		return false
	}
	first, current := start.Year(), occurrence.Year()
	if converter, ok := calendarPkg.Get(calendarPkg.CalendarType(r.CalendarType)); ok && r.OriginalMonth != nil && r.OriginalDay != nil {
		first = calendarYearForGregorianDate(converter, start)
		current = calendarYearForGregorianDate(converter, occurrence)
	}
	return current >= first && (current-first)%interval == 0
}
