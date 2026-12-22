package services

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"
	calendarPkg "github.com/naiba/bonds/internal/calendar"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

func onlyPendingReminder(t *testing.T, ctx importantDateTestCtx, id uint) models.ContactReminderScheduled {
	t.Helper()
	var rows []models.ContactReminderScheduled
	if err := ctx.db.Where("contact_reminder_id = ? AND triggered_at IS NULL", id).Find(&rows).Error; err != nil || len(rows) != 1 {
		t.Fatalf("pending schedules for %d: %v, error %v", id, rows, err)
	}
	return rows[0]
}

func exportedReminder(t *testing.T, ctx importantDateTestCtx, id uint) ical.Props {
	t.Helper()
	data, err := NewCalendarICSService(ctx.db).ExportVault(ctx.vaultID, ctx.userID)
	if err != nil {
		t.Fatal(err)
	}
	cal, err := ical.NewDecoder(bytes.NewReader(data)).Decode()
	if err != nil {
		t.Fatal(err)
	}
	var result ical.Props
	for _, event := range cal.Children {
		if uid, _ := event.Props.Text(ical.PropUID); uid == fmt.Sprintf("bonds-reminder-%d", id) {
			if result != nil {
				t.Fatal("duplicate reminder event")
			}
			result = event.Props
		}
	}
	if result == nil {
		t.Fatalf("missing reminder %d", id)
	}
	return result
}

func TestCalendarYearlessLunarOneTimeReminder(t *testing.T) {
	for _, month := range []int{8, -6} {
		t.Run(fmt.Sprintf("month=%d", month), func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			zone, err := time.LoadLocation("Pacific/Auckland")
			if err != nil {
				t.Fatal(err)
			}
			if err := ctx.db.Model(&models.User{}).Where("id = ?", ctx.userID).Update("timezone", zone.String()).Error; err != nil {
				t.Fatal(err)
			}
			reminders := NewReminderService(ctx.db)
			var saved *dto.ReminderResponse
			day := 15
			if month == 8 {
				saved, err = reminders.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
					Label: "Mid-Autumn", Type: "one_time", CalendarType: "lunar", OriginalDay: &day, OriginalMonth: &month,
				})
			} else {
				enabled := true
				date, createErr := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
					Label: "Leap June", DatePrecision: "month_day", CalendarType: "lunar", OriginalDay: &day, OriginalMonth: &month, RemindMe: &enabled,
				})
				if createErr != nil {
					t.Fatal(createErr)
				}
				var linked models.ContactReminder
				if err := ctx.db.First(&linked, "important_date_id = ?", date.ID).Error; err != nil {
					t.Fatal(err)
				}
				saved, err = reminders.Update(linked.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{
					Label: date.Label, Type: "one_time", CalendarType: "lunar", OriginalDay: &day, OriginalMonth: &month,
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			if saved.Year != nil || saved.OriginalYear != nil {
				t.Fatal("edit lost yearless precision")
			}
			row := onlyPendingReminder(t, ctx, saved.ID)
			local := row.ScheduledAt.In(zone)
			calendar := NewCalendarService(ctx.db)
			check := func() {
				t.Helper()
				props := exportedReminder(t, ctx, saved.ID)
				if start := props.Get(ical.PropDateTimeStart); start == nil || start.Value != local.Format("20060102") {
					t.Errorf("DTSTART = %v, want %s", start, local)
				}
				if props.Get(ical.PropRecurrenceDates) != nil || props.Get(ical.PropRecurrenceRule) != nil {
					t.Error("one-time reminder has recurrence")
				}
				for _, year := range []int{local.Year() - 1, local.Year(), local.Year() + 1} {
					listing, err := calendar.GetCalendar(ctx.vaultID, ctx.userID, 0, year, "en")
					if err != nil {
						t.Fatal(err)
					}
					if year != local.Year() {
						if len(listing.Reminders) != 0 {
							t.Errorf("one-time reminder repeated in %d", year)
						}
						continue
					}
					if len(listing.Reminders) != 1 {
						t.Fatalf("expected one occurrence, got %v", listing.Reminders)
					}
					item := listing.Reminders[0]
					assertOptionalInt(t, "year", item.Year, intPtr(year))
					assertOptionalInt(t, "month", item.Month, intPtr(int(local.Month())))
					assertOptionalInt(t, "day", item.Day, intPtr(local.Day()))
					assertOptionalInt(t, "original month", item.OriginalMonth, &month)
				}
				detail, err := calendar.GetCalendarDay(ctx.vaultID, ctx.userID, local.Year(), int(local.Month()), local.Day(), "en")
				if err != nil || len(detail.Reminders) != 1 || detail.Reminders[0].ID != saved.ID {
					t.Errorf("missing occurrence on %s: %+v, %v", local, detail, err)
				}
			}
			check()
			NewReminderSchedulerService(ctx.db, &mockMailer{}, nil).processOne(&row)
			var pending int64
			if err := ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ? AND triggered_at IS NULL", saved.ID).Count(&pending).Error; err != nil || pending != 0 {
				t.Fatalf("one-time reminder rescheduled: %d %v", pending, err)
			}
			check()
		})
	}
}

