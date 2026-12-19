package services

import (
	"errors"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Hold the row the real editor writes, then let delivery reach its first
// conflicting lock. The editor must still be able to replace the schedule.
func TestReminderDeliveryOverlappingEdit(t *testing.T) {
	for _, edit := range []string{"retry_change_time", "rename", "change_date"} {
		t.Run(edit, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			if ctx.db.Dialector.Name() != "postgres" {
				t.Skip("requires PostgreSQL row locks")
			}
			ch := reminderChannelForTest(t, ctx)
			if err := ctx.db.Model(&ch).Update("preferred_time", "00:00").Error; err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Visit", Type: "one_time", Year: new(now.Year()), Month: new(int(now.Month())), Day: new(now.Day())})
			if err != nil {
				t.Fatal(err)
			}
			if edit == "retry_change_time" {
				failed := &mockMailer{sendErr: errors.New("offline")}
				NewReminderSchedulerService(ctx.db, failed, nil).ProcessDueReminders()
				if len(failed.calls) != 1 || reminderChannelForTest(t, ctx).Fails != 1 {
					t.Fatal("missing failed first attempt")
				}
			}
			m := &mockMailer{}
			s := NewReminderSchedulerService(ctx.db, m, nil)
			var done chan struct{}
			err = ctx.db.Transaction(func(tx *gorm.DB) error {
				var pid int
				if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
					return err
				}
				parent, id := any(&models.ContactReminder{}), r.ID
				if edit == "retry_change_time" {
					parent, id = &models.UserNotificationChannel{}, ch.ID
				}
				if err := tx.Clauses(clause.Locking{Strength: "NO KEY UPDATE"}).First(parent, id).Error; err != nil {
					return err
				}
				done = make(chan struct{})
				go func() { defer close(done); s.ProcessDueReminders() }()
				if err := waitForReminderLockConflict(ctx.db, pid); err != nil {
					return err
				}
				if edit == "retry_change_time" {
					_, err := NewNotificationService(tx).Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "23:59"})
					return err
				}
				date := now
				if edit == "change_date" {
					date = now.AddDate(0, 0, 1)
				}
				_, err := NewReminderService(tx).Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{
					Label: "Renamed", Type: r.Type, Year: new(date.Year()), Month: new(int(date.Month())), Day: new(date.Day()),
				})
				return err
			})
			if done == nil {
				t.Fatalf("editor setup failed: %v", err)
			}
			if err != nil {
				t.Errorf("transaction failed: %v", err)
			}
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("delivery did not finish")
			}
			s.ProcessDueReminders()
			var rows []models.ContactReminderScheduled
			if err := ctx.db.Where("contact_reminder_id = ?", r.ID).Order("id").Find(&rows).Error; err != nil {
				t.Fatal(err)
			}
			want := 1
			if edit == "change_date" {
				want = 2
			}
			if len(rows) != want || rows[0].TriggeredAt == nil || len(m.calls) != 1 {
				t.Fatalf("expected one committed delivery, schedules=%d sends=%d", len(rows), len(m.calls))
			}
			if edit == "change_date" && (rows[1].TriggeredAt != nil || !rows[1].ScheduledAt.Equal(civilDay(now).AddDate(0, 0, 1))) {
				t.Errorf("new date consumed or lost: %s, triggered %v", rows[1].ScheduledAt, rows[1].TriggeredAt)
			}
			var tracked models.ContactReminder
			if err := ctx.db.First(&tracked, r.ID).Error; err != nil || tracked.NumberTimesTriggered != 1 || tracked.LastTriggeredAt == nil || (edit == "rename" && tracked.Label != "Renamed") {
				t.Errorf("tracking or rename lost: %+v %v", tracked, err)
			}
			if got := reminderChannelForTest(t, ctx); got.Fails != 0 || (edit == "retry_change_time" && ptrToStr(got.PreferredTime) != "23:59") {
				t.Errorf("channel state %+v", got)
			}
			var logs int64
			if err := ctx.db.Model(&models.UserNotificationSent{}).Where("user_notification_channel_id = ? AND error IS NULL", ch.ID).Count(&logs).Error; err != nil || logs != 1 {
				t.Errorf("success logs=%d err=%v", logs, err)
			}
		})
	}
}

func waitForReminderLockConflict(db *gorm.DB, pid int) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting bool
		if err := db.Raw("SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE ? = ANY(pg_blocking_pids(pid)))", pid).Scan(&waiting).Error; err != nil {
			return err
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("second transaction did not wait")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil
}

// When delivery owns the channel first, an editor reading the old failure
// count must not write it back after a successful retry.
func TestReminderDeliveryBeforeChannelEdit(t *testing.T) {
	ctx := setupImportantDateTest(t)
	if ctx.db.Dialector.Name() != "postgres" {
		t.Skip("requires PostgreSQL row locks")
	}
	ch := reminderChannelForTest(t, ctx)
	if err := ctx.db.Model(&ch).Updates(map[string]any{"preferred_time": "00:00", "fails": 1}).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
		Label: "Visit", Type: "one_time", Year: new(now.Year()), Month: new(int(now.Month())), Day: new(now.Day()),
	})
	if err != nil {
		t.Fatal(err)
	}
	var edited chan error
	m := &mockMailer{}
	err = ctx.db.Transaction(func(tx *gorm.DB) error {
		var pid int
		if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
			return err
		}
		NewReminderSchedulerService(tx, m, nil).ProcessDueReminders()
		edited = make(chan error, 1)
		go func() {
			_, err := NewNotificationService(ctx.db).Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "23:59"})
			edited <- err
		}()
		return waitForReminderLockConflict(ctx.db, pid)
	})
	if edited != nil {
		if err := <-edited; err != nil {
			t.Fatal(err)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	NewReminderSchedulerService(ctx.db, m, nil).ProcessDueReminders()
	got := reminderChannelForTest(t, ctx)
	var pending int64
	if err := ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ? AND triggered_at IS NULL", r.ID).Count(&pending).Error; err != nil {
		t.Fatal(err)
	}
	if len(m.calls) != 1 || pending != 0 || ptrToStr(got.PreferredTime) != "23:59" || got.Fails != 0 {
		t.Errorf("deliveries=%d pending=%d preferred=%s failures=%d", len(m.calls), pending, ptrToStr(got.PreferredTime), got.Fails)
	}
}
