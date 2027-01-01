package services

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func reminderReplica(db *gorm.DB, offset time.Duration) *gorm.DB {
	return db.Session(&gorm.Session{NowFunc: func() time.Time { return time.Now().Add(offset) }})
}

func createReplicaReminder(t *testing.T, ctx importantDateTestCtx, label string) models.ContactReminderScheduled {
	t.Helper()
	next, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
		Label: label, Year: new(2026), Month: new(12), Day: new(19), Type: "one_time",
	})
	if err != nil {
		t.Fatal(err)
	}
	return onlyPendingReminder(t, ctx, next.ID)
}

func TestReminderReplicaFailureStreak(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
		ch := reminderChannelForTest(t, ctx)
		id := decemberBirthdayReminder(t, ctx)
		time.Sleep(time.Hour)
		fast, slow := reminderReplica(ctx.db, time.Minute), reminderReplica(ctx.db, 0)
		fail := &mockMailer{sendErr: errors.New("provider rejected")}
		success := &mockMailer{}
		check := func(want int, active bool) {
			t.Helper()
			got := reminderChannelForTest(t, ctx)
			if got.Fails != want || got.Active != active || got.DisabledByFailures == active {
				t.Errorf("want %d failures active=%t, got %d active=%t automatic=%t", want, active, got.Fails, got.Active, got.DisabledByFailures)
			}
		}
		// A fast replica's failure is followed by a slow replica's success.
		NewReminderSchedulerService(fast, fail, nil).ProcessDueReminders()
		check(1, true)
		NewReminderSchedulerService(slow, success, nil).ProcessDueReminders()
		check(0, true)
		// The next acceptance moves the other way. Even an identical
		// timestamp must not suppress the rejections that follow.
		createReplicaReminder(t, ctx, "Visit")
		NewReminderSchedulerService(fast, success, nil).ProcessDueReminders()
		createReplicaReminder(t, ctx, "Call")
		for i := 1; i <= maxChannelFails; i++ {
			NewReminderSchedulerService(slow, fail, nil).ProcessDueReminders()
			if i == 1 || i >= maxChannelFails-1 {
				check(i, i < maxChannelFails)
			}
		}
		NewReminderSchedulerService(fast, success, nil).ProcessDueReminders()
		if len(fail.calls) != 11 || len(success.calls) != 2 {
			t.Fatalf("rejects=%d accepts=%d", len(fail.calls), len(success.calls))
		}
		check(10, false)
		notifications := NewNotificationService(ctx.db)
		if _, err := notifications.Toggle(ch.ID, ctx.userID); err != nil {
			t.Fatal(err)
		}
		check(0, true)
		// The rejected Call is still due after an automatic shutdown.
		NewReminderSchedulerService(slow, fail, nil).ProcessDueReminders()
		check(1, true)
		createReplicaReminder(t, ctx, "Follow up")
		for range 2 {
			NewReminderSchedulerService(slow, success, nil).ProcessDueReminders()
		}
		check(0, true)
		if len(fail.calls) != 12 || len(success.calls) != 4 {
			t.Fatalf("after restart rejects=%d accepts=%d", len(fail.calls), len(success.calls))
		}
		for _, label := range []string{"Call", "Follow up"} {
			delivered := 0
			for _, call := range success.calls[2:] {
				if strings.Contains(call.Body, label) {
					delivered++
				}
			}
			if delivered != 1 {
				t.Errorf("%s delivered %d times after restart", label, delivered)
			}
		}
		assertRecipientCount(t, ctx.db, &models.UserNotificationSent{}, "user_notification_channel_id", ch.ID, 16)
		assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "user_notification_channel_id", ch.ID, 0)
		if next := onlyPendingReminder(t, ctx, id); ptrToStr(next.StartDate) != "2027-12-19" {
			t.Errorf("birthday advanced incorrectly: %v", next.ScheduledAt)
		}
	})
}

