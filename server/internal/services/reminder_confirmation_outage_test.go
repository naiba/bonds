package services

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func interruptReminderConfirmation(t *testing.T, ctx importantDateTestCtx) *atomic.Bool {
	t.Helper()
	var outage atomic.Bool
	block := func(tx *gorm.DB) {
		if outage.Load() {
			tx.AddError(errors.New("database unavailable"))
		}
	}
	const hook = "test:confirmation_outage"
	if err := ctx.db.Callback().Update().Before("gorm:update").Register(hook, block); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ctx.db.Callback().Update().Remove(hook) })
	if err := ctx.db.Callback().Delete().Before("gorm:delete").Register(hook, block); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ctx.db.Callback().Delete().Remove(hook) })
	return &outage
}

// The success itself can reach storage after the next delivery. A test
// notification in between must not contribute to reminder failure counts.
func TestReminderDelayedConfirmationAfterFailure(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
		ch := reminderChannelForTest(t, ctx)
		if err := ctx.db.Model(&ch).Update("fails", maxChannelFails-1).Error; err != nil {
			t.Fatal(err)
		}
		id := decemberBirthdayReminder(t, ctx)
		first := onlyPendingReminder(t, ctx, id)
		next, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
			Label: "Visit", Year: new(2026), Month: new(12), Day: new(19), Type: "one_time",
		})
		if err != nil {
			t.Fatal(err)
		}
		second := onlyPendingReminder(t, ctx, next.ID)
		thirdReminder, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
			Label: "Call", Year: new(2026), Month: new(12), Day: new(19), Type: "one_time",
		})
		if err != nil {
			t.Fatal(err)
		}
		third := onlyPendingReminder(t, ctx, thirdReminder.ID)
		outage := interruptReminderConfirmation(t, ctx)
		mail := &preferenceChangeMailer{change: func() { outage.Store(true) }}
		time.Sleep(time.Hour)
		service := NewReminderSchedulerService(ctx.db, mail, nil)
		service.processOne(&first)
		outage.Store(false)
		time.Sleep(time.Second)
		mail.sendErr = errors.New("rejected")
		notifications := NewNotificationService(ctx.db)
		notifications.SetMailer(mail)
		if err := notifications.SendTest(ch.ID, ctx.userID); !errors.Is(err, mail.sendErr) {
			t.Fatalf("test failure: %v", err)
		}
		time.Sleep(time.Second)
		service.processOne(&second)
		// This row was also scanned while the channel was still active.
		service.processOne(&third)
		time.Sleep(time.Minute)
		if err := recoverReminderReceipts(ctx.db); err != nil {
			t.Fatal(err)
		}
		logs, err := notifications.ListLogs(ch.ID, ctx.userID)
		if err != nil || len(mail.calls) != 3 || len(logs) != 3 || logs[0].Error == "" || logs[1].Error == "" || logs[2].Error != "" {
			t.Fatalf("calls=%d logs=%+v: %v", len(mail.calls), logs, err)
		}
		if current := reminderChannelForTest(t, ctx); current.Fails != 1 || !current.Active {
			t.Errorf("after late confirmation active=%t fails=%d", current.Active, current.Fails)
		}
		mail.sendErr = nil
		service.ProcessDueReminders()
		service.ProcessDueReminders()
		if len(mail.calls) != 5 {
			t.Fatalf("expected retry and remaining one-time reminder after recovery, calls=%d", len(mail.calls))
		}
		for _, reminder := range []uint{next.ID, thirdReminder.ID} {
			var count int64
			if err := ctx.db.Table("contact_reminder_scheduled").Where("contact_reminder_id = ? AND triggered_at IS NOT NULL", reminder).Count(&count).Error; err != nil || count != 1 {
				t.Errorf("reminder %d sent %d times: %v", reminder, count, err)
			}
		}
	})
}

func pauseChannelWithDelayedSuccess(t *testing.T, ctx importantDateTestCtx, first, retry models.ContactReminderScheduled) (*ReminderSchedulerService, *preferenceChangeMailer) {
	t.Helper()
	ch := reminderChannelForTest(t, ctx)
	if err := ctx.db.Model(&ch).Update("fails", maxChannelFails-1).Error; err != nil {
		t.Fatal(err)
	}
	outage := interruptReminderConfirmation(t, ctx)
	mail := &preferenceChangeMailer{change: func() { outage.Store(true) }}
	service := NewReminderSchedulerService(ctx.db, mail, nil)
	time.Sleep(time.Hour)
	service.processOne(&first)
	outage.Store(false)
	time.Sleep(time.Second)
	mail.sendErr = errors.New("rejected")
	service.processOne(&retry)
	mail.sendErr = nil
	if paused := reminderChannelForTest(t, ctx); paused.Active || !paused.DisabledByFailures || paused.Fails != maxChannelFails {
		t.Fatalf("expected automatic pause at %d failures", maxChannelFails)
	}
	return service, mail
}

