package services

import (
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/emersion/go-ical"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

// The DB belongs to the parent test. Only the reminder operations use the
// virtual clock, so midnight, DST and same-day edits are repeatable.
func atReminderTime(t *testing.T, instant string, check func(*testing.T)) {
	t.Helper()
	target, err := time.Parse("2006-01-02 15:04", instant)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(target.Sub(time.Now()))
		if !time.Now().Equal(target) {
			t.Fatal(time.Now())
		}
		check(t)
	})
}

func reminderChannelForTest(t *testing.T, ctx importantDateTestCtx) models.UserNotificationChannel {
	t.Helper()
	var ch models.UserNotificationChannel
	if err := ctx.db.Where("user_id = ?", ctx.userID).First(&ch).Error; err != nil {
		t.Fatal(err)
	}
	return ch
}

func checkOnlyReminderDay(t *testing.T, ctx importantDateTestCtx, id uint, want string) {
	t.Helper()
	date, err := time.Parse(time.DateOnly, want)
	if err != nil {
		t.Fatal(err)
	}
	items, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
	if err != nil || len(items) != 1 || items[0].ID != id || ptrToStr(items[0].NextOccurrence) != want {
		t.Errorf("dashboard expected %s, got %+v %v", want, items, err)
	}
	event := exportedReminder(t, ctx, id)
	if dt := event.Get(ical.PropDateTimeStart); dt == nil || dt.Value != date.Format("20060102") || event.Get(ical.PropRecurrenceRule) != nil || event.Get(ical.PropRecurrenceDates) != nil {
		t.Errorf("expected a single ICS occurrence on %s, got %v", want, event)
	}
	for _, offset := range []int{-1, 0, 1} {
		result, err := NewCalendarService(ctx.db).GetCalendar(ctx.vaultID, ctx.userID, 0, date.Year()+offset, "en")
		if err != nil {
			t.Fatal(err)
		}
		if offset != 0 {
			if len(result.Reminders) != 0 {
				t.Errorf("one-time date also in %d: %+v", date.Year()+offset, result.Reminders)
			}
			continue
		}
		if len(result.Reminders) != 1 || result.Reminders[0].ID != id || *result.Reminders[0].Month != int(date.Month()) || *result.Reminders[0].Day != date.Day() {
			t.Errorf("missing %s in calendar: %+v", want, result.Reminders)
		}
	}
}

func TestReminderMissingLocalMidnight(t *testing.T) {
	loc, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"one_time", "recurring_week", "recurring_month", "recurring_year"} {
		t.Run(kind, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2027-08-01 12:00", func(t *testing.T) {
				if err := NewPreferenceService(ctx.db).UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: loc.String()}); err != nil {
					t.Fatal(err)
				}
				ch := reminderChannelForTest(t, ctx)
				if _, err := NewNotificationService(ctx.db).Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "00:30"}); err != nil {
					t.Fatal(err)
				}
				var id uint
				if kind == "recurring_year" {
					birthday, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{Label: "Birthday", Year: new(1990), Month: new(9), Day: new(5), RemindMe: new(true)})
					if err != nil {
						t.Fatal(err)
					}
					var linked models.ContactReminder
					if err := ctx.db.Where("important_date_id = ?", birthday.ID).First(&linked).Error; err != nil {
						t.Fatal(err)
					}
					id = linked.ID
				} else {
					month, day := 9, 5
					if kind == "recurring_week" {
						month, day = 8, 29
					}
					if kind == "recurring_month" {
						month = 8
					}
					r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Birthday call", Year: new(2027), Month: &month, Day: &day, Type: kind})
					if err != nil {
						t.Fatal(err)
					}
					id = r.ID
				}
				mailer := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, mailer, nil)
				row := onlyPendingReminder(t, ctx, id)
				if kind == "recurring_week" || kind == "recurring_month" {
					scheduler.processOne(&row)
					row = onlyPendingReminder(t, ctx, id)
				}
				if got := row.ScheduledAt.In(loc).Format("2006-01-02 15:04"); got != "2027-09-05 01:30" {
					t.Errorf("missing hour should advance by DST gap, got %s", got)
				}
				list, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
				if err != nil || len(list) != 1 || ptrToStr(list[0].NextOccurrence) != "2027-09-05" {
					t.Errorf("dashboard %+v %v", list, err)
				}
				day, err := NewCalendarService(ctx.db).GetCalendarDay(ctx.vaultID, ctx.userID, 2027, 9, 5, "en")
				if err != nil || len(day.Reminders) != 1 || (kind == "recurring_year" && len(day.ImportantDates) != 1) {
					t.Fatalf("calendar %+v %v", day, err)
				}
				scheduler.processOne(&row)
				if len(mailer.calls) == 0 || !strings.Contains(mailer.calls[len(mailer.calls)-1].Body, "2027-09-05") {
					t.Errorf("delivery %+v", mailer.calls)
				}
				if kind != "one_time" {
					next := onlyPendingReminder(t, ctx, id).ScheduledAt.In(loc)
					want := map[string]string{"recurring_week": "2027-09-12", "recurring_month": "2027-10-05", "recurring_year": "2028-09-05"}[kind]
					if next.Format("2006-01-02 15:04") != want+" 00:30" {
						t.Errorf("next delivery %v", next)
					}
				}
			})
		})
	}
}

