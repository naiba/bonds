package services

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

func decemberBirthdayReminder(t *testing.T, ctx importantDateTestCtx) uint {
	t.Helper()
	d, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label: "Birthday", Year: new(1990), Month: new(12), Day: new(19), RemindMe: new(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	var linked models.ContactReminder
	if err := ctx.db.First(&linked, "important_date_id = ?", d.ID).Error; err != nil {
		t.Fatal(err)
	}
	return linked.ID
}

func addEveningChannel(t *testing.T, ctx importantDateTestCtx) models.UserNotificationChannel {
	t.Helper()
	ch := models.UserNotificationChannel{UserID: &ctx.userID, Type: "email", Content: "evening@example.com", Active: true, VerifiedAt: new(time.Now()), PreferredTime: new("18:00")}
	if err := ctx.db.Create(&ch).Error; err != nil {
		t.Fatal(err)
	}
	return ch
}

type preferenceChangeMailer struct {
	mockMailer
	change func()
}

func (m *preferenceChangeMailer) Send(to, subject, body string) error {
	if len(m.calls) == 0 {
		m.change()
	}
	return m.mockMailer.Send(to, subject, body)
}

func TestReminderDeliveryDuringChannelRebuild(t *testing.T) {
	for _, change := range []string{"reactivate", "later_today", "edit_date", "delete"} {
		t.Run(change, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
				id := decemberBirthdayReminder(t, ctx)
				ch := reminderChannelForTest(t, ctx)
				if err := ctx.db.Model(&ch).Update("verified_at", time.Now()).Error; err != nil {
					t.Fatal(err)
				}
				want := "2027-12-19 09:00"
				m := &preferenceChangeMailer{change: func() {
					svc := NewNotificationService(ctx.db)
					switch change {
					case "reactivate":
						for _, enabled := range []bool{false, true} {
							if got, err := svc.Toggle(ch.ID, ctx.userID); err != nil || got.Active != enabled {
								t.Fatalf("channel active=%t: %+v %v", enabled, got, err)
							}
						}
					case "later_today":
						want = "2027-12-19 18:00"
						if _, err := svc.Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "18:00"}); err != nil {
							t.Fatal(err)
						}
					case "delete":
						if err := NewReminderService(ctx.db).Delete(id, ctx.contactID, ctx.vaultID); err != nil {
							t.Fatal(err)
						}
					case "edit_date":
						want = "2026-12-20 09:00"
						if _, err := NewReminderService(ctx.db).Update(id, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{Label: "Visit", Type: "one_time", Year: new(2026), Month: new(12), Day: new(20)}); err != nil {
							t.Fatal(err)
						}
					}
				}}
				scheduler := NewReminderSchedulerService(ctx.db, m, nil)
				time.Sleep(61 * time.Minute)
				scheduler.ProcessDueReminders()
				if len(m.calls) != 1 || !strings.Contains(m.calls[0].Body, "2026-12-19") {
					t.Fatal(m.calls)
				}
				if change == "delete" {
					var count int64
					if err := ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ?", id).Count(&count).Error; err != nil || count != 0 {
						t.Fatalf("deleted reminder regained %d schedule rows: %v", count, err)
					}
					return
				}
				var history []models.ContactReminderScheduled
				if err := ctx.db.Where("contact_reminder_id = ? AND triggered_at IS NOT NULL", id).Find(&history).Error; err != nil || len(history) != 1 || ptrToStr(history[0].StartDate) != "2026-12-19" {
					t.Errorf("missing original local delivery: %+v %v", history, err)
				}
				pending := onlyPendingReminder(t, ctx, id)
				if got := pending.ScheduledAt.UTC().Format("2006-01-02 15:04"); got != want {
					t.Errorf("pending %s, want %s", got, want)
				}
				target, err := time.Parse("2006-01-02 15:04", want)
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(target.Sub(time.Now()))
				scheduler.ProcessDueReminders()
				if len(m.calls) != 2 || !strings.Contains(m.calls[1].Body, want[:10]) {
					t.Errorf("deliveries %+v", m.calls)
				}
			})
		})
	}
}

func TestReminderLegacyBirthdayAcrossDateline(t *testing.T) {
	for _, migration := range []string{"before_move", "after_move", "on_rebuild"} {
		t.Run(migration, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-18 18:00", func(t *testing.T) {
				prefs := NewPreferenceService(ctx.db)
				if err := prefs.UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: "Pacific/Kiritimati"}); err != nil {
					t.Fatal(err)
				}
				id := decemberBirthdayReminder(t, ctx)
				m := &mockMailer{}
				s := NewReminderSchedulerService(ctx.db, m, nil)
				time.Sleep(61 * time.Minute)
				s.ProcessDueReminders()
				if len(m.calls) != 1 || !strings.Contains(m.calls[0].Body, "2026-12-19") {
					t.Fatal(m.calls)
				}
				if err := ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ?", id).UpdateColumn("start_date", nil).Error; err != nil {
					t.Fatal(err)
				}
				if migration == "after_move" {
					if err := ctx.db.Model(&models.User{}).Where("id = ?", ctx.userID).Update("timezone", "Pacific/Pago_Pago").Error; err != nil {
						t.Fatal(err)
					}
				}
				if migration != "on_rebuild" {
					for range 2 {
						BackfillImportantDateReminderSchedules(ctx.db)
					}
					var past models.ContactReminderScheduled
					if err := ctx.db.First(&past, "contact_reminder_id = ? AND triggered_at IS NOT NULL", id).Error; err != nil || ptrToStr(past.StartDate) != "2026-12-19" {
						t.Errorf("history=%v err=%v", past.StartDate, err)
					}
				}
				if err := prefs.UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: "Pacific/Honolulu"}); err != nil {
					t.Fatal(err)
				}
				if got := onlyPendingReminder(t, ctx, id).ScheduledAt.UTC().Format("2006-01-02 15:04"); got != "2027-12-19 19:00" {
					t.Errorf("next %s", got)
				}
				time.Sleep(24 * time.Hour)
				s.ProcessDueReminders()
				if len(m.calls) != 1 {
					t.Fatalf("duplicate birthday: %+v", m.calls)
				}
			})
		})
	}
}

func TestVaultReminderRetryDoesNotHideEveningDelivery(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
		evening := addEveningChannel(t, ctx)
		id := decemberBirthdayReminder(t, ctx)
		m := &mockMailer{sendErr: errors.New("mail offline")}
		s := NewReminderSchedulerService(ctx.db, m, nil)
		time.Sleep(time.Hour)
		s.ProcessDueReminders()
		if len(m.calls) != 1 || m.calls[0].To == evening.Content {
			t.Fatal(m.calls)
		}
		time.Sleep(3 * time.Hour)
		items, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
		if err != nil || len(items) != 1 || items[0].ID != id || ptrToStr(items[0].NextOccurrence) != "2026-12-19" {
			t.Errorf("dashboard at noon: %+v %v", items, err)
		}
		m.sendErr = nil
		time.Sleep(6 * time.Hour)
		s.ProcessDueReminders()
		if len(m.calls) != 3 || m.calls[1].To == m.calls[2].To || (m.calls[1].To != evening.Content && m.calls[2].To != evening.Content) {
			t.Fatalf("expected retry and evening delivery: %+v", m.calls)
		}
	})
}

