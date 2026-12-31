package services

import (
	"errors"
	"testing"
	"time"

	"github.com/emersion/go-ical"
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

// Keep the first edit uncommitted until PostgreSQL confirms the second
// writer is waiting. Both requests originate from the same initial form.
func TestReminderConcurrentEditors(t *testing.T) {
	for _, test := range []struct {
		first, second string
		day, hour     int
	}{
		{"date", "reminder_label", 1, 9},
		{"time", "channel_label", 1, 9},
		{"time", "date", 2, 18},
		{"date", "time", 2, 18},
		{"date", "enable", 2, 9},
		{"enable", "date", 2, 9},
		{"date", "timezone", 2, 9},
		{"timezone", "date", 2, 9},
		{"timezone", "restore_zone", 1, 9},
	} {
		t.Run(test.first+"_then_"+test.second, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			if ctx.db.Dialector.Name() != "postgres" {
				t.Skip("requires PostgreSQL row locks")
			}
			ch := reminderChannelForTest(t, ctx)
			if err := ctx.db.Model(&models.User{}).Where("id = ?", ctx.userID).Update("timezone", "UTC").Error; err != nil {
				t.Fatal(err)
			}
			// Enabling starts with no pending row for either editor to lock.
			active := test.first != "enable" && test.second != "enable"
			if err := ctx.db.Model(&ch).Updates(map[string]any{"preferred_time": "09:00", "active": active, "verified_at": time.Now()}).Error; err != nil {
				t.Fatal(err)
			}
			r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Visit", Type: "one_time", Year: new(2099), Month: new(1), Day: new(1)})
			if err != nil {
				t.Fatal(err)
			}
			edit := func(db *gorm.DB, field string) error {
				switch field {
				case "date", "reminder_label":
					day := 1
					if field == "date" {
						day = 2
					}
					_, err := NewReminderService(db).Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{Label: "Edited visit", Type: r.Type, Year: r.Year, Month: r.Month, Day: &day})
					return err
				case "enable":
					_, err := NewNotificationService(db).Toggle(ch.ID, ctx.userID)
					return err
				case "timezone", "restore_zone":
					zone := "Asia/Shanghai"
					if field == "restore_zone" {
						zone = "UTC"
					}
					return NewPreferenceService(db).UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: zone})
				case "time", "channel_label":
					hour := "09:00"
					if field == "time" {
						hour = "18:00"
					}
					_, err := NewNotificationService(db).Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Label: "Edited channel", Content: ch.Content, PreferredTime: hour})
					return err
				default:
					return errors.New("unknown edit")
				}
			}
			var done chan error
			err = ctx.db.Transaction(func(tx *gorm.DB) error {
				var pid int
				if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
					return err
				}
				if err := edit(tx, test.first); err != nil {
					return err
				}
				done = make(chan error, 1)
				go func() { done <- edit(ctx.db, test.second) }()
				return waitForReminderLockConflict(ctx.db, pid)
			})
			if done != nil {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			loc := time.UTC
			if (test.first == "timezone" || test.second == "timezone") && test.second != "restore_zone" {
				loc = time.FixedZone("Shanghai", 8*3600)
			}
			want := time.Date(2099, 1, test.day, test.hour, 0, 0, 0, loc)
			var stored models.ContactReminder
			if err := ctx.db.First(&stored, r.ID).Error; err != nil {
				t.Fatal(err)
			}
			assertOptionalInt(t, "saved day", stored.Day, &test.day)
			if got := ptrToStr(reminderChannelForTest(t, ctx).PreferredTime); got != want.Format("15:04") {
				t.Errorf("saved time %s, want %s", got, want.Format("15:04"))
			}
			if dt := exportedReminder(t, ctx, r.ID).Get(ical.PropDateTimeStart); dt == nil || dt.Value != want.Format("20060102") {
				t.Errorf("DTSTART %v, want %s", dt, want.Format("20060102"))
			}
			row := onlyPendingReminder(t, ctx, r.ID)
			if row.UserNotificationChannelID != ch.ID || !row.ScheduledAt.Equal(want) {
				t.Errorf("pending channel %d at %v, want channel %d at %v", row.UserNotificationChannelID, row.ScheduledAt, ch.ID, want)
			}
		})
	}
}

