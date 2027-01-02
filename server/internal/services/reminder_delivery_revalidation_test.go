package services

import (
	"errors"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

// Commit the edit after the scheduler read selected_users but before its
// recipient count. An overdue one-off cannot be recreated by a later scan.
func TestReminderAudienceDuringDelivery(t *testing.T) {
	for _, keep := range []bool{true, false} {
		name := "revoked"
		if keep {
			name = "expanded"
		}
		t.Run(name, func(t *testing.T) {
			ctx := setupReminderAudienceTest(t)
			other := ctx.createVaultMember(t, "member@example.org")
			ch := models.UserNotificationChannel{UserID: &ctx.ownerID, Type: "email", Content: "owner@example.org", Active: true}
			if err := ctx.db.Create(&ch).Error; err != nil {
				t.Fatal(err)
			}
			atReminderTime(t, "2028-06-02 08:00", func(t *testing.T) {
				r, err := ctx.service.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
					Label: "Visit", Type: "one_time", Year: new(2028), Month: new(6), Day: new(2), Audience: models.ReminderAudienceSelectedUsers, SelectedUserIDs: []string{ctx.ownerID},
				})
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(61 * time.Minute)
				var row models.ContactReminderScheduled
				if err := ctx.db.Where("contact_reminder_id = ?", r.ID).First(&row).Error; err != nil {
					t.Fatal(err)
				}
				changed := false
				const hook = "test:change_audience_before_recipient_count"
				if err := ctx.db.Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
					if changed || tx.Statement.Table != "contact_reminder_selected_users" {
						return
					}
					changed = true
					audience := models.ReminderAudienceSelectedUsers
					ids := []string{other}
					if keep {
						audience = models.ReminderAudienceAllVaultUsers
						ids = nil
					}
					_, err := ctx.service.Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{
						Label: r.Label, Type: r.Type, Year: r.Year, Month: r.Month, Day: r.Day, Audience: &audience, SelectedUserIDs: &ids,
					})
					if err != nil {
						t.Fatal(err)
					}
					var pending int64
					if err := ctx.db.Model(&row).Where("triggered_at IS NULL").Count(&pending).Error; err != nil || (pending == 1) != keep {
						t.Fatalf("pending at edit commit=%d: %v", pending, err)
					}
				}); err != nil {
					t.Fatal(err)
				}
				defer ctx.db.Callback().Query().Remove(hook)
				mail := &mockMailer{}
				NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
				if !changed {
					t.Fatal("missing concurrent audience edit")
				}
				for range 2 {
					NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
				}
				want := 0
				if keep {
					want = 1
				}
				var rows []models.ContactReminderScheduled
				if err := ctx.db.Where("contact_reminder_id = ?", r.ID).Find(&rows).Error; err != nil {
					t.Fatal(err)
				}
				t.Logf("calls=%d retained schedules=%d", len(mail.calls), len(rows))
				if len(mail.calls) != want || len(rows) != want || keep && (mail.calls[0].To != ch.Content || rows[0].ID != row.ID || rows[0].TriggeredAt == nil) {
					t.Errorf("expected %d deliveries on original schedule", want)
				}
				assertRecipientCount(t, ctx.db, &models.UserNotificationSent{}, "user_notification_channel_id", ch.ID, int64(want))
				assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "user_notification_channel_id", ch.ID, 0)
			})
		})
	}
}

func TestReminderRejectionAcrossChannelReset(t *testing.T) {
	for _, change := range []string{"reactivate", "second_reset", "rename"} {
		t.Run(change, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			withBirthdaySchedulers(t, ctx, func(t *testing.T, sender *gorm.DB) {
				ch := reminderChannelForTest(t, ctx)
				if err := ctx.db.Model(&ch).Update("verified_at", time.Now()).Error; err != nil {
					t.Fatal(err)
				}
				ns := NewNotificationService(ctx.db)
				reset := func() {
					t.Helper()
					for _, active := range []bool{false, true} {
						if updated, err := ns.Toggle(ch.ID, ctx.userID); err != nil || updated.Active != active {
							t.Fatalf("toggle to %t: %v", active, err)
						}
					}
				}
				time.Sleep(time.Hour)
				if change == "second_reset" {
					reset()
				}
				first := createReplicaReminder(t, ctx, "Visit")
				outage := interruptReminderConfirmation(t, ctx)
				early := &preferenceChangeMailer{mockMailer: mockMailer{sendErr: errors.New("rejected before edit")}, change: func() { outage.Store(true) }}
				// Both synchronous commits roll back. The old result is still owned
				// by the live worker while the user edits this same destination.
				NewReminderSchedulerService(sender, early, nil).processOne(&first)
				outage.Store(false)
				assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "user_notification_channel_id", ch.ID, 1)
				if change == "rename" {
					if _, err := ns.Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "09:00", Label: "Personal"}); err != nil {
						t.Fatal(err)
					}
				} else {
					reset()
				}
				if got := reminderChannelForTest(t, ctx); got.Fails != 0 || !got.Active {
					t.Fatal("expected a clean channel before recovery")
				}
				time.Sleep(2 * deliveryWriteRetry)
				var history []models.UserNotificationSent
				if err := ctx.db.Where("user_notification_channel_id = ?", ch.ID).Find(&history).Error; err != nil {
					t.Fatal(err)
				}
				got := reminderChannelForTest(t, ctx)
				excluded := change != "rename"
				t.Logf("restored=%d sends=%d failures=%d active=%t", len(history), len(early.calls), got.Fails, got.Active)
				if len(early.calls) != 1 || len(history) != 1 || history[0].Error == nil || *history[0].Error != "rejected before edit" || history[0].ReminderDeliveryID == nil || history[0].ExcludedFromStreak != excluded || (got.Fails == 0) != excluded {
					t.Error("preserve the original failure once and count it only in its own period")
				}
				assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "user_notification_channel_id", ch.ID, 0)
				if !excluded {
					if got.Fails != 1 {
						t.Error("rename lost a failure")
					}
					return
				}
				next := createReplicaReminder(t, ctx, "Call")
				later := &mockMailer{sendErr: errors.New("current rejection")}
				for n := 1; n <= 10; n++ {
					NewReminderSchedulerService(ctx.db, later, nil).processOne(&next)
					got = reminderChannelForTest(t, ctx)
					if n >= 9 {
						t.Logf("new rejections=%d fails=%d active=%t", n, got.Fails, got.Active)
					}
					if got.Fails != n || got.Active != (n < 10) || got.DisabledByFailures != (n == 10) {
						t.Errorf("after %d failures got %d active=%t", n, got.Fails, got.Active)
					}
				}
				if len(later.calls) != 10 {
					t.Errorf("later sends=%d", len(later.calls))
				}
				assertRecipientCount(t, ctx.db, &models.UserNotificationSent{}, "user_notification_channel_id", ch.ID, 11)
				assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "user_notification_channel_id", ch.ID, 0)
			})
		})
	}
}