func TestYearlessOneTimeReminderKeepsOccurrence(t *testing.T) {
	for _, change := range []string{"earlier_time", "resume", "two_channels", "rename_then_move"} {
		t.Run(change, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-19 12:00", func(t *testing.T) {
				ch := reminderChannelForTest(t, ctx)
				channels := NewNotificationService(ctx.db)
				clock := func(value string) {
					t.Helper()
					if _, err := channels.Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: value}); err != nil {
						t.Fatal(err)
					}
				}
				toggle := func() {
					t.Helper()
					if _, err := channels.Toggle(ch.ID, ctx.userID); err != nil {
						t.Fatal(err)
					}
				}
				switch change {
				case "earlier_time":
					clock("18:00")
				case "resume", "rename_then_move":
					if err := ctx.db.Model(&ch).Update("verified_at", time.Now()).Error; err != nil {
						t.Fatal(err)
					}
					toggle()
				case "two_channels":
					addEveningChannel(t, ctx)
				}
				svc := NewReminderService(ctx.db)
				r, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Visit", Type: "one_time", Month: new(12), Day: new(19)})
				if err != nil {
					t.Fatal(err)
				}
				check := func() {
					t.Helper()
					event := exportedReminder(t, ctx, r.ID)
					if start := event.Get(ical.PropDateTimeStart); start == nil || start.Value != "20261219" || event.Get(ical.PropRecurrenceRule) != nil || event.Get(ical.PropRecurrenceDates) != nil {
						t.Errorf("unexpected ICS %v", event)
					}
					for year, want := range map[int]int{2026: 1, 2027: 0} {
						cal, err := NewCalendarService(ctx.db).GetCalendarDay(ctx.vaultID, ctx.userID, year, 12, 19, "en")
						if err != nil || len(cal.Reminders) != want {
							t.Errorf("calendar %d: %+v %v", year, cal, err)
						}
					}
				}
				check()
				m := &mockMailer{}
				s := NewReminderSchedulerService(ctx.db, m, nil)
				switch change {
				case "earlier_time":
					clock("09:00")
					s.ProcessDueReminders()
					if len(m.calls) != 1 || m.calls[0].To != ch.Content {
						t.Errorf("after moving earlier: %+v", m.calls)
					}
				case "resume":
					time.Sleep(72 * time.Hour)
					toggle()
				case "two_channels":
					time.Sleep(6 * time.Hour)
					s.ProcessDueReminders()
					if len(m.calls) != 2 || m.calls[0].To == m.calls[1].To {
						t.Errorf("expected both channels today: %+v", m.calls)
					}
				case "rename_then_move":
					time.Sleep(366 * 24 * time.Hour)
					req := dto.UpdateReminderRequest{Label: "Renamed", Type: r.Type, Month: r.Month, Day: r.Day}
					if _, err := svc.Update(r.ID, ctx.contactID, ctx.vaultID, req); err != nil {
						t.Fatal(err)
					}
					check()
					req.Day = new(22)
					if _, err := svc.Update(r.ID, ctx.contactID, ctx.vaultID, req); err != nil {
						t.Fatal(err)
					}
					toggle()
					checkOnlyReminderDay(t, ctx, r.ID, "2027-12-22")
					return
				}
				check()
				time.Sleep(365 * 24 * time.Hour)
				s.ProcessDueReminders()
				want := map[string]int{"earlier_time": 1, "two_channels": 2, "resume": 0}[change]
				if len(m.calls) != want {
					t.Errorf("after a year: got %d deliveries, want %d", len(m.calls), want)
				}
				for _, call := range m.calls {
					if !strings.Contains(call.Body, "2026-12-19") {
						t.Errorf("one-off rolled into next year: %s", call.Body)
					}
				}
				check()
			})
		})
	}
}

// A matching month and day in an older series is not a delivery of the
// newly selected one-off. A second edit the same day must still deduplicate.
func TestYearlessReminderReusesMonthDayInAnotherYear(t *testing.T) {
	for _, kind := range []string{"recurring_year", "one_time"} {
		t.Run(kind, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
				svc := NewReminderService(ctx.db)
				r, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
					Label: "Visit", Type: kind, Month: new(12), Day: new(19),
				})
				if err != nil {
					t.Fatal(err)
				}
				m := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, m, nil)
				time.Sleep(time.Hour)
				scheduler.ProcessDueReminders()
				if len(m.calls) != 1 {
					t.Fatal(m.calls)
				}
				time.Sleep(364 * 24 * time.Hour)
				edit := func(day int) {
					t.Helper()
					if _, err := svc.Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{
						Label: "New visit", Type: "one_time", Month: new(12), Day: &day,
					}); err != nil {
						t.Fatal(err)
					}
				}
				if kind == "one_time" {
					edit(20)
				}
				edit(19)
				checkOnlyReminderDay(t, ctx, r.ID, "2027-12-19")
				time.Sleep(24 * time.Hour)
				scheduler.ProcessDueReminders()
				edit(19)
				scheduler.ProcessDueReminders()
				if len(m.calls) != 2 || !strings.Contains(m.calls[1].Body, "2027-12-19") {
					t.Fatalf("expected one delivery in each year: %+v", m.calls)
				}
			})
		})
	}
}

func TestReminderLegacyYearlessPendingAcrossChannels(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
		ch := addEveningChannel(t, ctx)
		svc := NewReminderService(ctx.db)
		r, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
			Label: "Visit", Type: "one_time", Month: new(12), Day: new(19),
		})
		if err != nil {
			t.Fatal(err)
		}
		// Before date_changed_at an edit could be years after creation.
		// Only the recipient's old schedules can recover the selected year.
		if err := ctx.db.Model(&models.ContactReminder{}).Where("id = ?", r.ID).UpdateColumn("created_at", time.Now().AddDate(-3, 0, 0)).Error; err != nil {
			t.Fatal(err)
		}
		if err := ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ?", r.ID).UpdateColumn("start_date", nil).Error; err != nil {
			t.Fatal(err)
		}
		if err := ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ? AND user_notification_channel_id = ?", r.ID, ch.ID).
			UpdateColumn("scheduled_at", time.Date(2027, 12, 19, 18, 0, 0, 0, time.UTC)).Error; err != nil {
			t.Fatal(err)
		}
		for range 2 {
			BackfillImportantDateReminderSchedules(ctx.db)
		}
		checkOnlyReminderDay(t, ctx, r.ID, "2026-12-19")
		m := &mockMailer{}
		s := NewReminderSchedulerService(ctx.db, m, nil)
		time.Sleep(time.Hour)
		s.ProcessDueReminders()
		if len(m.calls) != 1 || !strings.Contains(m.calls[0].Body, "2026-12-19") {
			t.Fatalf("morning delivery: %+v", m.calls)
		}
		if next := onlyPendingReminder(t, ctx, r.ID); next.ScheduledAt.UTC().Format("2006-01-02 15:04") != "2026-12-19 18:00" {
			t.Errorf("evening schedule: %+v", next)
		}
		time.Sleep(9 * time.Hour)
		s.ProcessDueReminders()
		time.Sleep(365 * 24 * time.Hour)
		s.ProcessDueReminders()
		if len(m.calls) != 2 || !strings.Contains(m.calls[1].Body, "2026-12-19") {
			t.Fatalf("both channels must fire on the same date: %+v", m.calls)
		}
	})
}

func TestNotificationDeleteWithReminderHistory(t *testing.T) {
	for _, order := range []string{"channel_first", "reminder_first"} {
		t.Run(order, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			db := ctx.db
			for name, model := range map[string]any{"UserNotificationChannel": &models.ContactReminderScheduled{}, "UserNotificationSent": &models.UserNotificationChannel{}} {
				if err := db.Migrator().CreateConstraint(model, name); err != nil {
					t.Fatal(err)
				}
				if !db.Migrator().HasConstraint(model, name) {
					t.Fatalf("missing constraint %s", name)
				}
			}
			if db.Dialector.Name() == "sqlite" {
				if err := db.Exec("PRAGMA foreign_keys = ON").Error; err != nil {
					t.Fatal(err)
				}
			}
			ch := reminderChannelForTest(t, ctx)
			other := addEveningChannel(t, ctx)
			atReminderTime(t, "2028-06-02 08:00", func(t *testing.T) {
				svc := NewReminderService(db)
				r, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Visit", Type: "recurring_week", Day: new(2), Month: new(6)})
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(11 * time.Hour)
				mail := &mockMailer{}
				scheduler := NewReminderSchedulerService(db, mail, nil)
				scheduler.ProcessDueReminders()
				if len(mail.calls) != 2 {
					t.Fatalf("before deletion: %v", mail.calls)
				}
				schedules := int64(2)
				if order == "reminder_first" {
					if err := svc.Delete(r.ID, ctx.contactID, ctx.vaultID); err != nil {
						t.Fatal(err)
					}
					schedules = 0
				}
				check := func(id uint, pendingAndSent, logs int64) {
					t.Helper()
					for model, want := range map[any]int64{&models.ContactReminderScheduled{}: pendingAndSent, &models.UserNotificationSent{}: logs} {
						var got int64
						if err := db.Model(model).Where("user_notification_channel_id = ?", id).Count(&got).Error; err != nil || got != want {
							t.Fatalf("channel %d %T: got %d want %d, %v", id, model, got, want, err)
						}
					}
				}
				check(ch.ID, schedules, 1)
				notifications := NewNotificationService(db)
				if err := notifications.Delete(ch.ID, ctx.userID); err != nil {
					t.Fatal(err)
				}
				if err := notifications.Delete(ch.ID, ctx.userID); !errors.Is(err, ErrNotificationChannelNotFound) {
					t.Fatalf("second delete: %v", err)
				}
				check(ch.ID, 0, 0)
				check(other.ID, schedules, 1)
				time.Sleep(7 * 24 * time.Hour)
				scheduler.ProcessDueReminders()
				if order == "channel_first" && (len(mail.calls) != 3 || mail.calls[2].To != other.Content) {
					t.Fatalf("remaining channel: %v", mail.calls)
				}
			})
		})
	}
}

