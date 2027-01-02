package services

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"
	calendarPkg "github.com/naiba/bonds/internal/calendar"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

func TestCalendarLunarAnniversaryMayOccurTwiceOrNotAtAll(t *testing.T) {
	ctx := setupImportantDateTest(t)
	d, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{Label: "Lunar November", CalendarType: "lunar", OriginalMonth: new(11), OriginalDay: new(15), RemindMe: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	svc := NewCalendarService(ctx.db)
	for _, tc := range []struct{ year, count int }{{2025, 0}, {2026, 2}} {
		cal, err := svc.GetCalendar(ctx.vaultID, ctx.userID, 0, tc.year, "en")
		if err != nil || len(cal.ImportantDates) != tc.count || len(cal.Reminders) != tc.count {
			t.Errorf("%d: expected %d dates and reminders, got %+v %v", tc.year, tc.count, cal, err)
		}
	}
	for _, tc := range []struct{ month, day int }{{1, 3}, {12, 23}} {
		cal, err := svc.GetCalendarDay(ctx.vaultID, ctx.userID, 2026, tc.month, tc.day, "en")
		if err != nil || len(cal.ImportantDates) != 1 || len(cal.Reminders) != 1 || cal.ImportantDates[0].ID != d.ID {
			t.Errorf("2026-%d-%d: %+v %v", tc.month, tc.day, cal, err)
		}
	}
}

func TestReminderAnnualIntervalUsesOriginalYear(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		kind string
		r    models.ContactReminder
		want string
	}{
		{"gregorian", models.ContactReminder{Year: new(2024), Month: new(7), Day: new(4)}, "20280704"},
		{"lunar", models.ContactReminder{CalendarType: "lunar", OriginalYear: new(2024), OriginalMonth: new(8), OriginalDay: new(15)}, "20281003"},
		{"future", models.ContactReminder{Year: new(2031), Month: new(2), Day: new(5)}, "20310205"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			r := tc.r
			r.Type = "recurring_year"
			r.FrequencyNumber = new(2)
			if r.OriginalYear != nil {
				applyCalendarFields(&r.CalendarType, &r.OriginalDay, &r.OriginalMonth, &r.OriginalYear, &r.Day, &r.Month, &r.Year, r.CalendarType, r.OriginalDay, r.OriginalMonth, r.OriginalYear)
			}
			got := calcInitialScheduleAt(&r, nil, time.UTC, now)
			if got.Format("20060102") != tc.want {
				t.Errorf("scheduled %v, want %s", got, tc.want)
			}
			ctx := setupImportantDateTest(t)
			saved, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
				Label: "Biennial", Type: r.Type, FrequencyNumber: r.FrequencyNumber, Day: r.Day, Month: r.Month, Year: r.Year,
				CalendarType: r.CalendarType, OriginalDay: r.OriginalDay, OriginalMonth: r.OriginalMonth, OriginalYear: r.OriginalYear,
			})
			if err != nil {
				t.Fatal(err)
			}
			pending := onlyPendingReminder(t, ctx, saved.ID).ScheduledAt.UTC()
			actual, err := NewCalendarService(ctx.db).GetCalendarDay(ctx.vaultID, ctx.userID, pending.Year(), int(pending.Month()), pending.Day(), "en")
			if err != nil || len(actual.Reminders) != 1 || actual.Reminders[0].ID != saved.ID {
				t.Errorf("missing pending day %s: %+v %v", pending, actual, err)
			}
			cal, err := NewCalendarService(ctx.db).GetCalendarDay(ctx.vaultID, ctx.userID, got.Year(), int(got.Month()), got.Day(), "en")
			if err != nil || len(cal.Reminders) != 1 {
				t.Errorf("calendar on %s: %+v %v", got, cal, err)
			}
			props := exportedReminder(t, ctx, saved.ID)
			if tc.kind == "lunar" {
				dates := props.Get(ical.PropRecurrenceDates)
				if dates == nil || !strings.Contains(dates.Value, pending.Format("20060102")) || strings.Contains(dates.Value, "20270915") {
					t.Errorf("wrong annual dates: %v", dates)
				}
			} else if rule := props.Get(ical.PropRecurrenceRule); rule == nil || rule.Value != "FREQ=YEARLY;INTERVAL=2" || (pending.Year()-*r.Year)%2 != 0 {
				t.Errorf("pending %s not in biennial rule %v", pending, rule)
			}
			if start := props.Get(ical.PropDateTimeStart); start == nil || start.Value != time.Date(*r.Year, time.Month(*r.Month), *r.Day, 0, 0, 0, 0, time.UTC).Format("20060102") {
				t.Errorf("wrong start: %v", start)
			}
		})
	}
}

