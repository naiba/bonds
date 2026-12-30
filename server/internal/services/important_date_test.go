package services

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

type importantDateTestCtx struct {
	svc       *ImportantDateService
	contactID string
	vaultID   string
	userID    string
	db        *gorm.DB
}

func setupImportantDateTest(t *testing.T) importantDateTestCtx {
	t.Helper()
	db := testutil.SetupTestDB(t)
	cfg := testutil.TestJWTConfig()
	authSvc := NewAuthService(db, cfg)
	vaultSvc := NewVaultService(db)

	resp, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "Test",
		LastName:  "User",
		Email:     "important-date-test@example.com",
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

	return importantDateTestCtx{
		svc:       NewImportantDateService(db),
		contactID: contact.ID,
		vaultID:   vault.ID,
		userID:    resp.User.ID,
		db:        db,
	}
}

func TestCreateImportantDate(t *testing.T) {
	ctx := setupImportantDateTest(t)

	day := 15
	month := 6
	year := 1990
	date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label: "Birthday",
		Day:   &day,
		Month: &month,
		Year:  &year,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if date.Label != "Birthday" {
		t.Errorf("Expected label 'Birthday', got '%s'", date.Label)
	}
	if date.ContactID != ctx.contactID {
		t.Errorf("Expected contact_id '%s', got '%s'", ctx.contactID, date.ContactID)
	}
	if date.Day == nil || *date.Day != 15 {
		t.Errorf("Expected day 15, got %v", date.Day)
	}
	if date.Month == nil || *date.Month != 6 {
		t.Errorf("Expected month 6, got %v", date.Month)
	}
	if date.Year == nil || *date.Year != 1990 {
		t.Errorf("Expected year 1990, got %v", date.Year)
	}
	if date.ID == 0 {
		t.Error("Expected important date ID to be non-zero")
	}
}