func TestReminderSchedulesAfterAutomaticRecovery(t *testing.T) {
	for _, kind := range []string{"annual", "one_time"} {
		t.Run(kind, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
				ch := reminderChannelForTest(t, ctx)
				create := func(label string, day int) uint {
					t.Helper()
					if kind == "annual" {
						date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
							Label: label, Year: new(2001), Month: new(12), Day: &day, RemindMe: new(true),
						})
						if err != nil {
							t.Fatal(err)
						}
						var linked models.ContactReminder
						if err := ctx.db.First(&linked, "important_date_id = ?", date.ID).Error; err != nil {
							t.Fatal(err)
						}
						return linked.ID
					}
					r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
						Label: label, Year: new(2026), Month: new(12), Day: &day, Type: "one_time",
					})
					if err != nil {
						t.Fatal(err)
					}
					return r.ID
				}
				first := onlyPendingReminder(t, ctx, decemberBirthdayReminder(t, ctx))
				retry := onlyPendingReminder(t, ctx, create("Visit", 19))
				existing := create("Appointment", 22)
				service, mail := pauseChannelWithDelayedSuccess(t, ctx, first, retry)
				if err := NewPreferenceService(ctx.db).UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: "Pacific/Honolulu"}); err != nil {
					t.Fatal(err)
				}
				hour := 19 // 09:00 in Honolulu
				if kind == "one_time" {
					if _, err := NewNotificationService(ctx.db).Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "10:00"}); err != nil {
						t.Fatal(err)
					}
					hour++
				}
				added := create("Graduation", 23)
				service.ProcessDueReminders()
				if len(mail.calls) != 2 {
					t.Fatal("delivery while paused")
				}
				time.Sleep(2 * time.Minute)
				service.ProcessDueReminders()
				if current := reminderChannelForTest(t, ctx); !current.Active || current.DisabledByFailures || current.Fails != 1 {
					t.Fatalf("recovery active=%t automatic=%t fails=%d", current.Active, current.DisabledByFailures, current.Fails)
				}
				items, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
				if err != nil {
					t.Fatal(err)
				}
				dashboard := map[uint]string{}
				for _, item := range items {
					dashboard[item.ID] = ptrToStr(item.NextOccurrence)
				}
				for id, day := range map[uint]int{existing: 22, added: 23} {
					want := time.Date(2026, 12, day, hour, 0, 0, 0, time.UTC)
					if dashboard[id] != want.Format(time.DateOnly) {
						t.Errorf("dashboard for %d: %s, want %s", id, dashboard[id], want.Format(time.DateOnly))
					}
					row := onlyPendingReminder(t, ctx, id)
					if !row.ScheduledAt.Equal(want) || ptrToStr(row.StartDate) != want.Format(time.DateOnly) {
						t.Errorf("reminder %d scheduled at %v for %s, want %v", id, row.ScheduledAt, ptrToStr(row.StartDate), want)
					}
				}
				for i, delivery := range []struct {
					day   int
					label string
				}{{19, "Visit"}, {22, "Appointment"}, {23, "Graduation"}} {
					want := time.Date(2026, 12, delivery.day, hour, 0, 0, 0, time.UTC)
					time.Sleep(want.Add(-time.Minute).Sub(time.Now()))
					service.ProcessDueReminders()
					if len(mail.calls) != i+2 {
						t.Fatalf("early or duplicate delivery before %v: %+v", want, mail.calls)
					}
					time.Sleep(time.Minute)
					service.ProcessDueReminders()
					service.ProcessDueReminders()
					if len(mail.calls) != i+3 || mail.calls[i+2].To != ch.Content ||
						!strings.Contains(mail.calls[i+2].Body, delivery.label) || !strings.Contains(mail.calls[i+2].Body, want.Format(time.DateOnly)) {
						t.Fatalf("expected only %s at %v: %+v", delivery.label, want, mail.calls)
					}
				}
			})
		})
	}
}

func TestReminderAudienceDuringAutomaticPause(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
		ch := reminderChannelForTest(t, ctx)
		reminders := NewReminderService(ctx.db)
		create := func(label string) uint {
			t.Helper()
			r, err := reminders.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
				Label: label, Year: new(2026), Month: new(12), Day: new(19), Type: "one_time",
			})
			if err != nil {
				t.Fatal(err)
			}
			return r.ID
		}
		first := onlyPendingReminder(t, ctx, decemberBirthdayReminder(t, ctx))
		retry := onlyPendingReminder(t, ctx, create("Visit"))
		excluded := create("Excluded")
		service, mail := pauseChannelWithDelayedSuccess(t, ctx, first, retry)
		for id, selected := range map[uint][]string{retry.ContactReminderID: {ctx.userID}, excluded: {}} {
			if _, err := reminders.Update(id, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{
				Label: "Updated", Year: new(2026), Month: new(12), Day: new(19), Type: "one_time",
				Audience: new(models.ReminderAudienceSelectedUsers), SelectedUserIDs: &selected,
			}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := NewNotificationService(ctx.db).Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "09:01"}); err != nil {
			t.Fatal(err)
		}
		// This date crosses the preferred hour before the next scan can
		// finish recording the first success. It must still be delivered.
		added := create("Call")
		service.ProcessDueReminders()
		if len(mail.calls) != 2 || reminderChannelForTest(t, ctx).Active {
			t.Fatal("expected pause before retry")
		}
		time.Sleep(2 * time.Minute)
		service.ProcessDueReminders()
		service.ProcessDueReminders()
		if len(mail.calls) != 4 {
			t.Errorf("expected retry and new reminder once each: %+v", mail.calls)
		}
		for id, want := range map[uint]int64{retry.ContactReminderID: 1, added: 1, excluded: 0, first.ContactReminderID: 1} {
			var delivered int64
			if err := ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ? AND triggered_at IS NOT NULL", id).Count(&delivered).Error; err != nil || delivered != want {
				t.Errorf("reminder %d delivered %d times, want %d: %v", id, delivered, want, err)
			}
		}
	})
}

