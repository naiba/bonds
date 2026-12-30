package dav

import (
	"bytes"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/emersion/go-ical"
	"github.com/emersion/go-webdav"
	"github.com/google/uuid"
	"gorm.io/gorm"

	calendarPkg "github.com/naiba/bonds/internal/calendar"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
)

// TestLunarImportantDateEmitsRDateNotRRule guards the export of a lunar
// birthday as iCalendar. The old export emitted RRULE=YEARLY on the cached
// Gregorian DTSTART, which causes Apple Calendar / Thunderbird / Google
// Calendar to fire on the *same Gregorian day* every year — wrong for a
// lunar-anchored event, which lands on a different Gregorian day each year.
// The fix replaces RRULE with explicit RDATE entries computed via the
// calendar converter for the next several years' actual Gregorian
// projections, so downstream clients render the event on the right day
// without needing lunar-calendar support of their own.
func TestLunarImportantDateEmitsRDateNotRRule(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCalDAVTest(t)

	contact := createTestContact(t, db, vaultID, userID, "Mid", "Autumn")

	uid := uuid.New().String()
	day := 25
	month := 9
	year := 2026
	origDay := 15
	origMonth := 8
	origYear := 2025
	calType := "lunar"
	date := models.ContactImportantDate{
		ContactID:     contact.ID,
		UUID:          &uid,
		Label:         "Lunar Birthday",
		Day:           &day,
		Month:         &month,
		Year:          &year,
		CalendarType:  calType,
		OriginalDay:   &origDay,
		OriginalMonth: &origMonth,
		OriginalYear:  &origYear,
	}
	if err := db.Create(&date).Error; err != nil {
		t.Fatalf("Create lunar date failed: %v", err)
	}

	path := "/dav/calendars/" + userID + "/" + vaultID + "/"
	objects, err := backend.ListCalendarObjects(ctx, path, nil)
	if err != nil {
		t.Fatalf("ListCalendarObjects failed: %v", err)
	}

	var lunarEvent *ical.Component
	for _, obj := range objects {
		if obj.Data == nil {
			continue
		}
		for i, child := range obj.Data.Children {
			summary, _ := child.Props.Text(ical.PropSummary)
			if summary == "Mid Autumn - Lunar Birthday" {
				lunarEvent = obj.Data.Children[i]
				break
			}
		}
	}
	if lunarEvent == nil {
		t.Fatal("did not find Mid Autumn - Lunar Birthday VEVENT")
	}

	if rrule := lunarEvent.Props.Get(ical.PropRecurrenceRule); rrule != nil {
		t.Errorf("lunar event must not carry RRULE (drifts year-over-year), got %q", rrule.Value)
	}

	rdates := lunarEvent.Props.Values(ical.PropRecurrenceDates)
	if len(rdates) == 0 {
		t.Fatal("lunar event must carry at least one RDATE so clients know when to fire")
	}

	converter, ok := calendarPkg.Get(calendarPkg.Lunar)
	if !ok {
		t.Fatal("lunar converter not registered")
	}

	// Verify each RDATE actually matches a converter-derived Gregorian
	// projection of the original lunar date. The format is YYYYMMDD per
	// the ValueDate type, possibly comma-separated within a single line.
	allValues := []string{}
	for _, prop := range rdates {
		for _, v := range strings.Split(prop.Value, ",") {
			v = strings.TrimSpace(v)
			if v != "" {
				allValues = append(allValues, v)
			}
		}
	}
	if len(allValues) < 3 {
		t.Errorf("expected at least 3 RDATE entries for a recurring lunar birthday, got %d (%v)", len(allValues), allValues)
	}

	for _, rdate := range allValues {
		if len(rdate) != 8 {
			t.Errorf("RDATE %q not in YYYYMMDD format", rdate)
			continue
		}
	}

	// Cross-check the first RDATE against what the converter would compute
	// for the next occurrence after origYear. This proves the values aren't
	// just hardcoded — they come from the lunar converter.
	wantOrig := calendarPkg.DateInfo{Day: origDay, Month: origMonth, Year: origYear}
	gd, err := converter.ToGregorian(wantOrig)
	if err != nil {
		t.Fatalf("converter.ToGregorian: %v", err)
	}
	wantFirst := wantOrig // for clarity; we expect the YEAR's projection somewhere in the list
	_ = wantFirst
	expected := []string{}
	for y := origYear; y < origYear+5; y++ {
		gd2, err := converter.ToGregorian(calendarPkg.DateInfo{Day: origDay, Month: origMonth, Year: y})
		if err != nil {
			continue
		}
		expected = append(expected, formatYYYYMMDDDay(gd2))
	}
	if !contains(allValues, formatYYYYMMDDDay(gd)) {
		t.Errorf("RDATE list does not contain the first-year projection %s (origYear=%d). got=%v", formatYYYYMMDDDay(gd), origYear, allValues)
	}
	for _, e := range expected[:min(3, len(expected))] {
		if !contains(allValues, e) {
			t.Errorf("RDATE list missing expected lunar projection %s; got=%v", e, allValues)
		}
	}
}

// TestGregorianImportantDateKeepsRRule asserts the Gregorian export path is
// unaffected by the lunar fix — recurring Gregorian birthdays continue to
// emit RRULE=FREQ=YEARLY rather than RDATE, since the same day every year
// is the correct semantics there.
func TestGregorianImportantDateKeepsRRule(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCalDAVTest(t)

	contact := createTestContact(t, db, vaultID, userID, "Greg", "Birthday")

	uid := uuid.New().String()
	day := 14
	month := 6
	year := 1990
	calType := "gregorian"
	date := models.ContactImportantDate{
		ContactID:    contact.ID,
		UUID:         &uid,
		Label:        "Gregorian Birthday",
		Day:          &day,
		Month:        &month,
		Year:         &year,
		CalendarType: calType,
	}
	if err := db.Create(&date).Error; err != nil {
		t.Fatalf("Create gregorian date failed: %v", err)
	}

	path := "/dav/calendars/" + userID + "/" + vaultID + "/"
	objects, err := backend.ListCalendarObjects(ctx, path, nil)
	if err != nil {
		t.Fatalf("ListCalendarObjects: %v", err)
	}

	var event *ical.Component
	for _, obj := range objects {
		if obj.Data == nil {
			continue
		}
		for i, child := range obj.Data.Children {
			summary, _ := child.Props.Text(ical.PropSummary)
			if summary == "Greg Birthday - Gregorian Birthday" {
				event = obj.Data.Children[i]
				break
			}
		}
	}
	if event == nil {
		t.Fatal("Gregorian event not found")
	}
	rrule := event.Props.Get(ical.PropRecurrenceRule)
	if rrule == nil {
		t.Fatal("Gregorian recurring date must keep RRULE=FREQ=YEARLY")
	}
	if !strings.Contains(rrule.Value, "YEARLY") {
		t.Errorf("Gregorian RRULE = %q; want FREQ=YEARLY", rrule.Value)
	}
	if rdates := event.Props.Values(ical.PropRecurrenceDates); len(rdates) > 0 {
		t.Errorf("Gregorian event should not carry RDATE; got %v", rdates)
	}
}