func TestListImportantDates(t *testing.T) {
	ctx := setupImportantDateTest(t)

	_, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{Label: "Birthday"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	_, err = ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{Label: "Anniversary"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	dates, err := ctx.svc.List(ctx.contactID, ctx.vaultID)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(dates) != 2 {
		t.Errorf("Expected 2 important dates, got %d", len(dates))
	}
}

func TestUpdateImportantDate(t *testing.T) {
	ctx := setupImportantDateTest(t)

	created, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{Label: "Original"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	day := 25
	month := 12
	updated, err := ctx.svc.Update(created.ID, ctx.contactID, ctx.vaultID, dto.UpdateImportantDateRequest{
		Label: "Updated",
		Day:   &day,
		Month: &month,
	})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	if updated.Label != "Updated" {
		t.Errorf("Expected label 'Updated', got '%s'", updated.Label)
	}
	if updated.Day == nil || *updated.Day != 25 {
		t.Errorf("Expected day 25, got %v", updated.Day)
	}
	if updated.Month == nil || *updated.Month != 12 {
		t.Errorf("Expected month 12, got %v", updated.Month)
	}
}

func TestDeleteImportantDate(t *testing.T) {
	ctx := setupImportantDateTest(t)

	created, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{Label: "To delete"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	if err := ctx.svc.Delete(created.ID, ctx.contactID, ctx.vaultID); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	dates, err := ctx.svc.List(ctx.contactID, ctx.vaultID)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(dates) != 0 {
		t.Errorf("Expected 0 important dates after delete, got %d", len(dates))
	}
}

func TestDeleteImportantDateNotFound(t *testing.T) {
	ctx := setupImportantDateTest(t)

	err := ctx.svc.Delete(9999, ctx.contactID, ctx.vaultID)
	if err != ErrImportantDateNotFound {
		t.Errorf("Expected ErrImportantDateNotFound, got %v", err)
	}
}

func TestCreateImportantDateLunar(t *testing.T) {
	ctx := setupImportantDateTest(t)

	origDay := 15
	origMonth := 1
	origYear := 2025
	date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label:         "Lunar New Year",
		CalendarType:  "lunar",
		OriginalDay:   &origDay,
		OriginalMonth: &origMonth,
		OriginalYear:  &origYear,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if date.Label != "Lunar New Year" {
		t.Errorf("Expected label 'Lunar New Year', got '%s'", date.Label)
	}
	if date.CalendarType != "lunar" {
		t.Errorf("Expected calendar_type 'lunar', got '%s'", date.CalendarType)
	}
	if date.OriginalDay == nil || *date.OriginalDay != 15 {
		t.Errorf("Expected original_day 15, got %v", date.OriginalDay)
	}
	if date.OriginalMonth == nil || *date.OriginalMonth != 1 {
		t.Errorf("Expected original_month 1, got %v", date.OriginalMonth)
	}
	if date.OriginalYear == nil || *date.OriginalYear != 2025 {
		t.Errorf("Expected original_year 2025, got %v", date.OriginalYear)
	}
	if date.Day == nil || date.Month == nil || date.Year == nil {
		t.Fatal("Expected gregorian day/month/year to be set after conversion")
	}
	if *date.Year != 2025 {
		t.Errorf("Expected gregorian year 2025, got %d", *date.Year)
	}
	if *date.Month != 2 {
		t.Errorf("Expected gregorian month 2 (Feb), got %d", *date.Month)
	}
}

func TestUpdateImportantDateLunar(t *testing.T) {
	ctx := setupImportantDateTest(t)

	created, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{Label: "Original"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	origDay := 8
	origMonth := 8
	origYear := 2025
	updated, err := ctx.svc.Update(created.ID, ctx.contactID, ctx.vaultID, dto.UpdateImportantDateRequest{
		Label:         "Mid-Autumn",
		CalendarType:  "lunar",
		OriginalDay:   &origDay,
		OriginalMonth: &origMonth,
		OriginalYear:  &origYear,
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
		t.Fatal("Expected gregorian day/month to be set")
	}
}

func TestCreateImportantDate_LabelAutoFilledFromType(t *testing.T) {
	ctx := setupImportantDateTest(t)

	var birthdateType models.ContactImportantDateType
	if err := ctx.db.Where("vault_id = ? AND label = ?", ctx.vaultID, "Birthdate").First(&birthdateType).Error; err != nil {
		t.Fatalf("Failed to find Birthdate type: %v", err)
	}

	day := 1
	month := 1
	date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Day:                        &day,
		Month:                      &month,
		ContactImportantDateTypeID: &birthdateType.ID,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if date.Label != "Birthdate" {
		t.Errorf("Expected label 'Birthdate' (auto-filled from type), got '%s'", date.Label)
	}
	if date.ContactImportantDateTypeID == nil || *date.ContactImportantDateTypeID != birthdateType.ID {
		t.Errorf("Expected type ID %d, got %v", birthdateType.ID, date.ContactImportantDateTypeID)
	}
}

func TestCreateImportantDate_LabelRequiredWithoutType(t *testing.T) {
	ctx := setupImportantDateTest(t)

	day := 1
	month := 1
	_, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Day:   &day,
		Month: &month,
	})
	if !errors.Is(err, ErrImportantDateLabelRequired) {
		t.Errorf("Expected ErrImportantDateLabelRequired, got %v", err)
	}
}

func TestCreateImportantDate_ExplicitLabelOverridesType(t *testing.T) {
	ctx := setupImportantDateTest(t)

	var birthdateType models.ContactImportantDateType
	if err := ctx.db.Where("vault_id = ? AND label = ?", ctx.vaultID, "Birthdate").First(&birthdateType).Error; err != nil {
		t.Fatalf("Failed to find Birthdate type: %v", err)
	}

	day := 1
	month := 1
	date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label:                      "My Custom Birthday",
		Day:                        &day,
		Month:                      &month,
		ContactImportantDateTypeID: &birthdateType.ID,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if date.Label != "My Custom Birthday" {
		t.Errorf("Expected label 'My Custom Birthday', got '%s'", date.Label)
	}
}

func TestImportantDateSingletonTypesRejectDuplicates(t *testing.T) {
	ctx := setupImportantDateTest(t)
	var birthdateType models.ContactImportantDateType
	if err := ctx.db.Where("vault_id = ? AND internal_type = ?", ctx.vaultID, "birthdate").First(&birthdateType).Error; err != nil {
		t.Fatalf("find birthdate type: %v", err)
	}
	year := 1990
	first, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label:                      "Birthdate",
		DatePrecision:              "year",
		Year:                       &year,
		ContactImportantDateTypeID: &birthdateType.ID,
	})
	if err != nil {
		t.Fatalf("create first birthdate: %v", err)
	}
	_, err = ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label:                      "Another birthdate",
		DatePrecision:              "year",
		Year:                       &year,
		ContactImportantDateTypeID: &birthdateType.ID,
	})
	if !errors.Is(err, ErrImportantDateSingletonConflict) {
		t.Fatalf("expected singleton conflict, got %v", err)
	}
	if _, err := ctx.svc.Update(first.ID, ctx.contactID, ctx.vaultID, dto.UpdateImportantDateRequest{
		Label:                      "Birthdate",
		DatePrecision:              "year",
		Year:                       &year,
		ContactImportantDateTypeID: &birthdateType.ID,
	}); err != nil {
		t.Fatalf("updating the existing singleton should succeed: %v", err)
	}

	// Older installations could already contain duplicates because this rule was
	// previously enforced only by the UI. Keep those rows editable so users can
	// correct or delete them without weakening the rule for new assignments.
	duplicate := models.ContactImportantDate{
		ContactID:                  ctx.contactID,
		Label:                      "Legacy duplicate birthdate",
		DatePrecision:              "year",
		Year:                       &year,
		ContactImportantDateTypeID: &birthdateType.ID,
	}
	if err := ctx.db.Create(&duplicate).Error; err != nil {
		t.Fatalf("insert legacy duplicate: %v", err)
	}
	if _, err := ctx.svc.Update(duplicate.ID, ctx.contactID, ctx.vaultID, dto.UpdateImportantDateRequest{
		Label:                      "Corrected legacy birthdate",
		DatePrecision:              "year",
		Year:                       &year,
		ContactImportantDateTypeID: &birthdateType.ID,
	}); err != nil {
		t.Fatalf("legacy duplicate should remain editable: %v", err)
	}
}