func TestReminderOneTimeWithoutActiveChannel(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2026-12-19 12:00", func(t *testing.T) {
		ch := reminderChannelForTest(t, ctx)
		if _, err := NewNotificationService(ctx.db).Toggle(ch.ID, ctx.userID); err != nil {
			t.Fatal(err)
		}
		r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Visit", Type: "one_time", Month: new(12), Day: new(20)})
		if err != nil {
			t.Fatal(err)
		}
		checkOnlyReminderDay(t, ctx, r.ID, "2026-12-20")
	})
}

func TestReminderReconcileLunarOneTime(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2026-12-19 12:00", func(t *testing.T) {
		r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Mid-Autumn", Type: "one_time", CalendarType: "lunar", OriginalYear: new(2028), OriginalMonth: new(8), OriginalDay: new(15)})
		if err != nil {
			t.Fatal(err)
		}
		row := onlyPendingReminder(t, ctx, r.ID)
		if row.ScheduledAt.UTC().Format(time.DateOnly) != "2028-10-03" {
			t.Fatal(row.ScheduledAt)
		}
		if err := ctx.db.Model(&row).UpdateColumns(map[string]any{"scheduled_at": time.Date(2027, 9, 15, 9, 0, 0, 0, time.UTC), "start_date": nil}).Error; err != nil {
			t.Fatal(err)
		}
		for range 2 {
			BackfillImportantDateReminderSchedules(ctx.db)
			pending := onlyPendingReminder(t, ctx, r.ID)
			if pending.ID != row.ID || pending.ScheduledAt.UTC().Format("2006-01-02 15:04") != "2028-10-03 09:00" {
				t.Errorf("incorrect pending date %v", pending)
			}
			checkOnlyReminderDay(t, ctx, r.ID, "2028-10-03")
		}
	})
}

func TestReminderRecurringDeliveryThenOneTime(t *testing.T) {
	for _, year := range []*int{nil, new(2026)} {
		ctx := setupImportantDateTest(t)
		atReminderTime(t, "2026-12-12 08:00", func(t *testing.T) {
			svc := NewReminderService(ctx.db)
			r, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Check in", Type: "recurring_week", Year: year, Month: new(12), Day: new(12)})
			if err != nil {
				t.Fatal(err)
			}
			mailer := &mockMailer{}
			scheduler := NewReminderSchedulerService(ctx.db, mailer, nil)
			time.Sleep(time.Hour)
			scheduler.ProcessDueReminders()
			time.Sleep(7 * 24 * time.Hour)
			scheduler.ProcessDueReminders()
			if len(mailer.calls) != 2 {
				t.Fatalf("expected two weekly deliveries, got %d", len(mailer.calls))
			}
			if _, err := svc.Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{Label: r.Label, Type: "one_time", Year: new(2026), Month: new(12), Day: new(19)}); err != nil {
				t.Fatal(err)
			}
			scheduler.ProcessDueReminders()
			if len(mailer.calls) != 2 {
				t.Errorf("same occurrence delivered twice: %d messages", len(mailer.calls))
			}
		})
	}
}

