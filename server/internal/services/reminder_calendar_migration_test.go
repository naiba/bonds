package services

import (
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"
	"github.com/naiba/bonds/internal/database"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func TestReminderUpgradeEditedSeries(t *testing.T) {
	for _, kind := range []string{"recurring_year", "recurring_week", "recurring_month"} {
		t.Run(kind, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			ch := reminderChannelForTest(t, ctx)
			useLegacyReminderSchema(t, ctx.db)
			atReminderTime(t, "2028-05-31 08:00", func(t *testing.T) {
				due := time.Date(2028, 6, 2, 9, 0, 0, 0, time.UTC)
				r := models.ContactReminder{ContactID: ctx.contactID, Label: "Visit", Type: kind, Month: new(6), Day: new(2), CreatedAt: time.Now().AddDate(-1, 0, 0)}
				var history *models.ContactReminderScheduled
				if kind == "recurring_year" {
					sent := due.Add(-15 * time.Hour)
					time.Sleep(sent.Add(time.Minute).Sub(time.Now()))
					r.Year = new(1990)
					r.LastTriggeredAt = &sent
					r.NumberTimesTriggered = 1
					history = &models.ContactReminderScheduled{UserNotificationChannelID: ch.ID, ScheduledAt: sent, TriggeredAt: &sent, CreatedAt: r.CreatedAt}
					due = due.Add(-2 * time.Hour)
				}
				r.UpdatedAt = time.Now()
				if err := ctx.db.Omit("DateChangedAt").Create(&r).Error; err != nil {
					t.Fatal(err)
				}
				if history != nil {
					history.ContactReminderID = r.ID
					if err := ctx.db.Omit("StartDate").Create(history).Error; err != nil {
						t.Fatal(err)
					}
					time.Sleep(time.Minute)
					if err := NewPreferenceService(ctx.db).UpdateLocale(ctx.userID, dto.UpdateLocaleRequest{Locale: "zh"}); err != nil {
						t.Fatal(err)
					}
					time.Sleep(time.Minute)
					if err := ctx.db.Model(&ch).Update("preferred_time", "07:00").Error; err != nil {
						t.Fatal(err)
					}
				}
				p := models.ContactReminderScheduled{UserNotificationChannelID: ch.ID, ContactReminderID: r.ID, ScheduledAt: due}
				if err := ctx.db.Omit("StartDate").Create(&p).Error; err != nil {
					t.Fatal(err)
				}
				if err := database.AutoMigrate(ctx.db); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					BackfillImportantDateReminderSchedules(ctx.db)
				}
				if history != nil {
					var sent models.ContactReminderScheduled
					if err := ctx.db.First(&sent, history.ID).Error; err != nil || ptrToStr(sent.StartDate) != "2028-06-01" {
						t.Errorf("previous delivery day %q, err %v", ptrToStr(sent.StartDate), err)
					}
				} else if start := exportedReminder(t, ctx, r.ID).Get(ical.PropDateTimeStart); start == nil || start.Value != "20280602" {
					t.Errorf("series start %v", start)
				}
				if got := onlyPendingReminder(t, ctx, r.ID); got.ID != p.ID || !got.ScheduledAt.Equal(due) {
					t.Errorf("pending %d at %v, want %d at %v", got.ID, got.ScheduledAt, p.ID, due)
				}
				mail := &mockMailer{}
				scan := NewReminderSchedulerService(ctx.db, mail, nil)
				time.Sleep(due.Add(-time.Minute).Sub(time.Now()))
				scan.ProcessDueReminders()
				if len(mail.calls) != 0 {
					t.Errorf("sent before %v", due)
				}
				time.Sleep(time.Minute)
				scan.ProcessDueReminders()
				if len(mail.calls) != 1 || mail.calls[0].To != ch.Content {
					t.Errorf("expected one delivery on %v, got %+v", due, mail.calls)
				}
			})
		})
	}
}

