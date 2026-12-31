package services

import (
	"errors"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
)

func setupContactTest(t *testing.T) (*ContactService, string, string, string) {
	t.Helper()
	db := testutil.SetupTestDB(t)
	cfg := testutil.TestJWTConfig()
	authSvc := NewAuthService(db, cfg)
	vaultSvc := NewVaultService(db)

	resp, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "Test",
		LastName:  "User",
		Email:     "contact-test@example.com",
		Password:  "password123",
	}, "en")
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	vault, err := vaultSvc.CreateVault(resp.User.AccountID, resp.User.ID, dto.CreateVaultRequest{Name: "Test Vault"}, "en")
	if err != nil {
		t.Fatalf("CreateVault failed: %v", err)
	}

	return NewContactService(db), vault.ID, resp.User.ID, resp.User.AccountID
}

func TestListContactsCompanySearchAndFilter(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	a, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Alice"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Bob"})
	if err != nil {
		t.Fatal(err)
	}
	company := models.Company{VaultID: vaultID, Name: "Northwind Studio"}
	if err := svc.db.Create(&company).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.db.Create(&models.ContactCompany{ContactID: a.ID, CompanyID: company.ID}).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.db.Create(&models.ContactCompany{ContactID: b.ID, CompanyID: company.ID}).Error; err != nil {
		t.Fatal(err)
	}
	contacts, meta, err := svc.ListContactsWithCompany(vaultID, userID, 1, 20, "", "", "", company.ID)
	if err != nil || meta.Total != 2 || len(contacts) != 2 {
		t.Fatalf("company filter: count=%d, err=%v", meta.Total, err)
	}
	contacts, meta, err = svc.ListContacts(vaultID, userID, 1, 20, "northwind", "", "")
	if err != nil || meta.Total != 2 || len(contacts) != 2 {
		t.Fatalf("company search: count=%d, err=%v", meta.Total, err)
	}
	var vault models.Vault
	if err := svc.db.First(&vault, "id = ?", vaultID).Error; err != nil {
		t.Fatal(err)
	}
	otherVault, err := NewVaultService(svc.db).CreateVault(vault.AccountID, userID, dto.CreateVaultRequest{Name: "Other"}, "en")
	if err != nil {
		t.Fatal(err)
	}
	other := models.Company{VaultID: otherVault.ID, Name: "Outside"}
	if err := svc.db.Create(&other).Error; err != nil {
		t.Fatal(err)
	}
	contacts, meta, err = svc.ListContactsWithCompany(vaultID, userID, 1, 20, "", "", "", other.ID)
	if err != nil || meta.Total != 0 || len(contacts) != 0 {
		t.Fatalf("cross-vault company filter: count=%d, err=%v", meta.Total, err)
	}
}

func setupContactWithFirstMetThrough(t *testing.T) (*ContactService, string, string, *dto.ContactResponse, *dto.ContactResponse) {
	t.Helper()
	svc, vaultID, userID, _ := setupContactTest(t)

	introducer, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Introducer"})
	if err != nil {
		t.Fatalf("Create introducer failed: %v", err)
	}

	firstMetAt := time.Date(2026, 3, 12, 9, 15, 0, 0, time.UTC)
	contact, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName:                "Met",
		FirstMetAt:               &firstMetAt,
		FirstMetThroughContactID: &introducer.ID,
	})
	if err != nil {
		t.Fatalf("Create contact failed: %v", err)
	}

	return svc, vaultID, userID, introducer, contact
}

func TestCreateContact(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)

	contact, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName: "John",
		LastName:  "Doe",
		Nickname:  "JD",
	})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}
	if contact.FirstName != "John" {
		t.Errorf("Expected first_name 'John', got '%s'", contact.FirstName)
	}
	if contact.LastName != "Doe" {
		t.Errorf("Expected last_name 'Doe', got '%s'", contact.LastName)
	}
	if contact.Nickname != "JD" {
		t.Errorf("Expected nickname 'JD', got '%s'", contact.Nickname)
	}
	if contact.ID == "" {
		t.Error("Expected contact ID to be non-empty")
	}
	if contact.VaultID != vaultID {
		t.Errorf("Expected vault_id '%s', got '%s'", vaultID, contact.VaultID)
	}
}

func TestCreateContactWithImportantDates(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	var birthdateType models.ContactImportantDateType
	if err := svc.db.Where("vault_id = ? AND internal_type = ?", vaultID, "birthdate").First(&birthdateType).Error; err != nil {
		t.Fatalf("find birthdate type: %v", err)
	}
	var anniversaryType models.ContactImportantDateType
	if err := svc.db.Where("vault_id = ? AND label = ?", vaultID, "Anniversary").First(&anniversaryType).Error; err != nil {
		t.Fatalf("find anniversary type: %v", err)
	}
	year, month, day := 1990, 6, 15
	remind := true
	contact, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName: "Dates",
		ImportantDates: []dto.CreateImportantDateRequest{
			{
				Label:                      "Birthdate",
				DatePrecision:              "full",
				Year:                       &year,
				Month:                      &month,
				Day:                        &day,
				ContactImportantDateTypeID: &birthdateType.ID,
				RemindMe:                   &remind,
			},
			{
				Label:                      "Our anniversary",
				DatePrecision:              "month_day",
				Month:                      &month,
				Day:                        &day,
				ContactImportantDateTypeID: &anniversaryType.ID,
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}
	if len(contact.ImportantDates) != 2 {
		t.Fatalf("expected 2 important dates, got %d", len(contact.ImportantDates))
	}
	if contact.Birthdate == nil || contact.Birthdate.Year == nil || *contact.Birthdate.Year != year {
		t.Fatalf("expected structured birthdate in response, got %+v", contact.Birthdate)
	}
	var reminderCount int64
	if err := svc.db.Model(&models.ContactReminder{}).Where("contact_id = ? AND important_date_id IS NOT NULL", contact.ID).Count(&reminderCount).Error; err != nil {
		t.Fatalf("count birthday reminders: %v", err)
	}
	if reminderCount != 1 {
		t.Fatalf("expected one birthday reminder, got %d", reminderCount)
	}
}

func TestCreateContactRollsBackWhenImportantDateFails(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	invalidTypeID := uint(999999)
	year := 1990
	_, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName: "Rolled Back",
		ImportantDates: []dto.CreateImportantDateRequest{{
			Label:                      "Invalid",
			DatePrecision:              "year",
			Year:                       &year,
			ContactImportantDateTypeID: &invalidTypeID,
		}},
	})
	if !errors.Is(err, ErrImportantDateTypeNotFound) {
		t.Fatalf("expected ErrImportantDateTypeNotFound, got %v", err)
	}
	var contactCount int64
	if err := svc.db.Model(&models.Contact{}).Where("vault_id = ? AND first_name = ?", vaultID, "Rolled Back").Count(&contactCount).Error; err != nil {
		t.Fatalf("count rolled-back contacts: %v", err)
	}
	if contactCount != 0 {
		t.Fatalf("expected contact transaction to roll back, got %d rows", contactCount)
	}
}