func TestReminderLegacyDeliveryAcrossDateline(t *testing.T) {
	for _, zones := range []struct{ from, to string }{
		{"Pacific/Kiritimati", "Pacific/Honolulu"},
		// 09:00 in Cape Verde is 10:00 UTC. At that instant, UTC-12 and
		// UTC+14 fall on either side of the actual delivery date.
		{"Atlantic/Cape_Verde", "Pacific/Pago_Pago"},
	} {
		t.Run(zones.from, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-19 12:00", func(t *testing.T) {
				prefs := NewPreferenceService(ctx.db)
				if err := prefs.UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: zones.from}); err != nil {
					t.Fatal(err)
				}
				svc := NewReminderService(ctx.db)
				r, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Visit", Type: "one_time", Year: new(2026), Month: new(12), Day: new(19)})
				if err != nil {
					t.Fatal(err)
				}
				p := onlyPendingReminder(t, ctx, r.ID)
				if err := ctx.db.Model(&p).UpdateColumns(map[string]any{"triggered_at": p.ScheduledAt, "start_date": nil}).Error; err != nil {
					t.Fatal(err)
				}
				if err := ctx.db.Model(&models.User{}).Where("id = ?", ctx.userID).Update("timezone", zones.to).Error; err != nil {
					t.Fatal(err)
				}
				BackfillImportantDateReminderSchedules(ctx.db)
				req := dto.UpdateReminderRequest{Label: "Renamed", Type: r.Type, Month: r.Month, Day: r.Day, Year: r.Year}
				if _, err := svc.Update(r.ID, ctx.contactID, ctx.vaultID, req); err != nil {
					t.Fatal(err)
				}
				var pending int64
				if err := ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ? AND triggered_at IS NULL", r.ID).Count(&pending).Error; err != nil || pending != 0 {
					t.Errorf("reactivated %d deliveries: %v", pending, err)
				}
				if dt := exportedReminder(t, ctx, r.ID).Get(ical.PropDateTimeStart); dt == nil || dt.Value != "20261219" {
					t.Errorf("wrong delivery day: %v", dt)
				}
				req.Day = new(20)
				if _, err := svc.Update(r.ID, ctx.contactID, ctx.vaultID, req); err != nil {
					t.Fatal(err)
				}
				checkOnlyReminderDay(t, ctx, r.ID, "2026-12-20")
			})
		})
	}
}

func TestReminderChannelTimeAfterDelivery(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
		d, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{Label: "Birthday", Year: new(1990), Month: new(12), Day: new(19), RemindMe: new(true)})
		if err != nil {
			t.Fatal(err)
		}
		var linked models.ContactReminder
		if err := ctx.db.First(&linked, "important_date_id = ?", d.ID).Error; err != nil {
			t.Fatal(err)
		}
		mailer := &mockMailer{}
		scheduler := NewReminderSchedulerService(ctx.db, mailer, nil)
		time.Sleep(time.Hour)
		scheduler.ProcessDueReminders()
		if len(mailer.calls) != 1 {
			t.Fatal("missing birthday delivery")
		}
		ch := reminderChannelForTest(t, ctx)
		if _, err := NewNotificationService(ctx.db).Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "23:00"}); err != nil {
			t.Fatal(err)
		}
		if got := onlyPendingReminder(t, ctx, linked.ID).ScheduledAt.UTC().Format("2006-01-02 15:04"); got != "2027-12-19 23:00" {
			t.Errorf("rescheduled to %s", got)
		}
		time.Sleep(14 * time.Hour)
		scheduler.ProcessDueReminders()
		if len(mailer.calls) != 1 {
			t.Errorf("birthday re-sent %d times", len(mailer.calls))
		}
	})
}

