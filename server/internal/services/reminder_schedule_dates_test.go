package services

import (
	"bytes"
	"testing"
	"time"

	"github.com/emersion/go-ical"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

func TestReminderLocalCreationDay(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"recurring_week", "recurring_month", "recurring_year"} {
		for _, date := range []string{"2026-09-25", "2026-12-31"} {
			created, err := time.ParseInLocation("2006-01-02 15:04", date+" 20:30", loc)
			if err != nil {
				t.Fatal(err)
			}
			r := models.ContactReminder{Type: kind, Day: new(31), Month: new(12), CreatedAt: created.UTC()}
			if created.Month() == 9 {
				applyCalendarFields(&r.CalendarType, &r.OriginalDay, &r.OriginalMonth, &r.OriginalYear, &r.Day, &r.Month, &r.Year, "lunar", new(15), new(8), nil)
			}
			got := calcInitialScheduleAt(&r, new("21:00"), loc, created.UTC())
			if !got.Equal(created.Add(30 * time.Minute)) {
				t.Errorf("%s %s: got %v, want same local day 21:00", kind, date, got)
			}
		}
	}
}

func TestReminderChangedDateAfterDelivery(t *testing.T) {
	for _, active := range []bool{true, false} {
		ctx := setupImportantDateTest(t)
		svc := NewReminderService(ctx.db)
		now := time.Now().UTC()
		r, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Visit", Type: "one_time", Year: new(now.Year()), Month: new(int(now.Month())), Day: new(now.Day())})
		if err != nil {
			t.Fatal(err)
		}
		row := onlyPendingReminder(t, ctx, r.ID)
		NewReminderSchedulerService(ctx.db, &mockMailer{}, nil).processOne(&row)
		var ch models.UserNotificationChannel
		if err := ctx.db.First(&ch, row.UserNotificationChannelID).Error; err != nil {
			t.Fatal(err)
		}
		channels := NewNotificationService(ctx.db)
		if _, err = channels.Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "10:00"}); err != nil {
			t.Fatal(err)
		}
		var count int64
		if err = ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ? AND triggered_at IS NULL", r.ID).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("changing time rearmed %d schedules: %v", count, err)
		}
		next := now.AddDate(0, 0, 1)
		year := new(next.Year())
		if !active {
			if _, err = channels.Toggle(ch.ID, ctx.userID); err != nil {
				t.Fatal(err)
			}
			next = now.AddDate(0, 0, 7)
			year = nil
		}
		if _, err = svc.Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{Label: "Visit", Type: "one_time", Year: year, Month: new(int(next.Month())), Day: new(next.Day())}); err != nil {
			t.Fatal(err)
		}
		list, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
		if err != nil || len(list) != 1 || list[0].NextOccurrence == nil || *list[0].NextOccurrence != next.Format(time.DateOnly) {
			t.Errorf("active=%v next date: %+v %v", active, list, err)
		}
		if got := exportedReminder(t, ctx, r.ID).Get(ical.PropDateTimeStart); got == nil || got.Value != next.Format("20060102") {
			t.Errorf("active=%v DTSTART %v", active, got)
		}
		cal, err := NewCalendarService(ctx.db).GetCalendarDay(ctx.vaultID, ctx.userID, next.Year(), int(next.Month()), next.Day(), "en")
		if err != nil || len(cal.Reminders) != 1 {
			t.Errorf("active=%v calendar %v %v", active, cal, err)
		}
		other, err := NewCalendarService(ctx.db).GetCalendarDay(ctx.vaultID, ctx.userID, next.Year()+1, int(next.Month()), next.Day(), "en")
		if err != nil || len(other.Reminders) != 0 {
			t.Errorf("active=%v changed one-off repeated the following year: %v %v", active, other, err)
		}
		if err = ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ? AND triggered_at IS NULL", r.ID).Count(&count).Error; err != nil || (active && count != 1) || (!active && count != 0) {
			t.Errorf("active=%v pending %d %v", active, count, err)
		}
	}
}

