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
	for _, action := range []string{"move", "pause", "move_when_due"} {
		t.Run(action, func(t *testing.T) {
			move, id, source, target, user := setupContactMoveTest(t)
			// Tuesday leaves one future row. On Wednesday the same zone
			// change crosses Tokyo's send time before New York's.
			instant := "2026-12-22 08:57"
			if action == "move_when_due" {
				instant = "2026-12-23 08:57"
			}
			atReminderTime(t, instant, func(t *testing.T) {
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
					if err := ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ?", r.ID).Update("scheduled_at", time.Now().UTC().Add(-time.Hour)).Error; err != nil {
						t.Fatal(err)
					}
					// The scan must see a due row before it can reject the paused channel.
					var due int64
					if err := ctx.db.Model(&models.ContactReminderScheduled{}).
						Where("contact_reminder_id = ? AND triggered_at IS NULL AND start_date IS NOT NULL AND scheduled_at <= ?", r.ID, time.Now().UTC().Truncate(time.Minute)).
						Count(&due).Error; err != nil || due != 1 {
						t.Fatalf("expected a due reminder on the paused channel, got %d: %v", due, err)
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
				if action == "move_when_due" {
					pendingRetryAndSuccessor(t, ctx, r.ID)
				}
				if action != "pause" {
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
				want := time.Date(2026, 12, 23, 9, 0, 0, 0, tokyo)
				if action == "move_when_due" {
					due, future := pendingRetryAndSuccessor(t, ctx, r.ID)
					if !due.ScheduledAt.Equal(want) || !future.ScheduledAt.Equal(want.AddDate(0, 0, 7)) {
						t.Fatalf("wrong weeks after move: %v and %v", due.ScheduledAt, future.ScheduledAt)
					}
					mail := &mockMailer{}
					scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
					for i, day := range []string{"2026-12-23", "2026-12-30"} {
						time.Sleep(want.Sub(time.Now()))
						scheduler.ProcessDueReminders()
						scheduler.ProcessDueReminders()
						if len(mail.calls) != i+1 || mail.calls[i].To != ch.Content || !strings.Contains(mail.calls[i].Body, day) {
							t.Fatalf("expected one delivery for %s: %+v", day, mail.calls)
						}
						want = want.AddDate(0, 0, 7)
						if next := onlyPendingReminder(t, ctx, r.ID); !next.ScheduledAt.Equal(want) {
							t.Fatalf("next delivery %v, want %v", next.ScheduledAt, want)
						}
					}
				}
				if got := onlyPendingReminder(t, ctx, r.ID).ScheduledAt.In(tokyo); !got.Equal(want) || got.Weekday() != time.Wednesday || got.Hour() != 9 || !got.After(time.Now()) {
					t.Errorf("delivery %v, expected a future Wednesday at %v", got, want)
				}
			})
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

// Lunar 11/15 of two consecutive years lands in the same Gregorian year.
// Neither editor may leave the January delivery attached to the December date.
func TestReminderLunarDateEdit(t *testing.T) {
	for _, tc := range []struct {
		name           string
		linked, legacy bool
	}{
		{"linked_year", true, false}, {"standalone_year", false, false},
		{"linked_projected_day", true, true}, {"standalone_projected_day", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-01-01 08:00", func(t *testing.T) {
				before := dto.CreateImportantDateRequest{
					Label: "Visit", CalendarType: "lunar", DatePrecision: "full", RemindMe: new(true),
					Year: new(2026), Month: new(1), Day: new(3), OriginalYear: new(2025), OriginalMonth: new(11), OriginalDay: new(15),
				}
				after := dto.UpdateImportantDateRequest(before)
				after.OriginalYear, after.Month, after.Day = new(2026), new(12), new(23)
				if tc.legacy {
					before = dto.CreateImportantDateRequest{Label: "Visit", CalendarType: "lunar", DatePrecision: "month_day", Month: new(6), Day: new(10), RemindMe: new(true)}
					after = dto.UpdateImportantDateRequest(before)
					after.Day = new(15)
				}
				oldDay := time.Date(2026, time.Month(*before.Month), *before.Day, 9, 0, 0, 0, time.UTC)
				newDay := time.Date(2026, time.Month(*after.Month), *after.Day, 9, 0, 0, 0, time.UTC)
				svc := NewReminderService(ctx.db)
				var id uint
				if tc.linked {
					date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, before)
					if err != nil {
						t.Fatal(err)
					}
					var r models.ContactReminder
					if err := ctx.db.First(&r, "important_date_id = ?", date.ID).Error; err != nil {
						t.Fatal(err)
					}
					id = r.ID
					if !onlyPendingReminder(t, ctx, id).ScheduledAt.Equal(oldDay) {
						t.Fatal("wrong original linked schedule")
					}
					if _, err := ctx.svc.Update(date.ID, ctx.contactID, ctx.vaultID, after); err != nil {
						t.Fatal(err)
					}
				} else {
					r, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: before.Label, Type: "one_time", CalendarType: before.CalendarType,
						Year: before.Year, Month: before.Month, Day: before.Day, OriginalYear: before.OriginalYear, OriginalMonth: before.OriginalMonth, OriginalDay: before.OriginalDay})
					if err != nil {
						t.Fatal(err)
					}
					id = r.ID
					if !onlyPendingReminder(t, ctx, id).ScheduledAt.Equal(oldDay) {
						t.Fatal("wrong original standalone schedule")
					}
					if _, err := svc.Update(id, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{Label: after.Label, Type: r.Type, CalendarType: after.CalendarType,
						Year: after.Year, Month: after.Month, Day: after.Day, OriginalYear: after.OriginalYear, OriginalMonth: after.OriginalMonth, OriginalDay: after.OriginalDay}); err != nil {
						t.Fatal(err)
					}
				}
				saved, err := svc.List(ctx.contactID, ctx.vaultID)
				if err != nil || len(saved) != 1 || saved[0].ID != id || saved[0].Month == nil || *saved[0].Month != *after.Month || saved[0].Day == nil || *saved[0].Day != *after.Day {
					t.Fatalf("edited reminder: %+v, %v", saved, err)
				}
				if !tc.legacy && (saved[0].OriginalYear == nil || *saved[0].OriginalYear != 2026) {
					t.Error("lost original year")
				}
				if got := onlyPendingReminder(t, ctx, id).ScheduledAt; !got.Equal(newDay) {
					t.Errorf("pending %s, want %s", got, newDay)
				}
				items, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
				if err != nil || len(items) != 1 || ptrToStr(items[0].NextOccurrence) != newDay.Format(time.DateOnly) {
					t.Errorf("dashboard: %+v, %v", items, err)
				}
				if dt := exportedReminder(t, ctx, id).Get(ical.PropDateTimeStart); dt == nil || dt.Value != newDay.Format("20060102") {
					t.Errorf("DTSTART %v", dt)
				}
				mailer := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, mailer, nil)
				for want, day := range []time.Time{oldDay, newDay} {
					view, err := NewCalendarService(ctx.db).GetCalendarDay(ctx.vaultID, ctx.userID, day.Year(), int(day.Month()), day.Day(), "en")
					if err != nil || len(view.Reminders) != want {
						t.Errorf("calendar on %s: %+v %v", day, view, err)
					}
					time.Sleep(day.Add(time.Minute).Sub(time.Now()))
					scheduler.ProcessDueReminders()
					if len(mailer.calls) != want {
						t.Errorf("through %s: sent %d, want %d", day, len(mailer.calls), want)
					}
				}
			})
		})
	}
}