func TestReminderSeriesSurvivesMoveAndChannelPause(t *testing.T) {
	for _, action := range []string{"move", "pause"} {
		t.Run(action, func(t *testing.T) {
			move, id, source, target, user := setupContactMoveTest(t)
			ctx := importantDateTestCtx{db: move.db, vaultID: source, userID: user, contactID: id}
			prefs := NewPreferenceService(ctx.db)
			if err := prefs.UpdateTimezone(user, dto.UpdateTimezoneRequest{Timezone: "America/New_York"}); err != nil {
				t.Fatal(err)
			}
			created := time.Date(2026, 1, 1, 1, 30, 0, 0, time.UTC)
			r := models.ContactReminder{ContactID: id, Label: "Wednesday", Type: "recurring_week", Day: new(31), Month: new(12), CreatedAt: created, UpdatedAt: created}
			if err := ctx.db.Create(&r).Error; err != nil {
				t.Fatal(err)
			}
			if err := scheduleReminderForVaultUsers(ctx.db, &r); err != nil {
				t.Fatal(err)
			}
			checkStart := func() {
				t.Helper()
				if dt := exportedReminder(t, ctx, r.ID).Get(ical.PropDateTimeStart); dt == nil || dt.Value != "20251231" {
					t.Errorf("lost Wednesday start %v", dt)
				}
			}
			checkStart()
			channels := NewNotificationService(ctx.db)
			ch := reminderChannelForTest(t, ctx)
			if action == "pause" {
				if err := ctx.db.Model(&ch).Update("verified_at", time.Now()).Error; err != nil {
					t.Fatal(err)
				}
				if _, err := channels.Toggle(ch.ID, user); err != nil {
					t.Fatal(err)
				}
				if err := ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ?", r.ID).Update("scheduled_at", time.Now().Add(-time.Hour)).Error; err != nil {
					t.Fatal(err)
				}
				mailer := &mockMailer{}
				NewReminderSchedulerService(ctx.db, mailer, nil).ProcessDueReminders()
				if len(mailer.calls) != 0 {
					t.Fatal("delivery while paused")
				}
			}
			if err := prefs.UpdateTimezone(user, dto.UpdateTimezoneRequest{Timezone: "Asia/Tokyo"}); err != nil {
				t.Fatal(err)
			}
			checkStart()
			if action == "move" {
				if _, err := move.Move(id, source, target, user); err != nil {
					t.Fatal(err)
				}
				ctx.vaultID = target
			} else if _, err := channels.Toggle(ch.ID, user); err != nil {
				t.Fatal(err)
			}
			checkStart()
			tokyo, err := time.LoadLocation("Asia/Tokyo")
			if err != nil {
				t.Fatal(err)
			}
			if got := onlyPendingReminder(t, ctx, r.ID).ScheduledAt.In(tokyo); got.Weekday() != time.Wednesday || got.Hour() != 9 || got.Before(time.Now()) {
				t.Errorf("delivery %v, expected a future Wednesday at 09:00", got)
			}
		})
	}
}

func TestNotificationPreferenceRebuildIsAtomic(t *testing.T) {
	ctx := setupImportantDateTest(t)
	ch := reminderChannelForTest(t, ctx)
	r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Meeting", Type: "recurring_year", Year: new(time.Now().Year() + 2), Month: new(4), Day: new(19)})
	if err != nil {
		t.Fatal(err)
	}
	before := onlyPendingReminder(t, ctx, r.ID)
	svc := NewNotificationService(ctx.db)
	req := dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "18:30"}
	fail := errors.New("cannot insert schedule")
	reject := true
	if err := ctx.db.Callback().Create().Before("gorm:create").Register("test:reject_schedule_insert", func(tx *gorm.DB) {
		if reject && tx.Statement.Table == "contact_reminder_scheduled" {
			tx.AddError(fail)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Update(ch.ID, ctx.userID, req); !errors.Is(err, fail) {
		t.Fatalf("expected injection failure, got %v", err)
	}
	reject = false
	current := reminderChannelForTest(t, ctx)
	pending := onlyPendingReminder(t, ctx, r.ID)
	if ptrToStr(current.PreferredTime) != ptrToStr(ch.PreferredTime) || pending.ID != before.ID || !pending.ScheduledAt.Equal(before.ScheduledAt) {
		t.Errorf("partial update: preferred=%q pending=%v", ptrToStr(current.PreferredTime), pending.ScheduledAt)
	}
	if _, err := svc.Update(ch.ID, ctx.userID, req); err != nil {
		t.Fatal(err)
	}
	if actual := onlyPendingReminder(t, ctx, r.ID).ScheduledAt.UTC().Format("15:04"); actual != "18:30" || ptrToStr(reminderChannelForTest(t, ctx).PreferredTime) != actual {
		t.Errorf("inconsistent retry: scheduled %s", actual)
	}
}