func TestReminderChannelDeletedDuringSend(t *testing.T) {
	for _, kind := range []string{"success", "failure", "test_message"} {
		t.Run(kind, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			ch := reminderChannelForTest(t, ctx)
			channels := NewNotificationService(ctx.db)
			m := &preferenceChangeMailer{change: func() {
				if err := channels.Delete(ch.ID, ctx.userID); err != nil {
					t.Fatal(err)
				}
			}}
			if kind == "failure" {
				m.sendErr = errors.New("failed")
			}
			atReminderTime(t, "2028-06-02 08:00", func(t *testing.T) {
				if _, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Visit", Type: "recurring_week", Month: new(6), Day: new(2)}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(61 * time.Minute)
				if kind == "test_message" {
					channels.SetMailer(m)
					if err := channels.SendTest(ch.ID, ctx.userID); !errors.Is(err, ErrNotificationChannelNotFound) {
						t.Fatalf("test after deletion: %v", err)
					}
				} else {
					NewReminderSchedulerService(ctx.db, m, nil).ProcessDueReminders()
				}
				if len(m.calls) != 1 {
					t.Fatalf("sends: %v", m.calls)
				}
				for _, model := range []any{&models.ContactReminderScheduled{}, &models.UserNotificationSent{}} {
					var n int64
					if err := ctx.db.Model(model).Where("user_notification_channel_id = ?", ch.ID).Count(&n).Error; err != nil || n != 0 {
						t.Fatalf("orphan %T: %d %v", model, n, err)
					}
				}
			})
		})
	}
}

func pendingRetryAndSuccessor(t *testing.T, ctx importantDateTestCtx, id uint) (models.ContactReminderScheduled, models.ContactReminderScheduled) {
	t.Helper()
	var rows []models.ContactReminderScheduled
	if err := ctx.db.Where("contact_reminder_id = ? AND triggered_at IS NULL", id).Order("scheduled_at").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].ScheduledAt.After(time.Now()) || !rows[1].ScheduledAt.After(time.Now()) ||
		rows[0].UserNotificationChannelID != rows[1].UserNotificationChannelID {
		t.Fatalf("want one due retry and one future delivery on the same channel, got %+v", rows)
	}
	return rows[0], rows[1]
}

// A migrated series can have a failed delivery and its successor on the
// same channel. Rebuilding the latter must preserve the former and vice versa.
func TestReminderRetryAndSuccessor(t *testing.T) {
	for _, tc := range []struct {
		action string
		offset time.Duration
	}{
		{"preferred_time", -15 * time.Minute},
		{"timezone", -time.Hour},
		{"move", 0},
		{"bulk_move", 0},
		{"equivalent_timezone", 0},
	} {
		t.Run(tc.action, func(t *testing.T) {
			move, contact, source, target, user := setupContactMoveTest(t)
			ctx := importantDateTestCtx{db: move.db, vaultID: source, contactID: contact, userID: user}
			prefs := NewPreferenceService(ctx.db)
			if err := prefs.UpdateTimezone(user, dto.UpdateTimezoneRequest{Timezone: "Asia/Tokyo"}); err != nil {
				t.Fatal(err)
			}
			ch := reminderChannelForTest(t, ctx)
			atReminderTime(t, "2026-05-31 23:59", func(t *testing.T) {
				r, err := NewReminderService(ctx.db).Create(contact, source, dto.CreateReminderRequest{
					Label: "Visit", Type: "recurring_week", Year: new(2026), Month: new(6), Day: new(1),
				})
				if err != nil {
					t.Fatal(err)
				}
				retry := onlyPendingReminder(t, ctx, r.ID)
				time.Sleep(31 * time.Minute)
				failed := &mockMailer{sendErr: errors.New("offline")}
				NewReminderSchedulerService(ctx.db, failed, nil).ProcessDueReminders()
				if len(failed.calls) != 1 || reminderChannelForTest(t, ctx).Fails != 1 {
					t.Fatal("expected one failed delivery")
				}

				// Older versions could leave next week's row without a local day.
				next := time.Date(2026, 6, 8, 0, 0, 0, 0, time.UTC)
				legacy := models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: next}
				if err := ctx.db.Create(&legacy).Error; err != nil {
					t.Fatal(err)
				}
				BackfillImportantDateReminderSchedules(ctx.db)
				check := func(want time.Time) uint {
					t.Helper()
					items, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, user)
					if err != nil || len(items) != 1 || items[0].ID != r.ID || ptrToStr(items[0].NextOccurrence) != "2026-06-08" {
						t.Errorf("dashboard missing June 8: %+v, %v", items, err)
					}
					due, future := pendingRetryAndSuccessor(t, ctx, r.ID)
					if due.ID != retry.ID || !due.ScheduledAt.Equal(retry.ScheduledAt) || ptrToStr(due.StartDate) != "2026-06-01" ||
						ptrToStr(future.StartDate) != "2026-06-08" || future.UserNotificationChannelID != ch.ID || !future.ScheduledAt.Equal(want) {
						t.Fatalf("want retry %d and successor at %v, got %+v, %+v", retry.ID, want, due, future)
					}
					return future.ID
				}
				if check(next) != legacy.ID {
					t.Fatal("backfill replaced valid successor")
				}
				switch tc.action {
				case "preferred_time":
					_, err = NewNotificationService(ctx.db).Update(ch.ID, user, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "08:45"})
				case "timezone":
					err = prefs.UpdateTimezone(user, dto.UpdateTimezoneRequest{Timezone: "Australia/Brisbane"})
				case "equivalent_timezone":
					err = prefs.UpdateTimezone(user, dto.UpdateTimezoneRequest{Timezone: "Asia/Seoul"})
				case "move":
					_, err = move.Move(contact, source, target, user)
					ctx.vaultID = target
				case "bulk_move":
					_, err = move.MoveMany([]string{contact}, source, target, user)
					ctx.vaultID = target
				}
				if err != nil {
					t.Fatal(err)
				}
				next = next.Add(tc.offset)
				successorID := check(next)
				if tc.action == "equivalent_timezone" && successorID != legacy.ID {
					t.Fatal("unchanged successor replaced")
				}

				mail := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
				scan := func(count int, day string) {
					t.Helper()
					for range 2 {
						scheduler.ProcessDueReminders()
					}
					if len(mail.calls) != count || mail.calls[count-1].To != ch.Content || !strings.Contains(mail.calls[count-1].Body, day) {
						t.Fatalf("expected one delivery for %s, got %+v", day, mail.calls)
					}
				}
				scan(1, "2026-06-01")
				if pending := onlyPendingReminder(t, ctx, r.ID); pending.ID != successorID || !pending.ScheduledAt.Equal(next) {
					t.Fatalf("retry replaced successor: %+v", pending)
				}
				time.Sleep(next.Sub(time.Now()))
				scan(2, "2026-06-08")
				if pending := onlyPendingReminder(t, ctx, r.ID); !pending.ScheduledAt.Equal(next.AddDate(0, 0, 7)) || ptrToStr(pending.StartDate) != "2026-06-15" {
					t.Fatalf("unexpected following week: %+v", pending)
				}
			})
		})
	}
}

