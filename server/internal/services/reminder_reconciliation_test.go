package services

import (
	"errors"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/database"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func useLegacyReminderSchema(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.Migrator().DropTable(&models.ContactReminderStart{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrator().DropColumn(&models.ContactReminderScheduled{}, "start_date"); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrator().DropColumn(&models.ContactReminder{}, "date_changed_at"); err != nil {
		t.Fatal(err)
	}
}

// Old concurrent date and preferred-time edits could leave the June 2
// schedule alongside June 1. Both project to June 1 after migration.
func TestReminderUpgradeOverlappingDeliveries(t *testing.T) {
	ctx := setupImportantDateTest(t)
	ch := reminderChannelForTest(t, ctx)
	other := addEveningChannel(t, ctx)
	if err := ctx.db.Model(&ch).Update("preferred_time", "10:00").Error; err != nil {
		t.Fatal(err)
	}
	useLegacyReminderSchema(t, ctx.db)
	atReminderTime(t, "2026-06-01 08:30", func(t *testing.T) {
		r := models.ContactReminder{ContactID: ctx.contactID, Label: "Visit", Type: "one_time", Year: new(2026), Month: new(6), Day: new(1)}
		if err := ctx.db.Omit("DateChangedAt").Create(&r).Error; err != nil {
			t.Fatal(err)
		}
		at := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
		rows := []models.ContactReminderScheduled{
			{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: at.AddDate(0, 0, 1)},
			{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: at},
			{ContactReminderID: r.ID, UserNotificationChannelID: other.ID, ScheduledAt: at.Add(8 * time.Hour)},
		}
		if err := ctx.db.Omit("StartDate").Create(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if err := database.AutoMigrate(ctx.db); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			BackfillImportantDateReminderSchedules(ctx.db)
			var pending []models.ContactReminderScheduled
			if err := ctx.db.Order("id").Find(&pending, "triggered_at IS NULL").Error; err != nil {
				t.Fatal(err)
			}
			if len(pending) != 2 || pending[0].ID != rows[1].ID || !pending[0].ScheduledAt.Equal(at) || pending[1].ID != rows[2].ID || !pending[1].ScheduledAt.Equal(at.Add(8*time.Hour)) {
				t.Errorf("expected the two original valid deliveries, got %d", len(pending))
			}
		}
		m := &mockMailer{}
		scheduler := NewReminderSchedulerService(ctx.db, m, nil)
		time.Sleep(91 * time.Minute)
		scheduler.ProcessDueReminders()
		if len(m.calls) != 1 || m.calls[0].To != ch.Content {
			t.Errorf("first scan: %+v", m.calls)
		}
		BackfillImportantDateReminderSchedules(ctx.db)
		time.Sleep(24 * time.Hour)
		scheduler.ProcessDueReminders()
		if len(m.calls) != 2 || m.calls[1].To != other.Content {
			t.Errorf("expected one per channel: %+v", m.calls)
		}
	})
}

// Local midnight divides occurrences, even if the UTC dates differ.
// Keep the due retry and the following week, without duplicating that
// week when the first delivery succeeds.
func TestReminderUpgradeRecurringLocalDay(t *testing.T) {
	ctx := setupImportantDateTest(t)
	ch := reminderChannelForTest(t, ctx)
	if err := ctx.db.Model(&models.User{}).Where("id = ?", ctx.userID).Update("timezone", "Asia/Tokyo").Error; err != nil {
		t.Fatal(err)
	}
	atReminderTime(t, "2026-06-01 00:01", func(t *testing.T) {
		r := models.ContactReminder{ContactID: ctx.contactID, Label: "Call", Type: "recurring_week", Year: new(2026), Month: new(6), Day: new(1)}
		if err := ctx.db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
		at := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		retry := models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: at.Add(-time.Hour)}
		next := models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: at.AddDate(0, 0, 7)}
		for _, row := range []*models.ContactReminderScheduled{&retry, &next} {
			if err := ctx.db.Create(row).Error; err != nil {
				t.Fatal(err)
			}
		}
		// A whole batch of duplicate rows must not reset the day check.
		duplicates := make([]models.ContactReminderScheduled, 100)
		for i := range duplicates {
			duplicates[i] = models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: at.Add(4 * time.Hour)}
		}
		if err := ctx.db.Create(&duplicates).Error; err != nil {
			t.Fatal(err)
		}
		BackfillImportantDateReminderSchedules(ctx.db)
		var pending []models.ContactReminderScheduled
		if err := ctx.db.Order("id").Find(&pending, "triggered_at IS NULL").Error; err != nil {
			t.Fatal(err)
		}
		if len(pending) != 2 || pending[0].ID != retry.ID || pending[1].ID != next.ID {
			t.Fatalf("expected one retry and next week, got %d rows", len(pending))
		}
		m := &mockMailer{}
		scheduler := NewReminderSchedulerService(ctx.db, m, nil)
		scheduler.ProcessDueReminders()
		if len(m.calls) != 1 || onlyPendingReminder(t, ctx, r.ID).ID != next.ID {
			t.Fatal("retry replaced next week's delivery")
		}
		time.Sleep(7 * 24 * time.Hour)
		scheduler.ProcessDueReminders()
		if len(m.calls) != 2 || !onlyPendingReminder(t, ctx, r.ID).ScheduledAt.Equal(at.AddDate(0, 0, 14)) {
			t.Fatal("weekly series duplicated or stopped")
		}
	})
}

