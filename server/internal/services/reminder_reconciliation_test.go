package services

import (
	"errors"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/database"
	"github.com/naiba/bonds/internal/dto"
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
		if err := reconcileReminderSchedules(ctx.db, time.Now().UTC()); !errors.Is(err, failure) {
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
		// The failed repair must not publish the old timestamps as event dates.
		checkOnlyReminderDay(t, ctx, r.ID, "2026-06-01")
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
		if err := reconcileReminderSchedules(tx, time.Now().UTC()); err != nil {
			return err
		}
		done = make(chan error, 1)
		go func() { done <- reconcileReminderSchedules(ctx.db, time.Now().UTC()) }()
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
		first := time.Now().UTC().Add(-time.Minute)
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

// Legacy edits replaced pending schedules but kept earlier deliveries.
// The first row can be yesterday's visit or last year's annual reminder.
func TestReminderUpgradeEditedOneTime(t *testing.T) {
	juneFirst := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	tomorrow := juneFirst.AddDate(0, 0, 1)
	for _, tt := range []struct {
		name, edited  string
		year          *int
		sent, due     time.Time
		channelEdited bool
	}{
		{"adjacent_days", "2026-06-01 10:01", new(2026), juneFirst, tomorrow, false},
		{"adjacent_yearless", "2026-06-01 10:01", nil, juneFirst, tomorrow, false},
		{"language_and_preference", "2026-06-01 10:01", new(2026), juneFirst, tomorrow.Add(time.Hour), true},
		{"before_backfill", "2026-06-01 10:01", new(2026), juneFirst, tomorrow.Add(time.Hour), true},
		{"changed_preference", "2026-06-01 10:01", new(2026), juneFirst, tomorrow.Add(time.Hour), true},
		{"annual_to_one_time", "2026-05-31 08:00", nil, juneFirst.AddDate(-1, 0, 0), juneFirst, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			ch := reminderChannelForTest(t, ctx)
			changed := tt.sent.Add(-time.Hour)
			if tt.channelEdited {
				changed = tt.sent.Add(2 * time.Minute)
				if tt.name == "language_and_preference" || tt.name == "before_backfill" {
					changed = changed.Add(time.Minute)
				}
				// The channel changed after delivery, but the recipient stayed in UTC.
				if err := ctx.db.Model(&models.User{}).Where("id = ?", ctx.userID).UpdateColumn("updated_at", tt.sent.Add(-48*time.Hour)).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := ctx.db.Model(&ch).UpdateColumns(map[string]any{"preferred_time": tt.due.Format("15:04"), "updated_at": changed}).Error; err != nil {
				t.Fatal(err)
			}
			useLegacyReminderSchema(t, ctx.db)
			atReminderTime(t, tt.edited, func(t *testing.T) {
				r := models.ContactReminder{
					ContactID: ctx.contactID, Label: "Visit", Type: "one_time",
					Year: tt.year, Month: new(6), Day: new(tt.due.Day()),
					CreatedAt: tt.sent.Add(-25 * time.Hour), UpdatedAt: time.Now(),
					LastTriggeredAt: &tt.sent, NumberTimesTriggered: 1,
				}
				if err := ctx.db.Omit("DateChangedAt").Create(&r).Error; err != nil {
					t.Fatal(err)
				}
				rows := []models.ContactReminderScheduled{
					{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: tt.sent, TriggeredAt: &tt.sent, CreatedAt: r.CreatedAt, UpdatedAt: tt.sent},
					{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: tt.due, CreatedAt: r.UpdatedAt, UpdatedAt: r.UpdatedAt},
				}
				if tt.channelEdited {
					if tt.name == "language_and_preference" || tt.name == "before_backfill" {
						time.Sleep(time.Minute)
						if err := NewPreferenceService(ctx.db).UpdateLocale(ctx.userID, dto.UpdateLocaleRequest{Locale: "zh"}); err != nil {
							t.Fatal(err)
						}
					}
					time.Sleep(4 * time.Minute)
					rows[1].CreatedAt = changed
					rows[1].UpdatedAt = changed
				}
				if err := ctx.db.Omit("StartDate").Create(&rows).Error; err != nil {
					t.Fatal(err)
				}
				if err := database.AutoMigrate(ctx.db); err != nil {
					t.Fatal(err)
				}
				// A channel can be rebuilt while the startup migration is
				// still working through other reminders.
				if tt.name == "before_backfill" {
					if _, err := NewNotificationService(ctx.db).Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Label: "Later", Content: ch.Content, PreferredTime: "12:00"}); err != nil {
						t.Fatal(err)
					}
					if got := onlyPendingReminder(t, ctx, r.ID); !got.ScheduledAt.Equal(tt.due.Add(time.Hour)) {
						t.Fatalf("channel rebuild moved tomorrow's reminder to %v", got.ScheduledAt)
					}
					if _, err := NewNotificationService(ctx.db).Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Label: "Visit", Content: ch.Content, PreferredTime: "11:00"}); err != nil {
						t.Fatal(err)
					}
					rows[1] = onlyPendingReminder(t, ctx, r.ID)
				}
				for range 2 {
					BackfillImportantDateReminderSchedules(ctx.db)
				}
				var past models.ContactReminderScheduled
				if err := ctx.db.First(&past, rows[0].ID).Error; err != nil || ptrToStr(past.StartDate) != tt.sent.Format(time.DateOnly) || past.TriggeredAt == nil || !past.TriggeredAt.Equal(tt.sent) {
					t.Errorf("history date %q triggered %v err %v", ptrToStr(past.StartDate), past.TriggeredAt, err)
				}
				checkOnlyReminderDay(t, ctx, r.ID, tt.due.Format(time.DateOnly))
				if got := onlyPendingReminder(t, ctx, r.ID); got.ID != rows[1].ID || !got.ScheduledAt.Equal(tt.due) {
					t.Fatalf("pending %d at %v", got.ID, got.ScheduledAt)
				}
				m := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, m, nil)
				scheduler.ProcessDueReminders()
				if len(m.calls) != 0 {
					t.Fatal("premature delivery")
				}
				time.Sleep(tt.due.Sub(time.Now()))
				scheduler.ProcessDueReminders()
				BackfillImportantDateReminderSchedules(ctx.db)
				scheduler.ProcessDueReminders()
				if len(m.calls) != 1 || m.calls[0].To != ch.Content {
					t.Fatalf("expected one delivery on %v, got %+v", tt.due, m.calls)
				}
			})
		})
	}
}