func TestLunarReminderFrequencyInCalendarAndICS(t *testing.T) {
	for _, tc := range []struct{ kind, rule, second, third string }{
		{"recurring_week", "FREQ=WEEKLY;INTERVAL=2", "2026-10-09", "2026-10-23"},
		{"recurring_month", "FREQ=MONTHLY;INTERVAL=2", "2026-11-25", "2027-01-25"},
		{"recurring_year", "", "2028-10-03", "2030-09-12"},
	} {
		for _, clock := range []string{"08:00", "18:00"} {
			t.Run(tc.kind+"/"+clock, func(t *testing.T) {
				ctx := setupImportantDateTest(t)
				atReminderTime(t, "2026-09-25 "+clock, func(t *testing.T) {
					month, day, interval := 8, 15, 2
					r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
						Label: "Mid-Autumn", Type: tc.kind, CalendarType: "lunar", OriginalMonth: &month, OriginalDay: &day, FrequencyNumber: &interval,
					})
					if err != nil {
						t.Fatal(err)
					}
					row := onlyPendingReminder(t, ctx, r.ID)
					// Mid-Autumn remains DTSTART even when today's preferred
					// hour has passed and the first pending send is later.
					delivery := func(day string) time.Time {
						dt, err := time.Parse("2006-01-02 15:04", day+" 09:00")
						if err != nil {
							t.Fatal(err)
						}
						return dt
					}
					start, next := delivery("2026-09-25"), delivery(tc.second)
					pending, successor := start, next
					if clock == "18:00" {
						pending, successor = next, delivery(tc.third)
					}
					if !row.ScheduledAt.Equal(pending) {
						t.Errorf("first pending delivery %s, want %s", row.ScheduledAt, pending)
					}
					props := exportedReminder(t, ctx, r.ID)
					if dt := props.Get(ical.PropDateTimeStart); dt == nil || dt.Value != start.Format("20060102") {
						t.Errorf("DTSTART = %v, want %s", dt, start)
					}
					rule, dates := props.Get(ical.PropRecurrenceRule), props.Get(ical.PropRecurrenceDates)
					if tc.rule != "" {
						if rule == nil || rule.Value != tc.rule || dates != nil {
							t.Errorf("want %s without annual RDATE, got %v, has RDATE %t", tc.rule, rule, dates != nil)
						}
					} else if rule != nil || dates == nil || !strings.HasPrefix(dates.Value, start.Format("20060102")+","+next.Format("20060102")+",") {
						t.Errorf("expected lunar occurrences %s, %s, got %v", start, next, dates)
					}
					calendar := NewCalendarService(ctx.db)
					for _, date := range []time.Time{start, next} {
						result, err := calendar.GetCalendarDay(ctx.vaultID, ctx.userID, date.Year(), int(date.Month()), date.Day(), "en")
						if err != nil || len(result.Reminders) != 1 || result.Reminders[0].ID != r.ID {
							t.Errorf("missing %s on %v: %+v %v", tc.kind, date, result, err)
						}
					}
					skipped := start.AddDate(0, 0, 7)
					if tc.kind == "recurring_month" {
						skipped = start.AddDate(0, 1, 0)
					}
					if tc.kind == "recurring_year" {
						skipped = start.AddDate(1, 0, 0)
					}
					listing, err := calendar.GetCalendar(ctx.vaultID, ctx.userID, 0, skipped.Year(), "en")
					if err != nil {
						t.Fatal(err)
					}
					for _, item := range listing.Reminders {
						if tc.kind == "recurring_year" || (*item.Month == int(skipped.Month()) && *item.Day == skipped.Day()) {
							t.Errorf("unexpected occurrence in skipped interval: %+v", item)
						}
					}
					NewReminderSchedulerService(ctx.db, &mockMailer{}, nil).processOne(&row)
					after := exportedReminder(t, ctx, r.ID)
					if dt := after.Get(ical.PropDateTimeStart); dt == nil || dt.Value != start.Format("20060102") {
						t.Errorf("delivery changed series start: %v", dt)
					}
					historical, err := calendar.GetCalendarDay(ctx.vaultID, ctx.userID, start.Year(), int(start.Month()), start.Day(), "en")
					if err != nil || len(historical.Reminders) != 1 {
						t.Errorf("delivery removed original occurrence: %+v %v", historical, err)
					}
					if actual := onlyPendingReminder(t, ctx, r.ID).ScheduledAt; !actual.Equal(successor) {
						t.Errorf("next delivery %s, want %s", actual, successor)
					}
				})
			})
		}
	}
}