func TestReminderChangeRecurrenceUnit(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2027-05-01 08:00", func(t *testing.T) {
		svc := NewReminderService(ctx.db)
		old, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Anniversary", Type: "recurring_year", Month: new(6), Day: new(2)})
		if err != nil {
			t.Fatal(err)
		}
		due := time.Date(2028, 6, 2, 9, 0, 0, 0, time.UTC)
		mail := &mockMailer{}
		scan := NewReminderSchedulerService(ctx.db, mail, nil)
		time.Sleep(due.AddDate(-1, 0, 0).Sub(time.Now()))
		scan.ProcessDueReminders()
		if len(mail.calls) != 1 {
			t.Fatal("missing annual delivery")
		}
		time.Sleep(due.Add(-49 * time.Hour).Sub(time.Now()))
		edit := dto.UpdateReminderRequest{Label: old.Label, Type: "recurring_week", Month: old.Month, Day: old.Day}
		if _, err = svc.Update(old.ID, ctx.contactID, ctx.vaultID, edit); err != nil {
			t.Fatal(err)
		}
		fresh, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Weekly", Type: edit.Type, Month: edit.Month, Day: edit.Day})
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []uint{old.ID, fresh.ID} {
			if got := onlyPendingReminder(t, ctx, id); !got.ScheduledAt.Equal(due) {
				t.Errorf("next delivery %v want %v", got.ScheduledAt, due)
			}
			if start := exportedReminder(t, ctx, id).Get(ical.PropDateTimeStart); start == nil || start.Value != "20280602" {
				t.Errorf("weekly start %v", start)
			}
		}
		time.Sleep(time.Hour)
		scan.ProcessDueReminders()
		if len(mail.calls) != 1 {
			t.Error("sent before the weekly start")
		}
		time.Sleep(48 * time.Hour)
		scan.ProcessDueReminders()
		if len(mail.calls) != 3 {
			t.Errorf("missing June 2 delivery %+v", mail.calls)
		}
	})
}

func TestPreferenceTimezoneAfterSkippedMidnight(t *testing.T) {
	for _, via := range []string{"UpdateTimezone", "UpdateAll"} {
		t.Run(via, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2027-08-01 12:00", func(t *testing.T) {
				prefs := NewPreferenceService(ctx.db)
				if err := prefs.UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: "America/Santiago"}); err != nil {
					t.Fatal(err)
				}
				ch := reminderChannelForTest(t, ctx)
				if _, err := NewNotificationService(ctx.db).Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "00:30"}); err != nil {
					t.Fatal(err)
				}
				create := func(label string) uint {
					t.Helper()
					d, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{Label: label, Year: new(1990), Month: new(9), Day: new(5), RemindMe: new(true)})
					if err != nil {
						t.Fatal(err)
					}
					var linked models.ContactReminder
					if err := ctx.db.First(&linked, "important_date_id = ?", d.ID).Error; err != nil {
						t.Fatal(err)
					}
					return linked.ID
				}
				old := create("Birthday")
				due := time.Date(2027, 9, 5, 3, 30, 0, 0, time.UTC)
				if before := onlyPendingReminder(t, ctx, old); !before.ScheduledAt.Equal(due.Add(time.Hour)) {
					t.Fatal(before.ScheduledAt)
				}
				target := "America/Sao_Paulo"
				var err error
				if via == "UpdateAll" {
					_, err = prefs.UpdateAll(ctx.userID, dto.UpdatePreferencesRequest{Timezone: target})
				} else {
					err = prefs.UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: target})
				}
				if err != nil {
					t.Fatal(err)
				}
				for _, id := range []uint{old, create("New birthday")} {
					if p := onlyPendingReminder(t, ctx, id); !due.Equal(p.ScheduledAt) {
						t.Errorf("expected 00:30 in São Paulo, got %v", p.ScheduledAt)
					}
				}
				time.Sleep(due.Sub(time.Now()))
				m := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, m, nil)
				scheduler.ProcessDueReminders()
				if len(m.calls) != 2 {
					t.Errorf("deliveries at preferred hour %d", len(m.calls))
				}
				time.Sleep(time.Hour)
				scheduler.ProcessDueReminders()
				if len(m.calls) != 2 {
					t.Errorf("total deliveries %d", len(m.calls))
				}
			})
		})
	}
}