func TestReminderDeliveryTimestampPrecision(t *testing.T) {
	ctx := setupReminderSchedulerTest(t)
	ch := ctx.createEmailChannel(t)
	r := ctx.createReminder(t, "one_time", nil)
	// PostgreSQL stores microseconds, even when the original value
	// returned from Create still has all nine fractional digits.
	when := time.Now().UTC().Add(-time.Hour).Truncate(time.Second).Add(123456789 * time.Nanosecond)
	row := ctx.createScheduled(t, r.ID, ch.ID, when, nil)
	ctx.svc.processOne(row)
	var stored models.ContactReminderScheduled
	if err := ctx.db.First(&stored, row.ID).Error; err != nil {
		t.Fatal(err)
	}
	if len(ctx.mailer.calls) != 1 || stored.TriggeredAt == nil {
		t.Fatalf("scheduled %v, stored %v, trigger %v, sends %d", when, stored.ScheduledAt, stored.TriggeredAt, len(ctx.mailer.calls))
	}
	ctx.svc.ProcessDueReminders()
	if len(ctx.mailer.calls) != 1 {
		t.Fatalf("repeated delivery after scan: %d sends", len(ctx.mailer.calls))
	}
}

func TestReminderReconciliationDuringDueScan(t *testing.T) {
	for _, phase := range []string{"selected", "loaded", "sending"} {
		for _, kind := range []string{"one_time", "recurring_year"} {
			t.Run(kind+"/"+phase, func(t *testing.T) {
				ctx := setupImportantDateTest(t)
				ch := reminderChannelForTest(t, ctx)
				atReminderTime(t, "2026-06-01 09:01", func(t *testing.T) {
					// SQLite compares stored wall times against the UTC due scan.
					at := time.Now().UTC().Add(-time.Minute)
					due := at.AddDate(0, 0, 1)
					if kind == "recurring_year" {
						due = at.AddDate(1, 0, 0)
					}
					r := models.ContactReminder{ContactID: ctx.contactID, Label: "Visit", Type: kind, Year: new(due.Year()), Month: new(6), Day: new(due.Day())}
					if err := ctx.db.Create(&r).Error; err != nil {
						t.Fatal(err)
					}
					row := models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: at, StartDate: new(at.Format(time.DateOnly))}
					if err := ctx.db.Create(&row).Error; err != nil {
						t.Fatal(err)
					}
					corrected := false
					correct := func() {
						corrected = true
						// Begin with a dispatchable snapshot. Invalidate it only at
						// the selected race point so the repair still overlaps delivery.
						if err := ctx.db.Model(&row).UpdateColumn("start_date", nil).Error; err != nil {
							t.Fatal(err)
						}
						BackfillImportantDateReminderSchedules(ctx.db)
					}
					m := &preferenceChangeMailer{change: func() {}}
					if phase == "sending" {
						m.change = correct
					} else if err := ctx.db.Callback().Query().After("gorm:after_query").Register("test:reconcile_during_scan", func(tx *gorm.DB) {
						if corrected {
							return
						}
						switch selected := tx.Statement.Dest.(type) {
						case *[]models.ContactReminderScheduled:
							if phase == "selected" && len(*selected) == 1 && (*selected)[0].ID == row.ID {
								correct()
							}
						case *models.ContactReminderScheduled:
							if phase == "loaded" && selected.ID == row.ID {
								correct()
							}
						}
					}); err != nil {
						t.Fatal(err)
					}
					scheduler := NewReminderSchedulerService(ctx.db, m, nil)
					scheduler.ProcessDueReminders()
					alreadySent := 0
					if phase == "sending" {
						// The external call has started. Its result belongs to
						// the original instant, never to the corrected schedule.
						alreadySent = 1
					}
					if !corrected || len(m.calls) != alreadySent {
						t.Fatalf("corrected=%v early deliveries=%d", corrected, len(m.calls))
					}
					var history []models.ContactReminderScheduled
					if err := ctx.db.Where("contact_reminder_id = ? AND triggered_at IS NOT NULL", r.ID).Find(&history).Error; err != nil {
						t.Fatal(err)
					}
					if len(history) != alreadySent || (alreadySent == 1 && (!history[0].ScheduledAt.Equal(at) || ptrToStr(history[0].StartDate) != at.Format(time.DateOnly))) {
						t.Fatalf("wrong initial history %+v", history)
					}
					if p := onlyPendingReminder(t, ctx, r.ID); p.ID != row.ID || !p.ScheduledAt.Equal(due) {
						t.Fatalf("expected corrected schedule %d at %v, got %d at %v", row.ID, due, p.ID, p.ScheduledAt)
					}
					time.Sleep(due.Sub(time.Now()))
					scheduler.ProcessDueReminders()
					scheduler.ProcessDueReminders()
					if len(m.calls) != alreadySent+1 || m.calls[alreadySent].To != ch.Content {
						t.Errorf("deliveries %+v", m.calls)
					}
					var logged int64
					if err := ctx.db.Model(&models.UserNotificationSent{}).Where("user_notification_channel_id = ?", ch.ID).Count(&logged).Error; err != nil || logged != int64(alreadySent+1) {
						t.Errorf("logged %d deliveries, error %v", logged, err)
					}
				})
			})
		}
	}
}