func TestImportantDateRejectsUnknownType(t *testing.T) {
	ctx := setupImportantDateTest(t)
	unknownTypeID := uint(999999)
	year := 1990
	_, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label:                      "Unknown",
		DatePrecision:              "year",
		Year:                       &year,
		ContactImportantDateTypeID: &unknownTypeID,
	})
	if !errors.Is(err, ErrImportantDateTypeNotFound) {
		t.Fatalf("expected ErrImportantDateTypeNotFound, got %v", err)
	}
}

func TestImportantDate_RemindMe(t *testing.T) {
	ctx := setupImportantDateTest(t)

	var birthdateType models.ContactImportantDateType
	if err := ctx.db.Where("vault_id = ? AND label = ?", ctx.vaultID, "Birthdate").First(&birthdateType).Error; err != nil {
		t.Fatalf("Failed to find Birthdate type: %v", err)
	}

	day, month, year := 15, 6, 1990
	remindTrue := true
	date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label:                      "Birthday",
		Day:                        &day,
		Month:                      &month,
		Year:                       &year,
		ContactImportantDateTypeID: &birthdateType.ID,
		RemindMe:                   &remindTrue,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if !date.RemindMe {
		t.Error("Expected RemindMe to be true after create")
	}

	var reminder models.ContactReminder
	if err := ctx.db.Where("contact_id = ? AND important_date_id = ?", ctx.contactID, date.ID).First(&reminder).Error; err != nil {
		t.Fatalf("Expected reminder to exist: %v", err)
	}
	if reminder.Type != "recurring_year" {
		t.Errorf("Expected reminder type 'recurring_year', got '%s'", reminder.Type)
	}
	if reminder.Label != "Birthday" {
		t.Errorf("Expected reminder label 'Birthday', got '%s'", reminder.Label)
	}

	remindFalse := false
	updated, err := ctx.svc.Update(date.ID, ctx.contactID, ctx.vaultID, dto.UpdateImportantDateRequest{
		Label:                      "Birthday",
		Day:                        &day,
		Month:                      &month,
		Year:                       &year,
		ContactImportantDateTypeID: &birthdateType.ID,
		RemindMe:                   &remindFalse,
	})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	if updated.RemindMe {
		t.Error("Expected RemindMe to be false after update")
	}

	var count int64
	ctx.db.Model(&models.ContactReminder{}).Where("contact_id = ? AND important_date_id = ?", ctx.contactID, date.ID).Count(&count)
	if count != 0 {
		t.Errorf("Expected 0 reminders after disabling remind_me, got %d", count)
	}

	updated2, err := ctx.svc.Update(date.ID, ctx.contactID, ctx.vaultID, dto.UpdateImportantDateRequest{
		Label:                      "Birthday",
		Day:                        &day,
		Month:                      &month,
		Year:                       &year,
		ContactImportantDateTypeID: &birthdateType.ID,
		RemindMe:                   &remindTrue,
	})
	if err != nil {
		t.Fatalf("Update (re-enable) failed: %v", err)
	}
	if !updated2.RemindMe {
		t.Error("Expected RemindMe to be true after re-enable")
	}

	ctx.db.Model(&models.ContactReminder{}).Where("contact_id = ? AND important_date_id = ?", ctx.contactID, date.ID).Count(&count)
	if count != 1 {
		t.Errorf("Expected 1 reminder after re-enabling remind_me, got %d", count)
	}
}

