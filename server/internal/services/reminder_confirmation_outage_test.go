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
	for _, test := range []struct {
		name                               string
		gap                                int
		sameSender, receiptFirst, readOnly bool
	}{
		{name: "sender_first", sameSender: true},
		{name: "replica_first"},
		{name: "receipt_first", receiptFirst: true},
		{name: "interrupted_recovery", gap: 240, sameSender: true},
		{name: "before_observation_threshold", gap: 89},
		{name: "at_observation_threshold", gap: 90},
		{name: "sender_after_second_outage", gap: 120, sameSender: true},
		{name: "replica_after_second_outage", gap: 120},
		{name: "receipt_after_second_outage", gap: 120, receiptFirst: true},
		{name: "before_lease_boundary", gap: 179},
		{name: "at_lease_boundary", gap: 180},
		{name: "read_only_connection", gap: 120, readOnly: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			withBirthdaySchedulers(t, ctx, func(t *testing.T, first *gorm.DB) {
				id := decemberBirthdayReminder(t, ctx)
				ch := reminderChannelForTest(t, ctx)
				setOutage := blockBirthdayWrites(t, ctx, first, test.readOnly)
				defer setOutage(false)
				mail := &preferenceChangeMailer{change: func() { setOutage(true) }}
				sender := NewReminderSchedulerService(first, mail, nil)
				time.Sleep(time.Hour + 2*time.Second)
				sentAt := time.Now()
				sender.ProcessDueReminders()
				if len(mail.calls) != 1 || mail.calls[0].To != ch.Content || !strings.Contains(mail.calls[0].Body, "2026-12-19") {
					t.Fatalf("missing provider acceptance: %+v", mail.calls)
				}
				time.Sleep(238 * time.Second)
				setOutage(false)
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
				scanner := replica
				if test.sameSender {
					scanner = sender
				}
				if test.gap != 0 {
					scanner.ProcessDueReminders()
					if len(mail.calls) != 1 {
						t.Fatal("duplicate on first recovery")
					}
					// Storage fails again after the observation, before the
					// sender can store a receipt or renew its heartbeat.
					setOutage(true)
					time.Sleep(time.Duration(test.gap) * time.Second)
					setOutage(false)
					ageReminderObservation(t, ctx.db, id, test.gap)
				}
				if test.receiptFirst {
					time.Sleep(3 * time.Second)
					assertRecipientCount(t, ctx.db.Where("receipt IS NOT NULL"), &models.ContactReminderDeliveryClaim{}, "contact_reminder_id", id, 1)
				}
				scanner.ProcessDueReminders()
				time.Sleep(5 * time.Second)
				replica.ProcessDueReminders()
				sender.ProcessDueReminders()

				checkBirthdayRecovery(t, ctx, id, ch, &mail.mockMailer, sentAt)
			})
		})
	}
}