// In the old schema delivering the morning message also updated the
// reminder timestamp, obscuring the conversion from annual to one-time.
func TestReminderUpgradePartlyDeliveredOneTime(t *testing.T) {
	ctx := setupImportantDateTest(t)
	morning, evening := reminderChannelForTest(t, ctx), addEveningChannel(t, ctx)
	useLegacyReminderSchema(t, ctx.db)
	atReminderTime(t, "2028-06-01 10:05", func(t *testing.T) {
		latest := time.Date(2028, 6, 1, 9, 0, 0, 0, time.UTC)
		prior := latest.AddDate(-1, 0, 0)
		r := models.ContactReminder{ContactID: ctx.contactID, Label: "Final", Type: "one_time", Month: new(6), Day: new(1), CreatedAt: prior.Add(-25 * time.Hour), UpdatedAt: latest, LastTriggeredAt: &latest, NumberTimesTriggered: 3}
		if err := ctx.db.Omit("DateChangedAt").Create(&r).Error; err != nil {
			t.Fatal(err)
		}
		for _, at := range []time.Time{prior, latest} {
			for _, ch := range []models.UserNotificationChannel{morning, evening} {
				due := at
				if ch.ID == evening.ID {
					due = at.Add(9 * time.Hour)
				}
				row := models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: due, CreatedAt: at.Add(-25 * time.Hour)}
				if due.Before(time.Now()) {
					row.TriggeredAt = &due
				}
				if err := ctx.db.Omit("StartDate").Create(&row).Error; err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := database.AutoMigrate(ctx.db); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			BackfillImportantDateReminderSchedules(ctx.db)
		}
		checkOnlyReminderDay(t, ctx, r.ID, "2028-06-01")
		pending := onlyPendingReminder(t, ctx, r.ID)
		if pending.UserNotificationChannelID != evening.ID || !pending.ScheduledAt.Equal(latest.Add(9*time.Hour)) {
			t.Fatalf("expected evening, got channel %d at %v", pending.UserNotificationChannelID, pending.ScheduledAt)
		}
		mail := &mockMailer{}
		svc := NewReminderSchedulerService(ctx.db, mail, nil)
		svc.ProcessDueReminders()
		if len(mail.calls) != 0 {
			t.Fatal("sent morning again")
		}
		time.Sleep(pending.ScheduledAt.Sub(time.Now()))
		svc.ProcessDueReminders()
		BackfillImportantDateReminderSchedules(ctx.db)
		svc.ProcessDueReminders()
		if len(mail.calls) != 1 || mail.calls[0].To != evening.Content {
			t.Fatalf("deliveries %+v", mail.calls)
		}
	})
}