func TestUpdateContactAppliesImportantDateChangesAtomically(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	var birthdateType models.ContactImportantDateType
	if err := svc.db.Where("vault_id = ? AND internal_type = ?", vaultID, "birthdate").First(&birthdateType).Error; err != nil {
		t.Fatalf("find birthdate type: %v", err)
	}
	var anniversaryType models.ContactImportantDateType
	if err := svc.db.Where("vault_id = ? AND label = ?", vaultID, "Anniversary").First(&anniversaryType).Error; err != nil {
		t.Fatalf("find anniversary type: %v", err)
	}
	year, month, day := 1990, 6, 15
	contact, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName: "Before",
		ImportantDates: []dto.CreateImportantDateRequest{
			{Label: "Birthdate", DatePrecision: "full", Year: &year, Month: &month, Day: &day, ContactImportantDateTypeID: &birthdateType.ID},
			{Label: "Old anniversary", DatePrecision: "month_day", Month: &month, Day: &day, ContactImportantDateTypeID: &anniversaryType.ID},
		},
	})
	if err != nil {
		t.Fatalf("create contact: %v", err)
	}
	var birthdateID, anniversaryID uint
	for _, date := range contact.ImportantDates {
		if date.ContactImportantDateTypeID != nil && *date.ContactImportantDateTypeID == birthdateType.ID {
			birthdateID = date.ID
		} else {
			anniversaryID = date.ID
		}
	}
	updatedYear := 1991
	updated, err := svc.UpdateContact(contact.ID, vaultID, userID, dto.UpdateContactRequest{
		FirstName: "After",
		ImportantDateChanges: &dto.ImportantDateChangesRequest{
			Create: []dto.CreateImportantDateRequest{{Label: "New anniversary", DatePrecision: "month_day", Month: &month, Day: &day, ContactImportantDateTypeID: &anniversaryType.ID}},
			Update: []dto.UpdateImportantDateWithIDRequest{{
				ID:            birthdateID,
				ImportantDate: dto.UpdateImportantDateRequest{Label: "Birthdate", DatePrecision: "full", Year: &updatedYear, Month: &month, Day: &day, ContactImportantDateTypeID: &birthdateType.ID},
			}},
			Delete: []uint{anniversaryID},
		},
	})
	if err != nil {
		t.Fatalf("UpdateContact failed: %v", err)
	}
	if updated.FirstName != "After" {
		t.Fatalf("expected updated name, got %q", updated.FirstName)
	}
	if updated.Birthdate == nil || updated.Birthdate.Year == nil || *updated.Birthdate.Year != updatedYear {
		t.Fatalf("expected updated birthdate, got %+v", updated.Birthdate)
	}
	if len(updated.ImportantDates) != 2 {
		t.Fatalf("expected two final important dates, got %d", len(updated.ImportantDates))
	}

	_, err = svc.UpdateContact(contact.ID, vaultID, userID, dto.UpdateContactRequest{
		FirstName: "Must Roll Back",
		ImportantDateChanges: &dto.ImportantDateChangesRequest{
			Update: []dto.UpdateImportantDateWithIDRequest{{ID: 999999, ImportantDate: dto.UpdateImportantDateRequest{Label: "Missing"}}},
		},
	})
	if !errors.Is(err, ErrImportantDateNotFound) {
		t.Fatalf("expected ErrImportantDateNotFound, got %v", err)
	}
	var persisted models.Contact
	if err := svc.db.First(&persisted, "id = ?", contact.ID).Error; err != nil {
		t.Fatalf("reload contact: %v", err)
	}
	if persisted.FirstName == nil || *persisted.FirstName != "After" {
		t.Fatalf("expected failed date change to roll back contact, got %v", persisted.FirstName)
	}
}

func TestCreateContactWithNicknameOnly(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)

	contact, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		Nickname: "Nickname Only",
	})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}
	if contact.FirstName != "" {
		t.Fatalf("expected empty first_name, got %q", contact.FirstName)
	}
	if contact.Nickname != "Nickname Only" {
		t.Fatalf("expected nickname-only contact, got %q", contact.Nickname)
	}
}

func TestCreateContactRejectsBlankFirstNameAndNickname(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)

	_, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName: "  ",
		Nickname:  "\t",
	})
	if !errors.Is(err, ErrContactNameRequired) {
		t.Fatalf("expected ErrContactNameRequired, got %v", err)
	}
}

func TestCreateContactStayInTouchFields(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	lastTalkedTo := time.Date(2026, 1, 15, 10, 30, 0, 0, time.UTC)
	frequencyDays := 30

	contact, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName:                "Stay",
		LastTalkedTo:             &lastTalkedTo,
		StayInTouchFrequencyDays: &frequencyDays,
	})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	if contact.LastTalkedTo == nil || !contact.LastTalkedTo.Equal(lastTalkedTo) {
		t.Fatalf("expected last_talked_to %v, got %v", lastTalkedTo, contact.LastTalkedTo)
	}
	if contact.StayInTouchFrequencyDays == nil || *contact.StayInTouchFrequencyDays != frequencyDays {
		t.Fatalf("expected stay_in_touch_frequency_days %d, got %v", frequencyDays, contact.StayInTouchFrequencyDays)
	}
	wantTriggerDate := lastTalkedTo.AddDate(0, 0, frequencyDays)
	if contact.StayInTouchTriggerDate == nil || !contact.StayInTouchTriggerDate.Equal(wantTriggerDate) {
		t.Fatalf("expected stay_in_touch_trigger_date %v, got %v", wantTriggerDate, contact.StayInTouchTriggerDate)
	}
}

func TestCreateContactFirstMetFields(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	introducedBy, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName: "Bob",
		LastName:  "Introducer",
	})
	if err != nil {
		t.Fatalf("Create introducer contact failed: %v", err)
	}
	firstMetAt := time.Date(2026, 3, 12, 9, 15, 0, 0, time.UTC)

	contact, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName:                "Alice",
		FirstMetAt:               &firstMetAt,
		FirstMetThroughContactID: &introducedBy.ID,
	})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}
	if contact.FirstMetAt == nil || !contact.FirstMetAt.Equal(firstMetAt) {
		t.Fatalf("expected first_met_at %v, got %v", firstMetAt, contact.FirstMetAt)
	}
	if contact.FirstMetThroughContactID == nil || *contact.FirstMetThroughContactID != introducedBy.ID {
		t.Fatalf("expected first_met_through_contact_id %s, got %v", introducedBy.ID, contact.FirstMetThroughContactID)
	}
	if contact.FirstMetThroughContact == nil {
		t.Fatal("expected first_met_through_contact brief response")
	}
	if contact.FirstMetThroughContact.ID != introducedBy.ID {
		t.Fatalf("expected first_met_through_contact id %s, got %s", introducedBy.ID, contact.FirstMetThroughContact.ID)
	}
	if contact.FirstMetThroughContact.Name != "Bob Introducer" {
		t.Fatalf("expected first_met_through_contact name 'Bob Introducer', got %q", contact.FirstMetThroughContact.Name)
	}

	got, err := svc.GetContact(contact.ID, userID, vaultID)
	if err != nil {
		t.Fatalf("GetContact failed: %v", err)
	}
	if got.FirstMetThroughContact == nil || got.FirstMetThroughContact.ID != introducedBy.ID {
		t.Fatalf("expected GetContact to return met-through brief contact, got %+v", got.FirstMetThroughContact)
	}
}

func TestCreateContactFirstMetThroughRejectsDifferentVault(t *testing.T) {
	svc, vaultID, userID, accountID := setupContactTest(t)
	otherVault, err := NewVaultService(svc.db).CreateVault(accountID, userID, dto.CreateVaultRequest{Name: "Other Vault"}, "en")
	if err != nil {
		t.Fatalf("Create other vault failed: %v", err)
	}
	otherVaultContact, err := svc.CreateContact(otherVault.ID, userID, dto.CreateContactRequest{FirstName: "Other", LastName: "Vault"})
	if err != nil {
		t.Fatalf("Create other vault contact failed: %v", err)
	}

	_, err = svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName:                "BlockedCreate",
		FirstMetThroughContactID: &otherVaultContact.ID,
	})
	if err != ErrContactNotFound {
		t.Fatalf("expected ErrContactNotFound for cross-vault met-through contact, got %v", err)
	}

	contacts, _, err := svc.ListContacts(vaultID, userID, 1, 15, "BlockedCreate", "first_name", "")
	if err != nil {
		t.Fatalf("ListContacts failed: %v", err)
	}
	if len(contacts) != 0 {
		t.Fatalf("expected rejected contact not to persist, got %+v", contacts)
	}
}

func TestCreateContactFirstMetThroughRejectsNonexistentContact(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	nonexistentContactID := "00000000-0000-0000-0000-000000000000"

	_, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName:                "MissingIntroducer",
		FirstMetThroughContactID: &nonexistentContactID,
	})
	if err != ErrContactNotFound {
		t.Fatalf("expected ErrContactNotFound for nonexistent met-through contact, got %v", err)
	}

	contacts, _, err := svc.ListContacts(vaultID, userID, 1, 15, "MissingIntroducer", "first_name", "")
	if err != nil {
		t.Fatalf("ListContacts failed: %v", err)
	}
	if len(contacts) != 0 {
		t.Fatalf("expected rejected contact not to persist, got %+v", contacts)
	}
}

func TestUpdateContactStayInTouchFields(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	created, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Original"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	lastTalkedTo := time.Date(2026, 2, 1, 8, 0, 0, 0, time.UTC)
	frequencyDays := 14
	updated, err := svc.UpdateContact(created.ID, vaultID, userID, dto.UpdateContactRequest{
		FirstName:                "Updated",
		LastTalkedTo:             &lastTalkedTo,
		StayInTouchFrequencyDays: &frequencyDays,
	})
	if err != nil {
		t.Fatalf("UpdateContact failed: %v", err)
	}
	wantTriggerDate := lastTalkedTo.AddDate(0, 0, frequencyDays)
	if updated.StayInTouchTriggerDate == nil || !updated.StayInTouchTriggerDate.Equal(wantTriggerDate) {
		t.Fatalf("expected stay_in_touch_trigger_date %v, got %v", wantTriggerDate, updated.StayInTouchTriggerDate)
	}

	clearedFrequency, err := svc.UpdateContact(created.ID, vaultID, userID, dto.UpdateContactRequest{
		FirstName:    "OnlyLastTalkedTo",
		LastTalkedTo: &lastTalkedTo,
	})
	if err != nil {
		t.Fatalf("UpdateContact without frequency failed: %v", err)
	}
	if clearedFrequency.LastTalkedTo == nil || !clearedFrequency.LastTalkedTo.Equal(lastTalkedTo) {
		t.Fatalf("expected last_talked_to %v after partial stay-in-touch update, got %v", lastTalkedTo, clearedFrequency.LastTalkedTo)
	}
	if clearedFrequency.StayInTouchFrequencyDays != nil {
		t.Fatalf("expected frequency to be nil when omitted, got %v", clearedFrequency.StayInTouchFrequencyDays)
	}
	if clearedFrequency.StayInTouchTriggerDate != nil {
		t.Fatalf("expected trigger date to be nil when frequency is omitted, got %v", clearedFrequency.StayInTouchTriggerDate)
	}
}

