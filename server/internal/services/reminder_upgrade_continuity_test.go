package services

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/database"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

// Fail the actual calendar-day write, after the schema change has committed.
func interruptReminderUpgrade(t *testing.T, db *gorm.DB, failures int) {
	t.Helper()
	if err := database.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Update().Before("gorm:update").Register("test:interrupt_reminder_day", func(tx *gorm.DB) {
		if failures > 0 && tx.Statement.Table == "contact_reminder_scheduled" {
			failures--
			tx.AddError(errors.New("calendar day write conflict"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	want := max(failures-1, 0)
	BackfillImportantDateReminderSchedules(db)
	if failures != want {
		t.Fatalf("remaining conflicts %d, expected %d", failures, want)
	}
}

func interruptReminderDiscovery(t *testing.T, db *gorm.DB, point string) {
	t.Helper()
	// Keep the fault active until startup finishes. Immediate retries
	// in the same outage cannot be the only copy of the boundary.
	failed := false
	offline := true
	fail := func(table string) func(*gorm.DB) {
		return func(tx *gorm.DB) {
			if offline && tx.Statement.Table == table {
				failed = true
				tx.AddError(errors.New("upgrade interrupted"))
			}
		}
	}
	var err error
	if point == "first_read" {
		err = db.Callback().Query().Before("gorm:query").Register("test:read_page", fail("contact_reminders"))
	} else {
		err = db.Callback().Create().Before("gorm:create").Register("test:save_boundary", fail("data_migrations"))
	}
	if err != nil {
		t.Fatal(err)
	}
	BackfillImportantDateReminderSchedules(db)
	offline = false
	if !failed {
		t.Fatal("expected upgrade interruption")
	}
}

func TestReminderUpgradeAcrossDeliveryTime(t *testing.T) {
	for _, tc := range []struct {
		name     string
		start    string
		failures int
		restart  bool
		want     int
	}{
		{"normal", "08:59", 0, false, 1},
		{"scan", "08:59", 1, false, 1},
		{"first_read", "08:59", 0, false, 1},
		{"save_boundary", "08:59", 0, true, 1},
		{"rolling_first_read", "08:59", 0, false, 1},
		{"rolling_save_boundary", "08:59", 0, false, 1},
		{"restart_next_day", "08:59", 1, true, 1},
		{"first_upgrade_after_hour", "09:01", 1, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			db := ctx.db
			ch := reminderChannelForTest(t, ctx)
			evening := addEveningChannel(t, ctx)
			useLegacyReminderSchema(t, db)
			// Existing conversion keys had no timestamp column.
			if err := db.Migrator().DropColumn(&models.DataMigration{}, "created_at"); err != nil {
				t.Fatal(err)
			}
			atReminderTime(t, "2026-02-28 "+tc.start, func(t *testing.T) {
				// An old replica can write the first pending row after schema
				// migration, before the service has scanned for legacy rows.
				rolling := strings.HasPrefix(tc.name, "rolling_")
				if rolling {
					if err := database.AutoMigrate(db); err != nil {
						t.Fatal(err)
					}
				}
				created := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
				birthday := models.ContactImportantDate{ContactID: ctx.contactID, Label: "Leap birthday", Year: new(2000), Month: new(2), Day: new(29), DatePrecision: "full", RemindMe: true, CreatedAt: created}
				if err := db.Create(&birthday).Error; err != nil {
					t.Fatal(err)
				}
				sent := time.Date(2026, 2, 28, 7, 0, 0, 0, time.UTC)
				r := models.ContactReminder{
					ContactID: ctx.contactID, ImportantDateID: &birthday.ID, Label: birthday.Label, Type: "recurring_year",
					Year: birthday.Year, Month: birthday.Month, Day: birthday.Day, CreatedAt: created, UpdatedAt: created,
					LastTriggeredAt: &sent, NumberTimesTriggered: 1,
				}
				if err := db.Omit("DateChangedAt").Create(&r).Error; err != nil {
					t.Fatal(err)
				}
				// The old scheduler normalized Feb 29 to March 1. The other
				// channel already sent on Feb 28 before its preference changed.
				stale := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
				rows := []models.ContactReminderScheduled{
					{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: stale, CreatedAt: created},
					{ContactReminderID: r.ID, UserNotificationChannelID: evening.ID, ScheduledAt: sent, TriggeredAt: &sent, CreatedAt: created},
					{ContactReminderID: r.ID, UserNotificationChannelID: evening.ID, ScheduledAt: stale.Add(9 * time.Hour), CreatedAt: created},
				}
				if err := db.Omit("StartDate").Create(&rows).Error; err != nil {
					t.Fatal(err)
				}
				point := strings.TrimPrefix(tc.name, "rolling_")
				if point == "first_read" || point == "save_boundary" {
					if !rolling {
						if err := database.AutoMigrate(db); err != nil {
							t.Fatal(err)
						}
					}
					interruptReminderDiscovery(t, db, point)
				} else {
					interruptReminderUpgrade(t, db, tc.failures)
				}
				var boundary models.DataMigration
				if err := db.First(&boundary, "name = ?", "reminder_local_days_started").Error; err != nil || !boundary.CreatedAt.Equal(time.Now()) {
					t.Errorf("startup boundary %v at %v: %v", boundary.CreatedAt, time.Now(), err)
				}
				var previous models.DataMigration
				if err := db.First(&previous, "name = ?", "explicit_birthdate_types").Error; err != nil || !previous.CreatedAt.IsZero() {
					t.Fatalf("existing conversion key: %+v, %v", previous, err)
				}
				time.Sleep(time.Minute + time.Second)
				if tc.restart {
					time.Sleep(24 * time.Hour)
					BackfillImportantDateReminderSchedules(db)
				}
				mail := &mockMailer{}
				scan := NewReminderSchedulerService(db, mail, nil)
				scan.ProcessDueReminders()
				if len(mail.calls) != tc.want || (tc.want == 1 && mail.calls[0].To != ch.Content) {
					t.Errorf("first scan at %v sent %d, want %d to morning channel", time.Now(), len(mail.calls), tc.want)
				}
				time.Sleep(24 * time.Hour)
				scan.ProcessDueReminders()
				var logged int64
				if err := db.Model(&models.UserNotificationSent{}).Count(&logged).Error; err != nil {
					t.Fatal(err)
				}
				var saved models.ContactReminder
				if err := db.First(&saved, r.ID).Error; err != nil {
					t.Fatal(err)
				}
				if len(mail.calls) != tc.want || int(logged) != tc.want || saved.NumberTimesTriggered != 1+tc.want {
					t.Errorf("mail=%d logged=%d triggered=%d", len(mail.calls), logged, saved.NumberTimesTriggered)
				}
				var history []models.ContactReminderScheduled
				if err := db.Order("id").Find(&history, "triggered_at IS NOT NULL").Error; err != nil {
					t.Fatal(err)
				}
				if len(history) != 1+tc.want {
					t.Fatalf("history count %d", len(history))
				}
				for _, row := range history {
					if ptrToStr(row.StartDate) != "2026-02-28" {
						t.Errorf("delivered date %q", ptrToStr(row.StartDate))
					}
				}
				var next []models.ContactReminderScheduled
				if err := db.Order("scheduled_at").Find(&next, "triggered_at IS NULL").Error; err != nil {
					t.Fatal(err)
				}
				if len(next) != 2 {
					t.Fatalf("pending count %d", len(next))
				}
				for i, hour := range []int{9, 18} {
					if next[i].UserNotificationChannelID != rows[2*i].UserNotificationChannelID || !next[i].ScheduledAt.Equal(time.Date(2027, 2, 28, hour, 0, 0, 0, time.UTC)) {
						t.Errorf("next delivery %d at %v", next[i].UserNotificationChannelID, next[i].ScheduledAt)
					}
				}
			})
		})
	}
}

func TestReminderUpgradePreferredTime(t *testing.T) {
	for _, tc := range []struct {
		name    string
		lead    time.Duration
		offsets []time.Duration
		retry   bool
		want    time.Duration
	}{
		{"early", 7 * 24 * time.Hour, []time.Duration{-time.Hour}, false, 0},
		{"late", 7 * 24 * time.Hour, []time.Duration{time.Hour}, false, 0},
		{"matching", 7 * 24 * time.Hour, []time.Duration{0}, false, 0},
		{"duplicates", 7 * 24 * time.Hour, []time.Duration{-time.Hour, -30 * time.Minute, 0, time.Hour}, false, 0},
		{"today", 2 * time.Hour, []time.Duration{-time.Hour}, false, 0},
		{"today_after_preference", -time.Minute, []time.Duration{time.Hour}, false, 0},
		{"overdue", 30 * time.Minute, []time.Duration{-time.Hour, 0}, false, -time.Hour},
		{"retry", 30 * time.Minute, []time.Duration{0, time.Hour}, true, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			db := ctx.db
			ch := reminderChannelForTest(t, ctx)
			if err := db.Model(&ch).Update("preferred_time", "10:00").Error; err != nil {
				t.Fatal(err)
			}
			useLegacyReminderSchema(t, db)
			due := time.Date(2026, 6, 8, 10, 0, 0, 0, time.UTC)
			atReminderTime(t, due.Add(-tc.lead).Format("2006-01-02 15:04"), func(t *testing.T) {
				created := due.AddDate(0, -1, 0)
				birthday := models.ContactImportantDate{ContactID: ctx.contactID, Label: "Birthday", Year: new(2000), Month: new(6), Day: new(8), DatePrecision: "full", RemindMe: true, CreatedAt: created}
				if err := db.Create(&birthday).Error; err != nil {
					t.Fatal(err)
				}
				r := models.ContactReminder{ContactID: ctx.contactID, ImportantDateID: &birthday.ID, Label: birthday.Label, Type: "recurring_year", Year: birthday.Year, Month: birthday.Month, Day: birthday.Day, CreatedAt: created, UpdatedAt: created}
				if err := db.Omit("DateChangedAt").Create(&r).Error; err != nil {
					t.Fatal(err)
				}
				var retryID uint
				for _, offset := range tc.offsets {
					row := models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: due.Add(offset), CreatedAt: created}
					if tc.retry && offset == tc.want {
						row.DueSince = new(due.Add(-time.Hour))
					}
					if err := db.Omit("StartDate").Create(&row).Error; err != nil {
						t.Fatal(err)
					}
					if row.DueSince != nil {
						retryID = row.ID
					}
				}
				if err := database.AutoMigrate(db); err != nil {
					t.Fatal(err)
				}
				want := due.Add(tc.want)
				for range 2 {
					BackfillImportantDateReminderSchedules(db)
					pending := onlyPendingReminder(t, ctx, r.ID)
					if !pending.ScheduledAt.Equal(want) || ptrToStr(pending.StartDate) != "2026-06-08" {
						t.Errorf("pending %v on %q, want %v", pending.ScheduledAt, ptrToStr(pending.StartDate), want)
					}
					if tc.retry && (pending.ID != retryID || pending.DueSince == nil || !pending.DueSince.Equal(due.Add(-time.Hour))) {
						t.Errorf("lost retry %d due since %v", pending.ID, pending.DueSince)
					}
				}
				mail := &mockMailer{}
				scan := NewReminderSchedulerService(db, mail, nil)
				for _, instant := range []time.Time{time.Now(), due.Add(-time.Hour), due.Add(-time.Minute), due, due.Add(time.Hour), due.Add(2 * time.Hour)} {
					if instant.Before(time.Now()) {
						continue
					}
					time.Sleep(time.Until(instant))
					scan.ProcessDueReminders()
					count := 1
					if instant.Before(want) {
						count = 0
					}
					if len(mail.calls) != count {
						t.Errorf("at %v: sent %d, want %d", instant, len(mail.calls), count)
					}
				}
				var logs int64
				if err := db.Model(&models.UserNotificationSent{}).Count(&logs).Error; err != nil || logs != 1 {
					t.Errorf("logged %d, err %v", logs, err)
				}
				if next := onlyPendingReminder(t, ctx, r.ID); !next.ScheduledAt.Equal(due.AddDate(1, 0, 0)) || next.DueSince != nil {
					t.Errorf("next %v due since %v", next.ScheduledAt, next.DueSince)
				}
			})
		})
	}
}

func TestReminderUpgradeDuringMove(t *testing.T) {
	for _, operation := range []string{"single", "bulk", "rollback"} {
		t.Run(operation, func(t *testing.T) {
			move, contact, source, target, owner := setupContactMoveTest(t)
			db := move.db
			ctx := importantDateTestCtx{db: db, contactID: contact, vaultID: source, userID: owner}
			ch := reminderChannelForTest(t, ctx)
			var user models.User
			if err := db.First(&user, "id = ?", owner).Error; err != nil {
				t.Fatal(err)
			}
			member := func(vault, email string) models.UserNotificationChannel {
				t.Helper()
				audience := reminderAudienceTestContext{db: db, vaultID: vault, accountID: user.AccountID}
				id := audience.createVaultMember(t, email)
				channel := models.UserNotificationChannel{UserID: &id, Type: "email", Content: email, PreferredTime: new("09:00"), Active: true, VerifiedAt: new(time.Now())}
				if err := db.Create(&channel).Error; err != nil {
					t.Fatal(err)
				}
				return channel
			}
			sourceOnly := member(source, "source@example.com")
			member(target, "destination@example.com")
			other, err := NewContactService(db).CreateContact(source, owner, dto.CreateContactRequest{FirstName: "Other"})
			if err != nil {
				t.Fatal(err)
			}
			useLegacyReminderSchema(t, db)
			atReminderTime(t, "2026-06-01 09:05", func(t *testing.T) {
				created := time.Now().AddDate(0, 0, -5)
				r := models.ContactReminder{ContactID: contact, Label: "Visit", Type: "one_time", Year: new(2026), Month: new(6), Day: new(1), CreatedAt: created, UpdatedAt: created}
				if err := db.Omit("DateChangedAt").Create(&r).Error; err != nil {
					t.Fatal(err)
				}
				due := time.Now().Add(-5 * time.Minute)
				rows := []models.ContactReminderScheduled{
					{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: due, CreatedAt: created},
					{ContactReminderID: r.ID, UserNotificationChannelID: sourceOnly.ID, ScheduledAt: due, CreatedAt: created},
				}
				if err := db.Omit("StartDate").Create(&rows).Error; err != nil {
					t.Fatal(err)
				}
				if operation == "rollback" {
					interruptReminderUpgrade(t, db, 2)
					if _, err := move.MoveMany([]string{contact, other.ID}, source, target, owner); err == nil {
						t.Fatal("move committed despite unresolved delivery")
					}
					var count int64
					if err := db.Model(&models.Contact{}).Where("vault_id = ?", source).Count(&count).Error; err != nil || count != 2 {
						t.Fatalf("source contacts %d, %v", count, err)
					}
					if err := db.Model(&models.ContactReminderScheduled{}).Where("start_date IS NULL").Count(&count).Error; err != nil || count != 2 {
						t.Fatalf("recoverable rows %d, %v", count, err)
					}
				} else {
					interruptReminderUpgrade(t, db, 1)
				}
				if operation == "single" {
					if moved, err := move.Move(contact, source, target, owner); err != nil || moved.VaultID != target {
						t.Fatalf("single move: %v", err)
					}
				} else if moved, err := move.MoveMany([]string{contact, other.ID}, source, target, owner); err != nil || len(moved.Contacts) != 2 {
					t.Fatalf("bulk move: %v", err)
				}
				mail := &mockMailer{}
				scan := NewReminderSchedulerService(db, mail, nil)
				scan.ProcessDueReminders()
				time.Sleep(time.Minute)
				scan.ProcessDueReminders()
				var logged int64
				if err := db.Model(&models.UserNotificationSent{}).Count(&logged).Error; err != nil {
					t.Fatal(err)
				}
				var parent models.ContactReminder
				if err := db.First(&parent, r.ID).Error; err != nil || parent.NumberTimesTriggered != 1 {
					t.Errorf("trigger count %d, error %v", parent.NumberTimesTriggered, err)
				}
				var saved []models.ContactReminderScheduled
				if err := db.Find(&saved).Error; err != nil {
					t.Fatal(err)
				}
				if len(mail.calls) != 1 || mail.calls[0].To != ch.Content || logged != 1 || len(saved) != 1 || saved[0].ID != rows[0].ID || saved[0].TriggeredAt == nil || !saved[0].ScheduledAt.Equal(due) {
					t.Errorf("expected only original continuing delivery, mail=%d logs=%d schedules=%d", len(mail.calls), logged, len(saved))
				}
			})
		})
	}
}

func TestReminderBackfillDiscoveryBatches(t *testing.T) {
	ctx := setupReminderAudienceTest(t)
	ctx.createVaultMember(t, "member@example.com")
	rows := make([]models.ContactReminder, reminderQueryBatchSize/2+2)
	for i := range rows {
		rows[i] = models.ContactReminder{ContactID: ctx.contactID, Label: "Visit", Type: "recurring_year", Month: new(6), Day: new(1)}
	}
	if err := ctx.db.CreateInBatches(rows, 50).Error; err != nil {
		t.Fatal(err)
	}
	keep := models.ContactReminderStart{ContactReminderID: rows[0].ID, UserID: ctx.ownerID, StartDate: "2001-06-01"}
	if err := ctx.db.Create(&keep).Error; err != nil {
		t.Fatal(err)
	}
	var discoveries int
	if err := ctx.db.Callback().Query().After("gorm:query").Register("test:count_start_discovery", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "AS contact_reminder_id, v.user_id") {
			discoveries++
		}
	}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{2, 1} {
		discoveries = 0
		if err := backfillReminderStarts(ctx.db); err != nil {
			t.Fatal(err)
		}
		var count int64
		if err := ctx.db.Model(&models.ContactReminderStart{}).Count(&count).Error; err != nil || int(count) != 2*len(rows) {
			t.Fatalf("starts=%d err=%v", count, err)
		}
		var saved models.ContactReminderStart
		if err := ctx.db.First(&saved, keep.ID).Error; err != nil || saved.StartDate != keep.StartDate {
			t.Fatalf("existing start=%q err=%v", saved.StartDate, err)
		}
		if discoveries != want {
			t.Errorf("discovery queries=%d want %d", discoveries, want)
		}
	}
}

// Rebuilding the future for an interval edit must also keep a delivery
// that became due under the old interval while its correction was blocked.
func TestReminderUpgradeBeforeIntervalChange(t *testing.T) {
	ctx := setupImportantDateTest(t)
	ch := reminderChannelForTest(t, ctx)
	useLegacyReminderSchema(t, ctx.db)
	atReminderTime(t, "2026-06-01 08:59", func(t *testing.T) {
		created := time.Now().AddDate(0, 0, -7)
		r := models.ContactReminder{
			ContactID: ctx.contactID, Label: "Visit", Type: "recurring_week",
			Year: new(2026), Month: new(5), Day: new(25), CreatedAt: created, UpdatedAt: created,
		}
		if err := ctx.db.Omit("DateChangedAt").Create(&r).Error; err != nil {
			t.Fatal(err)
		}
		due := time.Now().Add(time.Minute)
		row := models.ContactReminderScheduled{
			ContactReminderID: r.ID, UserNotificationChannelID: ch.ID,
			ScheduledAt: due.AddDate(0, 0, 7), CreatedAt: created,
		}
		if err := ctx.db.Omit("StartDate").Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		interruptReminderUpgrade(t, ctx.db, 1)
		time.Sleep(time.Minute + time.Second)
		if _, err := NewReminderService(ctx.db).Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{
			Label: r.Label, Type: r.Type, Year: r.Year, Month: r.Month, Day: r.Day, FrequencyNumber: new(2),
		}); err != nil {
			t.Fatal(err)
		}
		mail := &mockMailer{}
		scan := NewReminderSchedulerService(ctx.db, mail, nil)
		scan.ProcessDueReminders()
		scan.ProcessDueReminders()
		next := onlyPendingReminder(t, ctx, r.ID)
		if len(mail.calls) != 1 || mail.calls[0].To != ch.Content || !next.ScheduledAt.Equal(row.ScheduledAt) {
			t.Errorf("mail=%d, next=%v, expected one delivery and June 8", len(mail.calls), next.ScheduledAt)
		}
		var delivered models.ContactReminderScheduled
		if err := ctx.db.First(&delivered, row.ID).Error; err != nil || delivered.TriggeredAt == nil || !delivered.ScheduledAt.Equal(due) {
			t.Errorf("missing original occurrence at %v, %v", due, err)
		}
	})
}