func TestImportantDate_RemindMe_RejectsImpossibleMonthDayWithoutYear(t *testing.T) {
	ctx := setupImportantDateTest(t)

	day, month := 31, 2
	remindTrue := true
	_, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label:         "Impossible Nameday",
		DatePrecision: importantDatePrecisionMonthDay,
		Day:           &day,
		Month:         &month,
		RemindMe:      &remindTrue,
	})
	if !errors.Is(err, ErrImportantDateInvalidPrecision) {
		t.Fatalf("expected ErrImportantDateInvalidPrecision, got %v", err)
	}

	var reminderCount int64
	if err := ctx.db.Model(&models.ContactReminder{}).Where("contact_id = ?", ctx.contactID).Count(&reminderCount).Error; err != nil {
		t.Fatalf("Count reminders failed: %v", err)
	}
	if reminderCount != 0 {
		t.Fatalf("expected 0 reminders after rejected create, got %d", reminderCount)
	}

	var scheduledCount int64
	if err := ctx.db.Model(&models.ContactReminderScheduled{}).Count(&scheduledCount).Error; err != nil {
		t.Fatalf("Count scheduled reminders failed: %v", err)
	}
	if scheduledCount != 0 {
		t.Fatalf("expected 0 scheduled reminders after rejected create, got %d", scheduledCount)
	}
}

func TestImportantDate_DeleteRemovesReminder(t *testing.T) {
	ctx := setupImportantDateTest(t)

	var birthdateType models.ContactImportantDateType
	if err := ctx.db.Where("vault_id = ? AND label = ?", ctx.vaultID, "Birthdate").First(&birthdateType).Error; err != nil {
		t.Fatalf("Failed to find Birthdate type: %v", err)
	}

	day, month, year := 25, 12, 1985
	remindTrue := true
	date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label:                      "Christmas Birthday",
		Day:                        &day,
		Month:                      &month,
		Year:                       &year,
		ContactImportantDateTypeID: &birthdateType.ID,
		RemindMe:                   &remindTrue,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	var count int64
	ctx.db.Model(&models.ContactReminder{}).Where("contact_id = ? AND important_date_id = ?", ctx.contactID, date.ID).Count(&count)
	if count != 1 {
		t.Fatalf("Expected 1 reminder before delete, got %d", count)
	}

	if err := ctx.svc.Delete(date.ID, ctx.contactID, ctx.vaultID); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	ctx.db.Model(&models.ContactReminder{}).Where("contact_id = ? AND important_date_id = ?", ctx.contactID, date.ID).Count(&count)
	if count != 0 {
		t.Errorf("Expected 0 reminders after deleting date, got %d", count)
	}
}