func TestMonthlyLunarReminderReturnsToMonthEndAfterFebruary(t *testing.T) {
	ctx := setupImportantDateTest(t)
	converter, _ := calendarPkg.Get(calendarPkg.Lunar)
	lunar, err := converter.FromGregorian(calendarPkg.GregorianDate{Year: 2025, Month: 1, Day: 31})
	if err != nil {
		t.Fatal(err)
	}
	r := models.ContactReminder{ContactID: ctx.contactID, Label: "Month end", Type: "recurring_month", UpdatedAt: time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)}
	applyCalendarFields(&r.CalendarType, &r.OriginalDay, &r.OriginalMonth, &r.OriginalYear, &r.Day, &r.Month, &r.Year, "lunar", &lunar.Day, &lunar.Month, nil)
	if err := ctx.db.Create(&r).Error; err != nil {
		t.Fatal(err)
	}
	var channel models.UserNotificationChannel
	if err := ctx.db.Where("user_id = ?", ctx.userID).First(&channel).Error; err != nil {
		t.Fatal(err)
	}
	start := calcInitialScheduleAt(&r, nil, time.UTC, r.UpdatedAt)
	if start.Format("20060102") != "20250131" {
		t.Fatalf("start %s", start)
	}
	row := models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: channel.ID, ScheduledAt: start, StartDate: new(start.Format(time.DateOnly))}
	if err := ctx.db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	scheduler := NewReminderSchedulerService(ctx.db, &mockMailer{}, nil)
	for i, want := range []string{"20250228", "20250331"} {
		scheduler.processOne(&row)
		var tracked models.ContactReminder
		if err := ctx.db.First(&tracked, r.ID).Error; err != nil || tracked.LastTriggeredAt == nil || tracked.NumberTimesTriggered != i+1 || !tracked.UpdatedAt.Equal(r.UpdatedAt) {
			t.Fatalf("delivery tracking or edit time changed unexpectedly: %+v, %v", tracked, err)
		}
		row = onlyPendingReminder(t, ctx, r.ID)
		if got := row.ScheduledAt.UTC().Format("20060102"); got != want {
			t.Errorf("next monthly delivery %s, want %s", got, want)
		}
		props := exportedReminder(t, ctx, r.ID)
		if dt := props.Get(ical.PropDateTimeStart); dt == nil || dt.Value != "20250131" {
			t.Errorf("series start changed: %v", dt)
		}
		if rule := props.Get(ical.PropRecurrenceRule); rule == nil || rule.Value != "FREQ=MONTHLY;BYMONTHDAY=31,-1;BYSETPOS=1" {
			t.Errorf("missing short month rule: %v", rule)
		}
		cal, err := NewCalendarService(ctx.db).GetCalendarDay(ctx.vaultID, ctx.userID, 2025, 3, 31, "en")
		if err != nil || len(cal.Reminders) != 1 {
			t.Errorf("missing March 31: %+v, %v", cal, err)
		}
	}
}