// Exercise connection-level read-only mode as well as transient write errors.
// PostgreSQL reserves a sender connection, SQLite shares a single connection.
func blockBirthdayWrites(t *testing.T, ctx importantDateTestCtx, first *gorm.DB, readOnly bool) func(bool) {
	t.Helper()
	if !readOnly {
		return interruptReminderConfirmation(t, ctx).Store
	}
	return func(enabled bool) {
		t.Helper()
		mode := "off"
		if enabled {
			mode = "on"
		}
		query := "PRAGMA query_only = " + mode
		if first.Dialector.Name() == "postgres" {
			query = "SET default_transaction_read_only = " + mode
		}
		if err := first.Exec(query).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func checkBirthdayRecovery(t *testing.T, ctx importantDateTestCtx, id uint, ch models.UserNotificationChannel, mail *mockMailer, sentAt time.Time) {
	t.Helper()
	logs, err := NewNotificationService(ctx.db).ListLogs(ch.ID, ctx.userID)
	if err != nil || len(mail.calls) != 1 || len(logs) != 1 || logs[0].Error != "" ||
		!logs[0].SentAt.Equal(sentAt) || logs[0].Payload != mail.calls[0].Body ||
		logs[0].SubjectLine != mail.calls[0].Subject || mail.calls[0].To != ch.Content || !strings.Contains(mail.calls[0].Body, "2026-12-19") {
		t.Errorf("expected one confirmed birthday at %v: sends=%d logs=%d err=%v", sentAt, len(mail.calls), len(logs), err)
	}
	var r models.ContactReminder
	if err := ctx.db.First(&r, id).Error; err != nil || r.NumberTimesTriggered != 1 ||
		r.LastTriggeredAt == nil || !r.LastTriggeredAt.Equal(sentAt) {
		t.Errorf("trigger count=%d last=%v err=%v", r.NumberTimesTriggered, r.LastTriggeredAt, err)
	}
	next := onlyPendingReminder(t, ctx, id)
	if ptrToStr(next.StartDate) != "2027-12-19" || !next.ScheduledAt.Equal(time.Date(2027, 12, 19, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("expected one successor on the next birthday: %+v", next)
	}
	assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "contact_reminder_id", id, 0)
}

// A long scan can skip several cron ticks. The next observation must still
// permit takeover if the process died before reaching the provider.
func TestBirthdayDeliveryAfterMissedScans(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
		id := decemberBirthdayReminder(t, ctx)
		ch := reminderChannelForTest(t, ctx)
		time.Sleep(time.Hour)
		owner := models.ContactReminderDeliveryClaim{ContactReminderID: id, UserNotificationChannelID: ch.ID, HeartbeatAt: time.Unix(0, 0)}
		if err := ctx.db.Create(&owner).Error; err != nil {
			t.Fatal(err)
		}
		mail := &mockMailer{}
		scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
		time.Sleep(4 * time.Minute)
		scheduler.ProcessDueReminders()
		if len(mail.calls) != 0 {
			t.Fatal("reclaimed before observing the missing sender")
		}
		time.Sleep(4 * time.Minute)
		ageReminderObservation(t, ctx.db, id, 240)
		scheduler.ProcessDueReminders()
		sentAt := time.Now()
		if len(mail.calls) != 1 {
			t.Fatalf("second scan sent %d birthdays, want one", len(mail.calls))
		}
		scheduler.ProcessDueReminders()
		checkBirthdayRecovery(t, ctx, id, ch, mail, sentAt)
	})
}