func TestCalendarYearlessGregorianReminderKeepsSeries(t *testing.T) {
	for _, tc := range []struct {
		kind            string
		month, day      int
		start, rule     string
		present, absent []string
	}{
		{"recurring_week", 12, 31, "20251231", "FREQ=WEEKLY", []string{"20260107"}, []string{"20260108"}},
		{"recurring_month", 12, 31, "20251231", "FREQ=MONTHLY;BYMONTHDAY=31,-1;BYSETPOS=1", []string{"20260131", "20260228", "20260331"}, []string{"20260328"}},
		{"recurring_month", 2, 29, "20250228", "FREQ=MONTHLY;BYMONTHDAY=29,-1;BYSETPOS=1", []string{"20250329", "20261229", "20280229"}, []string{"20250301", "20280228"}},
		{"recurring_year", 2, 29, "20250228", "FREQ=YEARLY;BYMONTH=2;BYMONTHDAY=-1", []string{"20260228", "20280229"}, []string{"20260301", "20280228"}},
	} {
		t.Run(tc.kind+tc.start, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			created := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
			r := models.ContactReminder{ContactID: ctx.contactID, Label: "Yearless", Type: tc.kind, Month: &tc.month, Day: &tc.day, CreatedAt: created, UpdatedAt: created}
			if err := ctx.db.Create(&r).Error; err != nil {
				t.Fatal(err)
			}
			start := calcInitialScheduleAt(&r, nil, time.UTC, created)
			if start.Format("20060102") != tc.start {
				t.Errorf("start %v, want %s", start, tc.start)
			}
			var ch models.UserNotificationChannel
			if err := ctx.db.First(&ch, "user_id = ?", ctx.userID).Error; err != nil {
				t.Fatal(err)
			}
			row := models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: start, StartDate: new(start.Format(time.DateOnly))}
			if err := ctx.db.Create(&row).Error; err != nil {
				t.Fatal(err)
			}
			NewReminderSchedulerService(ctx.db, &mockMailer{}, nil).processOne(&row)
			if got := onlyPendingReminder(t, ctx, r.ID).ScheduledAt.UTC().Format("20060102"); got != tc.present[0] {
				t.Errorf("next %s, want %s", got, tc.present[0])
			}
			props := exportedReminder(t, ctx, r.ID)
			if dt, rule := props.Get(ical.PropDateTimeStart), props.Get(ical.PropRecurrenceRule); dt == nil || dt.Value != tc.start || rule == nil || rule.Value != tc.rule {
				t.Errorf("start=%v rule=%v", dt, rule)
			}
			for _, key := range append(tc.present, tc.absent...) {
				dt, err := time.Parse("20060102", key)
				if err != nil {
					t.Fatal(err)
				}
				cal, err := NewCalendarService(ctx.db).GetCalendarDay(ctx.vaultID, ctx.userID, dt.Year(), int(dt.Month()), dt.Day(), "en")
				want := 0
				if slices.Contains(tc.present, key) {
					want = 1
				}
				if err != nil || len(cal.Reminders) != want {
					t.Errorf("%s: %+v %v", key, cal, err)
				}
			}
		})
	}
}