// Two instances can both discover the same unscheduled important date.
func TestReminderConcurrentBackfill(t *testing.T) {
	ctx := setupImportantDateTest(t)
	if ctx.db.Dialector.Name() != "postgres" {
		t.Skip("requires PostgreSQL row locks")
	}
	birthday, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label: "Birthday", Year: new(1990), Month: new(1), Day: new(1), RemindMe: new(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	var reminder models.ContactReminder
	if err := ctx.db.Where("important_date_id = ?", birthday.ID).First(&reminder).Error; err != nil {
		t.Fatal(err)
	}
	if err := deletePendingReminders(ctx.db, "contact_reminder_id = ?", reminder.ID); err != nil {
		t.Fatal(err)
	}
	var done chan struct{}
	err = ctx.db.Transaction(func(tx *gorm.DB) error {
		var pid int
		if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
			return err
		}
		BackfillImportantDateReminderSchedules(tx)
		done = make(chan struct{})
		go func() { defer close(done); BackfillImportantDateReminderSchedules(ctx.db) }()
		return waitForReminderLockConflict(ctx.db, pid)
	})
	if done != nil {
		<-done
	}
	if err != nil {
		t.Fatal(err)
	}
	row := onlyPendingReminder(t, ctx, reminder.ID)
	if row.UserNotificationChannelID != reminderChannelForTest(t, ctx).ID || row.ScheduledAt.UTC().Format("01-02 15:04") != "01-01 09:00" {
		t.Errorf("wrong birthday delivery %d %v", row.UserNotificationChannelID, row.ScheduledAt)
	}
}

func TestReminderBatchImportantDateEditDuringDelete(t *testing.T) {
	testConcurrentBatchDateEdit(t, "delete")
}

func TestReminderBatchImportantDateEditDuringReschedule(t *testing.T) {
	t.Run("editor", func(t *testing.T) { testConcurrentBatchDateEdit(t, "editor") })
	t.Run("scheduler", func(t *testing.T) { testConcurrentBatchDateEdit(t, "scheduler") })
}

func testConcurrentBatchDateEdit(t *testing.T, operation string) {
	deleting := operation == "delete"
	ctx := setupImportantDateTest(t)
	if ctx.db.Dialector.Name() != "postgres" {
		t.Skip("requires PostgreSQL row locks")
	}
	for _, fk := range []struct {
		model any
		field string
	}{
		{&models.Contact{}, "Reminders"},
		{&models.ContactReminderScheduled{}, "ContactReminder"},
		{&models.ContactReminderScheduled{}, "UserNotificationChannel"},
	} {
		if err := ctx.db.Migrator().CreateConstraint(fk.model, fk.field); err != nil {
			t.Fatal(err)
		}
		if !ctx.db.Migrator().HasConstraint(fk.model, fk.field) {
			t.Fatalf("missing foreign key %s", fk.field)
		}
	}
	changes := &dto.ImportantDateChangesRequest{}
	var lastID uint
	for i, label := range []string{"Birthday", "Visit"} {
		d, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
			Label: label, Year: new(2099), Month: new(5), Day: new(i + 1), RemindMe: new(true),
		})
		if err != nil {
			t.Fatal(err)
		}
		var linked models.ContactReminder
		if err := ctx.db.First(&linked, "important_date_id = ?", d.ID).Error; err != nil {
			t.Fatal(err)
		}
		lastID = linked.ID
		changes.Update = append(changes.Update, dto.UpdateImportantDateWithIDRequest{
			ID: d.ID, ImportantDate: dto.UpdateImportantDateRequest{
				Label: label, Year: new(2099), Month: new(6), Day: new(i + 1), RemindMe: new(true),
			},
		})
	}
	var edited chan error
	err := ctx.db.Transaction(func(tx *gorm.DB) error {
		var pid int
		if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
			return err
		}
		// Both editor operations lock the owner before the reminder. Leave
		// the actual edit uncommitted instead of taking the locks in reverse.
		var scheduled models.ContactReminder
		switch operation {
		case "delete":
			if err := NewReminderService(tx).Delete(lastID, ctx.contactID, ctx.vaultID); err != nil {
				return err
			}
		case "editor":
			updated, err := NewReminderService(tx).Update(lastID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{
				Label: "Visit", Type: "recurring_year", Year: new(2099), Month: new(5), Day: new(3),
			})
			if err != nil {
				return err
			}
			if updated.ID != lastID || updated.Day == nil || *updated.Day != 3 {
				return errors.New("uncommitted reschedule missing")
			}
		case "scheduler":
			if err := reminderWrite(tx).First(&scheduled, lastID).Error; err != nil {
				return err
			}
		}
		edited = make(chan error, 1)
		go func() {
			_, err := NewContactService(ctx.db).UpdateContact(ctx.contactID, ctx.vaultID, ctx.userID, dto.UpdateContactRequest{FirstName: "John", ImportantDateChanges: changes})
			edited <- err
		}()
		if err := waitForReminderLockConflict(ctx.db, pid); err != nil || operation != "scheduler" {
			return err
		}
		// Scheduling still starts at the second reminder, without the
		// contact lock. The waiting batch must not hold its recipients.
		return rescheduleEditedReminder(tx, &scheduled, &scheduled, nil)
	})
	if edited == nil {
		t.Fatalf("lock setup: %v", err)
	}
	if editErr := <-edited; err != nil || editErr != nil {
		t.Fatalf("reminder=%v batch=%v", err, editErr)
	}
	var reminders []models.ContactReminder
	if err := ctx.db.Order("important_date_id").Find(&reminders, "contact_id = ?", ctx.contactID).Error; err != nil || len(reminders) != 2 {
		t.Fatalf("linked reminders=%d err=%v", len(reminders), err)
	}
	for i, r := range reminders {
		if (r.ID == lastID) != (i == 1 && !deleting) {
			t.Fatalf("unexpected reminder identity %d after editing %d (deleting=%t)", r.ID, lastID, deleting)
		}
		if r.ImportantDateID == nil || *r.ImportantDateID != changes.Update[i].ID || *r.Month != 6 || *r.Day != i+1 {
			t.Fatalf("stale reminder %+v", r)
		}
		var date models.ContactImportantDate
		if err := ctx.db.First(&date, *r.ImportantDateID).Error; err != nil || *date.Month != 6 || *date.Day != i+1 || *date.Year != 2099 {
			t.Fatalf("stale date %+v err=%v", date, err)
		}
		p := onlyPendingReminder(t, ctx, r.ID)
		if !p.ScheduledAt.Equal(time.Date(2099, 6, i+1, 9, 0, 0, 0, time.UTC)) {
			t.Errorf("schedule %s", p.ScheduledAt)
		}
	}
}