func TestReminderReplicaAcceptanceOrder(t *testing.T) {
	for _, scenario := range []string{"late_confirmation", "equal_clocks", "slow_provider", "manual_reset", "read_outage"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
				ch := reminderChannelForTest(t, ctx)
				if err := ctx.db.Model(&ch).Update("fails", 9).Error; err != nil {
					t.Fatal(err)
				}
				first := onlyPendingReminder(t, ctx, decemberBirthdayReminder(t, ctx))
				second := createReplicaReminder(t, ctx, "Visit")
				outage := interruptReminderConfirmation(t, ctx)
				if scenario == "read_outage" {
					const hook = "test:unavailable_history"
					if err := ctx.db.Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
						if outage.Load() {
							tx.AddError(errors.New("read unavailable"))
						}
					}); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { ctx.db.Callback().Query().Remove(hook) })
				}
				offset := time.Minute
				if scenario == "equal_clocks" {
					offset = 0
				}
				if scenario == "slow_provider" {
					offset = -offset
				}
				failure := &mockMailer{sendErr: errors.New("rejected")}
				reject := func() {
					NewReminderSchedulerService(reminderReplica(ctx.db, -offset), failure, nil).processOne(&second)
				}
				success := &preferenceChangeMailer{change: func() {
					if scenario == "slow_provider" {
						reject()
					} else {
						outage.Store(true)
					}
				}}
				time.Sleep(time.Hour + time.Minute)
				if scenario == "read_outage" {
					if err := ctx.db.Model(&ch).Update("fails", 8).Error; err != nil {
						t.Fatal(err)
					}
					reject()
					if reminderChannelForTest(t, ctx).Fails != 9 {
						t.Fatal("missing prior failure")
					}
				}
				NewReminderSchedulerService(reminderReplica(ctx.db, offset), success, nil).processOne(&first)
				outage.Store(false)
				want := 1
				if scenario == "slow_provider" {
					want = 0
				} else {
					reject()
					if paused := reminderChannelForTest(t, ctx); paused.Active || paused.Fails != 10 || !paused.DisabledByFailures {
						t.Fatal("expected automatic pause before recovery")
					}
					if scenario == "manual_reset" {
						if _, err := NewNotificationService(ctx.db).Toggle(ch.ID, ctx.userID); err != nil {
							t.Fatal(err)
						}
						second = createReplicaReminder(t, ctx, "Follow up")
						reject()
					}
				}
				time.Sleep(time.Minute)
				for range 2 {
					if err := recoverReminderReceipts(ctx.db); err != nil {
						t.Fatal(err)
					}
				}
				got := reminderChannelForTest(t, ctx)
				if !got.Active || got.DisabledByFailures || got.Fails != want {
					t.Errorf("after recovery got failures=%d active=%t automatic=%t, want %d active", got.Fails, got.Active, got.DisabledByFailures, want)
				}
				rejections := 1
				if scenario == "manual_reset" || scenario == "read_outage" {
					rejections++
				}
				if len(success.calls) != 1 || len(failure.calls) != rejections {
					t.Fatalf("unexpected delivery counts %d/%d", len(success.calls), len(failure.calls))
				}
				assertRecipientCount(t, ctx.db, &models.UserNotificationSent{}, "user_notification_channel_id", ch.ID, int64(1+rejections))
				assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "user_notification_channel_id", ch.ID, 0)
			})
		})
	}
}

// The accepting replica has returned from Send, but has not recorded the
// receipt or even observed its wall clock. Run the other sender at that gap.
func TestReminderFailuresAfterProviderReturn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rejects int
		offset  time.Duration
	}{
		{"later_rejection", 1, time.Minute},
		{"last_active", 9, 0},
		{"automatic_pause", 10, -time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			withBirthdaySchedulers(t, ctx, func(t *testing.T, db *gorm.DB) {
				ch := reminderChannelForTest(t, ctx)
				first := onlyPendingReminder(t, ctx, decemberBirthdayReminder(t, ctx))
				second := createReplicaReminder(t, ctx, "Visit")
				time.Sleep(time.Hour + time.Minute)
				accepted := &mockMailer{}
				rejected := &mockMailer{sendErr: errors.New("provider rejected")}
				ran := false
				sender := db.Session(&gorm.Session{NowFunc: func() time.Time {
					if !ran && len(accepted.calls) == 1 {
						ran = true
						for range tc.rejects {
							NewReminderSchedulerService(reminderReplica(ctx.db, -tc.offset), rejected, nil).processOne(&second)
						}
						if got := reminderChannelForTest(t, ctx); got.Fails != tc.rejects || got.Active != (tc.rejects < 10) {
							t.Fatalf("before confirmation got %d failures active=%t", got.Fails, got.Active)
						}
					}
					return time.Now().Add(tc.offset)
				}})
				NewReminderSchedulerService(sender, accepted, nil).processOne(&first)
				for range 2 {
					if err := recoverReminderReceipts(ctx.db); err != nil {
						t.Fatal(err)
					}
				}
				got := reminderChannelForTest(t, ctx)
				t.Logf("after recovery accepts=%d rejects=%d fails=%d active=%t automatic=%t", len(accepted.calls), len(rejected.calls), got.Fails, got.Active, got.DisabledByFailures)
				if !ran || len(accepted.calls) != 1 || len(rejected.calls) != tc.rejects || got.Fails != tc.rejects || got.Active != (tc.rejects < 10) || got.DisabledByFailures != (tc.rejects == 10) {
					t.Errorf("expected %d later rejections to survive confirmation", tc.rejects)
				}
				assertRecipientCount(t, ctx.db, &models.UserNotificationSent{}, "user_notification_channel_id", ch.ID, int64(tc.rejects+1))
				assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "user_notification_channel_id", ch.ID, 0)
				if tc.rejects == 10 {
					NewReminderSchedulerService(ctx.db, accepted, nil).ProcessDueReminders()
					if len(accepted.calls) != 1 {
						t.Error("paused channel sent again")
					}
				}
			})
		})
	}
}