func TestReminderReconciliationSkipsCurrentSchedules(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2028-06-01 08:00", func(t *testing.T) {
		r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Visit", Type: "recurring_week", Month: new(6), Day: new(1)})
		if err != nil {
			t.Fatal(err)
		}
		initial := onlyPendingReminder(t, ctx, r.ID)
		if ptrToStr(initial.StartDate) != "2028-06-01" {
			t.Errorf("initial day %q", ptrToStr(initial.StartDate))
		}
		if err := ctx.db.Model(&initial).UpdateColumn("start_date", nil).Error; err != nil {
			t.Fatal(err)
		}
		BackfillImportantDateReminderSchedules(ctx.db)
		if row := onlyPendingReminder(t, ctx, r.ID); row.ID != initial.ID || ptrToStr(row.StartDate) != "2028-06-01" {
			t.Errorf("migrated day %q", ptrToStr(row.StartDate))
		}
		time.Sleep(time.Hour)
		mail := &mockMailer{}
		NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
		if row := onlyPendingReminder(t, ctx, r.ID); len(mail.calls) != 1 || ptrToStr(row.StartDate) != "2028-06-08" {
			t.Errorf("successor %q sends %d", ptrToStr(row.StartDate), len(mail.calls))
		}
		individual := 0
		if err := ctx.db.Callback().Query().After("gorm:after_query").Register("test:count_reminder_reload", func(tx *gorm.DB) {
			if _, ok := tx.Statement.Dest.(*models.ContactReminder); ok {
				individual++
			}
		}); err != nil {
			t.Fatal(err)
		}
		BackfillImportantDateReminderSchedules(ctx.db)
		if individual != 0 {
			t.Errorf("already migrated reminders reloaded %d times", individual)
		}
	})
}