func TestReminderImportWithoutInitialDate(t *testing.T) {
	svc, vid, uid, _ := setupMonicaImportTest(t)
	atReminderTime(t, "2028-01-01 08:00", func(t *testing.T) {
		input := []byte(`{"version":"1.0-preview.1","account":{"data":[{"type":"contacts","values":[{"uuid":"visits","properties":{"first_name":"Jules"},"data":[{"type":"reminders","values":[
 {"properties":{"title":"Empty weekly","frequency_type":"week"}},
 {"properties":{"title":"Empty monthly","frequency_type":"month","initial_date":""}},
 {"properties":{"title":"Invalid visit","frequency_type":"one_time","initial_date":"unknown"}},
 {"properties":{"title":"Known visit","frequency_type":"one_time","initial_date":"2028-01-11"}}]}]}]}]}}`)
		resp, err := svc.Import(vid, uid, input)
		if err != nil || resp.ImportedReminders != 4 {
			t.Fatalf("import=%+v err=%v", resp, err)
		}
		assertCalendar := func() {
			t.Helper()
			items, err := NewVaultReminderService(svc.DB).List(vid, uid)
			if err != nil || len(items) != 4 {
				t.Fatalf("reminders=%+v err=%v", items, err)
			}
			for _, item := range items {
				want := ""
				if item.Label == "Known visit" {
					want = "2028-01-11"
				}
				if ptrToStr(item.NextOccurrence) != want {
					t.Errorf("%s next %q, want %q", item.Label, ptrToStr(item.NextOccurrence), want)
				}
			}
			cal, err := NewCalendarService(svc.DB).GetCalendar(vid, uid, 1, 2028, "en")
			if err != nil || len(cal.Reminders) != 1 || cal.Reminders[0].Label != "Known visit" || cal.Reminders[0].Day == nil || *cal.Reminders[0].Day != 11 {
				t.Errorf("January reminders %+v err=%v", cal, err)
			}
			feed, err := NewCalendarICSService(svc.DB).ExportVault(vid, uid)
			if err != nil || strings.Count(string(feed), "BEGIN:VEVENT") != 1 || !strings.Contains(string(feed), "SUMMARY:Known visit") {
				t.Errorf("calendar %s err=%v", feed, err)
			}
			var pending []models.ContactReminderScheduled
			if err := svc.DB.Where("triggered_at IS NULL").Find(&pending).Error; err != nil || len(pending) != 1 || !pending[0].ScheduledAt.Equal(time.Date(2028, 1, 11, 9, 0, 0, 0, time.UTC)) {
				t.Errorf("expected one Jan 11 schedule, got %d err=%v", len(pending), err)
			}
		}
		assertCalendar()
		var missing models.ContactReminder
		if err := svc.DB.First(&missing, "label = ?", "Empty weekly").Error; err != nil {
			t.Fatal(err)
		}
		reminders := NewReminderService(svc.DB)
		edit := dto.UpdateReminderRequest{Label: "Renamed weekly", Type: missing.Type}
		renamed, err := reminders.Update(missing.ID, missing.ContactID, vid, edit)
		if err != nil || renamed.Label != edit.Label || renamed.Month != nil || renamed.Day != nil || renamed.Year != nil {
			t.Fatalf("renaming an undated import: %+v err=%v", renamed, err)
		}
		assertCalendar()
		edit.Month = new(2)
		if _, err := reminders.Update(missing.ID, missing.ContactID, vid, edit); err != ErrReminderInvalidDate {
			t.Fatalf("partial month/day accepted: %v", err)
		}
		var ch models.UserNotificationChannel
		if err := svc.DB.First(&ch, "user_id = ?", uid).Error; err != nil {
			t.Fatal(err)
		}
		// Older imports scheduled Jan 1 even when there was no initial date.
		legacy := models.ContactReminderScheduled{ContactReminderID: missing.ID, UserNotificationChannelID: ch.ID, ScheduledAt: time.Now().Add(time.Hour)}
		if err := svc.DB.Create(&legacy).Error; err != nil {
			t.Fatal(err)
		}
		BackfillImportantDateReminderSchedules(svc.DB)
		assertCalendar()
		if _, err := NewNotificationService(svc.DB).Update(ch.ID, uid, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "10:00"}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10*24*time.Hour + 2*time.Hour)
		mail := &mockMailer{}
		NewReminderSchedulerService(svc.DB, mail, nil).ProcessDueReminders()
		if len(mail.calls) != 1 || !strings.Contains(mail.calls[0].Body, "Known visit") {
			t.Fatalf("deliveries %+v", mail.calls)
		}
		edit.Day, edit.Year = new(2), new(2028)
		if _, err := reminders.Update(missing.ID, missing.ContactID, vid, edit); err != nil {
			t.Fatal(err)
		}
		if cal, err := NewCalendarService(svc.DB).GetCalendarDay(vid, uid, 2028, 2, 2, "en"); err != nil || len(cal.Reminders) != 1 || cal.Reminders[0].ID != missing.ID {
			t.Errorf("missing explicit reminder date: %+v err=%v", cal, err)
		}
		if _, err := reminders.Update(missing.ID, missing.ContactID, vid, dto.UpdateReminderRequest{Label: edit.Label, Type: edit.Type}); err != ErrReminderInvalidDate {
			t.Fatalf("cleared a required date: %v", err)
		}
	})
}