func TestUpdateContactFirstMetFieldsChangesAndClears(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	created, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Original"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}
	firstIntroducer, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "First", LastName: "Introducer"})
	if err != nil {
		t.Fatalf("Create first introducer failed: %v", err)
	}
	secondIntroducer, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Second", LastName: "Introducer"})
	if err != nil {
		t.Fatalf("Create second introducer failed: %v", err)
	}

	firstMetAt := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	updated, err := svc.UpdateContact(created.ID, vaultID, userID, dto.UpdateContactRequest{
		FirstName:                "Updated",
		FirstMetAt:               &firstMetAt,
		FirstMetThroughContactID: &firstIntroducer.ID,
	})
	if err != nil {
		t.Fatalf("UpdateContact failed: %v", err)
	}
	if updated.FirstMetAt == nil || !updated.FirstMetAt.Equal(firstMetAt) {
		t.Fatalf("expected first_met_at %v, got %v", firstMetAt, updated.FirstMetAt)
	}
	if updated.FirstMetThroughContact == nil || updated.FirstMetThroughContact.Name != "First Introducer" {
		t.Fatalf("expected first introducer brief contact, got %+v", updated.FirstMetThroughContact)
	}

	changedFirstMetAt := time.Date(2026, 5, 2, 13, 30, 0, 0, time.UTC)
	changed, err := svc.UpdateContact(created.ID, vaultID, userID, dto.UpdateContactRequest{
		FirstName:                "Changed",
		FirstMetAt:               &changedFirstMetAt,
		FirstMetThroughContactID: &secondIntroducer.ID,
	})
	if err != nil {
		t.Fatalf("UpdateContact change failed: %v", err)
	}
	if changed.FirstMetAt == nil || !changed.FirstMetAt.Equal(changedFirstMetAt) {
		t.Fatalf("expected changed first_met_at %v, got %v", changedFirstMetAt, changed.FirstMetAt)
	}
	if changed.FirstMetThroughContactID == nil || *changed.FirstMetThroughContactID != secondIntroducer.ID {
		t.Fatalf("expected changed met-through id %s, got %v", secondIntroducer.ID, changed.FirstMetThroughContactID)
	}
	if changed.FirstMetThroughContact == nil || changed.FirstMetThroughContact.Name != "Second Introducer" {
		t.Fatalf("expected second introducer brief contact, got %+v", changed.FirstMetThroughContact)
	}

	cleared, err := svc.UpdateContact(created.ID, vaultID, userID, dto.UpdateContactRequest{FirstName: "Cleared"})
	if err != nil {
		t.Fatalf("UpdateContact clear failed: %v", err)
	}
	if cleared.FirstMetAt != nil {
		t.Fatalf("expected first_met_at to clear on full update, got %v", cleared.FirstMetAt)
	}
	if cleared.FirstMetThroughContactID != nil {
		t.Fatalf("expected first_met_through_contact_id to clear on full update, got %v", *cleared.FirstMetThroughContactID)
	}
	if cleared.FirstMetThroughContact != nil {
		t.Fatalf("expected first_met_through_contact to clear on full update, got %+v", cleared.FirstMetThroughContact)
	}
}

func TestCreateContactFirstMetPrecisionVariants(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)

	yearOnly, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName:             "YearOnly",
		FirstMetDatePrecision: strPtr("year"),
		FirstMetYear:          intPtr(2026),
	})
	if err != nil {
		t.Fatalf("CreateContact year-only failed: %v", err)
	}
	if yearOnly.FirstMetAt != nil {
		t.Fatalf("expected first_met_at nil for year-only, got %v", yearOnly.FirstMetAt)
	}
	if yearOnly.FirstMetDatePrecision != "year" {
		t.Fatalf("expected year precision, got %q", yearOnly.FirstMetDatePrecision)
	}
	if yearOnly.FirstMetYear == nil || *yearOnly.FirstMetYear != 2026 {
		t.Fatalf("expected first_met_year 2026, got %+v", yearOnly.FirstMetYear)
	}

	monthOnly, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName:             "MonthYear",
		FirstMetDatePrecision: strPtr("month"),
		FirstMetYear:          intPtr(2026),
		FirstMetMonth:         intPtr(5),
	})
	if err != nil {
		t.Fatalf("CreateContact month-year failed: %v", err)
	}
	if monthOnly.FirstMetAt != nil {
		t.Fatalf("expected first_met_at nil for month precision, got %v", monthOnly.FirstMetAt)
	}
	if monthOnly.FirstMetDatePrecision != "month" {
		t.Fatalf("expected month precision, got %q", monthOnly.FirstMetDatePrecision)
	}
	if monthOnly.FirstMetYear == nil || *monthOnly.FirstMetYear != 2026 {
		t.Fatalf("expected first_met_year 2026, got %+v", monthOnly.FirstMetYear)
	}
	if monthOnly.FirstMetMonth == nil || *monthOnly.FirstMetMonth != 5 {
		t.Fatalf("expected first_met_month 5, got %+v", monthOnly.FirstMetMonth)
	}
}

func TestUpdateContactFirstMetPrecisionClearsStaleFields(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	created, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Original"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	fullDate := time.Date(2026, 5, 15, 0, 0, 0, 0, time.UTC)
	if _, err := svc.UpdateContact(created.ID, vaultID, userID, dto.UpdateContactRequest{
		FirstName:  "Original",
		FirstMetAt: &fullDate,
	}); err != nil {
		t.Fatalf("UpdateContact full date failed: %v", err)
	}

	updated, err := svc.UpdateContact(created.ID, vaultID, userID, dto.UpdateContactRequest{
		FirstName:             "Original",
		FirstMetDatePrecision: strPtr("year"),
		FirstMetYear:          intPtr(2026),
	})
	if err != nil {
		t.Fatalf("UpdateContact year precision failed: %v", err)
	}
	if updated.FirstMetAt != nil {
		t.Fatalf("expected first_met_at cleared, got %v", updated.FirstMetAt)
	}
	if updated.FirstMetMonth != nil || updated.FirstMetDay != nil {
		t.Fatalf("expected first_met month/day cleared, got month=%v day=%v", updated.FirstMetMonth, updated.FirstMetDay)
	}
}

func TestCreateContactFirstMetPrecisionRejectsImpossibleFullDate(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)

	_, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName:             "ImpossibleDate",
		FirstMetDatePrecision: strPtr("full"),
		FirstMetYear:          intPtr(2026),
		FirstMetMonth:         intPtr(2),
		FirstMetDay:           intPtr(31),
	})
	if err != ErrContactInvalidFirstMetPrecision {
		t.Fatalf("expected ErrContactInvalidFirstMetPrecision, got %v", err)
	}
}

func TestCreateContactFirstMetPrecisionRejectsImpossibleMonth(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)

	_, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName:             "ImpossibleMonth",
		FirstMetDatePrecision: strPtr("month"),
		FirstMetYear:          intPtr(2026),
		FirstMetMonth:         intPtr(13),
	})
	if err != ErrContactInvalidFirstMetPrecision {
		t.Fatalf("expected ErrContactInvalidFirstMetPrecision, got %v", err)
	}
}

func TestUpdateContactFirstMetThroughRejectsDifferentVault(t *testing.T) {
	svc, vaultID, userID, accountID := setupContactTest(t)
	created, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Original"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}
	otherVault, err := NewVaultService(svc.db).CreateVault(accountID, userID, dto.CreateVaultRequest{Name: "Other Vault"}, "en")
	if err != nil {
		t.Fatalf("Create other vault failed: %v", err)
	}
	otherVaultContact, err := svc.CreateContact(otherVault.ID, userID, dto.CreateContactRequest{FirstName: "Other", LastName: "Vault"})
	if err != nil {
		t.Fatalf("Create other vault contact failed: %v", err)
	}

	_, err = svc.UpdateContact(created.ID, vaultID, userID, dto.UpdateContactRequest{
		FirstName:                "BlockedUpdate",
		FirstMetThroughContactID: &otherVaultContact.ID,
	})
	if err != ErrContactNotFound {
		t.Fatalf("expected ErrContactNotFound for cross-vault met-through contact, got %v", err)
	}

	reloaded, err := svc.GetContact(created.ID, userID, vaultID)
	if err != nil {
		t.Fatalf("GetContact failed: %v", err)
	}
	if reloaded.FirstName != "Original" {
		t.Fatalf("expected rejected update not to modify first_name, got %q", reloaded.FirstName)
	}
	if reloaded.FirstMetThroughContactID != nil || reloaded.FirstMetThroughContact != nil {
		t.Fatalf("expected rejected update not to persist met-through data, got id=%v brief=%+v", reloaded.FirstMetThroughContactID, reloaded.FirstMetThroughContact)
	}
}