func formatYYYYMMDDDay(g calendarPkg.GregorianDate) string {
	const pad = "00000000"
	y := intToStr(g.Year, 4)
	m := intToStr(g.Month, 2)
	d := intToStr(g.Day, 2)
	_ = pad
	return y + m + d
}

func intToStr(n, width int) string {
	s := ""
	if n == 0 {
		s = "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		s = string('0'+rune(n%10)) + s
		n /= 10
	}
	for len(s) < width {
		s = "0" + s
	}
	if neg {
		s = "-" + s
	}
	return s
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func TestCalDAVYearlessLunarStartMatchesVaultCalendar(t *testing.T) {
	for _, precision := range []string{"month_day", ""} {
		t.Run("precision="+precision, func(t *testing.T) {
			backend, db, ctx, vault, user := setupCalDAVTest(t)
			contact := createTestContact(t, db, vault, user, "Mid", "Autumn")
			month, day := 8, 15
			date, err := services.NewImportantDateService(db).Create(contact.ID, vault, dto.CreateImportantDateRequest{
				Label: "Birthday", DatePrecision: precision, CalendarType: "lunar", OriginalMonth: &month, OriginalDay: &day,
			})
			if err != nil || date.Year != nil || date.DatePrecision != "month_day" {
				t.Fatalf("create: %+v %v", date, err)
			}
			year := time.Now().UTC().Year()
			listing, err := services.NewCalendarService(db).GetCalendar(vault, user, 0, year, "en")
			if err != nil || len(listing.ImportantDates) != 1 {
				t.Fatalf("calendar: %+v %v", listing, err)
			}
			item := listing.ImportantDates[0]
			want := formatYYYYMMDDDay(calendarPkg.GregorianDate{Year: year, Month: *item.Month, Day: *item.Day})
			objects, err := backend.ListCalendarObjects(ctx, "/dav/calendars/"+user+"/"+vault+"/", nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(objects) != 1 || len(objects[0].Data.Children) != 1 {
				t.Fatalf("expected a single birthday event, got %+v", objects)
			}
			props := objects[0].Data.Children[0].Props
			start, dates := props.Get(ical.PropDateTimeStart), props.Get(ical.PropRecurrenceDates)
			if start == nil || dates == nil || start.Value != want || !strings.HasPrefix(dates.Value, want+",") || props.Get(ical.PropRecurrenceRule) != nil {
				t.Errorf("expected DTSTART and first RDATE %s, got %v and %v", want, start, dates)
			}
		})
	}
}

func TestCalDAVYearlessImportantDateRoundTrip(t *testing.T) {
	for _, kind := range []string{"lunar", "gregorian"} {
		t.Run(kind, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVTest(t)
			c := createTestContact(t, db, vault, user, "Calendar", "Reader")
			req := dto.CreateImportantDateRequest{Label: "Birthday", CalendarType: kind, DatePrecision: "month_day", Month: new(8), Day: new(15), RemindMe: new(true)}
			if kind == "lunar" {
				req.OriginalMonth, req.OriginalDay = req.Month, req.Day
			}
			d, err := services.NewImportantDateService(db).Create(c.ID, vault, req)
			if err != nil {
				t.Fatal(err)
			}
			var linked models.ContactReminder
			if err := db.First(&linked, "important_date_id = ?", d.ID).Error; err != nil {
				t.Fatal(err)
			}
			var pending models.ContactReminderScheduled
			if err := db.First(&pending, "contact_reminder_id = ?", linked.ID).Error; err != nil {
				t.Fatal(err)
			}
			objects, err := b.ListCalendarObjects(ctx, "/dav/calendars/"+user+"/"+vault+"/", nil)
			if err != nil || len(objects) != 1 {
				t.Fatalf("objects %v, %v", objects, err)
			}
			if _, err := b.PutCalendarObject(ctx, objects[0].Path, objects[0].Data, nil); err != nil {
				t.Fatal(err)
			}
			start := objects[0].Data.Children[0].Props.Get(ical.PropDateTimeStart)
			day, err := start.DateTime(time.UTC)
			if err != nil {
				t.Fatal(err)
			}
			start.Value = day.AddDate(0, 0, 1).Format("20060102")
			if _, err = b.PutCalendarObject(ctx, objects[0].Path, objects[0].Data, nil); err == nil || !strings.HasPrefix(err.Error(), webdav.NewHTTPError(409, nil).Error()) {
				t.Errorf("expected conflict moving a projected date, got %v", err)
			}
			// A client may also sync an unchanged object cached before New Year.
			last := time.Now().UTC().Year() - 1
			previous := calendarPkg.GregorianDate{Year: last, Month: 8, Day: 15}
			if kind == "lunar" {
				converter, _ := calendarPkg.Get(calendarPkg.Lunar)
				previous, err = converter.ToGregorian(calendarPkg.DateInfo{Year: last, Month: 8, Day: 15})
				if err != nil {
					t.Fatal(err)
				}
			}
			objects[0].Data.Children[0].Props.Get(ical.PropDateTimeStart).Value = formatYYYYMMDDDay(previous)
			if _, err := b.PutCalendarObject(ctx, objects[0].Path, objects[0].Data, nil); err != nil {
				t.Fatal(err)
			}
			var stored models.ContactImportantDate
			var after models.ContactReminder
			if err := db.First(&stored, d.ID).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.First(&after, linked.ID).Error; err != nil {
				t.Fatal(err)
			}
			if stored.Year != nil || after.Year != nil || stored.OriginalYear != nil || after.OriginalYear != nil || stored.DatePrecision != "month_day" || !stored.IsYearUnknown ||
				stored.Label != req.Label || after.Label != req.Label || stored.CalendarType != kind || after.CalendarType != kind || *stored.Month != *d.Month || *stored.Day != *d.Day || *after.Month != *d.Month || *after.Day != *d.Day {
				t.Errorf("round trip changed date or linked reminder: %+v %+v", stored, after)
			}
			if kind == "lunar" && (*stored.OriginalMonth != 8 || *stored.OriginalDay != 15 || *after.OriginalMonth != 8 || *after.OriginalDay != 15) {
				t.Error("original lunar values lost")
			}
			var rows []models.ContactReminderScheduled
			if err := db.Where("contact_reminder_id = ? AND triggered_at IS NULL", linked.ID).Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].ID != pending.ID {
				t.Errorf("unchanged write replaced schedule %d: %v %v", pending.ID, rows, err)
			}
		})
	}
}