func TestReminderReconciliationRollsBackOnConflictDeletionFailure(t *testing.T) {
	ctx := setupImportantDateTest(t)
	ch := reminderChannelForTest(t, ctx)
	atReminderTime(t, "2026-06-01 08:00", func(t *testing.T) {
		r := models.ContactReminder{ContactID: ctx.contactID, Label: "Visit", Type: "one_time", Year: new(2026), Month: new(6), Day: new(1)}
		if err := ctx.db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
		var rows []models.ContactReminderScheduled
		for _, d := range []int{2, 3} {
			rows = append(rows, models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: time.Date(2026, 6, d, 9, 0, 0, 0, time.UTC)})
		}
		if err := ctx.db.Create(&rows).Error; err != nil {
			t.Fatal(err)
		}
		failure := errors.New("cannot remove duplicate")
		if err := ctx.db.Callback().Delete().Before("gorm:delete").Register("test:reject_duplicate_delete", func(tx *gorm.DB) {
			if tx.Statement.Table == "contact_reminder_scheduled" {
				tx.AddError(failure)
			}
		}); err != nil {
			t.Fatal(err)
		}
		if err := reconcileReminderSchedules(ctx.db); !errors.Is(err, failure) {
			t.Errorf("expected conflict failure, got %v", err)
		}
		var after []models.ContactReminderScheduled
		if err := ctx.db.Order("id").Find(&after).Error; err != nil || len(after) != len(rows) {
			t.Fatalf("rows=%d err=%v", len(after), err)
		}
		for i, row := range after {
			if row.ID != rows[i].ID || !row.ScheduledAt.Equal(rows[i].ScheduledAt) {
				t.Errorf("partially updated row %d at %v", row.ID, row.ScheduledAt)
			}
		}
	})
}

// During rolling upgrades another instance can see the same two legacy rows
// until the first repair commits. Both must finish with the same survivor.
func TestReminderUpgradeConcurrentReconciliation(t *testing.T) {
	ctx := setupImportantDateTest(t)
	if ctx.db.Dialector.Name() != "postgres" {
		t.Skip("requires PostgreSQL row locks")
	}
	r := models.ContactReminder{ContactID: ctx.contactID, Label: "Visit", Type: "one_time", Year: new(2099), Month: new(6), Day: new(1)}
	if err := ctx.db.Create(&r).Error; err != nil {
		t.Fatal(err)
	}
	ch := reminderChannelForTest(t, ctx)
	for _, d := range []int{2, 3} {
		row := models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: time.Date(2099, 6, d, 9, 0, 0, 0, time.UTC)}
		if err := ctx.db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	var done chan error
	err := ctx.db.Transaction(func(tx *gorm.DB) error {
		var pid int
		if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
			return err
		}
		if err := reconcileReminderSchedules(tx); err != nil {
			return err
		}
		done = make(chan error, 1)
		go func() { done <- reconcileReminderSchedules(ctx.db) }()
		return waitForReminderLockConflict(ctx.db, pid)
	})
	if done != nil {
		if otherErr := <-done; otherErr != nil {
			t.Errorf("second reconciliation: %v", otherErr)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	got := onlyPendingReminder(t, ctx, r.ID)
	if got.UserNotificationChannelID != ch.ID || !got.ScheduledAt.Equal(time.Date(2099, 6, 1, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("unexpected surviving delivery: %d %v", got.UserNotificationChannelID, got.ScheduledAt)
	}
}

// Amman observed 00:30 twice on this date. Reconciliation should keep
// the first due delivery and must not postpone it by an hour.
func TestReminderUpgradeRepeatedMidnight(t *testing.T) {
	ctx := setupImportantDateTest(t)
	ch := reminderChannelForTest(t, ctx)
	if err := ctx.db.Model(&models.User{}).Where("id = ?", ctx.userID).Update("timezone", "Asia/Amman").Error; err != nil {
		t.Fatal(err)
	}
	atReminderTime(t, "2021-10-28 21:31", func(t *testing.T) {
		r := models.ContactReminder{ContactID: ctx.contactID, Label: "Visit", Type: "one_time", Year: new(2021), Month: new(10), Day: new(29)}
		if err := ctx.db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
		first := time.Now().Add(-time.Minute)
		for _, at := range []time.Time{first, first.Add(time.Hour)} {
			row := models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: at}
			if err := ctx.db.Create(&row).Error; err != nil {
				t.Fatal(err)
			}
		}
		BackfillImportantDateReminderSchedules(ctx.db)
		if got := onlyPendingReminder(t, ctx, r.ID); !got.ScheduledAt.Equal(first) {
			t.Errorf("postponed first 00:30 at %v to %v", first, got.ScheduledAt)
		}
		m := &mockMailer{}
		scheduler := NewReminderSchedulerService(ctx.db, m, nil)
		scheduler.ProcessDueReminders()
		if len(m.calls) != 1 {
			t.Errorf("first 00:30 deliveries = %d", len(m.calls))
		}
		time.Sleep(time.Hour)
		scheduler.ProcessDueReminders()
		if len(m.calls) != 1 {
			t.Errorf("after second 00:30 deliveries = %d", len(m.calls))
		}
	})
}