func TestUpdateContactFirstMetThroughRejectsNonexistentContact(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	created, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Original"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}
	nonexistentContactID := "00000000-0000-0000-0000-000000000000"

	_, err = svc.UpdateContact(created.ID, vaultID, userID, dto.UpdateContactRequest{
		FirstName:                "MissingIntroducerUpdate",
		FirstMetThroughContactID: &nonexistentContactID,
	})
	if err != ErrContactNotFound {
		t.Fatalf("expected ErrContactNotFound for nonexistent met-through contact, got %v", err)
	}

	reloaded, err := svc.GetContact(created.ID, userID, vaultID)
	if err != nil {
		t.Fatalf("GetContact failed: %v", err)
	}
	if reloaded.FirstName != "Original" {
		t.Fatalf("expected rejected update not to modify first_name, got %q", reloaded.FirstName)
	}
	if reloaded.FirstMetThroughContactID != nil || reloaded.FirstMetThroughContact != nil {
		t.Fatalf("expected rejected update not to persist met-through data, got id=%v brief=%+v", reloaded.FirstMetThroughContactID, reloaded.FirstMetThroughContact)
	}
}

func TestListContacts(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)

	_, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Alice"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}
	_, err = svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Bob"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	contacts, meta, err := svc.ListContacts(vaultID, userID, 1, 15, "", "", "")
	if err != nil {
		t.Fatalf("ListContacts failed: %v", err)
	}
	if len(contacts) != 2 {
		t.Errorf("Expected 2 contacts, got %d", len(contacts))
	}
	if meta.Total != 2 {
		t.Errorf("Expected total 2, got %d", meta.Total)
	}
}

func TestListContactsReturnsFirstMetThroughBriefContact(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	introducedBy, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Casey", LastName: "Connector"})
	if err != nil {
		t.Fatalf("Create introducer contact failed: %v", err)
	}
	firstMetAt := time.Date(2026, 6, 3, 18, 45, 0, 0, time.UTC)
	created, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName:                "Dana",
		FirstMetAt:               &firstMetAt,
		FirstMetThroughContactID: &introducedBy.ID,
	})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	contacts, _, err := svc.ListContacts(vaultID, userID, 1, 15, "Dana", "first_name", "")
	if err != nil {
		t.Fatalf("ListContacts failed: %v", err)
	}
	if len(contacts) != 1 {
		t.Fatalf("expected 1 filtered contact, got %d", len(contacts))
	}
	if contacts[0].ID != created.ID {
		t.Fatalf("expected contact %s, got %s", created.ID, contacts[0].ID)
	}
	if contacts[0].FirstMetAt == nil || !contacts[0].FirstMetAt.Equal(firstMetAt) {
		t.Fatalf("expected first_met_at %v, got %v", firstMetAt, contacts[0].FirstMetAt)
	}
	if contacts[0].FirstMetThroughContact == nil {
		t.Fatal("expected list response to include met-through brief contact")
	}
	if contacts[0].FirstMetThroughContact.ID != introducedBy.ID || contacts[0].FirstMetThroughContact.Name != "Casey Connector" {
		t.Fatalf("expected met-through brief Casey Connector, got %+v", contacts[0].FirstMetThroughContact)
	}
}

func TestListContactsSortByFirstName(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)

	svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Charlie"})
	svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Alice"})
	svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Bob"})

	contacts, _, err := svc.ListContacts(vaultID, userID, 1, 15, "", "first_name", "")
	if err != nil {
		t.Fatalf("ListContacts failed: %v", err)
	}
	if len(contacts) != 3 {
		t.Fatalf("Expected 3 contacts, got %d", len(contacts))
	}
	if contacts[0].FirstName != "Alice" {
		t.Errorf("Expected first contact 'Alice', got '%s'", contacts[0].FirstName)
	}
	if contacts[1].FirstName != "Bob" {
		t.Errorf("Expected second contact 'Bob', got '%s'", contacts[1].FirstName)
	}
	if contacts[2].FirstName != "Charlie" {
		t.Errorf("Expected third contact 'Charlie', got '%s'", contacts[2].FirstName)
	}
}

func TestListContactsSortByFirstMetAtPutsDatedContactsBeforeNil(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	olderMetAt := time.Date(2025, 1, 10, 10, 0, 0, 0, time.UTC)
	newerMetAt := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)

	if _, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "NoDate"}); err != nil {
		t.Fatalf("Create no-date contact failed: %v", err)
	}
	if _, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Older", FirstMetAt: &olderMetAt}); err != nil {
		t.Fatalf("Create older contact failed: %v", err)
	}
	if _, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Newer", FirstMetAt: &newerMetAt}); err != nil {
		t.Fatalf("Create newer contact failed: %v", err)
	}
	if _, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "AlsoNoDate"}); err != nil {
		t.Fatalf("Create second no-date contact failed: %v", err)
	}

	contacts, _, err := svc.ListContacts(vaultID, userID, 1, 15, "", "first_met_at", "")
	if err != nil {
		t.Fatalf("ListContacts failed: %v", err)
	}
	if len(contacts) != 4 {
		t.Fatalf("expected 4 contacts, got %d", len(contacts))
	}
	wantNames := []string{"Newer", "Older", "AlsoNoDate", "NoDate"}
	for i, wantName := range wantNames {
		if contacts[i].FirstName != wantName {
			t.Fatalf("expected contact %d to be %s, got %s", i, wantName, contacts[i].FirstName)
		}
	}
	if contacts[0].FirstMetAt == nil || contacts[1].FirstMetAt == nil {
		t.Fatalf("expected dated contacts first, got %+v", contacts[:2])
	}
	if contacts[2].FirstMetAt != nil || contacts[3].FirstMetAt != nil {
		t.Fatalf("expected nil first_met_at contacts last, got %+v", contacts[2:])
	}
}

func TestListContactsByLabelFirstMetResponseAndSort(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	label := models.Label{VaultID: vaultID, Name: "MetAtConference", Slug: "met-at-conference"}
	if err := svc.db.Create(&label).Error; err != nil {
		t.Fatalf("Create label failed: %v", err)
	}
	introducedBy, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Evan", LastName: "Host"})
	if err != nil {
		t.Fatalf("Create introducer contact failed: %v", err)
	}
	olderMetAt := time.Date(2025, 7, 4, 10, 0, 0, 0, time.UTC)
	newerMetAt := time.Date(2026, 7, 4, 10, 0, 0, 0, time.UTC)
	older, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "OlderLabel", FirstMetAt: &olderMetAt})
	if err != nil {
		t.Fatalf("Create older label contact failed: %v", err)
	}
	newer, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName:                "NewerLabel",
		FirstMetAt:               &newerMetAt,
		FirstMetThroughContactID: &introducedBy.ID,
	})
	if err != nil {
		t.Fatalf("Create newer label contact failed: %v", err)
	}
	withoutDate, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "NoDateLabel"})
	if err != nil {
		t.Fatalf("Create no-date label contact failed: %v", err)
	}
	for _, contactID := range []string{older.ID, newer.ID, withoutDate.ID} {
		contactLabel := models.ContactLabel{LabelID: label.ID, ContactID: contactID}
		if err := svc.db.Create(&contactLabel).Error; err != nil {
			t.Fatalf("Create contact label for %s failed: %v", contactID, err)
		}
	}

	contacts, meta, err := svc.ListContactsByLabel(vaultID, userID, label.ID, 1, 15, "first_met_at", "")
	if err != nil {
		t.Fatalf("ListContactsByLabel failed: %v", err)
	}
	if meta.Total != 3 || len(contacts) != 3 {
		t.Fatalf("expected 3 labeled contacts, got len=%d total=%d", len(contacts), meta.Total)
	}
	wantNames := []string{"NewerLabel", "OlderLabel", "NoDateLabel"}
	for i, wantName := range wantNames {
		if contacts[i].FirstName != wantName {
			t.Fatalf("expected labeled contact %d to be %s, got %s", i, wantName, contacts[i].FirstName)
		}
	}
	if contacts[0].FirstMetThroughContact == nil {
		t.Fatal("expected labeled list response to include met-through brief contact")
	}
	if contacts[0].FirstMetThroughContact.ID != introducedBy.ID || contacts[0].FirstMetThroughContact.Name != "Evan Host" {
		t.Fatalf("expected met-through brief Evan Host, got %+v", contacts[0].FirstMetThroughContact)
	}
	if contacts[2].FirstMetAt != nil {
		t.Fatalf("expected nil first_met_at labeled contact last, got %+v", contacts[2])
	}
}

