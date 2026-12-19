package dav

import (
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"
	"github.com/emersion/go-webdav"
	"github.com/google/uuid"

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