// Regression test for #81: "Remind me" on important dates must enqueue
// ContactReminderScheduled rows so notifications actually fire.
func TestImportantDate_RemindMe_SchedulesNotifications(t *testing.T) {
	ctx := setupImportantDateTest(t)

	var ch models.UserNotificationChannel
	if err := ctx.db.Where("user_id = ? AND active = ?", ctx.userID, true).First(&ch).Error; err != nil {
		t.Fatalf("load seeded channel: %v", err)
	}

	var birthdateType models.ContactImportantDateType
	if err := ctx.db.Where("vault_id = ? AND label = ?", ctx.vaultID, "Birthdate").First(&birthdateType).Error; err != nil {
		t.Fatalf("Failed to find Birthdate type: %v", err)
	}

	day, month, year := 15, 6, 1990
	remindTrue := true
	date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label:                      "Birthday",
		Day:                        &day,
		Month:                      &month,
		Year:                       &year,
		ContactImportantDateTypeID: &birthdateType.ID,
		RemindMe:                   &remindTrue,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	var reminder models.ContactReminder
	if err := ctx.db.Where("contact_id = ? AND important_date_id = ?", ctx.contactID, date.ID).First(&reminder).Error; err != nil {
		t.Fatalf("Expected reminder to exist: %v", err)
	}

	var scheduledCount int64
	if err := ctx.db.Model(&models.ContactReminderScheduled{}).
		Where("contact_reminder_id = ?", reminder.ID).Count(&scheduledCount).Error; err != nil {
		t.Fatalf("count scheduled: %v", err)
	}
	if scheduledCount != 1 {
		t.Fatalf("Expected 1 scheduled entry for important-date reminder, got %d", scheduledCount)
	}

	var scheduled models.ContactReminderScheduled
	if err := ctx.db.Where("contact_reminder_id = ?", reminder.ID).First(&scheduled).Error; err != nil {
		t.Fatalf("load scheduled: %v", err)
	}
	if scheduled.UserNotificationChannelID != ch.ID {
		t.Errorf("Expected scheduled for channel %d, got %d", ch.ID, scheduled.UserNotificationChannelID)
	}
	if scheduled.TriggeredAt != nil {
		t.Error("Expected TriggeredAt to be nil on fresh schedule")
	}
}

func TestImportantDate_RemindMe_Update_TogglesScheduling(t *testing.T) {
	ctx := setupImportantDateTest(t)

	day, month, year := 15, 6, 1990
	remindFalse := false
	date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label:    "Birthday",
		Day:      &day,
		Month:    &month,
		Year:     &year,
		RemindMe: &remindFalse,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	var n int64
	ctx.db.Model(&models.ContactReminderScheduled{}).Count(&n)
	if n != 0 {
		t.Fatalf("Expected 0 scheduled before enabling, got %d", n)
	}

	remindTrue := true
	if _, err := ctx.svc.Update(date.ID, ctx.contactID, ctx.vaultID, dto.UpdateImportantDateRequest{
		Label:    "Birthday",
		Day:      &day,
		Month:    &month,
		Year:     &year,
		RemindMe: &remindTrue,
	}); err != nil {
		t.Fatalf("Update enable failed: %v", err)
	}
	ctx.db.Model(&models.ContactReminderScheduled{}).Count(&n)
	if n != 1 {
		t.Fatalf("Expected 1 scheduled after enabling, got %d", n)
	}

	if _, err := ctx.svc.Update(date.ID, ctx.contactID, ctx.vaultID, dto.UpdateImportantDateRequest{
		Label:    "Birthday",
		Day:      &day,
		Month:    &month,
		Year:     &year,
		RemindMe: &remindFalse,
	}); err != nil {
		t.Fatalf("Update disable failed: %v", err)
	}
	ctx.db.Model(&models.ContactReminderScheduled{}).Count(&n)
	if n != 0 {
		t.Errorf("Expected 0 scheduled after disabling, got %d", n)
	}
}