func TestUpdateContact(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)

	created, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Original"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	updated, err := svc.UpdateContact(created.ID, vaultID, userID, dto.UpdateContactRequest{
		FirstName: "Updated",
		LastName:  "Name",
	})
	if err != nil {
		t.Fatalf("UpdateContact failed: %v", err)
	}
	if updated.FirstName != "Updated" {
		t.Errorf("Expected first_name 'Updated', got '%s'", updated.FirstName)
	}
	if updated.LastName != "Name" {
		t.Errorf("Expected last_name 'Name', got '%s'", updated.LastName)
	}
}

func TestUpdateContactWithNicknameOnly(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)

	created, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Original"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	updated, err := svc.UpdateContact(created.ID, vaultID, userID, dto.UpdateContactRequest{
		Nickname: "Updated Nickname",
	})
	if err != nil {
		t.Fatalf("UpdateContact failed: %v", err)
	}
	if updated.FirstName != "" {
		t.Fatalf("expected empty first_name, got %q", updated.FirstName)
	}
	if updated.Nickname != "Updated Nickname" {
		t.Fatalf("expected nickname-only update, got %q", updated.Nickname)
	}
}

func TestUpdateContactRejectsBlankFirstNameAndNickname(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)

	created, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Original"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	_, err = svc.UpdateContact(created.ID, vaultID, userID, dto.UpdateContactRequest{
		FirstName: "  ",
		Nickname:  "\n",
	})
	if !errors.Is(err, ErrContactNameRequired) {
		t.Fatalf("expected ErrContactNameRequired, got %v", err)
	}

	reloaded, err := svc.GetContact(created.ID, userID, vaultID)
	if err != nil {
		t.Fatalf("GetContact failed: %v", err)
	}
	if reloaded.FirstName != "Original" {
		t.Fatalf("expected rejected update not to modify first_name, got %q", reloaded.FirstName)
	}
}

func TestDeleteContact(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)

	created, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "ToDelete"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	if err := svc.DeleteContact(created.ID, vaultID); err != nil {
		t.Fatalf("DeleteContact failed: %v", err)
	}

	contacts, _, err := svc.ListContacts(vaultID, userID, 1, 15, "", "", "")
	if err != nil {
		t.Fatalf("ListContacts failed: %v", err)
	}
	if len(contacts) != 0 {
		t.Errorf("Expected 0 contacts after delete, got %d", len(contacts))
	}
}

func TestDeleteContactRejectsProtectedContact(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	contact, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Protected"})
	if err != nil {
		t.Fatalf("create contact: %v", err)
	}
	if err := svc.db.Model(&models.Contact{}).Where("id = ?", contact.ID).Update("can_be_deleted", false).Error; err != nil {
		t.Fatalf("protect contact: %v", err)
	}

	err = svc.DeleteContact(contact.ID, vaultID)
	if !errors.Is(err, ErrContactCannotBeDeleted) {
		t.Fatalf("DeleteContact protected error = %v, want ErrContactCannotBeDeleted", err)
	}
	if err := svc.db.First(&models.Contact{}, "id = ? AND vault_id = ?", contact.ID, vaultID).Error; err != nil {
		t.Fatalf("protected contact should remain: %v", err)
	}
}

func TestDeleteContactsDeletesUniqueContactsAtomically(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	first, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Bulk First"})
	if err != nil {
		t.Fatalf("create first contact: %v", err)
	}
	second, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Bulk Second"})
	if err != nil {
		t.Fatalf("create second contact: %v", err)
	}

	result, err := svc.DeleteContacts([]string{first.ID, second.ID, first.ID}, vaultID)
	if err != nil {
		t.Fatalf("DeleteContacts: %v", err)
	}
	if result.DeletedCount != 2 {
		t.Fatalf("DeletedCount = %d, want 2", result.DeletedCount)
	}
	var count int64
	if err := svc.db.Model(&models.Contact{}).Where("id IN ?", []string{first.ID, second.ID}).Count(&count).Error; err != nil {
		t.Fatalf("count contacts: %v", err)
	}
	if count != 0 {
		t.Fatalf("remaining selected contacts = %d, want 0", count)
	}
}

func TestDeleteContactsRollsBackWhenSelectionContainsProtectedContact(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	regular, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Keep Me"})
	if err != nil {
		t.Fatalf("create regular contact: %v", err)
	}
	protected, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Protected"})
	if err != nil {
		t.Fatalf("create protected contact: %v", err)
	}
	if err := svc.db.Model(&models.Contact{}).Where("id = ?", protected.ID).Update("can_be_deleted", false).Error; err != nil {
		t.Fatalf("protect contact: %v", err)
	}

	_, err = svc.DeleteContacts([]string{regular.ID, protected.ID}, vaultID)
	if !errors.Is(err, ErrContactCannotBeDeleted) {
		t.Fatalf("DeleteContacts error = %v, want ErrContactCannotBeDeleted", err)
	}
	for _, contactID := range []string{regular.ID, protected.ID} {
		var count int64
		if err := svc.db.Model(&models.Contact{}).Where("id = ?", contactID).Count(&count).Error; err != nil {
			t.Fatalf("count contact %s: %v", contactID, err)
		}
		if count != 1 {
			t.Fatalf("contact %s count = %d, want 1 after rollback", contactID, count)
		}
	}
}

func TestProtectedContactProfileUpdateStaysHiddenAndCannotBeArchived(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	contact, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Protected"})
	if err != nil {
		t.Fatalf("create protected contact: %v", err)
	}
	if err := svc.db.Model(&models.Contact{}).Where("id = ?", contact.ID).Updates(map[string]interface{}{"can_be_deleted": false, "listed": false}).Error; err != nil {
		t.Fatalf("protect contact: %v", err)
	}
	updated, err := svc.UpdateContact(contact.ID, vaultID, userID, dto.UpdateContactRequest{
		FirstName: "Updated Self",
	})
	if err != nil {
		t.Fatalf("UpdateContact protected profile: %v", err)
	}
	if updated.FirstName != "Updated Self" || updated.Listed {
		t.Fatalf("updated protected profile = %+v, want editable name but listed=false", updated)
	}
	if _, err := svc.ToggleArchive(contact.ID, vaultID, userID); !errors.Is(err, ErrContactCannotBeDeleted) {
		t.Fatalf("ToggleArchive protected error = %v, want ErrContactCannotBeDeleted", err)
	}
}

func TestDeleteContact_FirstMetThroughSoftDeleteSetsNull(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	introducer, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Soft", LastName: "Introducer"})
	if err != nil {
		t.Fatalf("Create introducer failed: %v", err)
	}
	introduced, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName:                "Introduced",
		FirstMetThroughContactID: &introducer.ID,
	})
	if err != nil {
		t.Fatalf("Create introduced contact failed: %v", err)
	}

	if err := svc.DeleteContact(introducer.ID, vaultID); err != nil {
		t.Fatalf("DeleteContact failed: %v", err)
	}

	var reloaded models.Contact
	if err := svc.db.First(&reloaded, "id = ?", introduced.ID).Error; err != nil {
		t.Fatalf("Reload introduced contact failed: %v", err)
	}
	if reloaded.FirstMetThroughContactID != nil {
		t.Fatalf("expected soft delete to clear first_met_through_contact_id, got %v", *reloaded.FirstMetThroughContactID)
	}

	resp, err := svc.GetContact(introduced.ID, userID, vaultID)
	if err != nil {
		t.Fatalf("GetContact failed: %v", err)
	}
	if resp.FirstMetThroughContactID != nil || resp.FirstMetThroughContact != nil {
		t.Fatalf("expected response to omit deleted introducer, got id=%v contact=%+v", resp.FirstMetThroughContactID, resp.FirstMetThroughContact)
	}
}