// The provider has accepted the birthday, but no confirmation or heartbeat
// can commit. A cron tick can beat the live sender's first successful retry.
func TestBirthdayConfirmationRecoveryOrder(t *testing.T) {
	for _, order := range []string{"sender_first", "replica_first", "receipt_first", "interrupted_recovery"} {
		t.Run(order, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			withBirthdaySchedulers(t, ctx, func(t *testing.T, first *gorm.DB) {
				id := decemberBirthdayReminder(t, ctx)
				ch := reminderChannelForTest(t, ctx)
				outage := interruptReminderConfirmation(t, ctx)
				mail := &preferenceChangeMailer{change: func() { outage.Store(true) }}
				sender := NewReminderSchedulerService(first, mail, nil)
				time.Sleep(time.Hour + 2*time.Second)
				sentAt := time.Now()
				sender.ProcessDueReminders()
				if len(mail.calls) != 1 || mail.calls[0].To != ch.Content || !strings.Contains(mail.calls[0].Body, "2026-12-19") {
					t.Fatalf("missing provider acceptance: %+v", mail.calls)
				}
				time.Sleep(238 * time.Second)
				outage.Store(false)
				// Only Go's clock advances in synctest. Align the last database
				// heartbeat with the outage, leaving the receipt and schedule intact.
				heartbeat := "datetime('now', '-238 seconds')"
				if ctx.db.Dialector.Name() == "postgres" {
					heartbeat = "CURRENT_TIMESTAMP - INTERVAL '238 seconds'"
				}
				aged := ctx.db.Model(&models.ContactReminderDeliveryClaim{}).
					Where("contact_reminder_id = ? AND receipt IS NULL", id).
					UpdateColumn("heartbeat_at", gorm.Expr(heartbeat))
				if aged.Error != nil || aged.RowsAffected != 1 {
					t.Fatalf("expected one unconfirmed attempt: rows=%d err=%v", aged.RowsAffected, aged.Error)
				}

				replica := NewReminderSchedulerService(ctx.db, mail, nil)
				if order == "receipt_first" {
					time.Sleep(3 * time.Second)
				}
				if order == "sender_first" {
					sender.ProcessDueReminders()
				}
				replica.ProcessDueReminders()
				if order == "interrupted_recovery" {
					// A brief recovery allowed the scanner to observe the claim
					// but storage failed again before the next sender tick.
					outage.Store(true)
					time.Sleep(4 * time.Minute)
					outage.Store(false)
					ageReminderObservation(t, ctx.db, id, 240)
					sender.ProcessDueReminders()
				}
				time.Sleep(5 * time.Second)
				replica.ProcessDueReminders()
				sender.ProcessDueReminders()

				logs, err := NewNotificationService(ctx.db).ListLogs(ch.ID, ctx.userID)
				if err != nil || len(mail.calls) != 1 || len(logs) != 1 || logs[0].Error != "" ||
					!logs[0].SentAt.Equal(sentAt) || logs[0].Payload != mail.calls[0].Body {
					t.Errorf("expected one confirmed birthday at %v: sends=%d logs=%d err=%v", sentAt, len(mail.calls), len(logs), err)
				}
				var r models.ContactReminder
				if err := ctx.db.First(&r, id).Error; err != nil || r.NumberTimesTriggered != 1 ||
					r.LastTriggeredAt == nil || !r.LastTriggeredAt.Equal(sentAt) {
					t.Errorf("trigger count=%d last=%v err=%v", r.NumberTimesTriggered, r.LastTriggeredAt, err)
				}
				if next := onlyPendingReminder(t, ctx, id); ptrToStr(next.StartDate) != "2027-12-19" || !next.ScheduledAt.Equal(sentAt.AddDate(1, 0, 0).Truncate(time.Minute)) {
					t.Errorf("expected one successor on the next birthday: %+v", next)
				}
				assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "contact_reminder_id", id, 0)
			})
		})
	}
}
