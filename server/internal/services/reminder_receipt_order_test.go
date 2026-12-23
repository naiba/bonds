package services

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

// Refuse only successful history inserts. The provider, the confirmation
// store and failure logging remain available to other sends in the scan.
func delaySuccessHistory(t *testing.T, db *gorm.DB, channel uint) func() {
	t.Helper()
	const hook = "test:delay_success_history"
	blocked := true
	if err := db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
		if msg, ok := tx.Statement.Dest.(*models.UserNotificationSent); ok && blocked && msg.Error == nil && msg.UserNotificationChannelID == channel {
			tx.AddError(errors.New("history unavailable"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Callback().Create().Remove(hook) })
	return func() { blocked = false }
}

type rejectSecondReminder struct{ mockMailer }

func (m *rejectSecondReminder) Send(to, subject, body string) error {
	time.Sleep(time.Second)
	if len(m.calls) == 1 {
		m.sendErr = errors.New("second reminder rejected")
	}
	return m.mockMailer.Send(to, subject, body)
}

func TestReminderChannelDeliveryOrder(t *testing.T) {
	for _, scenario := range []string{"same_scan", "next_scan", "manual_pause", "changed_target"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
				ch := reminderChannelForTest(t, ctx)
				if err := ctx.db.Model(&ch).Update("fails", maxChannelFails-1).Error; err != nil {
					t.Fatal(err)
				}
				decemberBirthdayReminder(t, ctx)
				day := 19
				if scenario == "next_scan" {
					day++
				}
				if _, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
					Label: "Visit", Year: new(2026), Month: new(12), Day: &day, Type: "one_time",
				}); err != nil {
					t.Fatal(err)
				}
				restore := delaySuccessHistory(t, ctx.db, ch.ID)
				mail := &rejectSecondReminder{}
				time.Sleep(time.Hour)
				NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
				if day == 20 {
					if len(mail.calls) != 1 {
						t.Fatalf("first scan sent %d messages", len(mail.calls))
					}
					time.Sleep(24 * time.Hour)
					NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
				}
				if len(mail.calls) != 2 || mail.calls[0].To != ch.Content || mail.calls[1].To != ch.Content || mail.calls[0].Body == mail.calls[1].Body {
					t.Fatalf("expected two distinct reminders for one address, got %+v", mail.calls)
				}
				svc := NewNotificationService(ctx.db)
				logs, err := svc.ListLogs(ch.ID, ctx.userID)
				if err != nil || len(logs) != 1 || logs[0].Error != mail.sendErr.Error() {
					t.Fatalf("before recovery: %+v, %v", logs, err)
				}
				if current := reminderChannelForTest(t, ctx); !current.Active || current.Fails != 1 {
					t.Errorf("before recovery active=%t fails=%d", current.Active, current.Fails)
				}
				wantFails := 1
				switch scenario {
				case "manual_pause":
					if _, err := svc.Toggle(ch.ID, ctx.userID); err != nil {
						t.Fatal(err)
					}
				case "changed_target":
					if _, err := svc.Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: "new@example.test"}); err != nil {
						t.Fatal(err)
					}
					wantFails = 0
				}
				restore()
				for range 2 {
					if err := recoverReminderReceipts(ctx.db); err != nil {
						t.Fatal(err)
					}
				}
				wantActive := scenario != "manual_pause" && scenario != "changed_target"
				if current := reminderChannelForTest(t, ctx); current.Active != wantActive || current.Fails != wantFails {
					t.Errorf("after recovery active=%t fails=%d, want %t/%d", current.Active, current.Fails, wantActive, wantFails)
				}
				logs, err = svc.ListLogs(ch.ID, ctx.userID)
				if err != nil || len(logs) != 2 || logs[0].Error != mail.sendErr.Error() || logs[1].Error != "" ||
					logs[0].Payload != mail.calls[1].Body || logs[1].Payload != mail.calls[0].Body || !logs[1].SentAt.Before(logs[0].SentAt) {
					t.Errorf("delivery order: %+v, %v", logs, err)
				}
			})
		})
	}
}

