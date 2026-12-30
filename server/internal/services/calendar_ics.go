package services

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-ical"

	calendarPkg "github.com/naiba/bonds/internal/calendar"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/utils"
	"gorm.io/gorm"
)

type CalendarICSService struct {
	db *gorm.DB
}

func NewCalendarICSService(db *gorm.DB) *CalendarICSService {
	return &CalendarICSService{db: db}
}

// ExportVault renders every dated item in a vault — important dates, reminders,
// tasks and activities — into a single read-only iCalendar feed.
func (s *CalendarICSService) ExportVault(vaultID, userID string) ([]byte, error) {
	var dates []models.ContactImportantDate
	var tasks []models.ContactTask
	var activities []models.Activity
	snapshot, err := readVaultCalendar(s.db, vaultID, userID, true, func(tx *gorm.DB) error {
		if err := calendarDatesQuery(tx, vaultID, 0).Find(&dates).Error; err != nil {
			return err
		}
		if err := CalendarTasks(tx, vaultID).Find(&tasks).Error; err != nil {
			return err
		}
		return tx.Where("activities.vault_id = ?", vaultID).Find(&activities).Error
	})
	if err != nil {
		return nil, err
	}
	// Expand recurrences and encode the feed after releasing the read transaction.
	viewer, contacts := snapshot.viewer, snapshot.contacts
	cal := ical.NewCalendar()
	cal.Props.SetText(ical.PropProductID, "-//Bonds//Calendar Feed//EN")
	cal.Props.SetText(ical.PropVersion, "2.0")
	cal.Props.SetText(ical.PropCalendarScale, "GREGORIAN")
	cal.Props.SetText("X-WR-CALNAME", "Bonds")

	contactNames := make(map[string]string, len(contacts))
	for i, c := range contacts {
		contactNames[c.ID] = utils.FormatContactName(viewer.User.NameOrder, &contacts[i], "")
	}

	for i := range dates {
		if event := ImportantDateEvent(&dates[i], contactNames[dates[i].ContactID], viewer.Now.Year(), 50); event != nil {
			cal.Children = append(cal.Children, event)
		}
	}

	reminders, schedules := snapshot.reminders, snapshot.schedules
	for i := range reminders {
		r := &reminders[i]
		if schedule, ok := schedules[r.ID]; ok {
			if event := icsReminderEvent(r, schedule.start, viewer.Now.Year()); event != nil {
				cal.Children = append(cal.Children, event)
			}
		}
	}
	for i := range tasks {
		cal.Children = append(cal.Children, icsTaskToDo(&tasks[i]))
	}

	for i := range activities {
		cal.Children = append(cal.Children, icsActivityEvent(&activities[i]))
	}

	// The feed has no filenames. Only components actually emitted by
	// this snapshot compete for a UID, across all four source types.
	counts := make(map[string]int, len(cal.Children))
	for _, child := range cal.Children {
		counts[child.Props.Get(ical.PropUID).Value]++
	}
	cal.Children = slices.DeleteFunc(cal.Children, func(child *ical.Component) bool {
		return counts[child.Props.Get(ical.PropUID).Value] > 1
	})

	if len(cal.Children) == 0 {
		// The go-ical encoder refuses a childless VCALENDAR, but a vault with no
		// dated items must still produce a valid (empty) feed for subscribers.
		return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Bonds//Calendar Feed//EN\r\nCALSCALE:GREGORIAN\r\nX-WR-CALNAME:Bonds\r\nEND:VCALENDAR\r\n"), nil
	}

	var buf bytes.Buffer
	if err := ical.NewEncoder(&buf).Encode(cal); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// CalendarTasks scopes ICS and CalDAV to standalone tasks and tasks with
// at least one active contact in the same vault.
func CalendarTasks(db *gorm.DB, vaultID string) *gorm.DB {
	// EXISTS cannot duplicate tasks. DISTINCT would prevent the CalDAV
	// writer from locking the visible task with FOR UPDATE on PostgreSQL.
	q := db.Model(&models.ContactTask{}).
		Where("contact_tasks.vault_id = ?", vaultID)

	standalone := `NOT EXISTS (
		SELECT 1 FROM task_contacts tc WHERE tc.contact_task_id = contact_tasks.id
	)`
	assigned := `EXISTS (
		SELECT 1 FROM task_contacts tc
		WHERE tc.contact_task_id = contact_tasks.id AND tc.contact_id IN (?)
	)`
	return q.Where("("+assigned+") OR ("+standalone+")", calendarContactIDs(db, vaultID))
}

// ImportantDateEvent builds the same all-day event for ICS and CalDAV.
// An unrepresentable start excludes only this event from the collection.
func ImportantDateEvent(d *models.ContactImportantDate, contactName string, localYear, horizon int) *ical.Component {
	start, ok := importantDateStart(d, localYear)
	if !ok {
		return nil
	}
	event := ical.NewComponent(ical.CompEvent)
	event.Props.SetText(ical.PropUID, CalendarUID(d.UUID, "important-date", d.ID))
	event.Props.SetText(ical.PropSummary, icsImportantDateSummary(d, contactName))
	event.Props.SetDateTime(ical.PropDateTimeStamp, d.UpdatedAt.UTC())

	setImportantDateRecurrence(event, d, start, localYear, horizon)

	return event
}

// Both subscriptions and CalDAV expose the same all-day projection.
func importantDateStart(d *models.ContactImportantDate, projectionYear int) (time.Time, bool) {
	if !ImportantDateHasCalendarDay(d) {
		return time.Time{}, false
	}
	sourceYear := importantDateYear(d)
	year, month, day := dateParts(sourceYear, d.Month, d.Day, projectionYear)
	start := gregorianDay(year, month, day)
	// A missing lunar year can still have an unambiguous full Gregorian
	// date. Keep that DTSTART for subscriptions and cached CalDAV writes.
	keepStart := d.OriginalYear == nil && sourceYear != nil
	if !keepStart && d.CalendarType != "" && d.CalendarType != "gregorian" && d.OriginalDay != nil && d.OriginalMonth != nil {
		if converter, ok := calendarPkg.Get(calendarPkg.CalendarType(d.CalendarType)); ok {
			start = projectLunarDtStart(converter, d.OriginalDay, d.OriginalMonth, d.OriginalYear, start, projectionYear)
		}
	}
	// A valid late lunar month can land in Gregorian year 10000. Validate
	// the actual DTSTART, including any retained legacy Gregorian start.
	return start, ValidCalendarYear(start.Year())
}

// Use explicit source-calendar anniversaries because a Gregorian yearly
// rule would drift for lunar dates.
func setImportantDateRecurrence(event *ical.Component, d *models.ContactImportantDate, start time.Time, localYear, horizon int) {
	setDateValue(event, ical.PropDateTimeStart, start)
	if d.CalendarType == "" || d.CalendarType == "gregorian" || d.OriginalDay == nil || d.OriginalMonth == nil {
		setRecurrence(event, yearlyRule(d.Month, d.Day), nil)
		return
	}
	if converter, ok := calendarPkg.Get(calendarPkg.CalendarType(d.CalendarType)); ok {
		emitLunarRecurrence(event, converter, d.OriginalDay, d.OriginalMonth, start, 1, localYear, horizon)
	}
	desc := fmt.Sprintf("Calendar: %s, Original date: %d/%d", d.CalendarType, *d.OriginalMonth, *d.OriginalDay)
	if d.OriginalYear != nil {
		desc = fmt.Sprintf("Calendar: %s, Original date: %d-%d-%d", d.CalendarType, *d.OriginalYear, *d.OriginalMonth, *d.OriginalDay)
	}
	event.Props.SetText(ical.PropDescription, desc)
}

func icsImportantDateSummary(d *models.ContactImportantDate, contactName string) string {
	// Calendar subscribers only see SUMMARY, so important dates need the contact
	// name there rather than relying on app-only context from the web calendar.
	if contactName == "" {
		return d.Label
	}
	return fmt.Sprintf("%s - %s", contactName, d.Label)
}

func icsReminderEvent(r *models.ContactReminder, dtStart time.Time, localYear int) *ical.Component {
	event := ical.NewComponent(ical.CompEvent)
	event.Props.SetText(ical.PropUID, CalendarUID(r.UUID, "reminder", r.ID))
	event.Props.SetText(ical.PropSummary, r.Label)
	event.Props.SetDateTime(ical.PropDateTimeStamp, r.UpdatedAt)

	// Only an annual lunar recurrence needs an explicit list of dates.
	// Weekly and monthly reminders follow their own interval after DTSTART.
	var lunar calendarPkg.Converter
	if r.Type == "recurring_year" && r.CalendarType != string(calendarPkg.Gregorian) && r.OriginalDay != nil && r.OriginalMonth != nil {
		lunar, _ = calendarPkg.Get(calendarPkg.CalendarType(r.CalendarType))
		if lunar != nil && (r.OriginalYear != nil || (reminderInterval(r) == 1 && isYearlessLunarReminder(r))) {
			dtStart = projectLunarDtStart(lunar, r.OriginalDay, r.OriginalMonth, r.OriginalYear, dtStart, localYear)
		}
	}
	// A linked reminder can have a different start from its important date.
	if !ValidCalendarYear(dtStart.Year()) {
		return nil
	}
	setDateValue(event, ical.PropDateTimeStart, dtStart)
	if lunar != nil {
		emitLunarRecurrence(event, lunar, r.OriginalDay, r.OriginalMonth, dtStart, reminderInterval(r), localYear, 50)
		return event
	}
	// Map the reminder recurrence type onto an RRULE. one_time reminders are
	// single occurrences and get no recurrence rule at all.
	switch r.Type {
	case "recurring_week":
		setRecurrence(event, "FREQ=WEEKLY", r.FrequencyNumber)
	case "recurring_month":
		rule := "FREQ=MONTHLY"
		// RFC 5545 skips invalid month days. Match the scheduler by
		// choosing the earlier of the anchor and the month's last day.
		if day := reminderMonthDay(r, dtStart); day > 28 {
			rule += fmt.Sprintf(";BYMONTHDAY=%d,-1;BYSETPOS=1", day)
		}
		setRecurrence(event, rule, r.FrequencyNumber)
	case "recurring_year":
		setRecurrence(event, yearlyRule(r.Month, r.Day), r.FrequencyNumber)
	}

	return event
}

func icsTaskToDo(t *models.ContactTask) *ical.Component {
	todo := ical.NewComponent(ical.CompToDo)
	todo.Props.SetText(ical.PropUID, CalendarUID(t.UUID, "task", t.ID))
	todo.Props.SetText(ical.PropSummary, t.Label)
	todo.Props.SetDateTime(ical.PropDateTimeStamp, t.UpdatedAt)

	if t.Description != nil && *t.Description != "" {
		todo.Props.SetText(ical.PropDescription, *t.Description)
	}
	if t.Completed {
		todo.Props.SetText(ical.PropStatus, "COMPLETED")
		if t.CompletedAt != nil {
			todo.Props.SetDateTime(ical.PropCompleted, *t.CompletedAt)
		}
		todo.Props.SetText(ical.PropPercentComplete, "100")
	} else {
		todo.Props.SetText(ical.PropStatus, "NEEDS-ACTION")
		todo.Props.SetText(ical.PropPercentComplete, "0")
	}
	if t.DueAt != nil {
		todo.Props.SetDateTime(ical.PropDue, *t.DueAt)
	}

	return todo
}

func icsActivityEvent(e *models.Activity) *ical.Component {
	event := ical.NewComponent(ical.CompEvent)
	event.Props.SetText(ical.PropUID, CalendarUID(e.UUID, "activity", e.ID))

	summary := "Activity"
	if e.Title != "" {
		summary = e.Title
	}
	event.Props.SetText(ical.PropSummary, summary)
	event.Props.SetDateTime(ical.PropDateTimeStamp, e.UpdatedAt)

	if e.Description != nil && *e.Description != "" {
		event.Props.SetText(ical.PropDescription, *e.Description)
	}

	if e.StartDate != nil {
		setDateValue(event, ical.PropDateTimeStart, e.StartDate.UTC())
	}
	if e.EndStatus == "known" && e.EndDate != nil {
		setDateValue(event, ical.PropDateTimeEnd, e.EndDate.UTC())
	}
	return event
}

func dateParts(y, m, d *int, year int) (int, time.Month, int) {
	month := time.January
	day := 1
	if y != nil {
		year = *y
	}
	if m != nil {
		month = time.Month(*m)
	}
	if d != nil {
		day = *d
	}
	return year, month, day
}

func setDateValue(c *ical.Component, name string, t time.Time) {
	prop := ical.NewProp(name)
	prop.SetValueType(ical.ValueDate)
	prop.Value = t.Format("20060102")
	c.Props.Set(prop)
}

func yearlyRule(month, day *int) string {
	if month != nil && *month == 2 && day != nil && *day == 29 {
		return "FREQ=YEARLY;BYMONTH=2;BYMONTHDAY=-1"
	}
	return "FREQ=YEARLY"
}

func setRecurrence(c *ical.Component, freq string, frequency *int) {
	value := freq
	if frequency != nil && *frequency > 1 {
		value = fmt.Sprintf("%s;INTERVAL=%d", freq, *frequency)
	}
	prop := ical.NewProp(ical.PropRecurrenceRule)
	prop.Value = value
	c.Props.Set(prop)
}

// A month/day-only projection must start at the first real occurrence
// for the requested year, including a cached CalDAV object's export year.
func projectLunarDtStart(converter calendarPkg.Converter, origDay, origMonth, origYear *int, fallback time.Time, projectionYear int) time.Time {
	original := calendarPkg.DateInfo{Day: *origDay, Month: *origMonth}
	if origYear == nil {
		if gd, err := firstCalendarOccurrence(converter, original, projectionYear); err == nil {
			return calendarDay(gd)
		}
		return fallback
	}
	original.Year = *origYear
	if gd, err := converter.ToGregorian(original); err == nil {
		return calendarDay(gd)
	}
	return fallback
}

func emitLunarRecurrence(c *ical.Component, converter calendarPkg.Converter, origDay, origMonth *int, dtStart time.Time, interval, localYear, horizonYears int) {
	startYear := calendarYearForGregorianDate(converter, dtStart)
	projectionYear := startYear
	// UTC can enter January while the viewer still needs December 31.
	if localYear > dtStart.Year() {
		if gd, err := firstCalendarOccurrence(converter, calendarPkg.DateInfo{Day: *origDay, Month: *origMonth}, localYear); err == nil {
			projectionYear = calendarYearForGregorianDate(converter, calendarDay(gd))
		}
	}
	// Roll history and future dates independently. Jumping straight to the
	// projection year at the horizon would erase the entire recent history.
	// Round up to a whole interval from DTSTART to keep multi-year reminders in phase.
	firstOffset := max(0, projectionYear-horizonYears-startYear)
	if remainder := firstOffset % interval; remainder != 0 {
		firstOffset += interval - remainder
	}
	endYear := projectionYear + horizonYears
	values := []string{}
	for offset := firstOffset; offset < endYear-startYear; offset += interval {
		gd, err := converter.ToGregorian(calendarPkg.DateInfo{
			Day:   *origDay,
			Month: *origMonth,
			Year:  startYear + offset,
		})
		if err != nil {
			continue
		}
		// Late lunar months can cross into Gregorian year 10000 even
		// when the source year still fits. Keep all earlier anniversaries.
		if !ValidCalendarYear(gd.Year) {
			break
		}
		// A legacy civil DTSTART can be later than the lunar anniversary
		// in its own year. Keep the interval anchored to that year.
		if calendarDay(gd).Before(dtStart) {
			continue
		}
		values = append(values, fmt.Sprintf("%04d%02d%02d", gd.Year, gd.Month, gd.Day))
	}
	if len(values) == 0 {
		return
	}

	prop := ical.NewProp(ical.PropRecurrenceDates)
	prop.SetValueType(ical.ValueDate)
	prop.Value = strings.Join(values, ",")
	c.Props.Set(prop)
}

// CalendarUID keeps the first identifier published by an ICS subscription
// when a subsequent DAV sync persists a previously unassigned UID.
func CalendarUID(uuid *string, kind string, id uint) string {
	if uuid != nil && *uuid != "" {
		return *uuid
	}
	return models.DerivedCalendarUID(kind, id)
}