func TestLunarOneTimeReminderWithExplicitYear(t *testing.T) {
	ctx := setupImportantDateTest(t)
	year := time.Now().UTC().Year() + 3
	r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
		Label: "Future trip", Type: "one_time", CalendarType: "lunar", OriginalYear: &year, OriginalMonth: intPtr(8), OriginalDay: intPtr(15),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%04d%02d%02d", *r.Year, *r.Month, *r.Day)
	if got := onlyPendingReminder(t, ctx, r.ID).ScheduledAt.UTC().Format("20060102"); got != want {
		t.Errorf("schedule %s, want explicit date %s", got, want)
	}
}

func TestYearlessLunarCalendarUsesOnlyViewerSchedules(t *testing.T) {
	ctx := setupReminderAudienceTest(t)
	member := ctx.createVaultMember(t, "member-calendar@example.com")
	channel := ctx.createActiveChannel(t, member)
	// Creation persists each recipient's start. Updating the row later
	// cannot move it back to a different test year.
	atReminderTime(t, "2026-12-01 00:00", func(t *testing.T) {
		saved, err := ctx.service.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
			Label: "Mid-Autumn", Type: "one_time", CalendarType: "lunar", OriginalMonth: intPtr(8), OriginalDay: intPtr(15),
		})
		if err != nil {
			t.Fatal(err)
		}
		// The owner has no active channels. Simulate a later channel activation
		// for the member so an unscoped schedule query would return the wrong year.
		delivery := time.Date(2028, 10, 3, 9, 0, 0, 0, time.UTC)
		result := ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ? AND user_notification_channel_id = ?", saved.ID, channel.ID).Update("scheduled_at", delivery)
		if result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("update member's schedule: %v (%d rows)", result.Error, result.RowsAffected)
		}
		for _, viewer := range []struct {
			id               string
			year, month, day int
		}{
			{ctx.ownerID, 2027, 9, 15}, {member, 2028, 10, 3},
		} {
			for _, year := range []int{2027, 2028} {
				cal, err := NewCalendarService(ctx.db).GetCalendar(ctx.vaultID, viewer.id, 0, year, "en")
				if err != nil {
					t.Fatal(err)
				}
				if year != viewer.year {
					if len(cal.Reminders) != 0 {
						t.Errorf("unexpected occurrence for %s in %d", viewer.id, year)
					}
					continue
				}
				if len(cal.Reminders) != 1 {
					t.Fatalf("missing occurrence in %d", year)
				}
				item := cal.Reminders[0]
				assertOptionalInt(t, "month", item.Month, &viewer.month)
				assertOptionalInt(t, "day", item.Day, &viewer.day)
			}
		}
	})
}

func TestYearlessLunarAnniversaryInFirstGregorianYear(t *testing.T) {
	svc, vault, user, contact := setupCalendarTest(t)
	converter, _ := calendarPkg.Get(calendarPkg.Lunar)
	january := calendarPkg.GregorianDate{Year: 1, Month: 1, Day: 10}
	source, err := converter.FromGregorian(january)
	if err != nil || source.Year != 0 || source.Month != 11 || source.Day != 27 {
		t.Fatalf("lunar source: %+v, %v", source, err)
	}
	if back, err := converter.ToGregorian(source); err != nil || back != january {
		t.Fatalf("Gregorian projection: %+v, %v", back, err)
	}
	event, err := NewImportantDateService(svc.db).Create(contact, vault, dto.CreateImportantDateRequest{
		Label: "Anniversary", CalendarType: "lunar", DatePrecision: "month_day",
		OriginalMonth: &source.Month, OriginalDay: &source.Day, RemindMe: new(true),
	})
	if err != nil || !event.RemindMe || event.OriginalYear != nil {
		t.Fatalf("create yearless anniversary: %+v, %v", event, err)
	}
	current, err := converter.NextOccurrence(source, time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	for _, date := range []calendarPkg.GregorianDate{january, current} {
		day, err := svc.GetCalendarDay(vault, user, date.Year, date.Month, date.Day, "en")
		if err != nil || len(day.ImportantDates) != 1 || day.ImportantDates[0].ID != event.ID ||
			len(day.Reminders) != 1 || day.Reminders[0].Type != "recurring_year" || day.Reminders[0].OriginalYear != nil {
			t.Errorf("expected yearless anniversary and linked reminder on %+v, got %+v, %v", date, day, err)
		}
	}
	if _, err := svc.GetCalendarDay(vault, user, 0, 1, 10, "en"); err != ErrInvalidCalendarYear {
		t.Fatalf("Gregorian year zero: %v", err)
	}
}