func TestReminderDeliveredLunarYearEditWhilePaused(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2026-01-03 08:00", func(t *testing.T) {
		svc := NewReminderService(ctx.db)
		r, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Visit", Type: "one_time", CalendarType: "lunar", OriginalYear: new(2025), OriginalMonth: new(11), OriginalDay: new(15)})
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(61 * time.Minute)
		m := &mockMailer{}
		NewReminderSchedulerService(ctx.db, m, nil).ProcessDueReminders()
		if len(m.calls) != 1 {
			t.Fatal("missing January delivery")
		}
		if _, err := NewNotificationService(ctx.db).Toggle(reminderChannelForTest(t, ctx).ID, ctx.userID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{Label: r.Label, Type: r.Type, CalendarType: r.CalendarType, OriginalYear: new(2026), OriginalMonth: new(11), OriginalDay: new(15)}); err != nil {
			t.Fatal(err)
		}
		checkOnlyReminderDay(t, ctx, r.ID, "2026-12-23")
	})
}

func TestPreferenceEquivalentTimezonePreservesDueReminder(t *testing.T) {
	for _, tc := range []struct {
		from, to   string
		all, retry bool
	}{
		{"Etc/UTC", "UTC", false, false},
		{"UTC", "Etc/UTC", true, true},
		{"", "UTC", true, false},
		{"US/Eastern", "America/New_York", false, true},
	} {
		t.Run(tc.from+"_to_"+tc.to, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2028-06-01 08:00", func(t *testing.T) {
				var zone *string
				if tc.from != "" {
					zone = &tc.from
				}
				if err := ctx.db.Model(&models.User{}).Where("id = ?", ctx.userID).UpdateColumn("timezone", zone).Error; err != nil {
					t.Fatal(err)
				}
				r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Visit", Type: "one_time", Year: new(2028), Month: new(6), Day: new(1)})
				if err != nil {
					t.Fatal(err)
				}
				due := onlyPendingReminder(t, ctx, r.ID)
				time.Sleep(due.ScheduledAt.Add(time.Minute).Sub(time.Now()))
				m := &mockMailer{}
				scan := NewReminderSchedulerService(ctx.db, m, nil)
				if tc.retry {
					m.sendErr = errors.New("offline")
					scan.ProcessDueReminders()
					if len(m.calls) != 1 {
						t.Fatal("missing failed attempt")
					}
					m.sendErr = nil
					m.calls = nil
				}
				prefs := NewPreferenceService(ctx.db)
				if tc.all {
					_, err = prefs.UpdateAll(ctx.userID, dto.UpdatePreferencesRequest{Timezone: tc.to, Locale: "zh"})
				} else {
					err = prefs.UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: tc.to})
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := onlyPendingReminder(t, ctx, r.ID); got.ID != due.ID || !got.ScheduledAt.Equal(due.ScheduledAt) {
					t.Fatal("replaced unchanged delivery")
				}
				scan.ProcessDueReminders()
				scan.ProcessDueReminders()
				if len(m.calls) != 1 || !strings.Contains(m.calls[0].Body, "2028-06-01") {
					t.Fatalf("deliveries %+v", m.calls)
				}
			})
		})
	}
}