func TestCalDAVFullGregorianDateCanMove(t *testing.T) {
	b, db, ctx, vault, user := setupCalDAVTest(t)
	c := createTestContact(t, db, vault, user, "Calendar", "Writer")
	d, err := services.NewImportantDateService(db).Create(c.ID, vault, dto.CreateImportantDateRequest{Label: "Anniversary", CalendarType: "gregorian", Year: new(2025), Month: new(9), Day: new(25), RemindMe: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	objects, err := b.ListCalendarObjects(ctx, "/dav/calendars/"+user+"/"+vault+"/", nil)
	if err != nil || len(objects) != 1 {
		t.Fatalf("list %v %v", objects, err)
	}
	event := objects[0]
	event.Data.Children[0].Props.Get(ical.PropDateTimeStart).Value = "20260926"
	saved, err := b.PutCalendarObject(ctx, event.Path, event.Data, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := saved.Data.Children[0].Props.Get(ical.PropDateTimeStart); got == nil || got.Value != "20260926" {
		t.Fatalf("returned %v", got)
	}
	var r models.ContactReminder
	if err := db.First(&r, "important_date_id = ?", d.ID).Error; err != nil {
		t.Fatal(err)
	}
	if r.Year == nil || *r.Year != 2026 || r.Month == nil || *r.Month != 9 || r.Day == nil || *r.Day != 26 {
		t.Fatalf("linked reminder did not move: %+v", r)
	}
}

func TestCalDAVImportantDateSummaryEdit(t *testing.T) {
	b, db, ctx, vault, user := setupCalDAVTest(t)
	c := createTestContact(t, db, vault, user, "Alice", "Calendar")
	d, err := services.NewImportantDateService(db).Create(c.ID, vault, dto.CreateImportantDateRequest{
		Label: "Birthday", Month: new(8), Day: new(15), DatePrecision: "month_day", RemindMe: new(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	objects, err := b.ListCalendarObjects(ctx, "/dav/calendars/"+user+"/"+vault+"/", nil)
	if err != nil || len(objects) != 1 {
		t.Fatalf("events=%d err=%v", len(objects), err)
	}
	event := &objects[0]
	const prefix = "Alice Calendar - "
	if got, err := event.Data.Children[0].Props.Text(ical.PropSummary); err != nil || got != prefix+"Birthday" {
		t.Fatalf("initial summary %q: %v", got, err)
	}
	for _, edit := range []struct{ summary, label string }{
		{prefix + "Anniversary", "Anniversary"},
		{"Office - Meeting", "Office - Meeting"},
		{prefix + prefix + "Reunion", prefix + "Reunion"},
	} {
		event.Data.Children[0].Props.SetText(ical.PropSummary, edit.summary)
		saved, err := b.PutCalendarObject(ctx, event.Path, event.Data, nil)
		if err != nil {
			t.Fatal(err)
		}
		event, err = b.GetCalendarObject(ctx, event.Path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, data := range []*ical.Calendar{saved.Data, event.Data} {
			if got, err := data.Children[0].Props.Text(ical.PropSummary); err != nil || got != prefix+edit.label {
				t.Errorf("summary after %q: %q, %v", edit.summary, got, err)
			}
		}
		var date models.ContactImportantDate
		var linked models.ContactReminder
		if err := db.First(&date, d.ID).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.First(&linked, "important_date_id = ?", d.ID).Error; err != nil {
			t.Fatal(err)
		}
		if date.Label != edit.label || linked.Label != edit.label || date.Year != nil || linked.Year != nil {
			t.Errorf("stored labels %q, %q or yearless precision changed", date.Label, linked.Label)
		}
	}
}

func TestCalDAVLegacyLunarSummaryPreservesReminder(t *testing.T) {
	for _, tc := range []struct {
		name        string
		reminderDay int
		due         string
	}{
		{"birthday", 15, "2026-09-25"},
		{"separately_edited_reminder", 16, "2026-09-26"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVTest(t)
			c := createTestContact(t, db, vault, user, "Alice", "Calendar")
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Sub(time.Now()))
				// Older dates and reminders have no cached Gregorian projection.
				date := models.ContactImportantDate{ContactID: c.ID, UUID: new(uuid.NewString()), Label: "Birthday",
					CalendarType: "lunar", OriginalMonth: new(8), OriginalDay: new(15), RemindMe: true}
				if err := db.Create(&date).Error; err != nil {
					t.Fatal(err)
				}
				r := models.ContactReminder{ContactID: c.ID, ImportantDateID: &date.ID, Label: date.Label, Type: "recurring_year",
					CalendarType: "lunar", OriginalMonth: new(8), OriginalDay: &tc.reminderDay, Audience: models.ReminderAudienceSelectedUsers}
				if err := db.Create(&r).Error; err != nil {
					t.Fatal(err)
				}
				recipient := models.ContactReminderSelectedUser{ContactReminderID: r.ID, UserID: user}
				if err := db.Create(&recipient).Error; err != nil {
					t.Fatal(err)
				}
				services.BackfillImportantDateReminderSchedules(db)
				var start models.ContactReminderStart
				var pending models.ContactReminderScheduled
				if err := db.First(&start, "contact_reminder_id = ? AND user_id = ?", r.ID, user).Error; err != nil || start.StartDate != tc.due {
					t.Fatalf("recipient start %q, want %s: %v", start.StartDate, tc.due, err)
				}
				if err := db.First(&pending, "contact_reminder_id = ? AND triggered_at IS NULL", r.ID).Error; err != nil || pending.ScheduledAt.UTC().Format("2006-01-02 15:04") != tc.due+" 09:00" {
					t.Fatalf("initial schedule %s: %v", pending.ScheduledAt, err)
				}

				path := "/dav/calendars/" + user + "/" + vault + "/" + *date.UUID + ".ics"
				event, err := b.GetCalendarObject(ctx, path, nil)
				if err != nil {
					t.Fatal(err)
				}
				dates := event.Data.Children[0].Props.Get(ical.PropRecurrenceDates)
				if dates == nil || dates.Value == "" {
					t.Fatal("missing initial lunar recurrence dates")
				}
				for _, label := range []string{"Birthday", "Anniversary", "Anniversary"} {
					summary := "Alice Calendar - " + label
					event.Data.Children[0].Props.SetText(ical.PropSummary, summary)
					saved, err := b.PutCalendarObject(ctx, path, event.Data, nil)
					if err != nil {
						t.Fatal(err)
					}
					event, err = b.GetCalendarObject(ctx, path, nil)
					if err != nil {
						t.Fatal(err)
					}
					for _, cal := range []*ical.Calendar{saved.Data, event.Data} {
						props := cal.Children[0].Props
						dt, recurrence := props.Get(ical.PropDateTimeStart), props.Get(ical.PropRecurrenceDates)
						if got, _ := props.Text(ical.PropSummary); got != summary || dt == nil || dt.Value != "20260925" || recurrence == nil || recurrence.Value != dates.Value {
							t.Fatalf("wrong lunar event after %q: %v", label, props)
						}
					}
					var stored models.ContactImportantDate
					if err := db.First(&stored, date.ID).Error; err != nil || stored.Label != label || !stored.RemindMe || stored.Year != nil || stored.Month != nil || stored.Day != nil ||
						stored.CalendarType != "lunar" || stored.OriginalYear != nil || stored.OriginalMonth == nil || *stored.OriginalMonth != 8 || stored.OriginalDay == nil || *stored.OriginalDay != 15 {
						t.Errorf("date or reminder switch changed after %q: %+v, %v", label, stored, err)
					}
					var linked models.ContactReminder
					if err := db.Preload("SelectedUsers").First(&linked, r.ID).Error; err != nil || linked.Label != label || linked.ImportantDateID == nil || *linked.ImportantDateID != date.ID ||
						linked.Audience != r.Audience || len(linked.SelectedUsers) != 1 || linked.SelectedUsers[0].ID != recipient.ID || linked.SelectedUsers[0].UserID != user ||
						linked.CalendarType != "lunar" || linked.OriginalMonth == nil || *linked.OriginalMonth != 8 || linked.OriginalDay == nil || *linked.OriginalDay != tc.reminderDay || linked.DateChangedAt != nil {
						t.Errorf("linked reminder or audience changed after %q: %+v, %v", label, linked, err)
					}
					var starts []models.ContactReminderStart
					if err := db.Where("contact_reminder_id = ?", r.ID).Find(&starts).Error; err != nil || len(starts) != 1 || starts[0] != start {
						t.Errorf("recipient start changed after %q: %v, %v", label, starts, err)
					}
					var rows []models.ContactReminderScheduled
					if err := db.Where("contact_reminder_id = ? AND triggered_at IS NULL", r.ID).Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].ID != pending.ID ||
						!rows[0].ScheduledAt.Equal(pending.ScheduledAt) || rows[0].UserNotificationChannelID != pending.UserNotificationChannelID || rows[0].StartDate == nil || *rows[0].StartDate != tc.due {
						t.Fatalf("pending delivery changed after %q: %v, %v", label, rows, err)
					}
				}
				scheduler := services.NewReminderSchedulerService(db, &services.NoopMailer{}, nil)
				time.Sleep(pending.ScheduledAt.Sub(time.Now()))
				scheduler.ProcessDueReminders()
				scheduler.ProcessDueReminders()
				var delivered models.ContactReminder
				if err := db.First(&delivered, r.ID).Error; err != nil || delivered.NumberTimesTriggered != 1 {
					t.Fatalf("deliveries after rename: %d, %v", delivered.NumberTimesTriggered, err)
				}
			})
		})
	}
}

func subscribedDate(t *testing.T, service *services.CalendarICSService, vault, user string) ical.Props {
	t.Helper()
	feed, err := service.ExportVault(vault, user)
	if err != nil {
		t.Fatal(err)
	}
	cal, err := ical.NewDecoder(bytes.NewReader(feed)).Decode()
	if err != nil || len(cal.Children) != 1 {
		t.Fatalf("expected one subscription event: %v, %s", err, feed)
	}
	return cal.Children[0].Props
}

func TestCalDAVLunarCachedStart(t *testing.T) {
	for _, tc := range []struct {
		name       string
		month, day int
		original   *int
		want       string
	}{
		{"yearless_reference", 1, 2, nil, "20260114"},
		{"second_occurrence", 12, 21, nil, "20001221"},
		{"previous_lunar_year", 1, 2, new(1999), "20000102"},
		{"explicit_year", 12, 21, new(2000), "20001221"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVTest(t)
			c := createTestContact(t, db, vault, user, "Alice", "Calendar")
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Sub(time.Now()))
				date := models.ContactImportantDate{ContactID: c.ID, UUID: new(uuid.NewString()), Label: "Festival",
					CalendarType: "lunar", DatePrecision: "full", Year: new(2000), Month: &tc.month, Day: &tc.day,
					OriginalYear: tc.original, OriginalMonth: new(11), OriginalDay: new(26)}
				if err := db.Create(&date).Error; err != nil {
					t.Fatal(err)
				}
				path := "/dav/calendars/" + user + "/" + vault + "/" + *date.UUID + ".ics"
				event, err := b.GetCalendarObject(ctx, path, nil)
				if err != nil {
					t.Fatal(err)
				}
				props := event.Data.Children[0].Props
				feed := subscribedDate(t, services.NewCalendarICSService(db), vault, user)
				for _, p := range []ical.Props{props, feed} {
					start := p.Get(ical.PropDateTimeStart)
					if start == nil || start.Value != tc.want || p.Get(ical.PropRecurrenceDates) == nil {
						t.Errorf("expected lunar DTSTART %s with recurrences, got %v", tc.want, p)
					}
				}
				// Clients can retain the Gregorian DTSTART from before the upgrade.
				start := props.Get(ical.PropDateTimeStart)
				if start == nil {
					t.Fatal("missing DTSTART")
				}
				start.Value = time.Date(2000, time.Month(tc.month), tc.day, 0, 0, 0, 0, time.UTC).Format("20060102")
				props.SetText(ical.PropSummary, "Alice Calendar - Renamed")
				saved, err := b.PutCalendarObject(ctx, path, event.Data, nil)
				if err != nil {
					t.Fatal(err)
				}
				if got := saved.Data.Children[0].Props.Get(ical.PropDateTimeStart); got == nil || got.Value != tc.want {
					t.Errorf("PUT returned a different start: %v", got)
				}
				var after models.ContactImportantDate
				if err := db.First(&after, date.ID).Error; err != nil || after.Label != "Renamed" ||
					!reflect.DeepEqual(after.OriginalYear, date.OriginalYear) || !reflect.DeepEqual(after.Year, date.Year) ||
					!reflect.DeepEqual(after.Month, date.Month) || !reflect.DeepEqual(after.Day, date.Day) ||
					!reflect.DeepEqual(after.OriginalMonth, date.OriginalMonth) || !reflect.DeepEqual(after.OriginalDay, date.OriginalDay) {
					t.Errorf("summary-only PUT changed source: %+v, %v", after, err)
				}
			})
		})
	}
}