func TestReminderBackfillRestoresInterval(t *testing.T) {
	ctx := setupImportantDateTest(t)
	year := time.Now().UTC().AddDate(0, 0, -1).Year()
	r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Biennial", Type: "recurring_year", FrequencyNumber: new(2), Year: new(year - 2), Month: new(1), Day: new(1)})
	if err != nil {
		t.Fatal(err)
	}
	pending := onlyPendingReminder(t, ctx, r.ID)
	old := time.Date(year+1, 1, 1, 9, 0, 0, 0, time.UTC)
	// The old scheduler had no local day column.
	if err = ctx.db.Model(&pending).UpdateColumns(map[string]any{"scheduled_at": old, "start_date": nil}).Error; err != nil {
		t.Fatal(err)
	}
	history := models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: pending.UserNotificationChannelID, ScheduledAt: old.AddDate(-2, 0, 0), TriggeredAt: new(old.AddDate(-2, 0, 0))}
	if err = ctx.db.Create(&history).Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		BackfillImportantDateReminderSchedules(ctx.db)
	}
	got := onlyPendingReminder(t, ctx, r.ID)
	if got.ID != pending.ID || got.ScheduledAt.UTC().Year() != year+2 {
		t.Errorf("pending %d at %v", got.ID, got.ScheduledAt)
	}
	items, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
	if err != nil || len(items) != 1 || items[0].NextOccurrence == nil || *items[0].NextOccurrence != old.AddDate(1, 0, 0).Format(time.DateOnly) {
		t.Errorf("dashboard after backfill: %+v %v", items, err)
	}
	window, err := NewCalendarService(ctx.db).GetCalendarDay(ctx.vaultID, ctx.userID, year+2, 1, 1, "en")
	if err != nil || len(window.Reminders) != 1 || window.Reminders[0].ID != r.ID {
		t.Errorf("missing corrected date: %+v %v", window, err)
	}
	if rule := exportedReminder(t, ctx, r.ID).Get(ical.PropRecurrenceRule); rule == nil || rule.Value != "FREQ=YEARLY;INTERVAL=2" {
		t.Errorf("unexpected rule %v", rule)
	}
	var retained models.ContactReminderScheduled
	if err = ctx.db.First(&retained, history.ID).Error; err != nil || retained.TriggeredAt == nil || !retained.ScheduledAt.Equal(history.ScheduledAt) {
		t.Errorf("history changed: %+v %v", retained, err)
	}
	NewReminderSchedulerService(ctx.db, &mockMailer{}, nil).processOne(&got)
	if next := onlyPendingReminder(t, ctx, r.ID).ScheduledAt.UTC(); next.Year() != year+4 {
		t.Errorf("next %v", next)
	}
}

func TestReminderExplicitAnnualStart(t *testing.T) {
	ctx := setupImportantDateTest(t)
	year := time.Now().UTC().Year() + 5
	svc := NewReminderService(ctx.db)
	r, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Annual", Type: "recurring_year", Year: &year, Month: new(2), Day: new(5)})
	if err != nil {
		t.Fatal(err)
	}
	for _, y := range []int{year - 1, year} {
		cal, err := NewCalendarService(ctx.db).GetCalendarDay(ctx.vaultID, ctx.userID, y, 2, 5, "en")
		if err != nil || len(cal.Reminders) != y-year+1 {
			t.Errorf("year %d: %+v %v", y, cal, err)
		}
	}
	if got := onlyPendingReminder(t, ctx, r.ID); got.ScheduledAt.UTC().Year() != year {
		t.Errorf("pending %v", got)
	}
}

func TestReminderUpdateKeepsInterval(t *testing.T) {
	for _, kind := range []string{"recurring_year", "recurring_month", "recurring_week"} {
		ctx := setupImportantDateTest(t)
		svc := NewReminderService(ctx.db)
		r, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Visit", Type: kind, Year: new(2024), Month: new(7), Day: new(4), FrequencyNumber: new(2)})
		if err != nil {
			t.Fatal(err)
		}
		pending := onlyPendingReminder(t, ctx, r.ID)
		req := dto.UpdateReminderRequest{Label: "New label", Type: kind, Year: r.Year, Month: r.Month, Day: r.Day}
		after, err := svc.Update(r.ID, ctx.contactID, ctx.vaultID, req)
		if err != nil || after.FrequencyNumber == nil || *after.FrequencyNumber != 2 || !onlyPendingReminder(t, ctx, r.ID).ScheduledAt.Equal(pending.ScheduledAt) {
			t.Errorf("after %s edit: %+v %v", kind, after, err)
		}
		// Another client changes the interval while the label editor is open.
		other := req
		other.FrequencyNumber = new(3)
		if _, err := svc.Update(r.ID, ctx.contactID, ctx.vaultID, other); err != nil {
			t.Fatal(err)
		}
		latest := onlyPendingReminder(t, ctx, r.ID)
		req.Label = "Updated visit"
		after, err = svc.Update(r.ID, ctx.contactID, ctx.vaultID, req)
		if err != nil || after.Label != req.Label || after.FrequencyNumber == nil || *after.FrequencyNumber != 3 {
			t.Fatalf("stale %s edit: %+v %v", kind, after, err)
		}
		if got := onlyPendingReminder(t, ctx, r.ID); got.ID != latest.ID || !got.ScheduledAt.Equal(latest.ScheduledAt) {
			t.Errorf("%s edit replaced schedule %d at %s with %d at %s", kind, latest.ID, latest.ScheduledAt, got.ID, got.ScheduledAt)
		}
		req.Type = "one_time"
		after, err = svc.Update(r.ID, ctx.contactID, ctx.vaultID, req)
		if err != nil || after.FrequencyNumber != nil {
			t.Errorf("after type switch: %+v %v", after, err)
		}
	}
}

