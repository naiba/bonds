package database

import (
	"testing"
	"time"

	"github.com/naiba/bonds/internal/models"
)

func TestAutoMigrateLegacyReminderScheduleDates(t *testing.T) {
	db := openMigrationTestDB(t)
	if err := db.Migrator().CreateTable(&models.Account{}, &models.ContactReminder{}, &models.ContactReminderScheduled{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrator().DropColumn(&models.ContactReminder{}, "date_changed_at"); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO contact_reminders (id,contact_id,label,type,month,day) VALUES (2,'contact','Visit','one_time',9,25)").Error; err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"start_date", "due_since"} {
		if err := db.Migrator().DropColumn(&models.ContactReminderScheduled{}, column); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Exec("INSERT INTO contact_reminder_scheduled (user_notification_channel_id,contact_reminder_id,scheduled_at) VALUES (1,2,'2026-09-25 09:00:00+00:00')").Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		if !db.Migrator().HasIndex(&models.ContactReminderDeliveryClaim{}, "idx_reminder_delivery_claim") {
			t.Fatal("missing cross-instance delivery protection after upgrade")
		}
		var reminder models.ContactReminder
		if err := db.Select("id, date_changed_at, month, day, year").First(&reminder, 2).Error; err != nil {
			t.Fatal(err)
		}
		if reminder.DateChangedAt != nil || reminder.Year != nil || reminder.Month == nil || *reminder.Month != 9 || reminder.Day == nil || *reminder.Day != 25 {
			t.Errorf("migration changed yearless one-off %+v", reminder)
		}
		var row models.ContactReminderScheduled
		if err := db.Select("id, start_date, scheduled_at, due_since, triggered_at").First(&row).Error; err != nil {
			t.Fatal(err)
		}
		if row.StartDate != nil || row.DueSince != nil || row.TriggeredAt != nil || !row.ScheduledAt.Equal(time.Date(2026, 9, 25, 9, 0, 0, 0, time.UTC)) {
			t.Errorf("migration changed pending row %+v", row)
		}
	}
}

// Existing messages lack an attempt identity. Upgrading must preserve their
// history and leave user-paused channels under the user's control.
func TestAutoMigrateLegacyNotificationHistory(t *testing.T) {
	db := openMigrationTestDB(t)
	m := db.Migrator()
	channel := models.UserNotificationChannel{Content: "history@example.test", Type: "email", Fails: 9}
	var history models.UserNotificationSent
	if err := m.CreateTable(&models.Account{}, &channel, &history); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&channel).Error; err != nil {
		t.Fatal(err)
	}
	for _, subject := range []string{"Birthday", "Visit"} {
		if err := db.Create(&models.UserNotificationSent{UserNotificationChannelID: channel.ID, SubjectLine: subject, SentAt: time.Now()}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := m.DropIndex(&history, "ReminderDeliveryID"); err != nil {
		t.Fatal(err)
	}
	if err := m.DropColumn(&history, "ReminderDeliveryID"); err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"FailureResetAt", "DisabledByFailures"} {
		if err := m.DropColumn(&channel, column); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		var current models.UserNotificationChannel
		if err := db.First(&current, channel.ID).Error; err != nil || current.Active || current.Fails != 9 || current.DisabledByFailures || current.FailureResetAt != nil {
			t.Fatalf("legacy channel changed on upgrade: %+v %v", current, err)
		}
		var logs []models.UserNotificationSent
		if err := db.Order("id").Find(&logs, "user_notification_channel_id = ?", channel.ID).Error; err != nil || len(logs) != 2 ||
			logs[0].SubjectLine != "Birthday" || logs[1].SubjectLine != "Visit" || logs[0].ReminderDeliveryID != nil || logs[1].ReminderDeliveryID != nil {
			t.Fatalf("legacy logs changed on upgrade: %+v %v", logs, err)
		}
	}
}