func TestReminderRetryAfterMidnight(t *testing.T) {
	for _, tc := range []struct {
		name, kind         string
		fail, changeZone   bool
		editBeforeMidnight bool
	}{
		{name: "unscanned", kind: "one_time"},
		{name: "retry", kind: "one_time", fail: true},
		{name: "before_midnight", kind: "one_time", fail: true, editBeforeMidnight: true},
		{name: "weekly", kind: "recurring_week", fail: true},
		{name: "weekly_after_timezone_change", kind: "recurring_week", fail: true, changeZone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2028-06-02 23:57", func(t *testing.T) {
				ch := reminderChannelForTest(t, ctx)
				setTime := func(clock string) {
					t.Helper()
					_, err := NewNotificationService(ctx.db).Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: clock})
					if err != nil {
						t.Fatal(err)
					}
				}
				setTime("23:59")
				r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
					Label: "Visit", Type: tc.kind, Year: new(2028), Month: new(6), Day: new(2),
				})
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(2 * time.Minute)
				before := onlyPendingReminder(t, ctx, r.ID)
				if !before.ScheduledAt.Equal(time.Now()) {
					t.Fatalf("expected due now, got %v", before.ScheduledAt)
				}
				if tc.fail {
					failed := &mockMailer{sendErr: errors.New("offline")}
					NewReminderSchedulerService(ctx.db, failed, nil).ProcessDueReminders()
					if len(failed.calls) != 1 || reminderChannelForTest(t, ctx).Fails != 1 {
						t.Fatalf("expected one failed attempt: %v", failed.calls)
					}
				}
				if tc.editBeforeMidnight {
					setTime("23:58")
				}
				time.Sleep(time.Minute)
				if !tc.editBeforeMidnight {
					setTime("23:58")
				}
				if tc.changeZone {
					if err := NewPreferenceService(ctx.db).UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: "Asia/Shanghai"}); err != nil {
						t.Fatal(err)
					}
				}
				want := time.Date(2028, 6, 9, 23, 58, 0, 0, time.UTC)
				if tc.changeZone {
					want = want.Add(-8 * time.Hour)
				}
				var pending, successor models.ContactReminderScheduled
				if tc.kind == "one_time" {
					pending = onlyPendingReminder(t, ctx, r.ID)
				} else {
					pending, successor = pendingRetryAndSuccessor(t, ctx, r.ID)
					if !successor.ScheduledAt.Equal(want) || ptrToStr(successor.StartDate) != "2028-06-09" {
						t.Fatalf("successor before retry %+v, want %v", successor, want)
					}
				}
				if pending.ID != before.ID || ptrToStr(pending.StartDate) != "2028-06-02" || pending.ScheduledAt.After(time.Now()) {
					t.Errorf("lost original due occurrence: %+v", pending)
				}
				mail := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
				scheduler.ProcessDueReminders()
				scheduler.ProcessDueReminders()
				if len(mail.calls) != 1 || mail.calls[0].To != ch.Content || !strings.Contains(mail.calls[0].Body, "2028-06-02") || reminderChannelForTest(t, ctx).Fails != 0 {
					t.Fatalf("expected just the June 2 delivery: %v", mail.calls)
				}
				if tc.kind == "one_time" {
					time.Sleep(366 * 24 * time.Hour)
					scheduler.ProcessDueReminders()
					if len(mail.calls) != 1 {
						t.Fatalf("repeated one-off: %v", mail.calls)
					}
					return
				}
				next := onlyPendingReminder(t, ctx, r.ID)
				if next.ID != successor.ID || !next.ScheduledAt.Equal(want) || ptrToStr(next.StartDate) != "2028-06-09" {
					t.Fatalf("next delivery %+v, want %v", next, want)
				}
				time.Sleep(want.Sub(time.Now()))
				scheduler.ProcessDueReminders()
				if len(mail.calls) != 2 || !strings.Contains(mail.calls[1].Body, "2028-06-09") {
					t.Errorf("missing next delivery: %v", mail.calls)
				}
			})
		})
	}
}

func TestReminderDeliveryDuringTargetEdit(t *testing.T) {
	for _, tc := range []struct {
		name, kind, destination string
		success, labelOnly      bool
		wantFails               int
	}{
		{name: "verified_email", kind: "email", destination: "replacement@example.test"},
		{name: "webhook_retry", kind: "webhook", destination: "https://new.example.test/hook"},
		{name: "old_success", kind: "webhook", destination: "https://new.example.test/hook", success: true, wantFails: 1},
		{name: "success_during_verification", kind: "email", destination: "replacement@example.test", success: true, wantFails: 1},
		{name: "same_target", kind: "webhook", labelOnly: true, wantFails: maxChannelFails},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			ch := reminderChannelForTest(t, ctx)
			if tc.kind == "webhook" {
				ch.Content = "https://original.example.test/hook"
			}
			if err := ctx.db.Model(&ch).Updates(map[string]any{
				"type": tc.kind, "content": ch.Content, "fails": maxChannelFails - 1,
			}).Error; err != nil {
				t.Fatal(err)
			}
			destination := tc.destination
			if tc.labelOnly {
				destination = ch.Content
			}
			atReminderTime(t, "2028-06-02 08:00", func(t *testing.T) {
				if _, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
					Label: "Visit", Type: "recurring_week", Month: new(6), Day: new(2),
				}); err != nil {
					t.Fatal(err)
				}
				// Commit the edit after dispatch but before the provider returns.
				transport := &preferenceChangeMailer{change: func() {
					svc := NewNotificationService(ctx.db)
					if _, err := svc.Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{
						Label: "Work", Content: destination, PreferredTime: "09:00",
					}); err != nil {
						t.Fatal(err)
					}
					edited := reminderChannelForTest(t, ctx)
					if !tc.labelOnly && edited.Fails != 0 {
						t.Errorf("new address inherited %d failures", edited.Fails)
					}
					if tc.kind == "email" {
						if edited.Active || edited.VerificationToken == nil {
							t.Fatal("expected replacement address to require verification")
						}
						if err := svc.Verify(ch.ID, ctx.userID, *edited.VerificationToken); err != nil {
							t.Fatal(err)
						}
					}
					if tc.success {
						// Another delivery has already failed at the new address.
						if err := ctx.db.Model(&edited).Update("fails", 1).Error; err != nil {
							t.Fatal(err)
						}
					}
				}}
				if !tc.success {
					transport.sendErr = errors.New("original target unavailable")
				}
				scheduler := NewReminderSchedulerService(ctx.db, transport, transport)
				time.Sleep(time.Hour)
				scheduler.ProcessDueReminders()
				if len(transport.calls) != 1 || transport.calls[0].To != ch.Content {
					t.Fatalf("original delivery: %+v", transport.calls)
				}
				var sent []models.UserNotificationSent
				if err := ctx.db.Where("user_notification_channel_id = ?", ch.ID).Find(&sent).Error; err != nil {
					t.Fatal(err)
				}
				if len(sent) != 1 || sent[0].SubjectLine != transport.calls[0].Subject || ptrToStr(sent[0].Payload) != transport.calls[0].Body ||
					(tc.success && sent[0].Error != nil) || (!tc.success && ptrToStr(sent[0].Error) != transport.sendErr.Error()) {
					t.Fatalf("original delivery log: %+v", sent)
				}
				current := reminderChannelForTest(t, ctx)
				wantActive := tc.wantFails < maxChannelFails
				if current.Content != destination || current.Active != wantActive || current.Fails != tc.wantFails {
					t.Errorf("destination=%q active=%t failures=%d, want %q/%t/%d", current.Content, current.Active, current.Fails, destination, wantActive, tc.wantFails)
				}
				transport.sendErr = nil
				time.Sleep(time.Minute)
				scheduler.ProcessDueReminders()
				if !wantActive {
					if len(transport.calls) != 1 {
						t.Fatal("disabled target retried")
					}
					return
				}
				if tc.success || tc.kind == "email" {
					if len(transport.calls) != 1 {
						t.Fatal("consumed or reverified schedule retried")
					}
					time.Sleep(7*24*time.Hour - time.Minute)
					scheduler.ProcessDueReminders()
				}
				scheduler.ProcessDueReminders()
				if len(transport.calls) != 2 || transport.calls[1].To != destination || reminderChannelForTest(t, ctx).Fails != 0 {
					t.Fatalf("expected exactly one successful delivery to replacement: %+v", transport.calls)
				}
				var history []models.UserNotificationSent
				if err := ctx.db.Where("user_notification_channel_id = ?", ch.ID).Order("id").Find(&history).Error; err != nil {
					t.Fatal(err)
				}
				if len(history) != 2 || history[0].ID != sent[0].ID || history[1].Error != nil {
					t.Fatalf("expected original log followed by a success: %+v", history)
				}
			})
		})
	}
}