func TestReminderLastSuccessAcrossChannels(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
		morning := reminderChannelForTest(t, ctx)
		evening := addEveningChannel(t, ctx)
		id := decemberBirthdayReminder(t, ctx)
		restore := delaySuccessHistory(t, ctx.db, morning.ID)
		mail := &mockMailer{}
		scan := func() { NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders() }
		time.Sleep(time.Hour)
		first := time.Now()
		scan()
		time.Sleep(9 * time.Hour)
		last := time.Now()
		scan()
		check := func(count int) {
			t.Helper()
			rows, err := NewReminderService(ctx.db).List(ctx.contactID, ctx.vaultID)
			if err != nil || len(rows) != 1 || rows[0].ID != id || rows[0].NumberTimesTriggered != count ||
				rows[0].LastTriggeredAt == nil || !rows[0].LastTriggeredAt.Equal(last) {
				t.Errorf("want %d successes through %v, got %+v, %v", count, last, rows, err)
			}
		}
		check(1)
		var accepted models.ContactReminderDeliveryClaim
		if err := ctx.db.First(&accepted, "user_notification_channel_id = ?", morning.ID).Error; err != nil || accepted.Receipt == nil {
			t.Fatalf("expected delayed morning confirmation: %v", err)
		}
		var receipt reminderReceipt
		if err := json.Unmarshal([]byte(*accepted.Receipt), &receipt); err != nil {
			t.Fatal(err)
		}
		restore()
		time.Sleep(time.Minute)
		scan()
		check(2)
		// Simulate a sender retrying an ambiguous commit after another
		// replica consumed it. This ID was accounted for, not abandoned.
		if err := persistReminderReceipt(ctx.db, &accepted, &receipt); err != nil {
			t.Fatal(err)
		}
		assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "contact_reminder_id", id, 0)
		scan()
		check(2)
		if len(mail.calls) != 2 || mail.calls[0].To != morning.Content || mail.calls[1].To != evening.Content {
			t.Fatalf("deliveries: %+v", mail.calls)
		}
		for channel, at := range map[uint]time.Time{morning.ID: first, evening.ID: last} {
			logs, err := NewNotificationService(ctx.db).ListLogs(channel, ctx.userID)
			if err != nil || len(logs) != 1 || !logs[0].SentAt.Equal(at) || logs[0].Error != "" {
				t.Errorf("channel %d receipts: %+v, %v", channel, logs, err)
			}
		}
	})
}

func TestReminderSuccessAfterClaimRecovery(t *testing.T) {
	for _, scenario := range []string{"unclaimed", "replacement", "replacement_and_outage", "replacement_sent"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
				id := decemberBirthdayReminder(t, ctx)
				ch := reminderChannelForTest(t, ctx)
				var replacement *reminderDeliveryClaim
				var restore func()
				replica := &mockMailer{}
				other := NewReminderSchedulerService(ctx.db, replica, nil)
				original := &preferenceChangeMailer{change: func() {
					aged := ctx.db.Model(&models.ContactReminderDeliveryClaim{}).Where("contact_reminder_id = ?", id).UpdateColumn("heartbeat_at", time.Unix(0, 0))
					if aged.Error != nil || aged.RowsAffected != 1 {
						t.Fatalf("expire claim: %v", aged.Error)
					}
					if err := releaseAbandonedDeliveries(ctx.db); err != nil {
						t.Fatal(err)
					}
					ageReminderObservation(t, ctx.db, id, 120)
					if err := releaseAbandonedDeliveries(ctx.db); err != nil {
						t.Fatal(err)
					}
					assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "contact_reminder_id", id, 0)
					if scenario == "replacement_sent" {
						other.ProcessDueReminders()
						time.Sleep(time.Second)
					} else if scenario != "unclaimed" {
						row := onlyPendingReminder(t, ctx, id)
						var err error
						replacement, err = claimReminderDelivery(ctx.db, &row)
						if err != nil || replacement == nil {
							t.Fatalf("acquire replacement: %v", err)
						}
						if scenario == "replacement_and_outage" {
							restore = delaySuccessHistory(t, ctx.db, ch.ID)
						}
					}
				}}
				time.Sleep(time.Hour)
				NewReminderSchedulerService(ctx.db, original, nil).ProcessDueReminders()
				sentAt := time.Now()
				if replacement != nil {
					var owner models.ContactReminderDeliveryClaim
					err := ctx.db.First(&owner, replacement.id).Error
					replacement.release()
					if err != nil || owner.Receipt != nil {
						t.Fatalf("replaced another sender's claim: %v", err)
					}
				}
				if restore != nil {
					other.ProcessDueReminders()
					restore()
				}
				for range 2 {
					time.Sleep(time.Minute)
					other.ProcessDueReminders()
				}
				count := 1
				if scenario == "replacement_sent" {
					count++
				}
				logs, err := NewNotificationService(ctx.db).ListLogs(ch.ID, ctx.userID)
				if err != nil || len(original.calls) != 1 || len(replica.calls) != count-1 || len(logs) != count ||
					logs[0].Payload != original.calls[0].Body || !logs[0].SentAt.Equal(sentAt) {
					t.Errorf("original=%d replica=%d history=%+v: %v", len(original.calls), len(replica.calls), logs, err)
				}
				var tracked models.ContactReminder
				if err := ctx.db.First(&tracked, id).Error; err != nil || tracked.NumberTimesTriggered != count || tracked.LastTriggeredAt == nil || !tracked.LastTriggeredAt.Equal(sentAt) {
					t.Errorf("count=%d latest=%v: %v", tracked.NumberTimesTriggered, tracked.LastTriggeredAt, err)
				}
				if next := onlyPendingReminder(t, ctx, id); ptrToStr(next.StartDate) != "2027-12-19" {
					t.Errorf("wrong next occurrence: %v", next.ScheduledAt)
				}
				assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "contact_reminder_id", id, 0)
			})
		})
	}
}