func TestReminderSeriesKeepsLocalStartAfterTimezoneChange(t *testing.T) {
	ctx := setupImportantDateTest(t)
	// Change zones before Wednesday's delivery. A change after 09:00
	// in Tokyo would also preserve the now-due occurrence.
	atReminderTime(t, "2026-12-22 08:57", func(t *testing.T) {
		mail := &mockMailer{}
		scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
		prefs := NewPreferenceService(ctx.db)
		if err := prefs.UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: "America/New_York"}); err != nil {
			t.Fatal(err)
		}
		// The recipient created this on Dec 31 in New York, Jan 1 in UTC.
		created := time.Date(2026, 1, 1, 1, 30, 0, 0, time.UTC)
		r := models.ContactReminder{ContactID: ctx.contactID, Label: "Weekly", Type: "recurring_week", Month: new(12), Day: new(31), CreatedAt: created, UpdatedAt: created}
		if err := ctx.db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
		if err := scheduleReminderForVaultUsers(ctx.db, &r); err != nil {
			t.Fatal(err)
		}
		for i, zone := range []string{"Asia/Tokyo", "America/Los_Angeles"} {
			if err := prefs.UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: zone}); err != nil {
				t.Fatal(err)
			}
			loc, err := time.LoadLocation(zone)
			if err != nil {
				t.Fatal(err)
			}
			row := onlyPendingReminder(t, ctx, r.ID)
			want := time.Date(2026, 12, 23+7*i, 9, 0, 0, 0, loc)
			if pending := row.ScheduledAt.In(loc); !pending.Equal(want) || pending.Weekday() != time.Wednesday || pending.Hour() != 9 {
				t.Errorf("%s rebuilt at %v, want Wednesday 09:00", zone, pending)
			}
			if dt := exportedReminder(t, ctx, r.ID).Get(ical.PropDateTimeStart); dt == nil || dt.Value != "20251231" {
				t.Errorf("%s changed the start: %v", zone, dt)
			}
			time.Sleep(want.Add(-time.Minute).Sub(time.Now()))
			scheduler.ProcessDueReminders()
			if len(mail.calls) != i {
				t.Fatalf("%s delivered early: %+v", zone, mail.calls)
			}
			time.Sleep(time.Minute)
			scheduler.ProcessDueReminders()
			if len(mail.calls) != i+1 {
				t.Fatalf("%s deliveries: %+v", zone, mail.calls)
			}
			if next := onlyPendingReminder(t, ctx, r.ID).ScheduledAt.In(loc); !next.Equal(row.ScheduledAt.In(loc).AddDate(0, 0, 7)) {
				t.Errorf("next delivery %v", next)
			}
		}
	})
}

func TestReminderBackfillPreservesOverdueDelivery(t *testing.T) {
	ctx := setupImportantDateTest(t)
	yesterday := time.Now().UTC().AddDate(0, 0, -1)
	r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Overdue", Type: "recurring_week", Day: new(yesterday.Day()), Month: new(int(yesterday.Month())), Year: new(yesterday.Year())})
	if err != nil {
		t.Fatal(err)
	}
	pending := onlyPendingReminder(t, ctx, r.ID)
	overdue := pending.ScheduledAt.UTC().AddDate(0, 0, -7)
	if err := ctx.db.Model(&pending).UpdateColumns(map[string]any{"scheduled_at": overdue, "start_date": nil}).Error; err != nil {
		t.Fatal(err)
	}
	BackfillImportantDateReminderSchedules(ctx.db)
	if got := onlyPendingReminder(t, ctx, r.ID); got.ID != pending.ID || !got.ScheduledAt.Equal(overdue) {
		t.Errorf("overdue delivery %v replaced by %v", overdue, got.ScheduledAt)
	}
}