func TestDeleteContact_FirstMetThroughHardDeleteSetsNull(t *testing.T) {
	db := testutil.SetupTestDBWithFKConstraints(t)
	cfg := testutil.TestJWTConfig()
	authSvc := NewAuthService(db, cfg)
	vaultSvc := NewVaultService(db)

	resp, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "FirstMet",
		LastName:  "User",
		Email:     "first-met-delete@example.com",
		Password:  "password123",
	}, "en")
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}
	vault, err := vaultSvc.CreateVault(resp.User.AccountID, resp.User.ID, dto.CreateVaultRequest{Name: "First Met Vault"}, "en")
	if err != nil {
		t.Fatalf("CreateVault failed: %v", err)
	}

	contactSvc := NewContactService(db)
	alice, err := contactSvc.CreateContact(vault.ID, resp.User.ID, dto.CreateContactRequest{FirstName: "Alice"})
	if err != nil {
		t.Fatalf("Create Alice failed: %v", err)
	}
	bob, err := contactSvc.CreateContact(vault.ID, resp.User.ID, dto.CreateContactRequest{FirstName: "Bob"})
	if err != nil {
		t.Fatalf("Create Bob failed: %v", err)
	}
	if err := db.Model(&models.Contact{}).
		Where("id = ?", alice.ID).
		Update("first_met_through_contact_id", bob.ID).Error; err != nil {
		t.Fatalf("Set first_met_through_contact_id failed: %v", err)
	}

	var bobModel models.Contact
	if err := db.First(&bobModel, "id = ?", bob.ID).Error; err != nil {
		t.Fatalf("Load Bob failed: %v", err)
	}
	// Monica imports can create first_met_through self-references. Hard-delete
	// paths must not be blocked by that optional historical pointer.
	if err := db.Unscoped().Delete(&bobModel).Error; err != nil {
		t.Fatalf("Hard delete referenced contact failed: %v", err)
	}

	var reloaded models.Contact
	if err := db.First(&reloaded, "id = ?", alice.ID).Error; err != nil {
		t.Fatalf("Reload Alice failed: %v", err)
	}
	if reloaded.FirstMetThroughContactID != nil {
		t.Fatalf("expected first_met_through_contact_id to be cleared, got %v", *reloaded.FirstMetThroughContactID)
	}
}

func TestToggleArchive(t *testing.T) {
	svc, vaultID, userID, introducer, created := setupContactWithFirstMetThrough(t)

	toggled, err := svc.ToggleArchive(created.ID, vaultID, userID)
	if err != nil {
		t.Fatalf("ToggleArchive failed: %v", err)
	}
	if !toggled.IsArchived {
		t.Error("Expected contact to be archived after toggle")
	}
	if toggled.FirstMetThroughContactID == nil || *toggled.FirstMetThroughContactID != introducer.ID {
		t.Fatalf("expected first_met_through_contact_id %s, got %v", introducer.ID, toggled.FirstMetThroughContactID)
	}
	if toggled.FirstMetThroughContact == nil || toggled.FirstMetThroughContact.ID != introducer.ID {
		t.Fatalf("expected first_met_through_contact to be preserved, got %+v", toggled.FirstMetThroughContact)
	}

	toggledBack, err := svc.ToggleArchive(created.ID, vaultID, userID)
	if err != nil {
		t.Fatalf("ToggleArchive back failed: %v", err)
	}
	if toggledBack.IsArchived {
		t.Error("Expected contact to not be archived after second toggle")
	}
	if toggledBack.FirstMetThroughContactID == nil || *toggledBack.FirstMetThroughContactID != introducer.ID {
		t.Fatalf("expected first_met_through_contact_id %s after second toggle, got %v", introducer.ID, toggledBack.FirstMetThroughContactID)
	}
	if toggledBack.FirstMetThroughContact == nil || toggledBack.FirstMetThroughContact.ID != introducer.ID {
		t.Fatalf("expected first_met_through_contact after second toggle, got %+v", toggledBack.FirstMetThroughContact)
	}
}

func TestToggleFavorite(t *testing.T) {
	svc, vaultID, userID, introducer, created := setupContactWithFirstMetThrough(t)

	toggled, err := svc.ToggleFavorite(created.ID, userID, vaultID)
	if err != nil {
		t.Fatalf("ToggleFavorite failed: %v", err)
	}
	if !toggled.IsFavorite {
		t.Error("Expected contact to be favorite after toggle")
	}
	if toggled.FirstMetThroughContactID == nil || *toggled.FirstMetThroughContactID != introducer.ID {
		t.Fatalf("expected first_met_through_contact_id %s, got %v", introducer.ID, toggled.FirstMetThroughContactID)
	}
	if toggled.FirstMetThroughContact == nil || toggled.FirstMetThroughContact.ID != introducer.ID {
		t.Fatalf("expected first_met_through_contact to be preserved, got %+v", toggled.FirstMetThroughContact)
	}

	toggledBack, err := svc.ToggleFavorite(created.ID, userID, vaultID)
	if err != nil {
		t.Fatalf("ToggleFavorite back failed: %v", err)
	}
	if toggledBack.IsFavorite {
		t.Error("Expected contact to not be favorite after second toggle")
	}
	if toggledBack.FirstMetThroughContactID == nil || *toggledBack.FirstMetThroughContactID != introducer.ID {
		t.Fatalf("expected first_met_through_contact_id %s after second toggle, got %v", introducer.ID, toggledBack.FirstMetThroughContactID)
	}
	if toggledBack.FirstMetThroughContact == nil || toggledBack.FirstMetThroughContact.ID != introducer.ID {
		t.Fatalf("expected first_met_through_contact after second toggle, got %+v", toggledBack.FirstMetThroughContact)
	}
}

func TestMarkCaughtUpPreservesFirstMetThroughMetadata(t *testing.T) {
	svc, vaultID, userID, introducer, created := setupContactWithFirstMetThrough(t)

	marked, err := svc.MarkCaughtUp(created.ID, vaultID, userID)
	if err != nil {
		t.Fatalf("MarkCaughtUp failed: %v", err)
	}
	if marked.LastTalkedTo == nil {
		t.Fatal("expected last_talked_to to be set after marking caught up")
	}
	if marked.FirstMetThroughContactID == nil || *marked.FirstMetThroughContactID != introducer.ID {
		t.Fatalf("expected first_met_through_contact_id %s, got %v", introducer.ID, marked.FirstMetThroughContactID)
	}
	if marked.FirstMetThroughContact == nil || marked.FirstMetThroughContact.ID != introducer.ID {
		t.Fatalf("expected first_met_through_contact to be preserved, got %+v", marked.FirstMetThroughContact)
	}
}

func TestListCatchUpPromptsFiltersAndSortsByPriority(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	now := time.Now()

	createPromptContact := func(firstName string, lastTalkedTo time.Time, frequencyDays int) *dto.ContactResponse {
		contact, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
			FirstName:                firstName,
			LastTalkedTo:             &lastTalkedTo,
			StayInTouchFrequencyDays: &frequencyDays,
		})
		if err != nil {
			t.Fatalf("CreateContact %s failed: %v", firstName, err)
		}
		return contact
	}

	veryOverdue := createPromptContact("VeryOverdue", now.AddDate(0, 0, -90), 30)
	lessOverdue := createPromptContact("LessOverdue", now.AddDate(0, 0, -40), 20)
	createPromptContact("NotDue", now.AddDate(0, 0, -5), 30)
	createPromptContact("NoFrequency", now.AddDate(0, 0, -100), 0)
	_, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "NoLastTalkedTo"})
	if err != nil {
		t.Fatalf("CreateContact without last_talked_to failed: %v", err)
	}
	archived := createPromptContact("Archived", now.AddDate(0, 0, -100), 10)
	if _, err := svc.ToggleArchive(archived.ID, vaultID, userID); err != nil {
		t.Fatalf("ToggleArchive failed: %v", err)
	}

	hidden := models.Contact{
		VaultID:                  vaultID,
		FirstName:                strPtrOrNil("Hidden"),
		LastTalkedTo:             ptrTime(now.AddDate(0, 0, -100)),
		StayInTouchFrequencyDays: ptrInt(10),
		StayInTouchTriggerDate:   ptrTime(now.AddDate(0, 0, -90)),
	}
	if err := svc.db.Create(&hidden).Error; err != nil {
		t.Fatalf("Create hidden contact failed: %v", err)
	}
	if err := svc.db.Model(&hidden).Updates(map[string]interface{}{"can_be_deleted": false, "listed": false}).Error; err != nil {
		t.Fatalf("Update hidden contact failed: %v", err)
	}

	prompts, err := svc.ListCatchUpPrompts(vaultID, userID)
	if err != nil {
		t.Fatalf("ListCatchUpPrompts failed: %v", err)
	}
	if len(prompts) != 2 {
		t.Fatalf("expected 2 catch-up prompts, got %d: %+v", len(prompts), prompts)
	}
	if prompts[0].ContactID != veryOverdue.ID || prompts[1].ContactID != lessOverdue.ID {
		t.Fatalf("expected prompts sorted by priority VeryOverdue then LessOverdue, got %+v", prompts)
	}
	if prompts[0].DaysOverdue < 59 || prompts[0].DaysOverdue > 60 {
		t.Fatalf("expected VeryOverdue days_overdue near 60, got %d", prompts[0].DaysOverdue)
	}
	if prompts[0].PriorityScore < 1.96 || prompts[0].PriorityScore > 2.01 {
		t.Fatalf("expected VeryOverdue priority score near 2.0, got %f", prompts[0].PriorityScore)
	}
	if prompts[1].PriorityScore >= prompts[0].PriorityScore {
		t.Fatalf("expected second prompt priority lower than first, got %f >= %f", prompts[1].PriorityScore, prompts[0].PriorityScore)
	}
}