// A failed upgrade leaves the old timestamps visible to every scheduler.
// Neither those timestamps nor a later retry should count as a delivery.
func TestReminderUpgradeRecoversDuringScans(t *testing.T) {
	for _, tc := range []struct {
		name    string
		due     int
		oldDays []int
	}{
		{"overlap", 1, []int{2, 1}},
		{"too early", 3, []int{1, 1}},
		{"retime", 3, []int{1, 1}},
		{"timezone", 3, []int{1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			ch := reminderChannelForTest(t, ctx)
			if err := ctx.db.Model(&ch).Update("preferred_time", "10:00").Error; err != nil {
				t.Fatal(err)
			}
			useLegacyReminderSchema(t, ctx.db)
			atReminderTime(t, "2026-06-01 08:30", func(t *testing.T) {
				create := func(label string, due int, days ...int) uint {
					t.Helper()
					reminder := models.ContactReminder{ContactID: ctx.contactID, Label: label, Type: "one_time", Year: new(2026), Month: new(6), Day: &due}
					if err := ctx.db.Omit("DateChangedAt").Create(&reminder).Error; err != nil {
						t.Fatal(err)
					}
					for i, day := range days {
						row := models.ContactReminderScheduled{ContactReminderID: reminder.ID, UserNotificationChannelID: ch.ID, ScheduledAt: time.Date(2026, 6, day, 10, i, 0, 0, time.UTC)}
						if err := ctx.db.Omit("StartDate").Create(&row).Error; err != nil {
							t.Fatal(err)
						}
					}
					return reminder.ID
				}
				affected := create("Visit", tc.due, tc.oldDays...)
				healthy := create("Call", 1, 1)
				if err := database.AutoMigrate(ctx.db); err != nil {
					t.Fatal(err)
				}
				blocked := true
				conflicts := 0
				if err := ctx.db.Callback().Delete().Before("gorm:delete").Register("test:unavailable_cleanup", func(tx *gorm.DB) {
					if blocked && tx.Statement.Table == "contact_reminder_scheduled" {
						conflicts++
						tx.AddError(errors.New("cleanup conflict"))
					}
				}); err != nil {
					t.Fatal(err)
				}
				BackfillImportantDateReminderSchedules(ctx.db)
				if conflicts != 1 {
					t.Fatalf("expected a conflict during startup, got %d", conflicts)
				}
				mailer := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, mailer, nil)
				check := func(want int) {
					t.Helper()
					var logs int64
					if err := ctx.db.Model(&models.UserNotificationSent{}).Where("user_notification_channel_id = ?", ch.ID).Count(&logs).Error; err != nil {
						t.Fatal(err)
					}
					if len(mailer.calls) != want+1 || logs != int64(want+1) {
						t.Errorf("sends=%d logs=%d, want %d including independent reminder", len(mailer.calls), logs, want+1)
					}
					for id, n := range map[uint]int{affected: want, healthy: 1} {
						var saved models.ContactReminder
						if err := ctx.db.First(&saved, id).Error; err != nil {
							t.Fatal(err)
						}
						var triggered int64
						if err := ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ? AND triggered_at IS NOT NULL", id).Count(&triggered).Error; err != nil {
							t.Fatal(err)
						}
						if int(saved.NumberTimesTriggered) != n || triggered != int64(n) {
							t.Errorf("reminder %d counter=%d history=%d, want %d", id, saved.NumberTimesTriggered, triggered, n)
						}
					}
				}
				time.Sleep(92 * time.Minute)
				hour := 10
				switch tc.name {
				case "retime":
					service := NewNotificationService(ctx.db)
					edit := func(preferred string) error {
						_, err := service.Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, Label: "Home", PreferredTime: preferred})
						return err
					}
					if err := edit("10:00"); err != nil {
						t.Fatalf("unrelated label edit: %v", err)
					}
					if err := edit("11:00"); err == nil {
						t.Fatal("retimed an uncorrected delivery")
					}
					// A preference edit can happen before the first recovery tick.
					// It must not turn the old timestamps into real overdue retries.
					blocked = false
					hour = 11
					if err := edit("11:00"); err != nil {
						t.Fatal(err)
					}
					time.Sleep(time.Hour)
				case "timezone":
					service := NewPreferenceService(ctx.db)
					if _, err := service.UpdateAll(ctx.userID, dto.UpdatePreferencesRequest{Locale: "zh", Timezone: "UTC"}); err != nil {
						t.Fatalf("unrelated language edit: %v", err)
					}
					zone := dto.UpdateTimezoneRequest{Timezone: "America/New_York"}
					if err := service.UpdateTimezone(ctx.userID, zone); err == nil {
						t.Fatal("changed zone with an uncorrected delivery")
					}
					blocked = false
					hour = 14
					if err := service.UpdateTimezone(ctx.userID, zone); err != nil {
						t.Fatal(err)
					}
					time.Sleep(4 * time.Hour)
				}
				scheduler.ProcessDueReminders()
				time.Sleep(time.Minute)
				scheduler.ProcessDueReminders()
				check(0)
				blocked = false
				scheduler.ProcessDueReminders()
				if tc.due > 1 {
					check(0)
					var pending []models.ContactReminderScheduled
					if err := ctx.db.Find(&pending, "contact_reminder_id = ? AND triggered_at IS NULL", affected).Error; err != nil {
						t.Fatal(err)
					}
					if len(pending) != 1 || !pending[0].ScheduledAt.Equal(time.Date(2026, 6, tc.due, hour, 0, 0, 0, time.UTC)) {
						t.Fatalf("expected one corrected future delivery, got %+v", pending)
					}
					time.Sleep(48 * time.Hour)
					scheduler.ProcessDueReminders()
				}
				check(1)
				time.Sleep(24 * time.Hour)
				scheduler.ProcessDueReminders()
				check(1)
			})
		})
	}
}