func TestReminderYearlessSeriesAfterDateEdit(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2027-05-01 08:00", func(t *testing.T) {
		svc := NewReminderService(ctx.db)
		old, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Old", Type: "one_time", Year: new(2030), Month: new(12), Day: new(31)})
		if err != nil {
			t.Fatal(err)
		}
		due := time.Date(2028, 6, 2, 9, 0, 0, 0, time.UTC)
		time.Sleep(due.Add(-49 * time.Hour).Sub(time.Now()))
		edit := dto.UpdateReminderRequest{Label: "Visit", Type: "recurring_week", Month: new(6), Day: new(2)}
		if _, err = svc.Update(old.ID, ctx.contactID, ctx.vaultID, edit); err != nil {
			t.Fatal(err)
		}
		fresh, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "New", Type: edit.Type, Month: edit.Month, Day: edit.Day})
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []uint{old.ID, fresh.ID} {
			if p := onlyPendingReminder(t, ctx, id); !p.ScheduledAt.Equal(due) {
				t.Errorf("first delivery %v want %v", p.ScheduledAt, due)
			}
			if dt := exportedReminder(t, ctx, id).Get(ical.PropDateTimeStart); dt == nil || dt.Value != "20280602" {
				t.Errorf("weekly start %v", dt)
			}
		}
		mail := &mockMailer{}
		scan := NewReminderSchedulerService(ctx.db, mail, nil)
		time.Sleep(time.Hour)
		scan.ProcessDueReminders()
		if len(mail.calls) != 0 {
			t.Error("sent before start")
		}
		time.Sleep(48 * time.Hour)
		scan.ProcessDueReminders()
		if len(mail.calls) != 2 {
			t.Fatalf("first deliveries %+v", mail.calls)
		}
		edit.Label = "Renamed"
		if _, err = svc.Update(old.ID, ctx.contactID, ctx.vaultID, edit); err != nil {
			t.Fatal(err)
		}
		if next := onlyPendingReminder(t, ctx, old.ID); !next.ScheduledAt.Equal(due.AddDate(0, 0, 7)) {
			t.Errorf("next week %v", next.ScheduledAt)
		}
	})
}

// These are the first sizes at which two ID lists plus the viewer and
// active flag exceed the database's bind parameter limit.
func TestReminderCalendarParameterBoundary(t *testing.T) {
	ctx := setupImportantDateTest(t)
	size := 16383
	if ctx.db.Dialector.Name() == "postgres" {
		size = 32767
	}
	reminders := make([]models.ContactReminder, size)
	for i := range reminders {
		reminders[i] = models.ContactReminder{ContactID: ctx.contactID, Label: "Visit", Type: "one_time", Day: new(2), Month: new(1), Year: new(2099)}
	}
	reminders[size-1].Audience = models.ReminderAudienceSelectedUsers
	if err := ctx.db.CreateInBatches(&reminders, 250).Error; err != nil {
		t.Fatal(err)
	}
	last := reminders[size-1].ID
	ch := reminderChannelForTest(t, ctx)
	when := time.Date(2099, 1, 2, 9, 0, 0, 0, time.UTC)
	if err := ctx.db.Create(&models.ContactReminderScheduled{
		ContactReminderID: last, UserNotificationChannelID: ch.ID, ScheduledAt: when, TriggeredAt: &when, StartDate: new("2099-01-02"),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := ctx.db.Create(&models.ContactReminderSelectedUser{ContactReminderID: last, UserID: ctx.userID}).Error; err != nil {
		t.Fatal(err)
	}
	items, err := NewReminderService(ctx.db).List(ctx.contactID, ctx.vaultID)
	if err != nil || len(items) != size {
		t.Errorf("contact reminders: %d/%d err=%v", len(items), size, err)
	}
	found := false
	for _, item := range items {
		if item.ID == last && len(item.SelectedUserIDs) == 1 && item.SelectedUserIDs[0] == ctx.userID {
			found = true
		} else if len(item.SelectedUserIDs) != 0 {
			t.Fatalf("unexpected recipients for %d: %v", item.ID, item.SelectedUserIDs)
		}
	}
	if !found {
		t.Error("missing selection on last reminder")
	}
	list, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
	if err != nil || len(list) != size {
		t.Errorf("vault reminders: %d/%d err=%v", len(list), size, err)
	} else if list[0].NextOccurrence == nil || *list[0].NextOccurrence != "2099-01-02" || list[size-1].ID != last || list[size-1].NextOccurrence != nil {
		t.Error("lost delivery state at the end of the list")
	}
	cal, err := NewCalendarService(ctx.db).GetCalendarDay(ctx.vaultID, ctx.userID, 2099, 1, 2, "en")
	if err != nil {
		t.Error(err)
	} else if len(cal.Reminders) != size {
		t.Errorf("calendar: %d/%d", len(cal.Reminders), size)
	}
	feed, err := NewCalendarICSService(ctx.db).ExportVault(ctx.vaultID, ctx.userID)
	if err != nil {
		t.Error(err)
	} else if n := bytes.Count(feed, []byte("UID:bonds-reminder-")); n != size {
		t.Errorf("ICS: %d/%d", n, size)
	}
}
