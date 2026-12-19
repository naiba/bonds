package database

import (
	"testing"
	"time"

	"github.com/naiba/bonds/internal/models"
)

func TestAutoMigrateLegacyReminderScheduleDates(t *testing.T) {
	db := openMigrationTestDB(t)
	if err := db.Migrator().CreateTable(&models.Account{}, &models.ContactReminderScheduled{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrator().DropColumn(&models.ContactReminderScheduled{}, "start_date"); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO contact_reminder_scheduled (user_notification_channel_id,contact_reminder_id,scheduled_at) VALUES (1,2,'2026-09-25 09:00:00+00:00')").Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		var row models.ContactReminderScheduled
		if err := db.Select("id, start_date, scheduled_at, triggered_at").First(&row).Error; err != nil {
			t.Fatal(err)
		}
		if row.StartDate != nil || row.TriggeredAt != nil || !row.ScheduledAt.Equal(time.Date(2026, 9, 25, 9, 0, 0, 0, time.UTC)) {
			t.Errorf("migration changed pending row %+v", row)
		}
	}
}
