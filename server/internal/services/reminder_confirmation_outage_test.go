package services

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"gorm.io/gorm"
)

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
		defer ctx.db.Callback().Update().Remove(hook)
		if err := ctx.db.Callback().Delete().Before("gorm:delete").Register(hook, block); err != nil {
			t.Fatal(err)
		}
		defer ctx.db.Callback().Delete().Remove(hook)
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