func TestReminderPendingAcrossDateline(t *testing.T) {
	for _, kind := range []string{"one_time", "birthday"} {
		for _, zone := range []string{"Pacific/Honolulu", "UTC", "Pacific/Kiritimati"} {
			t.Run(kind+"/"+zone, func(t *testing.T) {
				ctx := setupImportantDateTest(t)
				atReminderTime(t, "2026-12-19 18:00", func(t *testing.T) {
					change := func(name string) {
						t.Helper()
						if err := NewPreferenceService(ctx.db).UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: name}); err != nil {
							t.Fatal(err)
						}
					}
					change("Pacific/Honolulu")
					ch := reminderChannelForTest(t, ctx)
					var id uint
					if kind == "birthday" {
						id = decemberBirthdayReminder(t, ctx)
					} else {
						r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
							Label: "Visit", Type: kind, Year: new(2026), Month: new(12), Day: new(19),
						})
						if err != nil {
							t.Fatal(err)
						}
						id = r.ID
					}
					due := onlyPendingReminder(t, ctx, id)
					if !due.ScheduledAt.Equal(time.Now().Add(time.Hour)) {
						t.Fatal(due.ScheduledAt)
					}
					change(zone)
					m := &mockMailer{}
					s := NewReminderSchedulerService(ctx.db, m, nil)
					s.ProcessDueReminders()
					if zone == "Pacific/Honolulu" {
						if len(m.calls) != 0 {
							t.Fatal("premature delivery")
						}
						time.Sleep(time.Hour)
					}
					s.ProcessDueReminders()
					if len(m.calls) != 1 || m.calls[0].To != ch.Content || !strings.Contains(m.calls[0].Body, "2026-12-19") {
						t.Fatalf("expected original occurrence once, got %+v", m.calls)
					}
					// Returning to the earlier zone must not create another copy.
					change("Pacific/Honolulu")
					time.Sleep(2 * time.Hour)
					s.ProcessDueReminders()
					if len(m.calls) != 1 {
						t.Fatal("duplicate delivery after return", m.calls)
					}
					if kind == "birthday" {
						if got := onlyPendingReminder(t, ctx, id).ScheduledAt.UTC().Format("2006-01-02 15:04"); got != "2027-12-19 19:00" {
							t.Fatalf("next birthday %s", got)
						}
					}
				})
			})
		}
	}
}

func TestReminderDatelineNewChannelStartsInFuture(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2026-12-19 18:00", func(t *testing.T) {
		prefs := NewPreferenceService(ctx.db)
		if err := prefs.UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: "Pacific/Honolulu"}); err != nil {
			t.Fatal(err)
		}
		ch := reminderChannelForTest(t, ctx)
		id := decemberBirthdayReminder(t, ctx)
		// A channel with no pending delivery gains no right to yesterday's mail.
		newChannel := addEveningChannel(t, ctx)
		if _, err := prefs.UpdateAll(ctx.userID, dto.UpdatePreferencesRequest{Timezone: "Pacific/Kiritimati"}); err != nil {
			t.Fatal(err)
		}
		m := &mockMailer{}
		s := NewReminderSchedulerService(ctx.db, m, nil)
		s.ProcessDueReminders()
		s.ProcessDueReminders()
		if len(m.calls) != 1 || m.calls[0].To != ch.Content {
			t.Fatalf("expected only existing channel, got %+v", m.calls)
		}
		var row models.ContactReminderScheduled
		if err := ctx.db.First(&row, "contact_reminder_id = ? AND user_notification_channel_id = ? AND triggered_at IS NULL", id, newChannel.ID).Error; err != nil || ptrToStr(row.StartDate) != "2027-12-19" {
			t.Fatalf("new channel start: %+v %v", row, err)
		}
	})
}

func TestReminderDatelineNewRecipient(t *testing.T) {
	ctx := setupReminderAudienceTest(t)
	added := ctx.createVaultMember(t, "added@example.com")
	for id, address := range map[string]string{ctx.ownerID: "owner@example.com", added: "added@example.com"} {
		ch := models.UserNotificationChannel{UserID: &id, Type: "email", Content: address, Active: true, PreferredTime: new("09:00")}
		if err := ctx.db.Create(&ch).Error; err != nil {
			t.Fatal(err)
		}
	}
	atReminderTime(t, "2026-12-19 18:00", func(t *testing.T) {
		change := func(userID, zone string) {
			t.Helper()
			if err := NewPreferenceService(ctx.db).UpdateTimezone(userID, dto.UpdateTimezoneRequest{Timezone: zone}); err != nil {
				t.Fatal(err)
			}
		}
		change(ctx.ownerID, "Pacific/Honolulu")
		change(added, "Pacific/Kiritimati")
		r, err := ctx.service.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
			Label: "Visit", Type: "recurring_year", Year: new(2026), Month: new(12), Day: new(19),
			Audience: models.ReminderAudienceSelectedUsers, SelectedUserIDs: []string{ctx.ownerID},
		})
		if err != nil {
			t.Fatal(err)
		}
		change(ctx.ownerID, "Pacific/Kiritimati")
		if _, err := ctx.service.Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{
			Label: r.Label, Type: r.Type, Year: r.Year, Month: r.Month, Day: r.Day,
			Audience: new(models.ReminderAudienceSelectedUsers), SelectedUserIDs: &[]string{ctx.ownerID, added},
		}); err != nil {
			t.Fatal(err)
		}
		mail := &mockMailer{}
		scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
		scheduler.ProcessDueReminders()
		scheduler.ProcessDueReminders()
		if len(mail.calls) != 1 || mail.calls[0].To != "owner@example.com" {
			t.Fatalf("expected only the continuing recipient: %+v", mail.calls)
		}
		time.Sleep(365 * 24 * time.Hour)
		scheduler.ProcessDueReminders()
		scheduler.ProcessDueReminders()
		got := map[string]int{}
		for _, call := range mail.calls[1:] {
			got[call.To]++
		}
		if len(got) != 2 || got["owner@example.com"] != 1 || got["added@example.com"] != 1 {
			t.Fatalf("expected one delivery each next year: %v", got)
		}
	})
}

func TestReminderRetryAfterIntervalAndClockChange(t *testing.T) {
	for _, weekly := range []bool{false, true} {
		testReminderRetryEdits(t, weekly)
	}
}