func TestImportantDate_RemindMe_MultipleChannels(t *testing.T) {
	ctx := setupImportantDateTest(t)

	tgVerified := time.Now()
	telegram := models.UserNotificationChannel{
		UserID:        &ctx.userID,
		Type:          "telegram",
		Content:       "12345",
		PreferredTime: strPtrLocal("09:00"),
		VerifiedAt:    &tgVerified,
		Active:        true,
	}
	if err := ctx.db.Create(&telegram).Error; err != nil {
		t.Fatalf("create telegram channel: %v", err)
	}

	var activeBefore int64
	ctx.db.Model(&models.UserNotificationChannel{}).Where("user_id = ? AND active = ?", ctx.userID, true).Count(&activeBefore)
	if activeBefore != 2 {
		t.Fatalf("Expected 2 active channels, got %d", activeBefore)
	}

	day, month, year := 15, 6, 1990
	remindTrue := true
	date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label:    "Birthday",
		Day:      &day,
		Month:    &month,
		Year:     &year,
		RemindMe: &remindTrue,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	var reminder models.ContactReminder
	if err := ctx.db.Where("important_date_id = ?", date.ID).First(&reminder).Error; err != nil {
		t.Fatalf("load reminder: %v", err)
	}
	var scheduled []models.ContactReminderScheduled
	if err := ctx.db.Where("contact_reminder_id = ?", reminder.ID).Find(&scheduled).Error; err != nil {
		t.Fatalf("load scheduled: %v", err)
	}
	if len(scheduled) != 2 {
		t.Fatalf("Expected 2 scheduled (one per active channel), got %d", len(scheduled))
	}
	channelIDs := map[uint]bool{}
	for _, s := range scheduled {
		channelIDs[s.UserNotificationChannelID] = true
	}
	if !channelIDs[telegram.ID] {
		t.Errorf("Expected scheduled row for telegram channel %d", telegram.ID)
	}
}

func TestImportantDate_Delete_RemovesScheduled(t *testing.T) {
	ctx := setupImportantDateTest(t)

	day, month, year := 15, 6, 1990
	remindTrue := true
	date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label:    "Birthday",
		Day:      &day,
		Month:    &month,
		Year:     &year,
		RemindMe: &remindTrue,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	var n int64
	ctx.db.Model(&models.ContactReminderScheduled{}).Count(&n)
	if n != 1 {
		t.Fatalf("Expected 1 scheduled before delete, got %d", n)
	}

	if err := ctx.svc.Delete(date.ID, ctx.contactID, ctx.vaultID); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	ctx.db.Model(&models.ContactReminderScheduled{}).Count(&n)
	if n != 0 {
		t.Errorf("Expected 0 scheduled after delete, got %d", n)
	}
	ctx.db.Model(&models.ContactReminder{}).Where("important_date_id = ?", date.ID).Count(&n)
	if n != 0 {
		t.Errorf("Expected 0 reminders after delete, got %d", n)
	}
}

func TestImportantDate_RemindMe_FirstScheduledAt_NoYear_RollsToFuture(t *testing.T) {
	ctx := setupImportantDateTest(t)

	now := time.Now()
	yesterday := now.AddDate(0, 0, -1)
	day := yesterday.Day()
	month := int(yesterday.Month())
	remindTrue := true
	date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label:    "Birthday",
		Day:      &day,
		Month:    &month,
		RemindMe: &remindTrue,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	var scheduled models.ContactReminderScheduled
	if err := ctx.db.Joins("JOIN contact_reminders ON contact_reminders.id = contact_reminder_scheduled.contact_reminder_id").
		Where("contact_reminders.important_date_id = ?", date.ID).
		First(&scheduled).Error; err != nil {
		t.Fatalf("load scheduled: %v", err)
	}
	if !scheduled.ScheduledAt.After(now) {
		t.Errorf("Year-less yesterday-anniversary should roll to next year, got ScheduledAt=%v (now=%v)", scheduled.ScheduledAt, now)
	}
}