func TestReminderDeleteDuringStartBackfill(t *testing.T) {
	ctx := setupImportantDateTest(t)
	r := models.ContactReminder{ContactID: ctx.contactID, Type: "recurring_week", Month: new(5), Day: new(1), Label: "Visit"}
	if err := ctx.db.Create(&r).Error; err != nil {
		t.Fatal(err)
	}
	deleted := false
	if err := ctx.db.Callback().Query().After("gorm:after_query").Register("test:delete_before_start", func(q *gorm.DB) {
		if _, ok := q.Statement.Dest.(*models.ContactReminderStart); ok && !deleted {
			deleted = true
			if err := NewReminderService(ctx.db).Delete(r.ID, ctx.contactID, ctx.vaultID); err != nil {
				t.Fatal(err)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := backfillReminderStarts(ctx.db); err != nil {
		t.Fatal(err)
	}
	if !deleted {
		t.Fatal("deletion did not run")
	}
	for _, model := range []any{&models.ContactReminder{}, &models.ContactReminderStart{}} {
		var count int64
		if err := ctx.db.Model(model).Count(&count).Error; err != nil || count != 0 {
			t.Errorf("%T count %d err %v", model, count, err)
		}
	}
}

func TestReminderChannelPausedBeforeDispatch(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2028-06-01 08:00", func(t *testing.T) {
		r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Visit", Type: "recurring_year", Month: new(6), Day: new(1)})
		if err != nil {
			t.Fatal(err)
		}
		p := onlyPendingReminder(t, ctx, r.ID)
		ch := reminderChannelForTest(t, ctx)
		paused := false
		if err := ctx.db.Callback().Query().After("gorm:after_query").Register("test:pause_before_dispatch", func(q *gorm.DB) {
			if loaded, ok := q.Statement.Dest.(*models.ContactReminderScheduled); ok && loaded.ID == p.ID && !paused {
				paused = true
				updated, err := NewNotificationService(ctx.db).Toggle(ch.ID, ctx.userID)
				if err != nil || updated.Active {
					t.Fatalf("pause %v, err %v", updated, err)
				}
			}
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		mail := &mockMailer{}
		NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
		if !paused || len(mail.calls) != 0 {
			t.Errorf("paused=%t deliveries %d", paused, len(mail.calls))
		}
		if got := onlyPendingReminder(t, ctx, r.ID); got.ID != p.ID {
			t.Error("paused schedule advanced")
		}
	})
}

func TestReminderUpgradeEditedWeekAfterDelivery(t *testing.T) {
	for _, delay := range []time.Duration{0, time.Hour} {
		t.Run(delay.String(), func(t *testing.T) {
			checkEditedWeekAfterDelivery(t, delay)
		})
	}
}

func checkEditedWeekAfterDelivery(t *testing.T, delay time.Duration) {
	ctx := setupImportantDateTest(t)
	ch := reminderChannelForTest(t, ctx)
	useLegacyReminderSchema(t, ctx.db)
	atReminderTime(t, "2028-06-03 08:00", func(t *testing.T) {
		first := time.Date(2028, 6, 2, 9, 0, 0, 0, time.UTC)
		next := first.AddDate(0, 0, 7)
		// The old scheduler also updated the parent when it sent the
		// first email. A later channel can change the parent again
		// without updating this recipient's pending row.
		last := first.Add(delay)
		r := models.ContactReminder{ContactID: ctx.contactID, Label: "Visit", Type: "recurring_week",
			Month: new(6), Day: new(2), CreatedAt: first.AddDate(-1, -1, 0), UpdatedAt: last, LastTriggeredAt: &last, NumberTimesTriggered: 1}
		if err := ctx.db.Omit("DateChangedAt").Create(&r).Error; err != nil {
			t.Fatal(err)
		}
		rows := []models.ContactReminderScheduled{
			{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: first, TriggeredAt: &first, CreatedAt: first.Add(-49 * time.Hour)},
			{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: next, CreatedAt: first},
		}
		if err := ctx.db.Omit("StartDate").Create(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if err := database.AutoMigrate(ctx.db); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			BackfillImportantDateReminderSchedules(ctx.db)
		}
		if start := exportedReminder(t, ctx, r.ID).Get(ical.PropDateTimeStart); start == nil || start.Value != "20280602" {
			t.Errorf("weekly start %v", start)
		}
		if got := onlyPendingReminder(t, ctx, r.ID); got.ID != rows[1].ID || !got.ScheduledAt.Equal(next) {
			t.Errorf("next delivery %v want %v", got.ScheduledAt, next)
		}
		mail := &mockMailer{}
		scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
		time.Sleep(next.Add(-time.Minute).Sub(time.Now()))
		scheduler.ProcessDueReminders()
		if len(mail.calls) != 0 {
			t.Error("early weekly delivery")
		}
		time.Sleep(time.Minute)
		scheduler.ProcessDueReminders()
		if len(mail.calls) != 1 || !onlyPendingReminder(t, ctx, r.ID).ScheduledAt.Equal(next.AddDate(0, 0, 7)) {
			t.Error("weekly sequence interrupted")
		}
	})
}