// A live claim held outside this scheduler's pool cannot share observations
// of provider returns. Its channel must wait, without starting an attempt.
func TestReminderForeignChannelDelivery(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
		ch := reminderChannelForTest(t, ctx)
		first := decemberBirthdayReminder(t, ctx)
		second := createReplicaReminder(t, ctx, "Visit")
		foreign := models.ContactReminderDeliveryClaim{ContactReminderID: first, UserNotificationChannelID: ch.ID}
		if err := ctx.db.Create(&foreign).Error; err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		mail := &mockMailer{sendErr: errors.New("rejected")}
		NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
		if len(mail.calls) != 0 || onlyPendingReminder(t, ctx, second.ContactReminderID).DueSince != nil || reminderChannelForTest(t, ctx).Fails != 0 {
			t.Fatal("delivery passed a live foreign sender")
		}
		assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "user_notification_channel_id", ch.ID, 1)
		if err := ctx.db.Delete(&foreign).Error; err != nil {
			t.Fatal(err)
		}
		NewReminderSchedulerService(ctx.db, mail, nil).processOne(&second)
		if len(mail.calls) != 1 || reminderChannelForTest(t, ctx).Fails != 1 {
			t.Fatal("lost deferred rejection")
		}
		mail.sendErr = nil
		for range 2 {
			NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
		}
		if len(mail.calls) != 3 || reminderChannelForTest(t, ctx).Fails != 0 {
			t.Fatal("unexpected sends or failures after restart")
		}
		assertRecipientCount(t, ctx.db, &models.UserNotificationSent{}, "user_notification_channel_id", ch.ID, 3)
		assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "user_notification_channel_id", ch.ID, 0)
	})
}

// Delay only the failure transaction's reply. Other senders see the real
// database outcome before the failing scheduler has returned from Commit.
type reminderCommitPool struct {
	gorm.ConnPool
	commit func(*sql.Tx) error
}

func (p *reminderCommitPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := p.ConnPool.(gorm.TxBeginner).BeginTx(ctx, opts)
	if err != nil || p.commit == nil {
		return tx, err
	}
	commit := p.commit
	p.commit = nil
	return &reminderCommitTx{tx, commit}, nil
}

type reminderCommitTx struct {
	*sql.Tx
	commit func(*sql.Tx) error
}

func (tx *reminderCommitTx) Commit() error { return tx.commit(tx.Tx) }