func testReminderRetryEdits(t *testing.T, weekly bool) {
	req := dto.CreateReminderRequest{
		Label: "Visit", Type: "recurring_month", CalendarType: "lunar",
		OriginalYear: new(2025), OriginalMonth: new(1), OriginalDay: new(15),
	}
	first, next, following := "2025-02-12", "2025-04-12", "2025-06-12"
	if weekly {
		req = dto.CreateReminderRequest{Label: "Visit", Type: "recurring_week", Year: new(2025), Month: new(3), Day: new(5)}
		first, next, following = "2025-03-05", "2025-03-19", "2025-04-02"
	}
	for _, tc := range []struct {
		name, clock, order, state string
		hour                      int // UTC after the preference edit
	}{
		{"preferred_time", "time", "", "", 18},
		{"timezone", "zone", "", "", 13},
		{"both", "both", "", "", 22},
		{"due_time_then_zone", "both", "", "due", 22},
		{"due_time_then_interval", "time", "clock_first", "due", 18},
		{"due_zone_then_move", "zone", "move", "due", 13},
		{"delivered", "time", "", "delivered", 18},
		{"revoked", "time", "", "revoked", 18},
		{"unattempted_time_then_interval", "time", "clock_first", "unattempted", 18},
		{"time_then_interval", "time", "clock_first", "", 18},
		{"zone_then_interval", "zone", "clock_first", "", 13},
		{"interval_time_interval", "time", "repeat", "", 18},
		{"interval_zone_interval", "zone", "repeat", "", 13},
		{"time_then_move", "time", "move", "", 18},
		{"zone_then_move", "zone", "move", "", 13},
		{"time_then_bulk_move", "time", "bulk_move", "", 18},
		{"zone_then_bulk_move", "zone", "bulk_move", "", 13},
		{"delivered_then_move", "time", "move", "delivered", 18},
		{"revoked_then_move", "zone", "move", "revoked", 13},
	} {
		t.Run(req.Type+"/"+tc.name, func(t *testing.T) {
			move, contact, source, target, user := setupContactMoveTest(t)
			ctx := importantDateTestCtx{db: move.db, vaultID: source, contactID: contact, userID: user}
			ch := reminderChannelForTest(t, ctx)
			atReminderTime(t, first+" 08:00", func(t *testing.T) {
				svc := NewReminderService(ctx.db)
				r, err := svc.Create(ctx.contactID, ctx.vaultID, req)
				if err != nil {
					t.Fatal(err)
				}
				mail := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
				at := func(day string, hour int) time.Time {
					t.Helper()
					d, err := time.Parse(time.DateOnly, day)
					if err != nil {
						t.Fatal(err)
					}
					return d.Add(time.Duration(hour) * time.Hour)
				}
				checkPending := func(hour int, days ...string) {
					t.Helper()
					var rows []models.ContactReminderScheduled
					if err := ctx.db.Where("contact_reminder_id = ? AND triggered_at IS NULL", r.ID).Order("scheduled_at").Find(&rows).Error; err != nil {
						t.Fatal(err)
					}
					if len(rows) != len(days) {
						t.Fatalf("want pending %v at %d UTC, got %+v", days, hour, rows)
					}
					for i, day := range days {
						if rows[i].UserNotificationChannelID != ch.ID || ptrToStr(rows[i].StartDate) != day || !rows[i].ScheduledAt.Equal(at(day, hour)) {
							t.Fatalf("want channel %d on %s at %d UTC, got %+v", ch.ID, day, hour, rows[i])
						}
					}
				}
				deliver := func(day string, hour int) {
					t.Helper()
					before := len(mail.calls)
					time.Sleep(at(day, hour).Sub(time.Now()) - time.Minute)
					scheduler.ProcessDueReminders()
					if len(mail.calls) != before {
						t.Fatalf("early delivery on %s: %v", day, mail.calls)
					}
					time.Sleep(time.Minute)
					scheduler.ProcessDueReminders()
					scheduler.ProcessDueReminders()
					if len(mail.calls) != before+1 || mail.calls[before].To != ch.Content || !strings.Contains(mail.calls[before].Body, day) || reminderChannelForTest(t, ctx).Fails != 0 {
						t.Fatalf("want one successful delivery on %s, got %v", day, mail.calls)
					}
				}
				deliver(first, 9)
				const retry = "2025-03-12"
				checkPending(9, retry)
				switch tc.state {
				case "due":
					time.Sleep(at(retry, 9).Sub(time.Now()))
				case "unattempted":
					// An ordinary future projection must still follow the new interval.
					time.Sleep(at(retry, 8).Sub(time.Now()))
				case "delivered":
					deliver(retry, 9)
				default:
					mail.sendErr = errors.New("offline")
					time.Sleep(at(retry, 9).Sub(time.Now()))
					scheduler.ProcessDueReminders()
					if len(mail.calls) != 2 || reminderChannelForTest(t, ctx).Fails != 1 {
						t.Fatal("expected one failed March 12 attempt")
					}
					mail.sendErr = nil
				}
				time.Sleep(time.Minute)
				edit := dto.UpdateReminderRequest{
					Label: r.Label, Type: r.Type,
					Year: r.Year, Month: r.Month, Day: r.Day, CalendarType: r.CalendarType,
					OriginalYear: r.OriginalYear, OriginalMonth: r.OriginalMonth, OriginalDay: r.OriginalDay,
				}
				if tc.state == "revoked" {
					edit.Audience, edit.SelectedUserIDs = new(models.ReminderAudienceSelectedUsers), &[]string{}
				}
				changeInterval := func(interval int) {
					t.Helper()
					edit.FrequencyNumber = &interval
					if _, err := svc.Update(r.ID, ctx.contactID, ctx.vaultID, edit); err != nil {
						t.Fatal(err)
					}
				}
				if tc.order != "clock_first" {
					if tc.order == "repeat" {
						changeInterval(3)
					} else {
						changeInterval(2)
					}
				}
				days := []string{retry, next}
				switch tc.state {
				case "delivered", "unattempted":
					days = []string{next}
				case "revoked":
					days = nil
				}
				if tc.order != "clock_first" && tc.order != "repeat" {
					checkPending(9, days...)
				}
				if tc.state == "delivered" || tc.state == "revoked" {
					// Even a stale copy from an older scheduler must not give
					// this channel another attempt after success or removal.
					stale := models.ContactReminderScheduled{
						ContactReminderID: r.ID, UserNotificationChannelID: ch.ID,
						ScheduledAt: at(retry, 9), StartDate: new(retry), DueSince: new(at(retry, 9)),
					}
					if err := ctx.db.Create(&stale).Error; err != nil {
						t.Fatal(err)
					}
				}
				if tc.clock != "zone" {
					if _, err := NewNotificationService(ctx.db).Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "18:00"}); err != nil {
						t.Fatal(err)
					}
				}
				if tc.clock != "time" {
					if err := NewPreferenceService(ctx.db).UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: "America/New_York"}); err != nil {
						t.Fatal(err)
					}
				}
				if tc.order == "clock_first" || tc.order == "repeat" {
					changeInterval(2)
				}
				if tc.order == "move" || tc.order == "bulk_move" {
					if tc.order == "bulk_move" {
						_, err = move.MoveMany([]string{contact}, source, target, user)
					} else {
						_, err = move.Move(contact, source, target, user)
					}
					if err != nil {
						t.Fatal(err)
					}
					ctx.vaultID = target
				}
				BackfillImportantDateReminderSchedules(ctx.db)
				checkPending(tc.hour, days...)
				if tc.state == "revoked" {
					time.Sleep(at(next, tc.hour).Sub(time.Now()))
					scheduler.ProcessDueReminders()
					if len(mail.calls) != 2 {
						t.Fatal("revoked recipient received a delivery")
					}
					return
				}
				items, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
				if err != nil || len(items) != 1 || items[0].ID != r.ID || ptrToStr(items[0].NextOccurrence) != days[0] {
					t.Fatalf("dashboard expected %s, got %+v %v", days[0], items, err)
				}
				if tc.state == "" || tc.state == "due" {
					deliver(retry, tc.hour)
					checkPending(tc.hour, next)
				}
				deliver(next, tc.hour)
				checkPending(tc.hour, following)
			})
		})
	}
}

func TestVaultReminderWhileDeliveryOverdue(t *testing.T) {
	for _, tc := range []struct {
		name, kind, next string
		interval         int
		awaitingScan     bool
	}{
		{"weekly", "recurring_week", "2026-12-26", 1, false},
		{"fortnightly", "recurring_week", "2027-01-02", 2, false},
		{"monthly", "recurring_month", "2027-01-19", 1, false},
		{"yearly", "recurring_year", "2027-12-19", 1, false},
		{"birthday_retry", "", "2027-12-19", 0, false},
		{"birthday_before_scan", "", "2027-12-19", 0, true},
		{"one_time", "one_time", "", 1, false},
		{"last_year", "recurring_year", "9999-12-19", 7973, false},
		{"beyond_range", "recurring_year", "", 7974, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-19 08:59", func(t *testing.T) {
				var id uint
				if tc.kind == "" {
					id = decemberBirthdayReminder(t, ctx)
				} else {
					reminder, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
						Label: "Call", Type: tc.kind, Year: new(2026), Month: new(12), Day: new(19), FrequencyNumber: &tc.interval,
					})
					if err != nil {
						t.Fatal(err)
					}
					id = reminder.ID
				}
				check := func(want string) {
					t.Helper()
					items, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
					if err != nil || len(items) != 1 || items[0].ID != id {
						t.Fatalf("list: %+v, %v", items, err)
					}
					got := items[0].NextOccurrence
					if ptrToStr(got) != want || (want == "") != (got == nil) {
						t.Errorf("at %v next_occurrence = %q, want %q", time.Now(), ptrToStr(got), want)
					}
				}
				mail := &mockMailer{sendErr: errors.New("offline")}
				scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
				time.Sleep(time.Minute)
				check("2026-12-19") // The exact due instant is still upcoming.
				attempts := 0
				if !tc.awaitingScan {
					scheduler.ProcessDueReminders()
					attempts++
				}
				time.Sleep(time.Second)
				pending := onlyPendingReminder(t, ctx, id)
				if !pending.ScheduledAt.Before(time.Now()) || (pending.DueSince == nil) != tc.awaitingScan || len(mail.calls) != attempts {
					t.Fatalf("expected an overdue delivery, got %+v and %d attempts", pending, len(mail.calls))
				}
				check(tc.next)
				if tc.next != "" {
					next, err := time.Parse(time.DateOnly, tc.next)
					if err != nil {
						t.Fatal(err)
					}
					day, err := NewCalendarService(ctx.db).GetCalendarDay(ctx.vaultID, ctx.userID, next.Year(), int(next.Month()), next.Day(), "en")
					if err != nil || len(day.Reminders) != 1 || day.Reminders[0].ID != id || (tc.kind == "" && len(day.ImportantDates) != 1) {
						t.Fatalf("calendar on %s: %+v, %v", tc.next, day, err)
					}
				}
				after := onlyPendingReminder(t, ctx, id)
				if after.ID != pending.ID || !after.ScheduledAt.Equal(pending.ScheduledAt) || !after.UpdatedAt.Equal(pending.UpdatedAt) {
					t.Fatalf("reading the dashboard changed the pending delivery: %+v", after)
				}
				mail.sendErr = nil
				time.Sleep(59 * time.Second)
				scheduler.ProcessDueReminders()
				scheduler.ProcessDueReminders()
				if len(mail.calls) != attempts+1 || !strings.Contains(mail.calls[attempts].Body, "2026-12-19") {
					t.Fatalf("expected one successful original delivery, got %+v", mail.calls)
				}
				check(tc.next)
				if tc.next != "" {
					if got := onlyPendingReminder(t, ctx, id); ptrToStr(got.StartDate) != tc.next {
						t.Fatalf("unexpected successor: %+v", got)
					}
				}
			})
		})
	}
}

