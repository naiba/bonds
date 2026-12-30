package services

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

// Stop immediately after Send returned, before the first transaction or
// clock observation. A channel lock alone cannot order these outcomes.
func TestReminderRejectionBeforeAcceptance(t *testing.T) {
	for _, tc := range []struct {
		name           string
		later          int
		delayedReceipt bool
		beforeResume   bool
	}{
		{"reset", 0, false, false},
		{"last_active", 9, false, false},
		{"automatic_pause", 10, false, false},
		{"late_receipt", 1, true, false},
		{"later_rejection_commits_first", 3, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			withBirthdaySchedulers(t, ctx, func(t *testing.T, db *gorm.DB) {
				ch := reminderChannelForTest(t, ctx)
				if err := ctx.db.Model(&ch).Update("fails", 2).Error; err != nil {
					t.Fatal(err)
				}
				first := onlyPendingReminder(t, ctx, decemberBirthdayReminder(t, ctx))
				second := createReplicaReminder(t, ctx, "Visit")
				third := createReplicaReminder(t, ctx, "Call")
				outage := interruptReminderConfirmation(t, ctx)
				time.Sleep(time.Hour + time.Minute)
				early := &mockMailer{sendErr: errors.New("early rejection")}
				returned, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
				paused := false
				sender := db.Session(&gorm.Session{NowFunc: func() time.Time {
					if !paused && len(early.calls) > 0 {
						close(returned)
						paused = true
						<-resume
					}
					return time.Now().Add(time.Minute)
				}})

				go func() {
					defer close(done)
					NewReminderSchedulerService(sender, early, nil).processOne(&first)
				}()
				select {
				case <-returned:
				case <-done:
					t.Fatal("rejection did not reach the observation point")
				}
				accepted := &preferenceChangeMailer{change: func() { outage.Store(tc.delayedReceipt) }}
				NewReminderSchedulerService(reminderReplica(ctx.db, -time.Minute), accepted, nil).processOne(&second)
				outage.Store(false)
				later := &mockMailer{sendErr: errors.New("later rejection")}
				reject := func() { NewReminderSchedulerService(ctx.db, later, nil).processOne(&third) }
				if tc.beforeResume {
					reject()
				}
				close(resume)
				<-done
				for range tc.later - len(later.calls) {
					reject()
				}
				time.Sleep(2 * deliveryWriteRetry)
				for range 2 {
					if err := recoverReminderReceipts(ctx.db); err != nil {
						t.Fatal(err)
					}
				}
				got := reminderChannelForTest(t, ctx)
				t.Logf("early=%d accepted=%d later=%d failures=%d active=%t automatic=%t", len(early.calls), len(accepted.calls), len(later.calls), got.Fails, got.Active, got.DisabledByFailures)
				if len(early.calls) != 1 || len(accepted.calls) != 1 || len(later.calls) != tc.later || got.Fails != tc.later || got.Active != (tc.later < 10) || got.DisabledByFailures != (tc.later >= 10) {
					t.Errorf("want only %d failures after the acceptance", tc.later)
				}
				assertRecipientCount(t, ctx.db, &models.UserNotificationSent{}, "user_notification_channel_id", ch.ID, int64(2+tc.later))
				assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "user_notification_channel_id", ch.ID, 0)
				onlyPendingReminder(t, ctx, first.ContactReminderID)
				onlyPendingReminder(t, ctx, third.ContactReminderID)
			})
		})
	}
}