// Claim renewal can commit even while the transaction that also updates
// the notification channel is failing. A healthy heartbeat is not a receipt.
func TestBirthdayReceiptRetryAfterHeartbeat(t *testing.T) {
	ctx := setupImportantDateTest(t)
	var offline atomic.Bool
	var failures, renewals atomic.Int32
	err := ctx.db.Callback().Update().Before("gorm:update").Register("test:channel_unavailable", func(tx *gorm.DB) {
		if offline.Load() && tx.Statement.Table == "user_notification_channels" {
			failures.Add(1)
			tx.AddError(errors.New("channel unavailable"))
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	err = ctx.db.Callback().Update().After("gorm:update").Register("test:delivery_renewed", func(tx *gorm.DB) {
		if m, ok := tx.Statement.Dest.(map[string]any); ok && m["heartbeat_at"] != nil && tx.Error == nil && tx.RowsAffected == 1 {
			renewals.Add(1)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	withBirthdaySchedulers(t, ctx, func(t *testing.T, first *gorm.DB) {
		id := decemberBirthdayReminder(t, ctx)
		ch := reminderChannelForTest(t, ctx)
		// A clean channel needs no write on success. Start with a failure
		// so the outage interrupts a real streak reset, not a preference edit.
		if err := ctx.db.Model(&ch).Update("fails", 1).Error; err != nil {
			t.Fatal(err)
		}
		mail := &preferenceChangeMailer{change: func() {
			// A slow provider still needs only the normal minute heartbeat.
			time.Sleep(61 * time.Second)
			if renewals.Load() != 1 {
				t.Errorf("slow delivery heartbeats=%d", renewals.Load())
			}
			offline.Store(true)
		}}
		time.Sleep(time.Hour)
		NewReminderSchedulerService(first, mail, nil).ProcessDueReminders()
		accepted := time.Now()
		time.Sleep(6 * time.Second)
		offline.Store(false)
		var claim models.ContactReminderDeliveryClaim
		if err := ctx.db.First(&claim, "contact_reminder_id=?", id).Error; err != nil || claim.Receipt != nil || renewals.Load() != 2 || failures.Load() < 2 {
			t.Fatalf("missing partial outage: failures=%d renewals=%d receipt=%v err=%v", failures.Load(), renewals.Load(), claim.Receipt != nil, err)
		}
		if got := reminderChannelForTest(t, ctx).Fails; got != 1 {
			t.Fatalf("streak changed during outage: %d", got)
		}
		time.Sleep(5 * time.Second)
		if err := ctx.db.First(&claim, claim.ID).Error; err != nil || claim.Receipt == nil {
			t.Errorf("receipt not saved on the first recovered tick: %v", err)
			time.Sleep(time.Minute)
		}
		if got := reminderChannelForTest(t, ctx).Fails; got != 0 {
			t.Fatalf("streak not reset on recovery: %d", got)
		}
		t.Logf("failed writes=%d renewals=%d receipt restored and streak reset", failures.Load(), renewals.Load())
		replica := NewReminderSchedulerService(ctx.db, mail, nil)
		replica.ProcessDueReminders()
		replica.ProcessDueReminders()
		checkBirthdayRecovery(t, ctx, id, ch, &mail.mockMailer, accepted)
	})
}

func TestReminderToggleAfterDeliveryFailure(t *testing.T) {
	for _, pause := range []string{"automatic", "manual"} {
		t.Run(pause, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
				ch := reminderChannelForTest(t, ctx)
				if err := ctx.db.Model(&ch).Update("fails", maxChannelFails-1).Error; err != nil {
					t.Fatal(err)
				}
				var ids []uint
				for _, label := range []string{"Visit", "Appointment"} {
					r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
						Label: label, Year: new(2026), Month: new(12), Day: new(19), Type: "one_time",
					})
					if err != nil {
						t.Fatal(err)
					}
					ids = append(ids, onlyPendingReminder(t, ctx, r.ID).ID)
				}
				notifications := NewNotificationService(ctx.db)
				mail := &mockMailer{sendErr: errors.New("delivery failed")}
				automatic := pause == "automatic"
				if !automatic {
					if _, err := notifications.Toggle(ch.ID, ctx.userID); err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(time.Hour)
				NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
				paused := reminderChannelForTest(t, ctx)
				if paused.Active || paused.DisabledByFailures != automatic || automatic && (len(mail.calls) != 1 || paused.Fails != maxChannelFails) || !automatic && len(mail.calls) != 0 {
					t.Fatalf("pause active=%t automatic=%t fails=%d attempts=%d", paused.Active, paused.DisabledByFailures, paused.Fails, len(mail.calls))
				}
				pending := func(want int) {
					t.Helper()
					var n int64
					// Match the scheduler's UTC cutoff. SQLite compares stored wall times.
					cutoff := ctx.db.NowFunc().UTC().Truncate(time.Minute)
					if err := ctx.db.Model(&models.ContactReminderScheduled{}).Where("id IN ? AND triggered_at IS NULL AND scheduled_at <= ?", ids, cutoff).Count(&n).Error; err != nil || n != int64(want) {
						t.Fatalf("due retries=%d want=%d err=%v", n, want, err)
					}
					t.Logf("due retries=%d", n)
				}
				if automatic {
					pending(2)
					outage := interruptReminderConfirmation(t, ctx)
					outage.Store(true)
					if _, err := notifications.Toggle(ch.ID, ctx.userID); err == nil {
						t.Fatal("accepted failed activation")
					}
					outage.Store(false)
					if current := reminderChannelForTest(t, ctx); current.Active || !current.DisabledByFailures || current.Fails != maxChannelFails {
						t.Fatal("failed activation changed pause")
					}
					pending(2)
				}
				if _, err := NewNotificationService(ctx.db).Toggle(ch.ID, ctx.userID); err != nil {
					t.Fatal(err)
				}
				if current := reminderChannelForTest(t, ctx); !current.Active || current.DisabledByFailures || current.Fails != 0 {
					t.Fatal("failed to reset channel")
				}
				want := 0
				if automatic {
					want = 2
				}
				pending(want)
				success := &mockMailer{}
				for range 2 {
					NewReminderSchedulerService(ctx.db, success, nil).ProcessDueReminders()
				}
				if len(success.calls) != want {
					t.Fatalf("sent %d want %d", len(success.calls), want)
				}
				for _, label := range []string{"Visit", "Appointment"} {
					count := 0
					for _, call := range success.calls {
						if strings.Contains(call.Body, label) && call.To == ch.Content {
							count++
						}
					}
					if count != want/2 {
						t.Fatalf("%s sent %d", label, count)
					}
				}
				t.Logf("successful deliveries after restart and replay=%d", len(success.calls))
				pending(0)
			})
		})
	}
}