func TestVaultReminderOverdueAcrossIntervals(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2025-01-31 08:00", func(t *testing.T) {
		addEveningChannel(t, ctx)
		reminder, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
			Label: "Month end", Type: "recurring_month", Year: new(2025), Month: new(1), Day: new(31),
		})
		if err != nil {
			t.Fatal(err)
		}
		// Both January deliveries are still pending. February's morning
		// time has passed, but the evening channel still has a turn today.
		for _, tc := range []struct{ at, next string }{
			{"2025-02-28 12:00", "2025-02-28"},
			{"2025-02-28 18:01", "2025-03-31"},
			{"2025-04-30 08:00", "2025-04-30"},
		} {
			instant, err := time.Parse("2006-01-02 15:04", tc.at)
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(instant.Sub(time.Now()))
			items, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
			if err != nil || len(items) != 1 || items[0].ID != reminder.ID || ptrToStr(items[0].NextOccurrence) != tc.next {
				t.Errorf("at %s want %s, got %+v, %v", tc.at, tc.next, items, err)
			}
		}
	})
}

func TestReminderIntervalEditAtFirstCalendarDay(t *testing.T) {
	for _, attempt := range []string{"awaiting scan", "failed", "awaiting scan retimed twice", "failed retimed twice"} {
		t.Run(attempt, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-14 08:50", func(t *testing.T) {
				svc := NewReminderService(ctx.db)
				r, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
					Label: "Call", Type: "recurring_week", Year: new(1), Month: new(1), Day: new(1),
				})
				if err != nil {
					t.Fatal(err)
				}
				mail := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
				time.Sleep(10 * time.Minute)
				failed := 0
				if strings.HasPrefix(attempt, "failed") {
					mail.sendErr = errors.New("offline")
					scheduler.ProcessDueReminders()
					if len(mail.calls) != 1 || onlyPendingReminder(t, ctx, r.ID).DueSince == nil {
						t.Fatal("expected a retry after the first attempt")
					}
					failed++
					mail.sendErr = nil
				}
				time.Sleep(time.Minute)
				if _, err := svc.Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{
					Label: r.Label, Type: r.Type, Year: r.Year, Month: r.Month, Day: r.Day, FrequencyNumber: new(2),
				}); err != nil {
					t.Fatal(err)
				}

				if strings.HasSuffix(attempt, "retimed twice") {
					ch := reminderChannelForTest(t, ctx)
					for _, hour := range []string{"18:00", "19:00"} {
						if _, err := NewNotificationService(ctx.db).Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: hour}); err != nil {
							t.Fatal(err)
						}
					}
					time.Sleep(9*time.Hour + 58*time.Minute)
					scheduler.ProcessDueReminders()
					if len(mail.calls) != failed {
						t.Fatalf("delivery before 19:00: %+v", mail.calls)
					}
					time.Sleep(time.Minute)
				}
				// Dec 14 was already due. Only Dec 21 is on the new cadence.
				for _, want := range []struct {
					day, events, sent int
					next              string
				}{{14, 0, 1, "2026-12-21"}, {21, 1, 2, "2027-01-04"}, {28, 0, 2, "2027-01-04"}} {
					day, err := NewCalendarService(ctx.db).GetCalendarDay(ctx.vaultID, ctx.userID, 2026, 12, want.day, "en")
					if err != nil || len(day.Reminders) != want.events {
						t.Fatalf("Dec %d calendar: %+v, %v", want.day, day, err)
					}
					scheduler.ProcessDueReminders()
					scheduler.ProcessDueReminders()
					if len(mail.calls)-failed != want.sent {
						t.Fatalf("Dec %d: got %d successful sends, want %d", want.day, len(mail.calls)-failed, want.sent)
					}
					if got := onlyPendingReminder(t, ctx, r.ID); ptrToStr(got.StartDate) != want.next {
						t.Fatalf("Dec %d: next %v, want %s", want.day, got.ScheduledAt, want.next)
					}
					time.Sleep(7 * 24 * time.Hour)
				}
			})
		})
	}
}

func TestVaultReminderAfterDisablingDeliveredChannel(t *testing.T) {
	for _, scenario := range []string{"only channel", "legacy history", "evening pending", "delete", "disable then delete", "delete legacy history", "delete evening pending", "delete one time"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			ch := reminderChannelForTest(t, ctx)
			var user models.User
			if err := ctx.db.First(&user, "id = ?", ctx.userID).Error; err != nil {
				t.Fatal(err)
			}
			audience := reminderAudienceTestContext{db: ctx.db, vaultID: ctx.vaultID, accountID: user.AccountID}
			other := audience.createVaultMember(t, "second@example.com")
			atReminderTime(t, "2026-12-19 06:50", func(t *testing.T) {
				channels := NewNotificationService(ctx.db)
				if _, err := channels.Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "07:00"}); err != nil {
					t.Fatal(err)
				}
				want, sends := "2027-12-19", 1
				if strings.HasSuffix(scenario, "evening pending") {
					addEveningChannel(t, ctx)
					want, sends = "2026-12-19", 2
				}
				var id uint
				if scenario == "delete one time" {
					r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
						Label: "Visit", Type: "one_time", Year: new(2026), Month: new(12), Day: new(19),
					})
					if err != nil {
						t.Fatal(err)
					}
					id, want = r.ID, ""
				} else {
					id = decemberBirthdayReminder(t, ctx)
				}
				check := func(viewer, date string) {
					t.Helper()
					items, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, viewer)
					if err != nil || len(items) != 1 || items[0].ID != id {
						t.Fatalf("list: %+v, %v", items, err)
					}
					if got := ptrToStr(items[0].NextOccurrence); got != date {
						t.Errorf("at %v next_occurrence = %q, want %q", time.Now(), got, date)
					}
				}
				check(ctx.userID, "2026-12-19")
				time.Sleep(10 * time.Minute)
				mail := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
				scheduler.ProcessDueReminders()
				if len(mail.calls) != 1 || !strings.Contains(mail.calls[0].Body, "2026-12-19") {
					t.Fatalf("expected morning birthday notification, got %+v", mail.calls)
				}
				if strings.HasSuffix(scenario, "legacy history") {
					result := ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ? AND triggered_at IS NOT NULL", id).Update("start_date", nil)
					if result.Error != nil || result.RowsAffected != 1 {
						t.Fatalf("clearing legacy date: %v, rows=%d", result.Error, result.RowsAffected)
					}
				}
				time.Sleep(time.Hour)
				check(ctx.userID, want)
				if !strings.HasPrefix(scenario, "delete") {
					if updated, err := channels.Toggle(ch.ID, ctx.userID); err != nil || updated.Active {
						t.Fatalf("disable morning channel: %+v, %v", updated, err)
					}
					check(ctx.userID, want)
				}
				if strings.Contains(scenario, "delete") {
					if err := channels.Delete(ch.ID, ctx.userID); err != nil {
						t.Fatal(err)
					}
					assertRecipientCount(t, ctx.db, &models.UserNotificationChannel{}, "id", ch.ID, 0)
					for _, model := range []any{&models.ContactReminderScheduled{}, &models.UserNotificationSent{}} {
						assertRecipientCount(t, ctx.db, model, "user_notification_channel_id", ch.ID, 0)
					}
					check(ctx.userID, want)
				}
				check(other, "2026-12-19")
				time.Sleep(61 * time.Minute)
				check(ctx.userID, want)
				time.Sleep(9 * time.Hour)
				scheduler.ProcessDueReminders()
				if len(mail.calls) != sends {
					t.Fatalf("expected %d deliveries, got %+v", sends, mail.calls)
				}
				if scenario == "delete one time" {
					check(ctx.userID, "")
				} else {
					check(ctx.userID, "2027-12-19")
				}
			})
		})
	}
}