func checkLunarAnniversaries(t *testing.T, dates string, month, day, first, last int) {
	t.Helper()
	converter, _ := calendarPkg.Get(calendarPkg.Lunar)
	var want []string
	for year := first; year <= last; year++ {
		date, err := converter.ToGregorian(calendarPkg.DateInfo{Year: year, Month: month, Day: day})
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, formatYYYYMMDDDay(date))
	}
	if !reflect.DeepEqual(strings.Split(dates, ","), want) {
		t.Errorf("RDATE for lunar years %d through %d: got %s, want %v", first, last, dates, want)
	}
}

func TestCalendarExportLocalYear(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind string
		year *int
	}{
		{"gregorian", "gregorian", nil},
		{"lunar", "lunar", nil},
		{"dav_horizon", "lunar", new(2017)},
		{"subscription_horizon", "lunar", new(1977)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVTest(t)
			c := createTestContact(t, db, vault, user, "Alice", "Calendar")
			if err := services.NewPreferenceService(db).UpdateTimezone(user, dto.UpdateTimezoneRequest{Timezone: "America/Los_Angeles"}); err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(time.Date(2026, 12, 31, 23, 30, 0, 0, time.UTC).Sub(time.Now()))
				req := dto.CreateImportantDateRequest{Label: "Birthday", CalendarType: tc.kind}
				if tc.kind == "lunar" {
					req.OriginalYear, req.OriginalMonth, req.OriginalDay = tc.year, new(11), new(23)
				} else {
					req.Month, req.Day = new(12), new(31)
				}
				if _, err := services.NewImportantDateService(db).Create(c.ID, vault, req); err != nil {
					t.Fatal(err)
				}
				path := "/dav/calendars/" + user + "/" + vault + "/"
				feed := services.NewCalendarICSService(db)
				type projection struct{ etag, subscription string }
				read := func(december bool) projection {
					t.Helper()
					list, err := b.ListCalendarObjects(ctx, path, nil)
					if err != nil || len(list) != 1 {
						t.Fatalf("expected one CalDAV event: %+v, %v", list, err)
					}
					obj, err := b.GetCalendarObject(ctx, list[0].Path, nil)
					if err != nil || obj.ETag == "" || obj.ETag != list[0].ETag {
						t.Fatalf("CalDAV GET and list differ: %+v, %v", obj, err)
					}
					dates := func(props ical.Props, horizon int) string {
						start := props.Get(ical.PropDateTimeStart)
						if start == nil {
							t.Fatal("missing DTSTART")
						}
						values := start.Value
						for _, recurrence := range props.Values(ical.PropRecurrenceDates) {
							values += "," + recurrence.Value
						}
						if tc.year != nil {
							// Both lunar 2025 and 2026 fall in Gregorian 2026.
							// Neither should vanish at the first horizon boundary.
							first, last := 2025-horizon, 2025+horizon-1
							if !december {
								first, last = 2027-horizon, 2027+horizon-1
							}
							_, recurrence, _ := strings.Cut(values, ",")
							checkLunarAnniversaries(t, recurrence, 11, 23, max(*tc.year, first), last)
							if !contains(strings.Split(recurrence, ","), "20261231") {
								t.Errorf("lost December 31 in %d-year export", horizon)
							}
						}
						if december && !contains(strings.Split(values, ","), "20261231") {
							t.Errorf("missing December 31 at %v: %s", time.Now(), values)
						}
						return values
					}
					dates(obj.Data.Children[0].Props, 10)
					return projection{obj.ETag, dates(subscribedDate(t, feed, vault, user), 50)}
				}
				before := read(true)
				time.Sleep(time.Hour)
				if read(true) != before {
					t.Error("UTC midnight changed the calendar during the same local day")
				}
				time.Sleep(7*time.Hour + 30*time.Minute)
				if next := read(false); next.etag == before.etag || next.subscription == before.subscription {
					t.Error("calendar did not advance at local New Year")
				}
			})
		})
	}
}

