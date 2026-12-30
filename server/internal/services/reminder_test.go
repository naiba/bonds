package services

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
)

func setupReminderTest(t *testing.T) (*ReminderService, string, string) {
	t.Helper()
	db := testutil.SetupTestDB(t)
	cfg := testutil.TestJWTConfig()
	authSvc := NewAuthService(db, cfg)
	vaultSvc := NewVaultService(db)

	resp, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "Test",
		LastName:  "User",
		Email:     "reminder-test@example.com",
		Password:  "password123",
	}, "en")
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	vault, err := vaultSvc.CreateVault(resp.User.AccountID, resp.User.ID, dto.CreateVaultRequest{Name: "Test Vault"}, "en")
	if err != nil {
		t.Fatalf("CreateVault failed: %v", err)
	}

	contactSvc := NewContactService(db)
	contact, err := contactSvc.CreateContact(vault.ID, resp.User.ID, dto.CreateContactRequest{FirstName: "John"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	return NewReminderService(db), contact.ID, vault.ID
}

func intPtr(v int) *int {
	return &v
}

func TestCreateReminder(t *testing.T) {
	svc, contactID, vaultID := setupReminderTest(t)

	reminder, err := svc.Create(contactID, vaultID, dto.CreateReminderRequest{
		Label: "Birthday",
		Day:   intPtr(15),
		Month: intPtr(6),
		Year:  intPtr(1990),
		Type:  "one_time",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if reminder.Label != "Birthday" {
		t.Errorf("Expected label 'Birthday', got '%s'", reminder.Label)
	}
	if reminder.ContactID != contactID {
		t.Errorf("Expected contact_id '%s', got '%s'", contactID, reminder.ContactID)
	}
	if reminder.Type != "one_time" {
		t.Errorf("Expected type 'one_time', got '%s'", reminder.Type)
	}
	if reminder.ID == 0 {
		t.Error("Expected reminder ID to be non-zero")
	}
}

func TestCreateReminder_AllowsMonthDayWithoutYear(t *testing.T) {
	svc, contactID, vaultID := setupReminderTest(t)

	reminder, err := svc.Create(contactID, vaultID, dto.CreateReminderRequest{
		Label: "Anniversary",
		Day:   intPtr(15),
		Month: intPtr(6),
		Type:  "recurring_year",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if reminder.Year != nil {
		t.Fatalf("expected yearless reminder, got %v", reminder.Year)
	}
	if reminder.Day == nil || *reminder.Day != 15 {
		t.Fatalf("expected day 15, got %v", reminder.Day)
	}
	if reminder.Month == nil || *reminder.Month != 6 {
		t.Fatalf("expected month 6, got %v", reminder.Month)
	}
}

func TestCreateReminder_RejectsYearWithoutMonthDay(t *testing.T) {
	svc, contactID, vaultID := setupReminderTest(t)

	_, err := svc.Create(contactID, vaultID, dto.CreateReminderRequest{
		Label: "Bad Reminder",
		Year:  intPtr(2026),
		Type:  "recurring_year",
	})
	if err != ErrReminderInvalidDate {
		t.Fatalf("expected ErrReminderInvalidDate, got %v", err)
	}
}

func TestCreateReminder_RejectsImpossibleDay(t *testing.T) {
	svc, contactID, vaultID := setupReminderTest(t)

	_, err := svc.Create(contactID, vaultID, dto.CreateReminderRequest{
		Label: "Bad Reminder",
		Day:   intPtr(31),
		Month: intPtr(2),
		Year:  intPtr(2026),
		Type:  "one_time",
	})
	if err != ErrReminderInvalidDate {
		t.Fatalf("expected ErrReminderInvalidDate, got %v", err)
	}
}

func TestCreateReminder_RejectsImpossibleDayWithoutYear(t *testing.T) {
	svc, contactID, vaultID := setupReminderTest(t)

	_, err := svc.Create(contactID, vaultID, dto.CreateReminderRequest{
		Label: "Bad Yearless Reminder",
		Day:   intPtr(31),
		Month: intPtr(2),
		Type:  "recurring_year",
	})
	if err != ErrReminderInvalidDate {
		t.Fatalf("expected ErrReminderInvalidDate, got %v", err)
	}
}

func TestCreateReminderSchedulesActiveChannelsAtPreferredTime(t *testing.T) {
	svc, contactID, vaultID := setupReminderTest(t)
	db := svc.db

	var contact models.Contact
	if err := db.First(&contact, "id = ?", contactID).Error; err != nil {
		t.Fatalf("Load contact failed: %v", err)
	}
	var userVault models.UserVault
	if err := db.Where("vault_id = ?", contact.VaultID).First(&userVault).Error; err != nil {
		t.Fatalf("Load user vault failed: %v", err)
	}
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatalf("Load Asia/Tokyo failed: %v", err)
	}
	timezone := "Asia/Tokyo"
	if err := db.Model(&models.User{}).Where("id = ?", userVault.UserID).
		Update("timezone", &timezone).Error; err != nil {
		t.Fatalf("Update user timezone failed: %v", err)
	}
	if err := db.Model(&models.UserNotificationChannel{}).Where("user_id = ?", userVault.UserID).
		Update("active", false).Error; err != nil {
		t.Fatalf("Deactivate seeded channels failed: %v", err)
	}

	morning := "07:30"
	evening := "18:45"
	channels := []models.UserNotificationChannel{
		{UserID: &userVault.UserID, Type: "email", Content: "morning@example.com", PreferredTime: &morning, Active: true},
		{UserID: &userVault.UserID, Type: "shoutrrr", Content: "telegram://token@telegram?channels=123", PreferredTime: &evening, Active: true},
	}
	for i := range channels {
		if err := db.Create(&channels[i]).Error; err != nil {
			t.Fatalf("Create channel %d failed: %v", i, err)
		}
	}

	nextYear := time.Now().Year() + 1
	reminder, err := svc.Create(contactID, vaultID, dto.CreateReminderRequest{
		Label: "Preferred time reminder",
		Day:   intPtr(2),
		Month: intPtr(1),
		Year:  intPtr(nextYear),
		Type:  "one_time",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	for _, expectation := range []struct {
		channelID uint
		hour      int
		minute    int
	}{
		{channelID: channels[0].ID, hour: 7, minute: 30},
		{channelID: channels[1].ID, hour: 18, minute: 45},
	} {
		var scheduled models.ContactReminderScheduled
		if err := db.Where("contact_reminder_id = ? AND user_notification_channel_id = ?", reminder.ID, expectation.channelID).
			First(&scheduled).Error; err != nil {
			t.Fatalf("Load scheduled reminder for channel %d failed: %v", expectation.channelID, err)
		}
		local := scheduled.ScheduledAt.In(tokyo)
		if local.Hour() != expectation.hour || local.Minute() != expectation.minute {
			t.Fatalf("Expected channel %d scheduled_at %02d:%02d Asia/Tokyo, got %s",
				expectation.channelID, expectation.hour, expectation.minute, local.Format(time.RFC3339))
		}
		if scheduled.TriggeredAt != nil {
			t.Fatalf("Expected channel %d scheduled reminder to be pending", expectation.channelID)
		}
		var dueCount int64
		if err := db.Model(&models.ContactReminderScheduled{}).
			Where("id = ? AND scheduled_at <= ?", scheduled.ID, scheduled.ScheduledAt.UTC()).
			Count(&dueCount).Error; err != nil {
			t.Fatalf("Query channel %d at its UTC fire instant failed: %v", expectation.channelID, err)
		}
		if dueCount != 1 {
			t.Fatalf("Expected channel %d schedule to be due at %s UTC", expectation.channelID, scheduled.ScheduledAt.UTC().Format(time.RFC3339))
		}
	}
}

func TestListReminders(t *testing.T) {
	svc, contactID, vaultID := setupReminderTest(t)

	dayOne := 1
	monthOne := 1
	_, err := svc.Create(contactID, vaultID, dto.CreateReminderRequest{Label: "Reminder 1", Day: &dayOne, Month: &monthOne, Type: "one_time"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	dayTwo := 2
	monthTwo := 2
	_, err = svc.Create(contactID, vaultID, dto.CreateReminderRequest{Label: "Reminder 2", Day: &dayTwo, Month: &monthTwo, Type: "recurring"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	reminders, err := svc.List(contactID, vaultID)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(reminders) != 2 {
		t.Errorf("Expected 2 reminders, got %d", len(reminders))
	}
}

func TestUpdateReminder(t *testing.T) {
	svc, contactID, vaultID := setupReminderTest(t)

	day := 1
	month := 1
	created, err := svc.Create(contactID, vaultID, dto.CreateReminderRequest{Label: "Original", Day: &day, Month: &month, Type: "one_time"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	updated, err := svc.Update(created.ID, contactID, vaultID, dto.UpdateReminderRequest{
		Label: "Updated",
		Day:   intPtr(25),
		Month: intPtr(12),
		Type:  "recurring",
	})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	if updated.Label != "Updated" {
		t.Errorf("Expected label 'Updated', got '%s'", updated.Label)
	}
	if updated.Type != "recurring" {
		t.Errorf("Expected type 'recurring', got '%s'", updated.Type)
	}
}

func TestUpdateReminder_AllowsMonthDayWithoutYear(t *testing.T) {
	svc, contactID, vaultID := setupReminderTest(t)

	created, err := svc.Create(contactID, vaultID, dto.CreateReminderRequest{Label: "Original", Type: "one_time", Day: intPtr(1), Month: intPtr(1), Year: intPtr(2026)})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	updated, err := svc.Update(created.ID, contactID, vaultID, dto.UpdateReminderRequest{
		Label: "Month Day",
		Day:   intPtr(15),
		Month: intPtr(6),
		Type:  "recurring_year",
	})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	if updated.Year != nil {
		t.Fatalf("expected yearless updated reminder, got %v", updated.Year)
	}
}

func TestUpdateReminder_RejectsImpossibleDayWithoutYear(t *testing.T) {
	svc, contactID, vaultID := setupReminderTest(t)

	created, err := svc.Create(contactID, vaultID, dto.CreateReminderRequest{Label: "Original", Type: "one_time", Day: intPtr(1), Month: intPtr(1), Year: intPtr(2026)})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	_, err = svc.Update(created.ID, contactID, vaultID, dto.UpdateReminderRequest{
		Label: "Bad Month Day",
		Day:   intPtr(31),
		Month: intPtr(2),
		Type:  "recurring_year",
	})
	if err != ErrReminderInvalidDate {
		t.Fatalf("expected ErrReminderInvalidDate, got %v", err)
	}
}

func TestUpdateReminder_RebuildsPendingSchedulesWhenDateChanges(t *testing.T) {
	svc, contactID, vaultID := setupReminderTest(t)
	db := svc.db

	var contact models.Contact
	if err := db.First(&contact, "id = ?", contactID).Error; err != nil {
		t.Fatalf("Load contact failed: %v", err)
	}
	var userVault models.UserVault
	if err := db.Where("vault_id = ?", contact.VaultID).First(&userVault).Error; err != nil {
		t.Fatalf("Load user vault failed: %v", err)
	}
	preferredTime := "07:30"
	if err := db.Model(&models.UserNotificationChannel{}).Where("user_id = ?", userVault.UserID).
		Update("active", false).Error; err != nil {
		t.Fatalf("Deactivate seeded channels failed: %v", err)
	}
	channel := models.UserNotificationChannel{
		UserID:        &userVault.UserID,
		Type:          "email",
		Content:       "refresh@example.com",
		PreferredTime: &preferredTime,
		Active:        true,
	}
	if err := db.Create(&channel).Error; err != nil {
		t.Fatalf("Create channel failed: %v", err)
	}

	nextYear := time.Now().Year() + 1
	created, err := svc.Create(contactID, vaultID, dto.CreateReminderRequest{
		Label: "Original",
		Day:   intPtr(2),
		Month: intPtr(1),
		Year:  intPtr(nextYear),
		Type:  "one_time",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	var originalScheduled models.ContactReminderScheduled
	if err := db.Where("contact_reminder_id = ? AND user_notification_channel_id = ?", created.ID, channel.ID).
		First(&originalScheduled).Error; err != nil {
		t.Fatalf("Load original scheduled reminder failed: %v", err)
	}
	originalScheduledAt := originalScheduled.ScheduledAt

	updated, err := svc.Update(created.ID, contactID, vaultID, dto.UpdateReminderRequest{
		Label: "Updated",
		Day:   intPtr(20),
		Month: intPtr(12),
		Year:  intPtr(nextYear + 1),
		Type:  "one_time",
	})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	var pendingSchedules []models.ContactReminderScheduled
	if err := db.Where("contact_reminder_id = ? AND triggered_at IS NULL", updated.ID).
		Order("id ASC").Find(&pendingSchedules).Error; err != nil {
		t.Fatalf("Load pending schedules failed: %v", err)
	}
	if len(pendingSchedules) != 1 {
		t.Fatalf("expected exactly 1 pending schedule after update, got %d", len(pendingSchedules))
	}
	if pendingSchedules[0].ScheduledAt.Equal(originalScheduledAt) {
		t.Fatalf("expected rebuilt schedule to differ from original %s", originalScheduledAt.Format(time.RFC3339))
	}
	if pendingSchedules[0].ScheduledAt.Year() != nextYear+1 || pendingSchedules[0].ScheduledAt.Month() != time.December || pendingSchedules[0].ScheduledAt.Day() != 20 {
		t.Fatalf("expected rebuilt schedule on %d-12-20, got %s", nextYear+1, pendingSchedules[0].ScheduledAt.Format(time.RFC3339))
	}
}

func TestDeleteReminder(t *testing.T) {
	svc, contactID, vaultID := setupReminderTest(t)

	day := 10
	month := 7
	created, err := svc.Create(contactID, vaultID, dto.CreateReminderRequest{Label: "To delete", Day: &day, Month: &month, Type: "one_time"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	if err := svc.Delete(created.ID, contactID, vaultID); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	reminders, err := svc.List(contactID, vaultID)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(reminders) != 0 {
		t.Errorf("Expected 0 reminders after delete, got %d", len(reminders))
	}
}

func TestReminderNotFound(t *testing.T) {
	svc, contactID, vaultID := setupReminderTest(t)

	_, err := svc.Update(9999, contactID, vaultID, dto.UpdateReminderRequest{Label: "nope", Type: "one_time"})
	if err != ErrReminderNotFound {
		t.Errorf("Expected ErrReminderNotFound, got %v", err)
	}

	err = svc.Delete(9999, contactID, vaultID)
	if err != ErrReminderNotFound {
		t.Errorf("Expected ErrReminderNotFound, got %v", err)
	}
}

func TestCreateReminderLunar(t *testing.T) {
	svc, contactID, vaultID := setupReminderTest(t)

	reminder, err := svc.Create(contactID, vaultID, dto.CreateReminderRequest{
		Label:         "Lunar Birthday",
		Type:          "recurring_year",
		CalendarType:  "lunar",
		OriginalDay:   intPtr(15),
		OriginalMonth: intPtr(1),
		OriginalYear:  intPtr(2025),
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if reminder.CalendarType != "lunar" {
		t.Errorf("Expected calendar_type 'lunar', got '%s'", reminder.CalendarType)
	}
	if reminder.OriginalDay == nil || *reminder.OriginalDay != 15 {
		t.Errorf("Expected original_day 15, got %v", reminder.OriginalDay)
	}
	if reminder.OriginalMonth == nil || *reminder.OriginalMonth != 1 {
		t.Errorf("Expected original_month 1, got %v", reminder.OriginalMonth)
	}
	if reminder.Day == nil || reminder.Month == nil || reminder.Year == nil {
		t.Fatal("Expected gregorian day/month/year to be converted")
	}
	if *reminder.Year != 2025 {
		t.Errorf("Expected gregorian year 2025, got %d", *reminder.Year)
	}
}

func TestUpdateReminderToLunar(t *testing.T) {
	svc, contactID, vaultID := setupReminderTest(t)

	created, err := svc.Create(contactID, vaultID, dto.CreateReminderRequest{
		Label: "Original",
		Type:  "one_time",
		Day:   intPtr(1),
		Month: intPtr(1),
		Year:  intPtr(2025),
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	updated, err := svc.Update(created.ID, contactID, vaultID, dto.UpdateReminderRequest{
		Label:         "Lunar Update",
		Type:          "recurring_year",
		CalendarType:  "lunar",
		OriginalDay:   intPtr(8),
		OriginalMonth: intPtr(8),
		OriginalYear:  intPtr(2025),
	})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	if updated.CalendarType != "lunar" {
		t.Errorf("Expected calendar_type 'lunar', got '%s'", updated.CalendarType)
	}
	if updated.OriginalDay == nil || *updated.OriginalDay != 8 {
		t.Errorf("Expected original_day 8, got %v", updated.OriginalDay)
	}
	if updated.Day == nil || updated.Month == nil {
		t.Fatal("Expected gregorian day/month to be set after lunar conversion")
	}
}

func TestYearlessLunarReminderKeepsOriginalDateAndSchedule(t *testing.T) {
	for _, tc := range []struct {
		label                               string
		month, projectedMonth, projectedDay int
	}{
		{"Mid-Autumn", 8, 9, 12},
		{"Leap June", -6, 7, 16},
	} {
		t.Run(tc.label, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			day, remind := 15, true
			date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
				Label: tc.label, DatePrecision: "month_day", CalendarType: "lunar",
				Month: &tc.month, Day: &day, OriginalMonth: &tc.month, OriginalDay: &day, RemindMe: &remind,
			})
			if err != nil {
				t.Fatal(err)
			}
			var linked models.ContactReminder
			if err := ctx.db.First(&linked, "important_date_id = ?", date.ID).Error; err != nil {
				t.Fatal(err)
			}
			pendingAt := func(id uint) time.Time {
				t.Helper()
				var pending []models.ContactReminderScheduled
				if err := ctx.db.Where("contact_reminder_id = ? AND triggered_at IS NULL", id).Find(&pending).Error; err != nil {
					t.Fatal(err)
				}
				if len(pending) != 1 {
					t.Fatalf("expected one pending notification, got %d", len(pending))
				}
				return pending[0].ScheduledAt
			}
			before := pendingAt(linked.ID)
			service := NewReminderService(ctx.db)
			updated, err := service.Update(linked.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{
				Label: tc.label, Type: "recurring_year", CalendarType: "lunar",
				Day: &day, Month: &tc.month, OriginalDay: &day, OriginalMonth: &tc.month,
			})
			if err != nil {
				t.Fatal(err)
			}
			created, err := service.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
				Label: tc.label, Type: "recurring_year", CalendarType: "lunar",
				Day: &day, Month: &tc.month, OriginalDay: &day, OriginalMonth: &tc.month,
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, response := range []*dto.ReminderResponse{updated, created} {
				var stored models.ContactReminder
				if err := ctx.db.First(&stored, response.ID).Error; err != nil {
					t.Fatal(err)
				}
				if after := pendingAt(stored.ID); !after.Equal(before) {
					t.Errorf("lunar notification moved from %v to %v", before, after)
				}
				if stored.CalendarType != "lunar" || stored.Year != nil || stored.OriginalYear != nil || response.Year != nil || response.OriginalYear != nil {
					t.Errorf("expected a yearless lunar reminder, got %+v", response)
				}
				assertOptionalInt(t, "original month", stored.OriginalMonth, &tc.month)
				assertOptionalInt(t, "original day", stored.OriginalDay, &day)
				assertOptionalInt(t, "projected month", stored.Month, &tc.projectedMonth)
				assertOptionalInt(t, "projected day", stored.Day, &tc.projectedDay)
			}
		})
	}
}

func TestListReminders_DoesNotExposeLegacyLunarProjectionYear(t *testing.T) {
	svc, contactID, vaultID := setupReminderTest(t)
	expectedYears := make(map[uint]*int)
	for _, originalYear := range []*int{nil, intPtr(2000)} {
		reminder := models.ContactReminder{
			ContactID: contactID, Label: "Mid-Autumn", Type: "recurring_year", CalendarType: "lunar",
			Month: intPtr(9), Day: intPtr(12), Year: intPtr(2000),
			OriginalMonth: intPtr(8), OriginalDay: intPtr(15), OriginalYear: originalYear,
		}
		if err := svc.db.Create(&reminder).Error; err != nil {
			t.Fatal(err)
		}
		expectedYears[reminder.ID] = originalYear
	}
	items, err := svc.List(contactID, vaultID)
	if err != nil || len(items) != 2 {
		t.Fatalf("expected both lunar dates, got %+v, err %v", items, err)
	}
	for _, item := range items {
		assertOptionalInt(t, "year", item.Year, expectedYears[item.ID])
		assertOptionalInt(t, "original year", item.OriginalYear, expectedYears[item.ID])
	}
}

func TestDeleteReminderAfterDeliveryWithForeignKeys(t *testing.T) {
	ctx := setupImportantDateTest(t)
	db := ctx.db
	schedule := &models.ContactReminderScheduled{}
	if err := db.Migrator().CreateConstraint(schedule, "ContactReminder"); err != nil {
		t.Fatal(err)
	}
	if !db.Migrator().HasConstraint(schedule, "ContactReminder") {
		t.Fatal("missing reminder foreign key")
	}
	if db.Dialector.Name() == "sqlite" {
		if err := db.Exec("PRAGMA foreign_keys = ON").Error; err != nil {
			t.Fatal(err)
		}
	}
	svc := NewReminderService(db)
	atReminderTime(t, "2028-06-02 08:00", func(t *testing.T) {
		r, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
			Label: "Visit", Type: "recurring_week", Month: new(6), Day: new(2),
			Audience: models.ReminderAudienceSelectedUsers, SelectedUserIDs: []string{ctx.userID},
		})
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(61 * time.Minute)
		mail := &mockMailer{}
		scheduler := NewReminderSchedulerService(db, mail, nil)
		scheduler.ProcessDueReminders()
		var rows []models.ContactReminderScheduled
		if err := db.Where("contact_reminder_id = ?", r.ID).Order("id").Find(&rows).Error; err != nil || len(rows) != 2 || rows[0].TriggeredAt == nil || rows[1].TriggeredAt != nil || len(mail.calls) != 1 {
			t.Fatalf("before delete: schedules=%v emails=%d err=%v", rows, len(mail.calls), err)
		}
		if err := svc.Delete(r.ID, ctx.contactID, ctx.vaultID); err != nil {
			t.Fatal(err)
		}
		for _, model := range []any{schedule, &models.ContactReminderStart{}, &models.ContactReminderSelectedUser{}} {
			var n int64
			if err := db.Model(model).Where("contact_reminder_id = ?", r.ID).Count(&n).Error; err != nil || n != 0 {
				t.Errorf("remaining %T: %d %v", model, n, err)
			}
		}
		if got, err := svc.List(ctx.contactID, ctx.vaultID); err != nil || len(got) != 0 {
			t.Fatalf("after delete: %v %v", got, err)
		}
		time.Sleep(7 * 24 * time.Hour)
		scheduler.ProcessDueReminders()
		var sent int64
		if err := db.Model(&models.UserNotificationSent{}).Where("user_notification_channel_id = ?", rows[0].UserNotificationChannelID).Count(&sent).Error; err != nil || sent != 1 || len(mail.calls) != 1 {
			t.Errorf("notification history=%d sends=%d err=%v", sent, len(mail.calls), err)
		}
	})
}

// Commit a real move precisely at the delete transaction boundary, after
// any preflight reads. A concurrent test with sleeps can miss this window.
type moveBeforeReminderDelete struct {
	*sql.DB
	move func() error
}

func (db moveBeforeReminderDelete) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if err := db.move(); err != nil {
		return nil, err
	}
	return db.DB.BeginTx(ctx, opts)
}

func TestDeleteReminderAfterContactMove(t *testing.T) {
	move, contact, source, target, owner := setupContactMoveTest(t)
	db := move.db
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	svc := NewReminderService(db)
	atReminderTime(t, "2028-06-02 08:00", func(t *testing.T) {
		r, err := svc.Create(contact, source, dto.CreateReminderRequest{
			Label: "Visit", Type: "recurring_year", Month: new(6), Day: new(2),
			Audience: models.ReminderAudienceSelectedUsers, SelectedUserIDs: []string{owner},
		})
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour + time.Minute)
		mail := &mockMailer{}
		NewReminderSchedulerService(db, mail, nil).ProcessDueReminders()
		if len(mail.calls) != 1 {
			t.Fatalf("deliveries = %d, want one before moving", len(mail.calls))
		}

		checkState := func(vaultID string, want int) {
			t.Helper()
			list, err := svc.List(contact, vaultID)
			if err != nil || len(list) != want || (want == 1 && (list[0].ID != r.ID ||
				len(list[0].SelectedUserIDs) != 1 || list[0].SelectedUserIDs[0] != owner)) {
				t.Errorf("reminders = %+v, want %d with original recipient, err = %v", list, want, err)
			}
			checkRows := func(model any, condition string, args ...any) {
				t.Helper()
				var count int64
				q := db.Model(model).Where("contact_reminder_id = ?", r.ID).Where(condition, args...)
				if err := q.Count(&count).Error; err != nil || count != int64(want) {
					t.Errorf("%T %s = %d, want %d, err = %v", model, condition, count, want, err)
				}
			}
			checkRows(&models.ContactReminderScheduled{}, "triggered_at IS NULL")
			checkRows(&models.ContactReminderScheduled{}, "triggered_at IS NOT NULL")
			checkRows(&models.ContactReminderStart{}, "user_id = ?", owner)
			checkRows(&models.ContactReminderSelectedUser{}, "user_id = ?", owner)
		}
		checkState(source, 1)
		stale := db.WithContext(t.Context())
		stale.Statement.ConnPool = moveBeforeReminderDelete{pool, func() error {
			_, err := move.Move(contact, source, target, owner)
			return err
		}}
		if err := NewReminderService(stale).Delete(r.ID, contact, source); !errors.Is(err, ErrContactNotFound) {
			t.Errorf("source vault delete = %v, want contact not found", err)
		}
		checkState(target, 1)
		other, err := NewContactService(db).CreateContact(target, owner, dto.CreateContactRequest{FirstName: "Other"})
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.Delete(r.ID, other.ID, target); !errors.Is(err, ErrReminderNotFound) {
			t.Errorf("different contact delete = %v, want reminder not found", err)
		}
		checkState(target, 1)
		if err := svc.Delete(r.ID, contact, target); err != nil {
			t.Fatal(err)
		}
		checkState(target, 0)
		if err := svc.Delete(r.ID, contact, target); !errors.Is(err, ErrReminderNotFound) {
			t.Errorf("repeated delete = %v, want reminder not found", err)
		}
	})
}

func TestReminderListOnTiedCreation(t *testing.T) {
	svc, contactID, vaultID := setupReminderTest(t)
	stamp := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, label := range []string{"First", "Second"} {
		row := models.ContactReminder{ContactID: contactID, Label: label, Day: new(29), Month: new(2), Type: "recurring_year", CreatedAt: stamp}
		if err := svc.db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	list, err := svc.List(contactID, vaultID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Label != "Second" || list[1].Label != "First" {
		t.Fatalf("want reminders newest ID first on a tie, got %+v", list)
	}
}