func TestReminderTimezoneRebuildKeepsDeliveredAndMonthlyOccurrences(t *testing.T) {
	ctx := setupImportantDateTest(t)
	// Kiritimati and Honolulu have the same wall clock on different days.
	startZone, err := time.LoadLocation("Pacific/Kiritimati")
	if err != nil {
		t.Fatal(err)
	}
	if err := NewPreferenceService(ctx.db).UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: startZone.String()}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().In(startZone)
	first := time.Date(now.Year(), now.Month(), now.Day()-7, 9, 0, 0, 0, startZone)
	converter, _ := calendarPkg.Get(calendarPkg.Lunar)
	lunar, err := converter.FromGregorian(calendarPkg.GregorianDate{Year: first.Year(), Month: int(first.Month()), Day: first.Day()})
	if err != nil {
		t.Fatal(err)
	}
	var channel models.UserNotificationChannel
	if err := ctx.db.First(&channel, "user_id = ?", ctx.userID).Error; err != nil {
		t.Fatal(err)
	}
	var ids []uint
	mailer := &mockMailer{}
	for _, kind := range []string{"one_time", "recurring_month"} {
		edited := first.AddDate(0, 0, -2)
		r := models.ContactReminder{ContactID: ctx.contactID, Label: kind, Type: kind, CreatedAt: edited, UpdatedAt: edited}
		applyCalendarFields(&r.CalendarType, &r.OriginalDay, &r.OriginalMonth, &r.OriginalYear, &r.Day, &r.Month, &r.Year, "lunar", &lunar.Day, &lunar.Month, nil)
		if err := ctx.db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.ID)
		row := models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: channel.ID, ScheduledAt: first.UTC(), StartDate: new(first.Format(time.DateOnly))}
		if err := ctx.db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		NewReminderSchedulerService(ctx.db, mailer, nil).processOne(&row)
	}
	if len(mailer.calls) != 2 {
		t.Fatalf("deliveries = %d", len(mailer.calls))
	}
	before := onlyPendingReminder(t, ctx, ids[1]).ScheduledAt.In(startZone)
	for _, name := range []string{"Asia/Shanghai", "Pacific/Honolulu"} {
		if err := NewPreferenceService(ctx.db).UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: name}); err != nil {
			t.Fatal(err)
		}
		zone, err := time.LoadLocation(name)
		if err != nil {
			t.Fatal(err)
		}
		var rows []models.ContactReminderScheduled
		if err := ctx.db.Where("contact_reminder_id = ?", ids[0]).Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].TriggeredAt == nil {
			t.Errorf("one-time delivery recreated: %+v %v", rows, err)
		}
		next := onlyPendingReminder(t, ctx, ids[1]).ScheduledAt.In(zone)
		if next.Format("20060102 15:04") != before.Format("20060102 15:04") {
			t.Errorf("monthly occurrence moved from %v to %v", before, next)
		}
		cal, err := NewCalendarService(ctx.db).GetCalendarDay(ctx.vaultID, ctx.userID, first.Year(), int(first.Month()), first.Day(), "en")
		if err != nil || len(cal.Reminders) != 2 {
			t.Errorf("historical occurrences: %+v %v", cal, err)
		}
		for _, id := range ids {
			if dt := exportedReminder(t, ctx, id).Get(ical.PropDateTimeStart); dt == nil || dt.Value != first.Format("20060102") {
				t.Errorf("%s: start for %d changed to %v", name, id, dt)
			}
		}
	}
}

func TestVaultRemindersPlaceExpiredAndSentAfterUpcoming(t *testing.T) {
	ctx := setupImportantDateTest(t)
	svc := NewReminderService(ctx.db)
	create := func(label string, date time.Time) uint {
		t.Helper()
		r, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: label, Type: "one_time", Year: new(date.Year()), Month: new(int(date.Month())), Day: new(date.Day())})
		if err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	now := time.Now().UTC()
	for day := 1; day <= 5; day++ {
		create("Expired", now.AddDate(-1, 0, day))
	}
	sent := create("Sent", now.AddDate(0, 0, 1))
	row := onlyPendingReminder(t, ctx, sent)
	NewReminderSchedulerService(ctx.db, &mockMailer{}, nil).processOne(&row)
	future := create("Upcoming", now.AddDate(0, 0, 2))
	items, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
	if err != nil || len(items) != 7 || items[0].ID != future || items[0].NextOccurrence == nil || *items[0].NextOccurrence != now.AddDate(0, 0, 2).Format(time.DateOnly) {
		t.Fatalf("expected upcoming first and all history retained: %+v %v", items, err)
	}
	for _, item := range items[1:] {
		if item.NextOccurrence != nil {
			t.Errorf("historical reminder %d still due on %s", item.ID, *item.NextOccurrence)
		}
	}
}