func TestImportantDate_RemindMe_PastBirthYear_SchedulesFuture(t *testing.T) {
	ctx := setupImportantDateTest(t)

	now := time.Now()
	day, month, year := 1, 12, 2000
	remindTrue := true
	date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label:    "Birthday",
		Day:      &day,
		Month:    &month,
		Year:     &year,
		RemindMe: &remindTrue,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	var scheduled models.ContactReminderScheduled
	if err := ctx.db.Joins("JOIN contact_reminders ON contact_reminders.id = contact_reminder_scheduled.contact_reminder_id").
		Where("contact_reminders.important_date_id = ?", date.ID).
		First(&scheduled).Error; err != nil {
		t.Fatalf("load scheduled: %v", err)
	}
	if !scheduled.ScheduledAt.After(now) {
		t.Fatalf("Birth year must not anchor schedule; expected future occurrence, got %v (now=%v) (#153)", scheduled.ScheduledAt, now)
	}
	if scheduled.ScheduledAt.Month() != time.December || scheduled.ScheduledAt.Day() != 1 {
		t.Errorf("Expected schedule on 12/01, got %02d/%02d", scheduled.ScheduledAt.Month(), scheduled.ScheduledAt.Day())
	}
}

func TestBackfillImportantDateReminderSchedules(t *testing.T) {
	ctx := setupImportantDateTest(t)

	day, month, year := 15, 6, 1990
	date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label: "Birthday",
		Day:   &day,
		Month: &month,
		Year:  &year,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	dateID := date.ID
	reminder := models.ContactReminder{
		ContactID:       ctx.contactID,
		ImportantDateID: &dateID,
		Label:           "Birthday",
		Day:             &day,
		Month:           &month,
		Year:            &year,
		Type:            "recurring_year",
	}
	if err := ctx.db.Create(&reminder).Error; err != nil {
		t.Fatalf("create stale reminder: %v", err)
	}

	var n int64
	ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ?", reminder.ID).Count(&n)
	if n != 0 {
		t.Fatalf("Expected 0 scheduled before backfill, got %d", n)
	}

	BackfillImportantDateReminderSchedules(ctx.db)

	ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ?", reminder.ID).Count(&n)
	if n != 1 {
		t.Errorf("Expected 1 scheduled after backfill, got %d", n)
	}

	BackfillImportantDateReminderSchedules(ctx.db)
	ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ?", reminder.ID).Count(&n)
	if n != 1 {
		t.Errorf("Expected backfill to be idempotent (still 1), got %d", n)
	}
}

func strPtrLocal(s string) *string { return &s }

func TestImportantDateListMatchesEditSnapshotOnTiedCreation(t *testing.T) {
	ctx := setupImportantDateTest(t)
	contacts := NewContactService(ctx.db)
	other, err := contacts.CreateContact(ctx.vaultID, ctx.userID, dto.CreateContactRequest{FirstName: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	insert := func(contact, label string, offset time.Duration) models.ContactImportantDate {
		t.Helper()
		d := models.ContactImportantDate{ContactID: contact, Label: label, Year: new(2024), Month: new(2), Day: new(29), CreatedAt: stamp.Add(offset)}
		if err := ctx.db.Create(&d).Error; err != nil {
			t.Fatal(err)
		}
		return d
	}
	first := insert(ctx.contactID, "First", 0)
	newest := insert(ctx.contactID, "Newest", time.Second)
	second := insert(ctx.contactID, "Second", 0)
	earliest := insert(ctx.contactID, "Earliest", -time.Second)
	removed := insert(ctx.contactID, "Removed", 0)
	if err := ctx.db.Delete(&removed).Error; err != nil {
		t.Fatal(err)
	}
	insert(other.ID, "Other", 0)
	list, err := ctx.svc.List(ctx.contactID, ctx.vaultID)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := contacts.EditSnapshot(ctx.contactID, ctx.userID, ctx.vaultID)
	if err != nil {
		t.Fatal(err)
	}
	ids := func(rows []dto.ImportantDateResponse) []uint {
		var result []uint
		for _, row := range rows {
			result = append(result, row.ID)
		}
		return result
	}
	want := []uint{newest.ID, second.ID, first.ID, earliest.ID}
	if !reflect.DeepEqual(ids(list), want) || !reflect.DeepEqual(list, snapshot.ImportantDates) {
		t.Fatalf("list IDs %v, editor IDs %v, want identical dates ordered %v", ids(list), ids(snapshot.ImportantDates), want)
	}
}