func TestPreferenceTimezoneChangeAcrossSeasons(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2028-01-01 08:00", func(t *testing.T) {
		create := func(month int) models.ContactReminderScheduled {
			r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Visit", Type: "one_time", Year: new(2028), Month: &month, Day: new(1)})
			if err != nil {
				t.Fatal(err)
			}
			return onlyPendingReminder(t, ctx, r.ID)
		}
		winter, summer := create(1), create(6)
		time.Sleep(61 * time.Minute)
		if err := NewPreferenceService(ctx.db).UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: "Europe/London"}); err != nil {
			t.Fatal(err)
		}
		if got := onlyPendingReminder(t, ctx, winter.ContactReminderID); got.ID != winter.ID || !got.ScheduledAt.Equal(winter.ScheduledAt) {
			t.Fatalf("lost winter delivery at %v", winter.ScheduledAt)
		}
		if got := onlyPendingReminder(t, ctx, summer.ContactReminderID); !got.ScheduledAt.Equal(summer.ScheduledAt.Add(-time.Hour)) {
			t.Fatalf("summer delivery did not follow British Summer Time: %v", got.ScheduledAt)
		}
	})
}

func TestLunarOneTimeChannelRecovery(t *testing.T) {
	for _, tc := range []struct {
		name           string
		year, original *int
		month, day     int
		saved, want    string
	}{
		{"legacy_full", new(2028), nil, 10, 3, "", "2028-10-03"},
		{"explicit", new(2028), new(2028), 10, 3, "", "2028-10-03"},
		{"yearless", nil, nil, 9, 25, "", "2026-09-25"},
		{"established_start", new(2028), nil, 10, 3, "2026-09-25", "2026-09-25"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-01-01 08:00", func(t *testing.T) {
				ch := reminderChannelForTest(t, ctx)
				if err := ctx.db.Model(&ch).Updates(map[string]any{"active": false, "verified_at": time.Now().UTC()}).Error; err != nil {
					t.Fatal(err)
				}
				r := models.ContactReminder{ContactID: ctx.contactID, Label: "Festival", Type: "one_time",
					Year: tc.year, Month: &tc.month, Day: &tc.day, CalendarType: "lunar",
					OriginalMonth: new(8), OriginalDay: new(15), OriginalYear: tc.original, Audience: models.ReminderAudienceAllVaultUsers}
				if err := ctx.db.Create(&r).Error; err != nil {
					t.Fatal(err)
				}
				if tc.saved != "" {
					start := models.ContactReminderStart{ContactReminderID: r.ID, UserID: ctx.userID, StartDate: tc.saved}
					if err := ctx.db.Create(&start).Error; err != nil {
						t.Fatal(err)
					}
				}
				checkOnlyReminderDay(t, ctx, r.ID, tc.want)
				BackfillImportantDateReminderSchedules(ctx.db)
				checkOnlyReminderDay(t, ctx, r.ID, tc.want)
				if _, err := NewNotificationService(ctx.db).Toggle(ch.ID, ctx.userID); err != nil {
					t.Fatal(err)
				}
				BackfillImportantDateReminderSchedules(ctx.db)
				checkOnlyReminderDay(t, ctx, r.ID, tc.want)
				if got := onlyPendingReminder(t, ctx, r.ID).ScheduledAt.UTC().Format("2006-01-02 15:04"); got != tc.want+" 09:00" {
					t.Errorf("recovered schedule %s, want %s at 09:00 UTC", got, tc.want)
				}
				mail := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
				for _, day := range []string{"2026-09-25", "2028-10-03"} {
					due, err := time.Parse(time.DateOnly, day)
					if err != nil {
						t.Fatal(err)
					}
					time.Sleep(due.Add(10 * time.Hour).Sub(time.Now()))
					scheduler.ProcessDueReminders()
					scheduler.ProcessDueReminders()
					if day < tc.want {
						if len(mail.calls) != 0 {
							t.Errorf("sent early on %s", day)
						}
					} else if len(mail.calls) != 1 || mail.calls[0].To != ch.Content || !strings.Contains(mail.calls[0].Body, tc.want) {
						t.Errorf("on %s expected one email for %s to %s, got %+v", day, tc.want, ch.Content, mail.calls)
					}
				}
			})
		})
	}
}