func TestVaultReminderDeliveryAcrossAudienceChanges(t *testing.T) {
	for _, tc := range []struct {
		name                                            string
		deleteFirst, disable, evening, move, duringSend bool
	}{
		{name: "exclude then delete"},
		{name: "delete during delivery", duringSend: true, deleteFirst: true},
		{name: "delete during delivery with evening channel", duringSend: true, deleteFirst: true, evening: true},
		{name: "exclude then disable and delete", disable: true},
		{name: "delete then exclude", deleteFirst: true},
		{name: "restore with evening channel", evening: true},
		{name: "delete while contact is in another vault", move: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			ch := reminderChannelForTest(t, ctx)
			var user models.User
			if err := ctx.db.First(&user, "id = ?", ctx.userID).Error; err != nil {
				t.Fatal(err)
			}
			audience := reminderAudienceTestContext{db: ctx.db, vaultID: ctx.vaultID, accountID: user.AccountID}
			other := audience.createVaultMember(t, "other@example.com")
			atReminderTime(t, "2026-12-19 06:50", func(t *testing.T) {
				channels := NewNotificationService(ctx.db)
				if _, err := channels.Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{
					Content: ch.Content, PreferredTime: "07:00",
				}); err != nil {
					t.Fatal(err)
				}
				if tc.evening {
					addEveningChannel(t, ctx)
				}
				id := decemberBirthdayReminder(t, ctx)
				svc := NewReminderService(ctx.db)
				birthdays, err := svc.List(ctx.contactID, ctx.vaultID)
				if err != nil || len(birthdays) != 1 || birthdays[0].ID != id {
					t.Fatalf("birthday reminder: %+v, %v", birthdays, err)
				}
				r := birthdays[0]
				var upcoming []uint
				for day := 20; day <= 24; day++ {
					item, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
						Label: "Visit", Type: "one_time", Year: new(2026), Month: new(12), Day: &day,
					})
					if err != nil {
						t.Fatal(err)
					}
					upcoming = append(upcoming, item.ID)
				}
				check := func(viewer string, today bool) {
					t.Helper()
					items, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, viewer)
					if err != nil || len(items) != len(upcoming)+1 {
						t.Fatalf("list: %+v, %v", items, err)
					}
					position, date := len(upcoming), "2027-12-19"
					if today {
						position, date = 0, "2026-12-19"
					}
					if got := items[position]; got.ID != id || ptrToStr(got.NextOccurrence) != date {
						t.Errorf("at %v want birthday at index %d on %s, got first %d (%s), last %d (%s)",
							time.Now(), position, date, items[0].ID, ptrToStr(items[0].NextOccurrence),
							items[len(upcoming)].ID, ptrToStr(items[len(upcoming)].NextOccurrence))
					}
					if !today {
						for i, want := range upcoming {
							if items[i].ID != want || items[i].NextOccurrence == nil {
								t.Errorf("dashboard item %d: got %d, want %d", i, items[i].ID, want)
								break
							}
						}
					}
				}
				changeAudience := func(mode string, users ...string) {
					t.Helper()
					updated, err := svc.Update(id, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{
						Label: r.Label, Type: r.Type, Year: r.Year, Month: r.Month, Day: r.Day,
						Audience: &mode, SelectedUserIDs: &users,
					})
					if err != nil || updated.Audience != mode {
						t.Fatalf("change audience to %s: %+v, %v", mode, updated, err)
					}
				}
				time.Sleep(10 * time.Minute)
				deleteChannel := func() {
					t.Helper()
					if err := channels.Delete(ch.ID, ctx.userID); err != nil {
						t.Fatal(err)
					}
				}
				mail := &preferenceChangeMailer{change: func() {
					if tc.duringSend {
						deleteChannel()
					}
				}}
				scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
				scheduler.ProcessDueReminders()
				if len(mail.calls) != 1 || !strings.Contains(mail.calls[0].Body, "2026-12-19") {
					t.Fatalf("morning birthday delivery: %+v", mail.calls)
				}
				time.Sleep(time.Hour)
				check(ctx.userID, tc.evening)
				if !tc.deleteFirst {
					changeAudience(models.ReminderAudienceSelectedUsers, other)
					check(ctx.userID, false)
				}
				var targetID string
				if tc.move {
					target, err := NewVaultService(ctx.db).CreateVault(user.AccountID, other, dto.CreateVaultRequest{Name: "Other vault"}, "en")
					if err != nil {
						t.Fatal(err)
					}
					targetID = target.ID
					if _, err := NewContactMoveService(ctx.db).Move(ctx.contactID, ctx.vaultID, targetID, other); err != nil {
						t.Fatal(err)
					}
				}
				if tc.disable {
					if updated, err := channels.Toggle(ch.ID, ctx.userID); err != nil || updated.Active {
						t.Fatalf("disable channel: %+v, %v", updated, err)
					}
				}
				if !tc.duringSend {
					deleteChannel()
				}
				assertRecipientCount(t, ctx.db, &models.UserNotificationChannel{}, "id", ch.ID, 0)
				for _, model := range []any{&models.ContactReminderScheduled{}, &models.UserNotificationSent{}} {
					assertRecipientCount(t, ctx.db, model, "user_notification_channel_id", ch.ID, 0)
				}
				if tc.move {
					if _, err := NewContactMoveService(ctx.db).Move(ctx.contactID, targetID, ctx.vaultID, other); err != nil {
						t.Fatal(err)
					}
				}
				if tc.deleteFirst {
					changeAudience(models.ReminderAudienceSelectedUsers, other)
				}
				check(ctx.userID, false)
				check(other, true)
				changeAudience(models.ReminderAudienceAllVaultUsers)
				check(ctx.userID, tc.evening)
				check(other, true)
				time.Sleep(10 * time.Hour)
				scheduler.ProcessDueReminders()
				scheduler.ProcessDueReminders()
				want := 1
				if tc.evening {
					want = 2
				}
				if len(mail.calls) != want {
					t.Fatalf("got %+v, want %d deliveries", mail.calls, want)
				}
				check(ctx.userID, false)
			})
		})
	}
}

func TestReminderLateReceiptAfterChannelDeletion(t *testing.T) {
	for _, change := range []string{"failed", "deleted parent", "changed date", "one time"} {
		t.Run(change, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			ch := reminderChannelForTest(t, ctx)
			atReminderTime(t, "2026-12-19 06:50", func(t *testing.T) {
				channels := NewNotificationService(ctx.db)
				if _, err := channels.Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "07:00"}); err != nil {
					t.Fatal(err)
				}
				svc := NewReminderService(ctx.db)
				kind := "recurring_year"
				if change == "one time" {
					kind = "one_time"
				}
				r, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Visit", Type: kind, Year: new(2026), Month: new(12), Day: new(19)})
				if err != nil {
					t.Fatal(err)
				}
				m := &preferenceChangeMailer{change: func() {
					if err := channels.Delete(ch.ID, ctx.userID); err != nil {
						t.Fatal(err)
					}
					switch change {
					case "deleted parent":
						if err := svc.Delete(r.ID, ctx.contactID, ctx.vaultID); err != nil {
							t.Fatal(err)
						}
					case "changed date":
						if _, err := svc.Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{Label: "Visit", Type: kind, Year: new(2026), Month: new(12), Day: new(20)}); err != nil {
							t.Fatal(err)
						}
					}
				}}
				if change == "failed" {
					m.sendErr = errors.New("delivery failed")
				}
				time.Sleep(10 * time.Minute)
				sent := time.Now()
				for range 2 {
					NewReminderSchedulerService(ctx.db, m, nil).ProcessDueReminders()
				}
				if change != "failed" && change != "deleted parent" {
					var parent models.ContactReminder
					if err := ctx.db.First(&parent, r.ID).Error; err != nil {
						t.Fatal(err)
					}
					t.Logf("sends=%d count=%d last=%v want=%v", len(m.calls), parent.NumberTimesTriggered, parent.LastTriggeredAt, sent)
					if parent.NumberTimesTriggered != 1 || parent.LastTriggeredAt == nil || !parent.LastTriggeredAt.Equal(sent) {
						t.Error("acceptance count or time differs")
					}
					assertRecipientCount(t, ctx.db, &models.ContactReminderAcceptance{}, "contact_reminder_id", r.ID, 1)
				}
				assertRecipientCount(t, ctx.db, &models.UserNotificationChannel{}, "id", ch.ID, 0)
				for _, model := range []any{&models.UserNotificationSent{}, &models.ContactReminderScheduled{}} {
					assertRecipientCount(t, ctx.db, model, "user_notification_channel_id", ch.ID, 0)
				}
				if len(m.calls) != 1 {
					t.Fatalf("sends: %v", m.calls)
				}
				time.Sleep(time.Hour)
				list, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
				if err != nil {
					t.Fatal(err)
				}
				if change != "one time" {
					assertRecipientCount(t, ctx.db, &models.ContactReminderStart{}, "contact_reminder_id", r.ID, 0)
				}
				if change == "deleted parent" {
					if len(list) != 0 {
						t.Fatalf("revived parent: %v", list)
					}
					return
				}
				want := map[string]string{"failed": "2026-12-19", "changed date": "2026-12-20", "one time": ""}[change]
				if len(list) != 1 || ptrToStr(list[0].NextOccurrence) != want {
					t.Fatalf("want %q after %s, got %+v", want, change, list)
				}
			})
		})
	}
}