func TestLunarAnniversaryCalendarYearLimit(t *testing.T) {
	for _, tc := range []struct {
		name             string
		year, month, day int
		legacy           bool
		dates            []string
	}{
		{"new_year", 9998, 1, 1, false, []string{"99980120", "99990208"}},
		{"legacy_projection", 9998, 1, 1, true, []string{"99980120", "99990208"}},
		// Lunar 9999-12-15 is already Gregorian 10000-01-13.
		{"cross_year", 9997, 12, 15, false, []string{"99980105", "99990124"}},
		{"legacy_cross_year", 9997, 12, 15, true, []string{"99980105", "99990124"}},
		{"last_occurrence", 9999, 12, 1, false, []string{"99991230"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVTest(t)
			c := createTestContact(t, db, vault, user, "Alice", "Calendar")
			date, err := services.NewImportantDateService(db).Create(c.ID, vault, dto.CreateImportantDateRequest{
				Label: "Birthday", CalendarType: "lunar", OriginalYear: &tc.year, OriginalMonth: &tc.month, OriginalDay: &tc.day, RemindMe: new(true),
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.legacy {
				// Old rows retained the Gregorian start and only the lunar month/day.
				for _, result := range []*gorm.DB{
					db.Model(&models.ContactImportantDate{}).Where("id = ?", date.ID).Update("original_year", nil),
					db.Model(&models.ContactReminder{}).Where("important_date_id = ?", date.ID).Update("original_year", nil),
				} {
					if result.Error != nil || result.RowsAffected != 1 {
						t.Fatalf("legacy projection: %d rows, %v", result.RowsAffected, result.Error)
					}
				}
			}
			check := func(source string, props ical.Props) {
				t.Helper()
				start := props.Get(ical.PropDateTimeStart)
				if start == nil || start.ValueType() != ical.ValueDate || start.Value != tc.dates[0] {
					t.Errorf("%s DTSTART %v, want %s", source, start, tc.dates[0])
				}
				var dates []string
				for _, prop := range props.Values(ical.PropRecurrenceDates) {
					if prop.ValueType() != ical.ValueDate {
						t.Errorf("%s RDATE has type %s", source, prop.ValueType())
					}
					dates = append(dates, strings.Split(prop.Value, ",")...)
				}
				for _, value := range dates {
					if dt, err := time.Parse("20060102", value); err != nil || len(value) != 8 || dt.Year() == 0 {
						t.Errorf("%s invalid RDATE %q", source, value)
						break
					}
				}
				if !reflect.DeepEqual(dates, tc.dates) || props.Get(ical.PropRecurrenceRule) != nil {
					t.Errorf("%s got %d recurrence dates, want %v without RRULE", source, len(dates), tc.dates)
				}
			}
			list, err := b.ListCalendarObjects(ctx, "/dav/calendars/"+user+"/"+vault+"/", nil)
			if err != nil || len(list) != 1 {
				t.Fatalf("CalDAV list: %v, %v", list, err)
			}
			check("CalDAV list", list[0].Data.Children[0].Props)
			obj, err := b.GetCalendarObject(ctx, list[0].Path, nil)
			if err != nil || obj.ETag != list[0].ETag {
				t.Fatalf("CalDAV GET: %v, %v", obj, err)
			}
			check("CalDAV GET", obj.Data.Children[0].Props)
			feed, err := services.NewCalendarICSService(db).ExportVault(vault, user)
			if err != nil {
				t.Fatal(err)
			}
			cal, err := ical.NewDecoder(bytes.NewReader(feed)).Decode()
			if err != nil || len(cal.Children) != 2 {
				t.Fatalf("expected date and linked reminder: %v, %s", err, feed)
			}
			reminders := 0
			for _, event := range cal.Children {
				uid, _ := event.Props.Text(ical.PropUID)
				if strings.HasPrefix(uid, "bonds-reminder-") {
					reminders++
				}
				check("ICS "+uid, event.Props)
			}
			if reminders != 1 {
				t.Errorf("got %d linked reminders", reminders)
			}
		})
	}
}

func TestLegacyLunarCalendarConversionGap(t *testing.T) {
	b, db, ctx, vault, user := setupCalDAVTest(t)
	c := createTestContact(t, db, vault, user, "Archive", "Calendar")
	// The stored Gregorian date exists even when the library cannot
	// reconstruct a missing lunar year from it.
	date := models.ContactImportantDate{
		ContactID: c.ID, Label: "Anniversary", CalendarType: "lunar", DatePrecision: "full",
		Year: new(1582), Month: new(10), Day: new(10), OriginalMonth: new(9), OriginalDay: new(14),
	}
	if err := db.Create(&date).Error; err != nil {
		t.Fatal(err)
	}
	check := func(source string, props ical.Props) {
		t.Helper()
		start := props.Get(ical.PropDateTimeStart)
		if start == nil || start.ValueType() != ical.ValueDate || start.Value != "15821010" {
			t.Errorf("%s lost original start: %v", source, start)
		}
		repeats := props.Get(ical.PropRecurrenceDates)
		if repeats == nil || repeats.ValueType() != ical.ValueDate {
			t.Fatalf("%s lost anniversary dates: %v", source, repeats)
		}
		converter, _ := calendarPkg.Get(calendarPkg.Lunar)
		for _, value := range strings.Split(repeats.Value, ",") {
			d, err := time.Parse("20060102", value)
			if err != nil {
				t.Fatal(err)
			}
			original, err := converter.FromGregorian(calendarPkg.GregorianDate{Year: d.Year(), Month: int(d.Month()), Day: d.Day()})
			if err != nil || original.Month != 9 || original.Day != 14 {
				t.Fatalf("%s invalid anniversary %s: %+v, %v", source, value, original, err)
			}
		}
	}
	list, err := b.ListCalendarObjects(ctx, "/dav/calendars/"+user+"/"+vault+"/", nil)
	if err != nil || len(list) != 1 {
		t.Fatalf("CalDAV list: %v, %v", list, err)
	}
	check("CalDAV list", list[0].Data.Children[0].Props)
	obj, err := b.GetCalendarObject(ctx, list[0].Path, nil)
	if err != nil || obj.ETag != list[0].ETag {
		t.Fatalf("CalDAV GET: %v, %v", obj, err)
	}
	check("CalDAV GET", obj.Data.Children[0].Props)
	feed, err := services.NewCalendarICSService(db).ExportVault(vault, user)
	if err != nil {
		t.Fatal(err)
	}
	cal, err := ical.NewDecoder(bytes.NewReader(feed)).Decode()
	if err != nil || len(cal.Children) != 1 {
		t.Fatalf("got %s, %v", feed, err)
	}
	check("ICS", cal.Children[0].Props)
}

func TestLegacyLunarStartOutsideCalendarRange(t *testing.T) {
	for _, tc := range []struct {
		name       string
		sourceYear *int
		year       int
	}{
		{"late_lunar_month", new(9999), 10000},
		{"missing_source_year", nil, 10000},
		{"stale_cached_year", new(9999), 9999},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVTest(t)
			c := createTestContact(t, db, vault, user, "Winter", "Calendar")
			path := "/dav/calendars/" + user + "/" + vault + "/"
			// Older writes allowed lunar 9999-12-29, which converts to 10000-01-27.
			legacy := models.ContactImportantDate{
				UUID: new(uuid.NewString()), ContactID: c.ID, Label: "Anniversary", CalendarType: "lunar", DatePrecision: "full",
				OriginalYear: tc.sourceYear, OriginalMonth: new(12), OriginalDay: new(29),
				Year: &tc.year, Month: new(1), Day: new(27), RemindMe: true,
			}
			other := models.ContactImportantDate{
				UUID: new(uuid.NewString()), ContactID: c.ID, Label: "Archive", Year: new(1), Month: new(1), Day: new(1),
			}
			if err := db.Create(&legacy).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&other).Error; err != nil {
				t.Fatal(err)
			}
			linked := models.ContactReminder{
				ContactID: c.ID, ImportantDateID: &legacy.ID, Type: "recurring_year", Label: legacy.Label, CalendarType: "lunar",
				OriginalYear: legacy.OriginalYear, OriginalMonth: legacy.OriginalMonth, OriginalDay: legacy.OriginalDay,
				Year: legacy.Year, Month: legacy.Month, Day: legacy.Day,
			}
			if err := db.Create(&linked).Error; err != nil {
				t.Fatal(err)
			}
			check := func(source string, props ical.Props, want string) {
				t.Helper()
				start := props.Get(ical.PropDateTimeStart)
				if start == nil || start.ValueType() != ical.ValueDate {
					t.Fatalf("%s missing DATE start: %v", source, start)
				}
				if _, err := start.DateTime(time.UTC); err != nil || start.Value != want {
					t.Errorf("%s DTSTART %q, want %q: %v", source, start.Value, want, err)
				}
			}
			checkFeed := func(corrected bool) {
				t.Helper()
				feed, err := services.NewCalendarICSService(db).ExportVault(vault, user)
				if err != nil {
					t.Fatal(err)
				}
				cal, err := ical.NewDecoder(bytes.NewReader(feed)).Decode()
				if err != nil {
					t.Fatal(err)
				}
				expected := map[string]string{*other.UUID: "00010101"}
				if corrected {
					expected[*legacy.UUID] = "99991230"
					expected[fmt.Sprintf("bonds-reminder-%d", linked.ID)] = "99991230"
				}
				for _, event := range cal.Children {
					uid, _ := event.Props.Text(ical.PropUID)
					check("ICS "+uid, event.Props, expected[uid])
					delete(expected, uid)
				}
				if len(expected) != 0 {
					t.Errorf("missing ICS events %v", expected)
				}
			}
			checkFeed(false)
			list, err := b.ListCalendarObjects(ctx, path, nil)
			if err != nil || len(list) != 1 || list[0].Path != path+*other.UUID+".ics" {
				t.Errorf("CalDAV should only list the valid event, got %d, %v", len(list), err)
			}
			for _, obj := range list {
				check("CalDAV list", obj.Data.Children[0].Props, "00010101")
			}
			url := path + *legacy.UUID + ".ics"
			notFound := webdav.NewHTTPError(404, services.ErrImportantDateNotFound).Error()
			if obj, err := b.GetCalendarObject(ctx, url, nil); obj != nil || err == nil || err.Error() != notFound {
				t.Errorf("expected missing calendar object, got %v, %v", obj, err)
			}

			// Cached DAV clients must not change a hidden source record.
			if _, err := b.PutCalendarObject(ctx, url, calendarOwnershipPayload(*legacy.UUID, ical.CompEvent), nil); err == nil || err.Error() != notFound {
				t.Errorf("expected missing calendar object on update, got %v", err)
			}
			if err := b.DeleteCalendarObject(ctx, url); err == nil || err.Error() != notFound {
				t.Fatalf("expected missing calendar object on delete, got %v", err)
			}

			svc := services.NewImportantDateService(db)
			dates, err := svc.List(c.ID, vault)
			if err != nil || len(dates) != 2 {
				t.Fatalf("both source records should still be editable: %v, %v", dates, err)
			}
			if _, err := svc.Update(legacy.ID, c.ID, vault, dto.UpdateImportantDateRequest{
				Label: legacy.Label, CalendarType: "lunar", OriginalYear: new(9999), OriginalMonth: new(12), OriginalDay: new(1),
			}); err != nil {
				t.Fatal(err)
			}
			obj, err := b.GetCalendarObject(ctx, url, nil)
			if err != nil {
				t.Fatal(err)
			}
			check("corrected CalDAV", obj.Data.Children[0].Props, "99991230")
			objects, err := b.QueryCalendarObjects(ctx, path, nil)
			if err != nil || len(objects) != 2 {
				t.Fatalf("expected both dates after correction: %d, %v", len(objects), err)
			}
			checkFeed(true)
		})
	}
}