func TestLunarAnnualSubscriptionStart(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2027-01-01 00:30", func(t *testing.T) {
		if err := NewPreferenceService(ctx.db).UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: "America/Los_Angeles"}); err != nil {
			t.Fatal(err)
		}
		var yearlessID uint
		for _, tc := range []struct {
			year *int
			want string
		}{{nil, "20260925"}, {new(2028), "20281003"}} {
			r := models.ContactReminder{ContactID: ctx.contactID, Label: "Festival", Type: "recurring_year",
				Year: tc.year, Month: new(10), Day: new(3), CalendarType: "lunar", OriginalMonth: new(8), OriginalDay: new(15)}
			if err := ctx.db.Create(&r).Error; err != nil {
				t.Fatal(err)
			}
			if tc.year == nil {
				yearlessID = r.ID
			}
			props := exportedReminder(t, ctx, r.ID)
			start, dates := props.Get(ical.PropDateTimeStart), props.Get(ical.PropRecurrenceDates)
			if start == nil || start.Value != tc.want || dates == nil || !strings.HasPrefix(dates.Value, tc.want+",") {
				t.Errorf("want lunar series beginning %s, got %v", tc.want, props)
			}
			view, err := NewCalendarService(ctx.db).GetCalendar(ctx.vaultID, ctx.userID, 9, 2027, "en")
			if err != nil || len(view.Reminders) != 1 || view.Reminders[0].ID != yearlessID || view.Reminders[0].Day == nil || *view.Reminders[0].Day != 15 {
				t.Errorf("only the yearless anniversary should appear in September 2027, got %+v, %v", view, err)
			}
		}
	})
}