func TestMarkCaughtUpRecomputesStayInTouchTrigger(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	lastTalkedTo := time.Now().AddDate(0, 0, -45)
	frequencyDays := 30
	created, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName:                "CatchUp",
		LastTalkedTo:             &lastTalkedTo,
		StayInTouchFrequencyDays: &frequencyDays,
	})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	before := time.Now().Add(-time.Second)
	updated, err := svc.MarkCaughtUp(created.ID, vaultID, userID)
	if err != nil {
		t.Fatalf("MarkCaughtUp failed: %v", err)
	}
	after := time.Now().Add(time.Second)

	if updated.LastTalkedTo == nil || updated.LastTalkedTo.Before(before) || updated.LastTalkedTo.After(after) {
		t.Fatalf("expected last_talked_to to be near now, got %v", updated.LastTalkedTo)
	}
	wantTriggerDate := updated.LastTalkedTo.AddDate(0, 0, frequencyDays)
	if updated.StayInTouchTriggerDate == nil || !updated.StayInTouchTriggerDate.Equal(wantTriggerDate) {
		t.Fatalf("expected recomputed trigger date %v, got %v", wantTriggerDate, updated.StayInTouchTriggerDate)
	}

	prompts, err := svc.ListCatchUpPrompts(vaultID, userID)
	if err != nil {
		t.Fatalf("ListCatchUpPrompts failed: %v", err)
	}
	for _, prompt := range prompts {
		if prompt.ContactID == created.ID {
			t.Fatalf("expected caught-up contact to no longer be due, got %+v", prompt)
		}
	}
}

func TestContactNotFound(t *testing.T) {
	svc, _, userID, _ := setupContactTest(t)

	_, err := svc.GetContact("nonexistent-id", "some-user", "some-vault")
	if err != ErrContactNotFound {
		t.Errorf("Expected ErrContactNotFound, got %v", err)
	}

	_, err = svc.UpdateContact("nonexistent-id", "some-vault", "some-user", dto.UpdateContactRequest{FirstName: "nope"})
	if err != ErrContactNotFound {
		t.Errorf("Expected ErrContactNotFound, got %v", err)
	}

	err = svc.DeleteContact("nonexistent-id", "some-vault")
	if err != ErrContactNotFound {
		t.Errorf("Expected ErrContactNotFound, got %v", err)
	}

	_, err = svc.ToggleArchive("nonexistent-id", "some-vault", userID)
	if err != ErrContactNotFound {
		t.Errorf("Expected ErrContactNotFound, got %v", err)
	}

	_, err = svc.ToggleFavorite("nonexistent-id", "some-user", "some-vault")
	if err != ErrContactNotFound {
		t.Errorf("Expected ErrContactNotFound, got %v", err)
	}
}

func ptrBool(b bool) *bool           { return &b }
func ptrUint(u uint) *uint           { return &u }
func ptrInt(i int) *int              { return &i }
func ptrTime(t time.Time) *time.Time { return &t }

func TestCreateContact_WithAllFields(t *testing.T) {
	svc, vaultID, userID, accountID := setupContactTest(t)

	db := svc.db
	gender := models.Gender{AccountID: accountID, Name: strPtrOrNil("Custom")}
	db.Create(&gender)
	pronoun := models.Pronoun{AccountID: accountID, Name: strPtrOrNil("they/them/custom")}
	db.Create(&pronoun)

	var tmpl models.VaultContactTemplate
	db.Where("vault_id = ?", vaultID).First(&tmpl)

	contact, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName:  "John",
		LastName:   "Doe",
		MiddleName: "Michael",
		Nickname:   "Johnny",
		MaidenName: "Smith",
		Prefix:     "Mr.",
		Suffix:     "Jr.",
		GenderID:   ptrUint(gender.ID),
		PronounID:  ptrUint(pronoun.ID),
		TemplateID: ptrUint(tmpl.ID),
	})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}
	if contact.FirstName != "John" {
		t.Errorf("Expected first_name 'John', got '%s'", contact.FirstName)
	}
	if contact.LastName != "Doe" {
		t.Errorf("Expected last_name 'Doe', got '%s'", contact.LastName)
	}
	if contact.MiddleName != "Michael" {
		t.Errorf("Expected middle_name 'Michael', got '%s'", contact.MiddleName)
	}
	if contact.Nickname != "Johnny" {
		t.Errorf("Expected nickname 'Johnny', got '%s'", contact.Nickname)
	}
	if contact.MaidenName != "Smith" {
		t.Errorf("Expected maiden_name 'Smith', got '%s'", contact.MaidenName)
	}
	if contact.Prefix != "Mr." {
		t.Errorf("Expected prefix 'Mr.', got '%s'", contact.Prefix)
	}
	if contact.Suffix != "Jr." {
		t.Errorf("Expected suffix 'Jr.', got '%s'", contact.Suffix)
	}
	if contact.GenderID == nil || *contact.GenderID != gender.ID {
		t.Errorf("Expected gender_id %d, got %v", gender.ID, contact.GenderID)
	}
	if contact.PronounID == nil || *contact.PronounID != pronoun.ID {
		t.Errorf("Expected pronoun_id %d, got %v", pronoun.ID, contact.PronounID)
	}
	if contact.TemplateID == nil || *contact.TemplateID != tmpl.ID {
		t.Errorf("Expected template_id %d, got %v", tmpl.ID, contact.TemplateID)
	}
	if !contact.Listed {
		t.Error("Expected listed to be true by default")
	}
	if contact.IsArchived {
		t.Error("Expected is_archived to be false by default")
	}
}

func TestCreateContact_WithListedFalse(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)

	contact, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName: "Unlisted",
		Listed:    ptrBool(false),
	})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}
	if contact.Listed {
		t.Error("Expected listed to be false")
	}
	if !contact.IsArchived {
		t.Error("Expected is_archived to be true when listed is false")
	}
}

func TestUpdateContact_WithAllFields(t *testing.T) {
	svc, vaultID, userID, accountID := setupContactTest(t)

	created, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{
		FirstName: "Original",
	})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	db := svc.db
	gender := models.Gender{AccountID: accountID, Name: strPtrOrNil("NonBinary")}
	db.Create(&gender)
	pronoun := models.Pronoun{AccountID: accountID, Name: strPtrOrNil("ze/zir")}
	db.Create(&pronoun)

	var tmpl models.VaultContactTemplate
	db.Where("vault_id = ?", vaultID).First(&tmpl)

	updated, err := svc.UpdateContact(created.ID, vaultID, userID, dto.UpdateContactRequest{
		FirstName:  "Updated",
		LastName:   "NewLast",
		MiddleName: "NewMiddle",
		Nickname:   "NewNick",
		MaidenName: "NewMaiden",
		Prefix:     "Dr.",
		Suffix:     "III",
		GenderID:   ptrUint(gender.ID),
		PronounID:  ptrUint(pronoun.ID),
		TemplateID: ptrUint(tmpl.ID),
	})
	if err != nil {
		t.Fatalf("UpdateContact failed: %v", err)
	}
	if updated.FirstName != "Updated" {
		t.Errorf("Expected first_name 'Updated', got '%s'", updated.FirstName)
	}
	if updated.LastName != "NewLast" {
		t.Errorf("Expected last_name 'NewLast', got '%s'", updated.LastName)
	}
	if updated.MiddleName != "NewMiddle" {
		t.Errorf("Expected middle_name 'NewMiddle', got '%s'", updated.MiddleName)
	}
	if updated.Nickname != "NewNick" {
		t.Errorf("Expected nickname 'NewNick', got '%s'", updated.Nickname)
	}
	if updated.MaidenName != "NewMaiden" {
		t.Errorf("Expected maiden_name 'NewMaiden', got '%s'", updated.MaidenName)
	}
	if updated.Prefix != "Dr." {
		t.Errorf("Expected prefix 'Dr.', got '%s'", updated.Prefix)
	}
	if updated.Suffix != "III" {
		t.Errorf("Expected suffix 'III', got '%s'", updated.Suffix)
	}
	if updated.GenderID == nil || *updated.GenderID != gender.ID {
		t.Errorf("Expected gender_id %d, got %v", gender.ID, updated.GenderID)
	}
	if updated.PronounID == nil || *updated.PronounID != pronoun.ID {
		t.Errorf("Expected pronoun_id %d, got %v", pronoun.ID, updated.PronounID)
	}
	if updated.TemplateID == nil || *updated.TemplateID != tmpl.ID {
		t.Errorf("Expected template_id %d, got %v", tmpl.ID, updated.TemplateID)
	}
}