func TestReminderFailureCommitBeforeAcceptance(t *testing.T) {
	for _, tc := range []struct {
		name  string
		later int
	}{
		{"reset", 0},
		{"last_active", 9},
		{"automatic_pause", 10},
		{"lost_commit_reply", 9},
		{"rollback", 1},
		{"expired_rollback", 0},
		{"reused_history_id", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			withBirthdaySchedulers(t, ctx, func(t *testing.T, db *gorm.DB) {
				ch := reminderChannelForTest(t, ctx)
				first := onlyPendingReminder(t, ctx, decemberBirthdayReminder(t, ctx))
				second := createReplicaReminder(t, ctx, "Visit")
				rollback := tc.name == "rollback" || tc.name == "expired_rollback" || tc.name == "reused_history_id"
				var third models.ContactReminderScheduled
				if tc.name == "reused_history_id" {
					third = createReplicaReminder(t, ctx, "Call")
				}
				// A non-zero streak exposes a delayed success incorrectly
				// including history-only failures in its remaining suffix.
				if rollback {
					if err := ctx.db.Model(&ch).Update("fails", 2).Error; err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(time.Hour + time.Minute)
				entered, accept := make(chan struct{}), make(chan struct{})
				accepted := &preferenceChangeMailer{change: func() { close(entered); <-accept }}
				// After a rollback, SQLite may reuse that history ID for a
				// different rejection between acceptance and confirmation.
				confirm := make(chan struct{})
				sender := db.Session(&gorm.Session{NowFunc: func() time.Time {
					if rollback && len(accepted.calls) == 1 {
						<-confirm
					}
					return time.Now()
				}})
				confirmed := make(chan struct{})
				go func() {
					defer close(confirmed)
					NewReminderSchedulerService(sender, accepted, nil).processOne(&first)
				}()
				<-entered
				visible, reply := make(chan error), make(chan struct{})
				failing := ctx.db.WithContext(t.Context())
				rejected := &preferenceChangeMailer{mockMailer: mockMailer{sendErr: errors.New("rejected")}, change: func() {
					if tc.name == "expired_rollback" {
						if err := ctx.db.Where("contact_reminder_id = ?", second.ContactReminderID).Delete(&models.ContactReminderDeliveryClaim{}).Error; err != nil {
							t.Error(err)
						}
					}
					failing.Statement.ConnPool = &reminderCommitPool{failing.Statement.ConnPool, func(tx *sql.Tx) error {
						if rollback {
							visible <- tx.Rollback()
						} else {
							visible <- tx.Commit()
						}
						<-reply
						if tc.name == "lost_commit_reply" || rollback {
							return errors.New("commit interrupted")
						}
						return nil
					}}
				}}
				finished := make(chan struct{})
				go func() {
					defer close(finished)
					NewReminderSchedulerService(failing, rejected, nil).processOne(&second)
				}()
				err := <-visible
				prior := 1
				if rollback {
					prior = 2
				}
				before := reminderChannelForTest(t, ctx)
				if err != nil || before.Fails != prior {
					t.Errorf("before acceptance: commit=%v failures=%d want %d", err, before.Fails, prior)
				}
				close(accept)
				// Drain the successful sender up to its next blocking point.
				synctest.Wait()
				later := &mockMailer{sendErr: errors.New("provider rejected")}
				if tc.name == "reused_history_id" {
					NewReminderSchedulerService(ctx.db, later, nil).processOne(&third)
				}
				close(reply)
				<-finished
				if tc.name == "rollback" {
					NewReminderSchedulerService(ctx.db, later, nil).processOne(&second)
				}
				close(confirm)
				<-confirmed
				if got := reminderChannelForTest(t, ctx); got.Fails != len(later.calls) || !got.Active || got.DisabledByFailures {
					t.Errorf("acceptance left %d failures, active=%t, want %d", got.Fails, got.Active, len(later.calls))
				}
				for range tc.later - len(later.calls) {
					NewReminderSchedulerService(ctx.db, later, nil).processOne(&second)
				}
				for range 2 {
					if err := recoverReminderReceipts(ctx.db); err != nil {
						t.Fatal(err)
					}
				}
				got := reminderChannelForTest(t, ctx)
				t.Logf("before=%d later=%d failures=%d active=%t automatic=%t", before.Fails, tc.later, got.Fails, got.Active, got.DisabledByFailures)
				if len(accepted.calls) != 1 || len(rejected.calls) != 1 || len(later.calls) != tc.later || got.Fails != tc.later || got.Active != (tc.later < 10) || got.DisabledByFailures != (tc.later == 10) {
					t.Errorf("expected only %d subsequent failures", tc.later)
				}
				// The provider returned a rejection even when its first history
				// transaction rolled back. Count sends, not successful commits.
				var history []models.UserNotificationSent
				if err := ctx.db.Where("user_notification_channel_id = ?", ch.ID).Find(&history).Error; err != nil {
					t.Fatal(err)
				}
				var successes, early, subsequent int
				for _, attempt := range history {
					switch {
					case attempt.Error == nil:
						successes++
					case *attempt.Error == "rejected":
						early++
					case *attempt.Error == "provider rejected":
						subsequent++
					default:
						t.Errorf("unexpected rejection: %s", *attempt.Error)
					}
				}
				t.Logf("history: early=%d successes=%d later=%d", early, successes, subsequent)
				if early != 1 || successes != 1 || subsequent != tc.later {
					t.Errorf("want one early rejection, one acceptance and %d later rejections", tc.later)
				}
				onlyPendingReminder(t, ctx, second.ContactReminderID)
				assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "user_notification_channel_id", ch.ID, 0)
			})
		})
	}
}