func TestReminderRejectionCommitRecovery(t *testing.T) {
	for _, outcome := range []string{"rollback", "lost_reply", "redirected_lost_reply", "redirected_rollback", "expired_lost_reply", "expired_rollback"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
				ch := reminderChannelForTest(t, ctx)
				first := onlyPendingReminder(t, ctx, decemberBirthdayReminder(t, ctx))
				second := createReplicaReminder(t, ctx, "Visit")
				time.Sleep(time.Hour)
				success := &mockMailer{}
				NewReminderSchedulerService(ctx.db, success, nil).processOne(&first)
				failing := ctx.db.WithContext(t.Context())
				interrupted := false
				want := 1
				rejection := &preferenceChangeMailer{mockMailer: mockMailer{sendErr: errors.New("rejected")}, change: func() {
					switch outcome {
					case "redirected_lost_reply", "redirected_rollback":
						want = 2
						if err := ctx.db.Model(&ch).Updates(map[string]any{"content": "changed@example.com", "fails": want}).Error; err != nil {
							t.Fatal(err)
						}
					case "expired_lost_reply", "expired_rollback":
						// Expiry while the provider is working does not cancel its result.
						if err := ctx.db.Where("contact_reminder_id = ?", second.ContactReminderID).Delete(&models.ContactReminderDeliveryClaim{}).Error; err != nil {
							t.Fatal(err)
						}
					}
					failing.Statement.ConnPool = &reminderCommitPool{failing.Statement.ConnPool, func(tx *sql.Tx) error {
						interrupted = true
						if outcome == "rollback" || outcome == "redirected_rollback" || outcome == "expired_rollback" {
							if err := tx.Rollback(); err != nil {
								t.Fatal(err)
							}
						} else if err := tx.Commit(); err != nil {
							t.Fatal(err)
						}
						return errors.New("commit interrupted")
					}}
				}}
				NewReminderSchedulerService(failing, rejection, nil).processOne(&second)
				time.Sleep(2 * deliveryWriteRetry)
				for range 2 {
					if err := recoverReminderReceipts(ctx.db); err != nil {
						t.Fatal(err)
					}
				}
				got := reminderChannelForTest(t, ctx)
				t.Logf("interrupted=%t accepts=%d rejects=%d failures=%d", interrupted, len(success.calls), len(rejection.calls), got.Fails)
				if !interrupted || len(success.calls) != 1 || len(rejection.calls) != 1 || got.Fails != want || !got.Active || got.DisabledByFailures {
					t.Error("a later rejection must be accounted for exactly once at its own destination")
				}
				assertRecipientCount(t, ctx.db, &models.UserNotificationSent{}, "user_notification_channel_id", ch.ID, 2)
				assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "user_notification_channel_id", ch.ID, 0)
				onlyPendingReminder(t, ctx, second.ContactReminderID)
			})
		})
	}
}

// The provider rejected a delivery while the database could not record
// history or update the streak. A retry must not call Send a second time.
func TestReminderRejectionStorageOutage(t *testing.T) {
	for _, tc := range []struct {
		name      string
		successes int
	}{
		{"still_failing", 0},
		{"accepted_during_outage", 1},
		{"two_acceptances", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			withBirthdaySchedulers(t, ctx, func(t *testing.T, sender *gorm.DB) {
				ch := reminderChannelForTest(t, ctx)
				first := onlyPendingReminder(t, ctx, decemberBirthdayReminder(t, ctx))
				var successes []models.ContactReminderScheduled
				for range tc.successes {
					successes = append(successes, createReplicaReminder(t, ctx, "Visit"))
				}
				third := createReplicaReminder(t, ctx, "Call")
				outage := interruptReminderConfirmation(t, ctx)
				time.Sleep(time.Hour)
				early := &preferenceChangeMailer{mockMailer: mockMailer{sendErr: errors.New("storage unavailable during rejection")}, change: func() { outage.Store(true) }}
				NewReminderSchedulerService(sender, early, nil).processOne(&first)
				time.Sleep(deliveryWriteRetry + time.Second)
				outage.Store(false)
				accepted := &mockMailer{}
				want := 2
				for i := range successes {
					NewReminderSchedulerService(ctx.db, accepted, nil).processOne(&successes[i])
					want = 1
				}
				later := &mockMailer{sendErr: errors.New("another rejection")}
				NewReminderSchedulerService(ctx.db, later, nil).processOne(&third)
				time.Sleep(2 * deliveryWriteRetry)
				for range 2 {
					if err := recoverReminderReceipts(ctx.db); err != nil {
						t.Fatal(err)
					}
				}
				got := reminderChannelForTest(t, ctx)
				t.Logf("reset=%t early=%d accepts=%d later=%d failures=%d", tc.successes > 0, len(early.calls), len(accepted.calls), len(later.calls), got.Fails)
				if len(early.calls) != 1 || len(accepted.calls) != tc.successes || len(later.calls) != 1 || got.Fails != want || !got.Active || got.DisabledByFailures {
					t.Errorf("expected %d failures after recovery", want)
				}
				assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "user_notification_channel_id", ch.ID, 0)
				assertRecipientCount(t, ctx.db, &models.UserNotificationSent{}, "user_notification_channel_id", ch.ID, int64(2+len(accepted.calls)))
				onlyPendingReminder(t, ctx, first.ContactReminderID)
				onlyPendingReminder(t, ctx, third.ContactReminderID)
			})
		})
	}
}