// An uncommitted membership is invisible to deletion's recipient lookup.
// Exercise both commit orders with the joining member's channels disabled.
func TestReminderDeleteDuringVaultJoin(t *testing.T) {
	for _, first := range []string{"join", "delete"} {
		t.Run(first, func(t *testing.T) {
			ctx := setupVaultUserReminderSchedulingTest(t)
			db := ctx.service.db
			if db.Dialector.Name() != "postgres" {
				t.Skip("requires PostgreSQL row locks")
			}
			if err := db.Model(&models.UserNotificationChannel{}).Where("id = ?", ctx.channelID).Update("active", false).Error; err != nil {
				t.Fatal(err)
			}
			r := ctx.createReminder(t, dto.CreateReminderRequest{Label: "Annual visit", Type: "recurring_year", Month: new(6), Day: new(2)})
			join := func(tx *gorm.DB) error {
				_, err := NewVaultUsersService(tx).Add(ctx.vaultID, dto.AddVaultUserRequest{Email: ctx.userEmail, Permission: models.PermissionEditor})
				return err
			}
			remove := func(tx *gorm.DB) error {
				return NewReminderService(tx).Delete(r.ID, ctx.contactID, ctx.vaultID)
			}
			before, after := join, remove
			if first == "delete" {
				before, after = remove, join
			}
			var done chan error
			err := db.Transaction(func(tx *gorm.DB) error {
				var pid int
				if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
					return err
				}
				if err := before(tx); err != nil {
					return err
				}
				done = make(chan error, 1)
				go func() { done <- after(db) }()
				return waitForReminderLockConflict(db, pid)
			})
			if done != nil {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, model := range []any{&models.ContactReminder{}, &models.ContactReminderStart{}, &models.ContactReminderScheduled{}} {
				var count int64
				if err := db.Model(model).Count(&count).Error; err != nil || count != 0 {
					t.Errorf("%T after concurrent join and delete: count=%d err=%v", model, count, err)
				}
			}
			var membership models.UserVault
			if err := db.First(&membership, "user_id = ? AND vault_id = ?", ctx.userID, ctx.vaultID).Error; err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Neither insert is visible to the other transaction. Both orders must
// schedule the joining member exactly once, even for a new vault's first reminder.
func TestReminderCreationDuringVaultJoin(t *testing.T) {
	for _, kind := range []string{"birthday", "weekly"} {
		for _, first := range []string{"join", "create"} {
			t.Run(kind+"/"+first, func(t *testing.T) {
				ctx := setupVaultUserReminderSchedulingTest(t)
				db := ctx.service.db
				if db.Dialector.Name() != "postgres" {
					t.Skip("requires PostgreSQL row locks")
				}
				for _, fk := range []struct {
					model any
					field string
				}{
					{&models.Contact{}, "Reminders"},
					{&models.ContactReminderScheduled{}, "ContactReminder"},
					{&models.ContactReminderScheduled{}, "UserNotificationChannel"},
				} {
					if err := db.Migrator().CreateConstraint(fk.model, fk.field); err != nil {
						t.Fatal(err)
					}
					if !db.Migrator().HasConstraint(fk.model, fk.field) {
						t.Fatal(fk.field)
					}
				}
				// A pending owner delivery prevents the empty-reminder startup
				// fallback from masking a missed schedule for the new member.
				if err := db.Model(&models.UserNotificationChannel{}).Where("user_id = ?", ctx.ownerID).Update("active", true).Error; err != nil {
					t.Fatal(err)
				}
				join := func(tx *gorm.DB) error {
					_, err := NewVaultUsersService(tx).Add(ctx.vaultID, dto.AddVaultUserRequest{Email: ctx.userEmail, Permission: models.PermissionEditor})
					return err
				}
				create := func(tx *gorm.DB) error {
					if kind == "birthday" {
						_, err := NewImportantDateService(tx).Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{Label: "Birthday", Month: new(6), Day: new(2), RemindMe: new(true)})
						return err
					}
					_, err := NewReminderService(tx).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Weekly visit", Type: "recurring_week", Month: new(6), Day: new(2)})
					return err
				}
				before, after := join, create
				if first == "create" {
					before, after = create, join
				}
				var done chan error
				err := db.Transaction(func(tx *gorm.DB) error {
					var pid int
					if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
						return err
					}
					if err := before(tx); err != nil {
						return err
					}
					done = make(chan error, 1)
					go func() { done <- after(db) }()
					return waitForReminderLockConflict(db, pid)
				})
				if done != nil {
					if e := <-done; e != nil {
						t.Fatal(e)
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				var r models.ContactReminder
				if err := db.First(&r, "contact_id = ?", ctx.contactID).Error; err != nil {
					t.Fatal(err)
				}
				for _, restart := range []bool{false, true} {
					if restart {
						BackfillImportantDateReminderSchedules(db)
					}
					var members, starts int64
					var pending []models.ContactReminderScheduled
					if err := db.Model(&models.UserVault{}).Where("vault_id = ? AND user_id = ?", ctx.vaultID, ctx.userID).Count(&members).Error; err != nil {
						t.Fatal(err)
					}
					if err := db.Model(&models.ContactReminderStart{}).Where("contact_reminder_id = ? AND user_id = ?", r.ID, ctx.userID).Count(&starts).Error; err != nil {
						t.Fatal(err)
					}
					if err := db.Where("contact_reminder_id = ? AND triggered_at IS NULL", r.ID).Order("user_notification_channel_id").Find(&pending).Error; err != nil {
						t.Fatal(err)
					}
					if members != 1 || starts != 1 || len(pending) != 2 {
						t.Fatalf("restart=%v member=%d starts=%d total pending=%d", restart, members, starts, len(pending))
					}
					var deliveries int
					for _, row := range pending {
						if row.UserNotificationChannelID == ctx.channelID {
							deliveries++
							local := row.ScheduledAt.In(ctx.location)
							if local.Format("15:04") != "07:30" || ptrToStr(row.StartDate) != local.Format(time.DateOnly) {
								t.Errorf("restart=%v incorrect member schedule at %s on %s", restart, local, ptrToStr(row.StartDate))
							}
						}
					}
					if deliveries != 1 {
						t.Errorf("restart=%v new member has %d pending deliveries", restart, deliveries)
					}
				}
			})
		}
	}
}