func TestQuickSearch(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)

	_, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Alice", LastName: "Johnson"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}
	_, err = svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Bob", LastName: "Smith"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}
	_, err = svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Charlie", LastName: "Johnson"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	results, err := svc.QuickSearch(vaultID, "Johnson", userID)
	if err != nil {
		t.Fatalf("QuickSearch failed: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("Expected 2 results, got %d", len(results))
	}
	if results[0].ID == "" {
		t.Error("Expected non-empty ID")
	}
	if results[0].Name == "" {
		t.Error("Expected non-empty Name")
	}

	results, err = svc.QuickSearch(vaultID, "Bob", userID)
	if err != nil {
		t.Fatalf("QuickSearch failed: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("Expected 1 result, got %d", len(results))
	}
	if results[0].Name != "Bob Smith" {
		t.Errorf("Expected name 'Bob Smith', got '%s'", results[0].Name)
	}

	results, err = svc.QuickSearch(vaultID, "nonexistent", userID)
	if err != nil {
		t.Fatalf("QuickSearch failed: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("Expected 0 results, got %d", len(results))
	}

	results, err = svc.QuickSearch(vaultID, "", userID)
	if err != nil {
		t.Fatalf("QuickSearch with empty term failed: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("Expected 0 results for empty term, got %d", len(results))
	}
}

func TestListSelectableContacts(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)

	active, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Alice", LastName: "Active"})
	if err != nil {
		t.Fatalf("CreateContact active failed: %v", err)
	}
	archived, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Bob", LastName: "Archived"})
	if err != nil {
		t.Fatalf("CreateContact archived failed: %v", err)
	}
	if err := svc.db.Model(&models.Contact{}).Where("id = ?", archived.ID).Update("listed", false).Error; err != nil {
		t.Fatalf("Archive contact failed: %v", err)
	}

	items, err := svc.ListSelectableContacts(vaultID, userID, "")
	if err != nil {
		t.Fatalf("ListSelectableContacts failed: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 selectable contacts, got %d", len(items))
	}
	if items[0].ID != active.ID {
		t.Fatalf("expected active contact first, got %q", items[0].ID)
	}

	filtered, err := svc.ListSelectableContacts(vaultID, userID, "Archived")
	if err != nil {
		t.Fatalf("ListSelectableContacts with search failed: %v", err)
	}
	if len(filtered) != 1 {
		t.Fatalf("expected 1 filtered selectable contact, got %d", len(filtered))
	}
	if filtered[0].ID != archived.ID {
		t.Fatalf("expected archived contact match, got %q", filtered[0].ID)
	}
}

func TestListContacts_BirthdayAgeGroups(t *testing.T) {
	db := testutil.SetupTestDB(t)
	cfg := testutil.TestJWTConfig()
	authSvc := NewAuthService(db, cfg)
	vaultSvc := NewVaultService(db)

	resp, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "Test",
		LastName:  "User",
		Email:     "contact-bdaygroup-test@example.com",
		Password:  "password123",
	}, "en")
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}
	vault, err := vaultSvc.CreateVault(resp.User.AccountID, resp.User.ID, dto.CreateVaultRequest{Name: "Test Vault"}, "en")
	if err != nil {
		t.Fatalf("CreateVault failed: %v", err)
	}
	vaultID := vault.ID
	userID := resp.User.ID

	contactSvc := NewContactService(db)
	c1, err := contactSvc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Alice"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}
	_, err = contactSvc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Bob"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	var birthdateType models.ContactImportantDateType
	if err := db.Where("vault_id = ? AND internal_type = ?", vaultID, "birthdate").First(&birthdateType).Error; err != nil {
		t.Fatalf("Failed to find Birthdate type: %v", err)
	}

	dateSvc := NewImportantDateService(db)
	day, month, year := 15, 6, 1990
	_, err = dateSvc.Create(c1.ID, vaultID, dto.CreateImportantDateRequest{
		Label:                      "Birthdate",
		Day:                        &day,
		Month:                      &month,
		Year:                       &year,
		ContactImportantDateTypeID: &birthdateType.ID,
	})
	if err != nil {
		t.Fatalf("Create important date failed: %v", err)
	}

	groupSvc := NewGroupService(db)
	grp, err := groupSvc.Create(vaultID, dto.CreateGroupRequest{Name: "Family"})
	if err != nil {
		t.Fatalf("Create group failed: %v", err)
	}
	if err := groupSvc.AddContactToGroup(c1.ID, vaultID, dto.AddContactToGroupRequest{GroupID: grp.ID}); err != nil {
		t.Fatalf("AddContactToGroup failed: %v", err)
	}

	contacts, _, err := contactSvc.ListContacts(vaultID, userID, 1, 20, "", "first_name", "")
	if err != nil {
		t.Fatalf("ListContacts failed: %v", err)
	}
	if len(contacts) != 2 {
		t.Fatalf("Expected 2 contacts, got %d", len(contacts))
	}

	var alice, bob *dto.ContactResponse
	for i := range contacts {
		if contacts[i].FirstName == "Alice" {
			alice = &contacts[i]
		}
		if contacts[i].FirstName == "Bob" {
			bob = &contacts[i]
		}
	}
	if alice == nil || bob == nil {
		t.Fatal("Expected to find both Alice and Bob in results")
	}

	if alice.Birthdate == nil {
		t.Error("Expected Alice to have a birthday")
	} else if alice.Birthdate.Year == nil || *alice.Birthdate.Year != 1990 || alice.Birthdate.Month == nil || *alice.Birthdate.Month != 6 || alice.Birthdate.Day == nil || *alice.Birthdate.Day != 15 {
		t.Errorf("Expected structured birthday 1990-06-15, got %+v", alice.Birthdate)
	}
	if alice.Age == nil {
		t.Error("Expected Alice to have an age")
	} else if *alice.Age < 30 {
		t.Errorf("Expected age >= 30, got %d", *alice.Age)
	}
	if len(alice.Groups) != 1 {
		t.Fatalf("Expected 1 group for Alice, got %d", len(alice.Groups))
	}
	if alice.Groups[0].Name != "Family" {
		t.Errorf("Expected group name 'Family', got '%s'", alice.Groups[0].Name)
	}

	if bob.Birthdate != nil {
		t.Errorf("Expected Bob to have no birthday, got %+v", bob.Birthdate)
	}
	if bob.Age != nil {
		t.Errorf("Expected Bob to have no age, got %d", *bob.Age)
	}
	if len(bob.Groups) != 0 {
		t.Errorf("Expected 0 groups for Bob, got %d", len(bob.Groups))
	}
}

// The contact edit form does not carry template_id, so a full-replace
// semantic would silently drop the contact's template on every edit. The
// template has its own endpoint; a general update that omits it must keep it.
func TestUpdateContact_KeepsTemplateWhenRequestOmitsIt(t *testing.T) {
	svc, vaultID, userID, _ := setupContactTest(t)
	var template models.VaultContactTemplate
	if err := svc.db.Where("vault_id = ?", vaultID).First(&template).Error; err != nil {
		t.Fatalf("find a contact template of the vault: %v", err)
	}
	created, err := svc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Templated", TemplateID: &template.ID})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	updated, err := svc.UpdateContact(created.ID, vaultID, userID, dto.UpdateContactRequest{FirstName: "Renamed"})

	if err != nil {
		t.Fatalf("UpdateContact failed: %v", err)
	}
	if updated.TemplateID == nil || *updated.TemplateID != template.ID {
		t.Fatalf("template_id after an update without template_id = %v, want %d", updated.TemplateID, template.ID)
	}
	var stored models.Contact
	if err := svc.db.First(&stored, "id = ?", created.ID).Error; err != nil {
		t.Fatalf("reload contact: %v", err)
	}
	if stored.TemplateID == nil || *stored.TemplateID != template.ID {
		t.Fatalf("stored template_id = %v, want %d", stored.TemplateID, template.ID)
	}
}

func TestEditStructuredNameWithoutGivenName(t *testing.T) {
	svc, vault, user, _ := setupContactTest(t)
	person := models.Contact{VaultID: vault, MiddleName: new("Rose"), Prefix: new("Dr"), Suffix: new("II")}
	if err := svc.db.Create(&person).Error; err != nil {
		t.Fatal(err)
	}
	result, err := svc.UpdateContact(person.ID, vault, user, dto.UpdateContactRequest{ChangedFields: &[]string{"suffix"}, Suffix: "III"})
	if err != nil || result.FirstName != "" || result.MiddleName != "Rose" || result.Suffix != "III" {
		t.Fatalf("editing an imported structured name failed: %v", err)
	}
	if _, err := svc.UpdateContact(person.ID, vault, user, dto.UpdateContactRequest{}); !errors.Is(err, ErrContactNameRequired) {
		t.Fatalf("allowed removing the whole name: %v", err)
	}
	if _, err := svc.UpdateContact(person.ID, vault, user, dto.UpdateContactRequest{FirstName: "June", MiddleName: "Rose"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdateContact(person.ID, vault, user, dto.UpdateContactRequest{MiddleName: "Rose"}); !errors.Is(err, ErrContactNameRequired) {
		t.Fatalf("allowed clearing the given name: %v", err)
	}
}