func TestLunarOneTimeLegacySchedule(t *testing.T) {
	for _, state := range []string{"pending", "delivered"} {
		t.Run(state, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-09-26 10:00", func(t *testing.T) {
				ch := reminderChannelForTest(t, ctx)
				r := models.ContactReminder{ContactID: ctx.contactID, Label: "Festival", Type: "one_time",
					Year: new(2028), Month: new(10), Day: new(3), CalendarType: "lunar",
					OriginalMonth: new(8), OriginalDay: new(15), Audience: models.ReminderAudienceAllVaultUsers,
					CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
				early := time.Date(2026, 9, 25, 9, 0, 0, 0, time.UTC)
				if state == "delivered" {
					r.LastTriggeredAt, r.NumberTimesTriggered = &early, 1
				}
				if err := ctx.db.Create(&r).Error; err != nil {
					t.Fatal(err)
				}
				row := models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: early, TriggeredAt: r.LastTriggeredAt}
				if err := ctx.db.Create(&row).Error; err != nil {
					t.Fatal(err)
				}
				if state == "pending" {
					checkOnlyReminderDay(t, ctx, r.ID, "2028-10-03")
				}
				for range 2 {
					BackfillImportantDateReminderSchedules(ctx.db)
				}
				mail := &mockMailer{}
				NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
				if len(mail.calls) != 0 {
					t.Error("a stale schedule consumed the future reminder")
				}
				if state == "pending" {
					checkOnlyReminderDay(t, ctx, r.ID, "2028-10-03")
					if current := onlyPendingReminder(t, ctx, r.ID); current.ID != row.ID || !current.ScheduledAt.Equal(time.Date(2028, 10, 3, 9, 0, 0, 0, time.UTC)) {
						t.Errorf("expected the same row on the correct day, got %+v", current)
					}
				} else {
					if dt := exportedReminder(t, ctx, r.ID).Get(ical.PropDateTimeStart); dt == nil || dt.Value != "20260925" {
						t.Errorf("already delivered on %s, got %v", early, dt)
					}
					var count int64
					if err := ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ? AND triggered_at IS NULL", r.ID).Count(&count).Error; err != nil || count != 0 {
						t.Errorf("restored %d already delivered notifications: %v", count, err)
					}
				}
			})
		})
	}
}

// Some old one-offs retained their actual Gregorian date but no lunar year.
// A successful 06:00 delivery must not turn back into a pending 09:00 item.
func TestLegacyLunarDeliveryOnPreservedStart(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2028-10-04 05:00", func(t *testing.T) {
		ch := reminderChannelForTest(t, ctx)
		if err := ctx.db.Model(&ch).Update("preferred_time", "06:00").Error; err != nil {
			t.Fatal(err)
		}
		r := models.ContactReminder{ContactID: ctx.contactID, Label: "Festival", Type: "one_time", Year: new(2028), Month: new(10), Day: new(4), CalendarType: "lunar", OriginalMonth: new(8), OriginalDay: new(15), Audience: models.ReminderAudienceAllVaultUsers, CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
		if err := ctx.db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
		if err := scheduleReminderRecipients(ctx.db, &r, time.Now(), nil); err != nil {
			t.Fatal(err)
		}
		BackfillImportantDateReminderSchedules(ctx.db)
		row := onlyPendingReminder(t, ctx, r.ID)
		if !row.ScheduledAt.Equal(time.Now().Add(time.Hour)) {
			t.Fatalf("schedule %v", row.ScheduledAt)
		}
		checkOnlyReminderDay(t, ctx, r.ID, "2028-10-04")
		mail := &mockMailer{}
		time.Sleep(time.Hour)
		NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
		time.Sleep(time.Hour)
		for _, step := range []string{"sent", "backfill", "removed"} {
			if step == "backfill" {
				BackfillImportantDateReminderSchedules(ctx.db)
			}
			if step == "removed" {
				if err := NewNotificationService(ctx.db).Delete(ch.ID, ctx.userID); err != nil {
					t.Fatal(err)
				}
			}
			NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
			items, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
			if err != nil || len(items) != 1 || items[0].ID != r.ID || items[0].NextOccurrence != nil || items[0].NumberTimesTriggered != 1 || len(mail.calls) != 1 {
				t.Errorf("%s: want one delivery and no upcoming date, sends=%d list=%+v err=%v", step, len(mail.calls), items, err)
			}
		}
	})
}