func TestOneTimeReminderCanMoveToAdjacentDateAfterDelivery(t *testing.T) {
	ctx := setupImportantDateTest(t)
	svc := NewReminderService(ctx.db)
	today := time.Now().UTC()
	start, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Check-in", Type: "one_time", Year: new(today.Year()), Month: new(int(today.Month())), Day: new(today.Day())})
	if err != nil {
		t.Fatal(err)
	}
	row := onlyPendingReminder(t, ctx, start.ID)
	NewReminderSchedulerService(ctx.db, &mockMailer{}, nil).processOne(&row)
	tomorrow := today.AddDate(0, 0, 1)
	if _, err = svc.Update(start.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{Label: "Check-in", Type: "one_time", Year: new(tomorrow.Year()), Month: new(int(tomorrow.Month())), Day: new(tomorrow.Day())}); err != nil {
		t.Fatal(err)
	}
	if got := onlyPendingReminder(t, ctx, start.ID).ScheduledAt.UTC(); got.Format(time.DateOnly) != tomorrow.Format(time.DateOnly) {
		t.Fatalf("rescheduled for %v, want tomorrow", got)
	}
}

func TestCalendarUsesOriginalLunarDateWithoutStoredProjection(t *testing.T) {
	ctx := setupImportantDateTest(t)
	d := models.ContactImportantDate{ContactID: ctx.contactID, Label: "Mid-Autumn", CalendarType: "lunar", OriginalMonth: new(8), OriginalDay: new(15), IsYearUnknown: true}
	if err := ctx.db.Create(&d).Error; err != nil {
		t.Fatal(err)
	}
	cal, err := NewCalendarService(ctx.db).GetCalendarDay(ctx.vaultID, ctx.userID, 2026, 9, 25, "en")
	if err != nil || len(cal.ImportantDates) != 1 || cal.ImportantDates[0].ID != d.ID {
		t.Fatalf("missing lunar date: %+v %v", cal, err)
	}
}

func TestExportVaultICSOlderLunarReminderIncludesNextInterval(t *testing.T) {
	ctx := setupImportantDateTest(t)
	year := time.Now().UTC().Year() - 49
	reminder, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
		Label: "Anniversary", Type: "recurring_year", FrequencyNumber: new(2),
		CalendarType: "lunar", OriginalYear: &year, OriginalMonth: new(8), OriginalDay: new(15),
	})
	if err != nil {
		t.Fatal(err)
	}
	next := onlyPendingReminder(t, ctx, reminder.ID).ScheduledAt.UTC()
	dates := exportedReminder(t, ctx, reminder.ID).Get(ical.PropRecurrenceDates)
	if dates == nil || !strings.Contains(dates.Value, next.Format("20060102")) || next.Year() != year+50 {
		t.Errorf("scheduled %v missing from recurring dates %v", next, dates)
	}
}

func TestExportVaultICSLunarReminderHistoryInterval(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2026-06-01 12:00", func(t *testing.T) {
		reminder, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
			Label: "Anniversary", Type: "recurring_year", FrequencyNumber: new(3),
			CalendarType: "lunar", OriginalYear: new(1975), OriginalMonth: new(8), OriginalDay: new(15),
		})
		if err != nil {
			t.Fatal(err)
		}
		props := exportedReminder(t, ctx, reminder.ID)
		dates := props.Get(ical.PropRecurrenceDates)
		start := props.Get(ical.PropDateTimeStart)
		if start == nil || dates == nil {
			t.Fatalf("missing DTSTART or RDATE: %v", props)
		}
		// 1975 remains DTSTART. Within [1976, 2076) the first
		// anniversary in phase is 1978, not the window's first year.
		converter, _ := calendarPkg.Get(calendarPkg.Lunar)
		var want []string
		for year := 1975; year <= 2074; year += 3 {
			gd, err := converter.ToGregorian(calendarPkg.DateInfo{Year: year, Month: 8, Day: 15})
			if err != nil {
				t.Fatal(err)
			}
			want = append(want, calendarDay(gd).Format("20060102"))
		}
		if start.Value != want[0] || !slices.Equal(strings.Split(dates.Value, ","), want[1:]) {
			t.Errorf("got DTSTART %s, RDATE %s, want %v", start.Value, dates.Value, want)
		}
	})
}