// Old records may have a full Gregorian start but only a lunar month and
// day. The start and that year's anniversary need not be the same date.
func TestLunarRecurrenceRespectsStoredStart(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		year, month, day, lunarMonth int
		start                        string
		annual, biennial             []string
	}{
		{"earlier", 2025, 6, 1, 1, "20250601", []string{"20260217", "20270206", "20280126"}, []string{"20270206", "20290213"}},
		{"previous_day", 2024, 2, 11, 1, "20240211", []string{"20250129", "20260217"}, []string{"20260217", "20280126"}},
		{"equal", 2025, 1, 29, 1, "20250129", []string{"20250129", "20260217"}, []string{"20250129", "20270206"}},
		{"later", 2025, 6, 1, 8, "20250601", []string{"20250922", "20260911"}, []string{"20250922", "20270901"}},
		{"no_remaining_day", 9999, 6, 1, 1, "99990601", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVTest(t)
			c := createTestContact(t, db, vault, user, "Calendar", "Reader")
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Sub(time.Now()))
				// Older records can retain the original civil start without the lunar year.
				d := models.ContactImportantDate{
					ContactID: c.ID, Label: "Anniversary", Year: &tc.year, Month: &tc.month, Day: &tc.day,
					CalendarType: "lunar", OriginalMonth: &tc.lunarMonth, OriginalDay: new(1),
				}
				if err := db.Create(&d).Error; err != nil {
					t.Fatal(err)
				}
				r := models.ContactReminder{
					ContactID: c.ID, Label: "Biennial", Type: "recurring_year", FrequencyNumber: new(2),
					Year: d.Year, Month: d.Month, Day: d.Day, CalendarType: d.CalendarType,
					OriginalMonth: d.OriginalMonth, OriginalDay: d.OriginalDay,
				}
				if err := db.Create(&r).Error; err != nil {
					t.Fatal(err)
				}
				check := func(source string, props ical.Props, want []string) {
					t.Helper()
					start := props.Get(ical.PropDateTimeStart)
					if start == nil || start.ValueType() != ical.ValueDate || start.Value != tc.start || props.Get(ical.PropRecurrenceRule) != nil {
						t.Fatalf("%s start %v, want %s without RRULE", source, start, tc.start)
					}
					var dates []string
					for _, p := range props.Values(ical.PropRecurrenceDates) {
						if p.ValueType() != ical.ValueDate {
							t.Errorf("%s not a civil date", source)
						}
						dates = append(dates, strings.Split(p.Value, ",")...)
					}
					prefix := dates[:min(len(want), len(dates))]
					t.Logf("%s start=%s first=%v", source, start.Value, prefix)
					if !reflect.DeepEqual(prefix, want) || len(want) == 0 && len(dates) != 0 {
						t.Errorf("%s expected %v, got %v", source, want, prefix)
					}
					for i, v := range dates {
						if v < tc.start || i > 0 && v <= dates[i-1] {
							t.Errorf("%s out of order: %s after start %s", source, v, tc.start)
						}
					}
				}
				path := "/dav/calendars/" + user + "/" + vault + "/"
				list, err := b.ListCalendarObjects(ctx, path, nil)
				if err != nil || len(list) != 1 {
					t.Fatalf("CalDAV list: %v (%d)", err, len(list))
				}
				check("CalDAV list", list[0].Data.Children[0].Props, tc.annual)
				obj, err := b.GetCalendarObject(ctx, list[0].Path, nil)
				if err != nil || obj.ETag == "" || obj.ETag != list[0].ETag {
					t.Fatalf("CalDAV GET inconsistent: %v", err)
				}
				check("CalDAV GET", obj.Data.Children[0].Props, tc.annual)
				feed, err := services.NewCalendarICSService(db).ExportVault(vault, user)
				if err != nil {
					t.Fatal(err)
				}
				cal, err := ical.NewDecoder(bytes.NewReader(feed)).Decode()
				if err != nil || len(cal.Children) != 2 {
					t.Fatalf("expected two ICS events: %v, %s", err, feed)
				}
				var reminders int
				for _, ev := range cal.Children {
					if ev.Props.Get(ical.PropSummary).Value == r.Label {
						reminders++
						check("ICS reminder", ev.Props, tc.biennial)
					} else {
						check("ICS date", ev.Props, tc.annual)
					}
				}
				if reminders != 1 {
					t.Fatalf("got %d reminders, want one date and one reminder", reminders)
				}
			})
		})
	}
}