// A Honolulu delivery and tomorrow's Kiritimati delivery can be the
// same instant. Changing the date must not change yesterday's history.
func TestReminderEditBeforeDeliveryBackfill(t *testing.T) {
	for _, mode := range []string{"direct", "linked", "backfilled", "rollback"} {
		t.Run(mode, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-19 18:00", func(t *testing.T) {
				db := ctx.db
				checkDavPublication(t, NewPreferenceService(db).UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: "Pacific/Honolulu"}))
				// The channel was seeded outside the virtual clock. It predates the delivery.
				channel := reminderChannelForTest(t, ctx)
				checkDavPublication(t, db.Model(&channel).UpdateColumn("updated_at", time.Now()).Error)
				time.Sleep(time.Minute)
				var id uint
				var edit func(int) error
				if mode == "linked" {
					date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{Label: "Visit", Year: new(2026), Month: new(12), Day: new(19), RemindMe: new(true)})
					checkDavPublication(t, err)
					var r models.ContactReminder
					checkDavPublication(t, db.Where("important_date_id = ?", date.ID).First(&r).Error)
					id = r.ID
					edit = func(day int) error {
						_, err := ctx.svc.Update(date.ID, ctx.contactID, ctx.vaultID, dto.UpdateImportantDateRequest{Label: "Visit", Year: new(2026), Month: new(12), Day: &day, RemindMe: new(true)})
						return err
					}
				} else {
					r, err := NewReminderService(db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Visit", Type: "one_time", Year: new(2026), Month: new(12), Day: new(19)})
					checkDavPublication(t, err)
					id = r.ID
					edit = func(day int) error {
						_, err := NewReminderService(db).Update(id, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{Label: r.Label, Type: r.Type, Year: r.Year, Month: r.Month, Day: &day})
						return err
					}
				}
				row := onlyPendingReminder(t, ctx, id)
				if !row.ScheduledAt.Equal(time.Date(2026, 12, 19, 19, 0, 0, 0, time.UTC)) {
					t.Fatal(row.ScheduledAt)
				}
				time.Sleep(time.Hour)
				checkDavPublication(t, db.Model(&row).UpdateColumns(map[string]any{"triggered_at": row.ScheduledAt, "start_date": nil}).Error)
				if mode == "backfilled" {
					BackfillImportantDateReminderSchedules(db)
				}
				if mode == "rollback" {
					failure := errors.New("delivery history unavailable")
					checkDavPublication(t, db.Callback().Update().Before("gorm:update").Register("delivery:history", func(tx *gorm.DB) {
						if tx.Statement.Table == (models.ContactReminderScheduled{}).TableName() {
							tx.AddError(failure)
						}
					}))
					err := edit(20)
					checkDavPublication(t, db.Callback().Update().Remove("delivery:history"))
					if !errors.Is(err, failure) {
						t.Fatalf("history failure not returned: %v", err)
					}
					var before models.ContactReminder
					checkDavPublication(t, db.First(&before, id).Error)
					if before.Day == nil || *before.Day != 19 {
						t.Fatal("partial date change")
					}
				}
				checkDavPublication(t, edit(20))
				pending := onlyPendingReminder(t, ctx, id)
				if !pending.ScheduledAt.Equal(row.ScheduledAt.AddDate(0, 0, 1)) {
					t.Fatalf("expected next day 09:00, got %v", pending.ScheduledAt)
				}
				var prior models.ContactReminderScheduled
				checkDavPublication(t, db.First(&prior, row.ID).Error)
				if ptrToStr(prior.StartDate) != "2026-12-19" {
					t.Fatalf("old day = %q", ptrToStr(prior.StartDate))
				}
				checkDavPublication(t, edit(19))
				var duplicates int64
				checkDavPublication(t, db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id=? AND triggered_at IS NULL AND scheduled_at<=?", id, time.Now()).Count(&duplicates).Error)
				if duplicates != 0 {
					t.Fatal("reactivated delivered day")
				}
				checkDavPublication(t, edit(20))
				BackfillImportantDateReminderSchedules(db)
				time.Sleep(24 * time.Hour)
				mailer := &mockMailer{}
				for range 2 {
					NewReminderSchedulerService(db, mailer, &NoopSender{}).ProcessDueReminders()
				}
				if len(mailer.calls) != 1 {
					t.Fatalf("got %d deliveries after restart", len(mailer.calls))
				}
				t.Log("prior day retained, next day 09:00 delivered once across two scans")
			})
		})
	}
}