// A legacy reminder's first delivery can be a different day from its
// lunar anniversary. The calendar must show both DTSTART and valid repeats.
func TestCalendarLunarReminderStoredStart(t *testing.T) {
	for _, tc := range []struct {
		name, start     string
		month, interval int
		anniversaries   []string
	}{
		{"earlier", "20250601", 1, 1, []string{"20260217", "20270206"}},
		{"previous_day", "20240211", 1, 1, []string{"20250129", "20260217"}},
		{"same_day", "20250129", 1, 1, []string{"20250129", "20260217"}},
		{"later", "20250601", 8, 2, []string{"20250922", "20270901"}},
		{"biennial", "20250601", 1, 2, []string{"20270206", "20290213"}},
		// January 2025 is still in lunar year 2024 before the 29th.
		{"before_new_year", "20250115", 1, 2, []string{"20260217", "20280126"}},
		{"last_year", "99990601", 1, 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2024-01-01 00:00", func(t *testing.T) {
				start, err := time.Parse("20060102", tc.start)
				if err != nil {
					t.Fatal(err)
				}
				r := models.ContactReminder{
					ContactID: ctx.contactID, Label: "Anniversary", Type: "recurring_year", FrequencyNumber: &tc.interval,
					Year: new(start.Year()), Month: new(int(start.Month())), Day: new(start.Day()),
					CalendarType: "lunar", OriginalMonth: &tc.month, OriginalDay: new(1),
				}
				if err := ctx.db.Create(&r).Error; err != nil {
					t.Fatal(err)
				}
				upcoming, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
				if err != nil || len(upcoming) != 1 || upcoming[0].NextOccurrence == nil || *upcoming[0].NextOccurrence != start.Format(time.DateOnly) {
					t.Fatalf("first delivery should be %s: %+v %v", tc.start, upcoming, err)
				}
				props := exportedReminder(t, ctx, r.ID)
				if first := props.Get(ical.PropDateTimeStart); first == nil || first.Value != tc.start {
					t.Fatalf("DTSTART = %v, want %s", first, tc.start)
				}
				var dates []string
				for _, p := range props.Values(ical.PropRecurrenceDates) {
					dates = append(dates, strings.Split(p.Value, ",")...)
				}
				if !slices.Equal(dates[:min(len(dates), len(tc.anniversaries))], tc.anniversaries) || len(tc.anniversaries) == 0 && len(dates) != 0 {
					t.Errorf("RDATE = %v, want prefix %v", dates, tc.anniversaries)
				}

				calendar := NewCalendarService(ctx.db)
				want := slices.Compact(append([]string{tc.start}, tc.anniversaries...))
				last, err := time.Parse("20060102", want[len(want)-1])
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for year := start.Year(); year <= last.Year(); year++ {
					view, err := calendar.GetCalendar(ctx.vaultID, ctx.userID, 0, year, "en")
					if err != nil {
						t.Fatal(err)
					}
					for _, item := range view.Reminders {
						if item.ID != r.ID || item.Year == nil || *item.Year != start.Year() || item.OriginalYear != nil || item.Month == nil || item.Day == nil {
							t.Fatalf("lost reminder source: %+v", item)
						}
						got = append(got, fmt.Sprintf("%04d%02d%02d", year, *item.Month, *item.Day))
					}
				}
				t.Logf("first delivery and DTSTART %s, RDATE prefix %v, calendar %v", tc.start, tc.anniversaries, got)
				if !slices.Equal(got, want) {
					t.Errorf("calendar %v, want %v", got, want)
				}
				for _, day := range []time.Time{start.AddDate(0, 0, -1), start} {
					view, err := calendar.GetCalendarDay(ctx.vaultID, ctx.userID, day.Year(), int(day.Month()), day.Day(), "en")
					if err != nil || (day.Before(start) && len(view.Reminders) != 0) || (day.Equal(start) && (len(view.Reminders) != 1 || view.Reminders[0].ID != r.ID)) {
						t.Errorf("day %s: %+v %v", day.Format(time.DateOnly), view, err)
					}
				}
			})
		})
	}
}