func TestCalDAVImportantDateSummaryReplay(t *testing.T) {
	for _, tc := range []struct{ name, first, last, prefix, input, label string }{
		{"prefixed", "Alice", "", "Alice - ", "Alice - Birthday", "Birthday"},
		{"plain", "Alice", "", "Alice - ", "Birthday", "Birthday"},
		{"different_contact", "Alice", "", "Alice - ", "Office - Meeting", "Office - Meeting"},
		{"literal_prefix", "Alice", "", "Alice - ", "Alice - Alice - Reunion", "Alice - Reunion"},
		{"unnamed", "", "", "", " - Birthday", " - Birthday"},
		{"name_order", "Alice", "Calendar", "Calendar Alice - ", "Calendar Alice - Birthday", "Birthday"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVTest(t)
			owner := createTestContact(t, db, vault, user, tc.first, tc.last)
			if tc.last != "" {
				if err := db.Model(&models.User{}).Where("id = ?", user).Update("name_order", "%last_name% %first_name%").Error; err != nil {
					t.Fatal(err)
				}
			}
			uid := uuid.NewString()
			collection := "/dav/calendars/" + user + "/" + vault + "/"
			path := collection + uid + ".ics"
			cal := calendarOwnershipPayload(uid, ical.CompEvent)
			cal.Children[0].Props.SetText(ical.PropSummary, tc.input)
			cal.Children[0].Props.SetDateTime(ical.PropDateTimeStamp, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
			var body bytes.Buffer
			if err := ical.NewEncoder(&body).Encode(cal); err != nil {
				t.Fatal(err)
			}
			if tc.name == "prefixed" {
				fail := true
				if err := db.Callback().Create().After("gorm:create").Register("calendar:fail_date_insert", func(tx *gorm.DB) {
					if fail && tx.Statement.Table == "contact_important_dates" {
						fail = false
						tx.AddError(fmt.Errorf("interrupted event creation"))
					}
				}); err != nil {
					t.Fatal(err)
				}
				calendarRequest(t, b, ctx, http.MethodPut, path, body.String(), http.StatusInternalServerError)
				if fail || len(calendarSnapshot(t, db).Dates) != 0 {
					t.Fatal("interrupted insert did not roll back")
				}
			}
			var initial models.ContactImportantDate
			var etag, exported string
			for _, stage := range []string{"create", "retry", "round_trip"} {
				// Lose the PUT response, then replay the original request on a new backend.
				request := body.String()
				if stage == "round_trip" {
					request = exported
				}
				b = NewCalDAVBackend(db)
				calendarRequest(t, b, ctx, http.MethodPut, path, request, http.StatusCreated)
				get := calendarRequest(t, b, ctx, http.MethodGet, path, "", http.StatusOK)
				exported = get.Body.String()
				read, err := ical.NewDecoder(strings.NewReader(exported)).Decode()
				if err != nil || len(read.Children) != 1 {
					t.Fatalf("%s GET: %v", stage, err)
				}
				events, err := b.ListCalendarObjects(ctx, collection, nil)
				if err != nil || len(events) != 1 || events[0].Path != path {
					t.Fatalf("%s listing: %d events, %v", stage, len(events), err)
				}
				for source, props := range map[string]ical.Props{"GET": read.Children[0].Props, "list": events[0].Data.Children[0].Props, "ICS": subscribedDate(t, services.NewCalendarICSService(db), vault, user)} {
					if got, err := props.Text(ical.PropSummary); err != nil || got != tc.prefix+tc.label {
						t.Errorf("%s %s summary %q, want %q: %v", stage, source, got, tc.prefix+tc.label, err)
					}
				}
				dates := calendarSnapshot(t, db).Dates
				if len(dates) != 1 {
					t.Fatalf("%s dates=%d", stage, len(dates))
				}
				date := dates[0]
				if date.ContactID != owner.ID || date.UUID == nil || *date.UUID != uid || date.Label != tc.label || date.Year == nil || *date.Year != 2027 || date.Month == nil || *date.Month != 6 || date.Day == nil || *date.Day != 16 {
					t.Errorf("%s persisted wrong owner, UID, date or label %q, want %q", stage, date.Label, tc.label)
				}
				if stage == "create" {
					initial, etag = date, get.Header().Get("ETag")
					calendarRequest(t, b, ctx, http.MethodPut, path, request, http.StatusPreconditionFailed, http.Header{"If-Match": {`"stale"`}})
				}
				if etag == "" || etag != get.Header().Get("ETag") || !reflect.DeepEqual(date, initial) {
					t.Errorf("%s changed stored event or ETag after create", stage)
				}
			}
		})
	}
}
