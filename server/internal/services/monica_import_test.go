package services

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/search"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

func TestParseMonicaExport_ValidFixture(t *testing.T) {
	data, err := os.ReadFile("../testdata/monica_export.json")
	if err != nil {
		t.Fatalf("failed to read fixture: %v", err)
	}
	export, err := ParseMonicaExport(data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if export.Version != "1.0-preview.1" {
		t.Errorf("expected version 1.0-preview.1, got %s", export.Version)
	}
	// u9a8cu8bc1 3 u4e2au8054u7cfbu4eba
	contacts := getCollectionByType(export.Account.Data, "contacts")
	if len(contacts) != 3 {
		t.Errorf("expected 3 contacts, got %d", len(contacts))
	}
	// u9a8cu8bc1 2 u6761 relationship
	relationships := getCollectionByType(export.Account.Data, "relationships")
	if len(relationships) != 2 {
		t.Errorf("expected 2 relationships, got %d", len(relationships))
	}
	// u9a8cu8bc1 instance.genders u975eu7a7a
	if len(export.Account.Instance.Genders) == 0 {
		t.Error("expected at least 1 gender in instance")
	}
	// u89e3u6790u7b2cu4e00u4e2au8054u7cfbu4ebauff08Johnuff09u5e76u9a8cu8bc1u5b50u8d44u6e90
	var john MonicaContact
	if err := json.Unmarshal(contacts[0], &john); err != nil {
		t.Fatalf("failed to unmarshal contact: %v", err)
	}
	if john.Properties.Birthdate == nil {
		t.Error("expected John to have birthdate")
	}
	notes := getCollectionByType(john.Data, "notes")
	if len(notes) == 0 {
		t.Error("expected John to have at least 1 note")
	}
}

func TestParseMonicaExport_InvalidJSON(t *testing.T) {
	_, err := ParseMonicaExport([]byte("not valid json"))
	if err == nil {
		t.Error("expected error for invalid JSON")
	}
}

func TestParseMonicaExport_WrongVersion(t *testing.T) {
	jsonData := `{"version": "2.0", "account": {"uuid": "test"}}`
	_, err := ParseMonicaExport([]byte(jsonData))
	if err == nil {
		t.Error("expected error for wrong version")
	}
	if !strings.Contains(err.Error(), "unsupported") {
		t.Errorf("expected 'unsupported' in error message, got: %v", err)
	}
}

func TestParseMonicaExport_EmptyContacts(t *testing.T) {
	jsonData := `{"version": "1.0-preview.1", "account": {"uuid": "test", "data": [], "instance": {}}}`
	export, err := ParseMonicaExport([]byte(jsonData))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	contacts := getCollectionByType(export.Account.Data, "contacts")
	if len(contacts) != 0 {
		t.Errorf("expected 0 contacts, got %d", len(contacts))
	}
}

// Regression for #83: real Monica 4.x JSON exports use singular collection
// type names (e.g. "contact", "note", "reminder") derived from
// Str::of(ClassName)->afterLast('\\')->kebab() in CountResourceCollection.
// Bonds must accept these singular names or no contacts get imported.
// Confirmed against the anonymized export attached to issue #83:
// {type: "contact"} with nested {type: "activity"|"call"|"gift"|"note"|"reminder"}.
func TestMonicaImport_SingularCollectionTypes(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)

	jsonData := `{
		"version": "1.0-preview.1",
		"app_version": "4.1.2",
		"account": {
			"uuid": "acct-1",
			"data": [
				{
					"count": 1,
					"type": "contact",
					"values": [
						{
							"uuid": "contact-uuid-1",
							"properties": {
								"first_name": "Jane",
								"last_name": "Smith"
							},
							"data": []
						}
					]
				}
			],
			"instance": {}
		}
	}`

	resp, err := svc.Import(vaultID, userID, []byte(jsonData))
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedContacts != 1 {
		t.Fatalf("expected 1 imported contact from singular-type export, got %d (errors=%v)",
			resp.ImportedContacts, resp.Errors)
	}

	var jane models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "Jane").First(&jane).Error; err != nil {
		t.Fatalf("Jane not found: %v", err)
	}
}

// Regression for #83: Monica 4.x exports use the relationship type name
// "sibling" but Bonds seeds the equivalent type as "brother/sister"
// (translation key brother_sister). Without an alias map the importer
// reports `relationship type not found: sibling` and drops the link.
func TestMonicaImport_SiblingMapsToBrotherSister(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)

	exportJSON := `{
		"version": "1.0-preview.1",
		"account": {
			"uuid": "test-account",
			"data": [
				{"count": 2, "type": "contacts", "values": [
					{"uuid": "c1", "properties": {"first_name": "Alice"}, "data": []},
					{"uuid": "c2", "properties": {"first_name": "Bob"}, "data": []}
				]},
				{"count": 1, "type": "relationships", "values": [
					{"uuid": "r1", "properties": {"type": "sibling", "contact_is": "c1", "of_contact": "c2"}}
				]}
			],
			"properties": {},
			"instance": {}
		}
	}`

	resp, err := svc.Import(vaultID, userID, []byte(exportJSON))
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedRelationships != 1 {
		t.Fatalf("expected 1 imported relationship, got %d (errors=%v)", resp.ImportedRelationships, resp.Errors)
	}

	var alice models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "Alice").First(&alice).Error; err != nil {
		t.Fatalf("Alice not found: %v", err)
	}
	var rels []models.Relationship
	if err := svc.DB.Where("contact_id = ?", alice.ID).Find(&rels).Error; err != nil {
		t.Fatalf("query relationships: %v", err)
	}
	if len(rels) != 1 {
		t.Fatalf("expected 1 relationship for Alice, got %d", len(rels))
	}
	var rt models.RelationshipType
	if err := svc.DB.First(&rt, rels[0].RelationshipTypeID).Error; err != nil {
		t.Fatalf("relationship type lookup: %v", err)
	}
	if rt.NameTranslationKey == nil || *rt.NameTranslationKey != "seed.relationship_types.brother_sister" {
		t.Errorf("expected translation key brother_sister, got %v", rt.NameTranslationKey)
	}
}

func TestMonicaImport_PreservesNumberOfViews(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)

	exportJSON := `{
		"version": "1.0-preview.1",
		"account": {
			"uuid": "test-account",
			"data": [
				{"count": 1, "type": "contacts", "values": [
					{"uuid": "c1", "properties": {"first_name": "Alice", "number_of_views": 7}, "data": []}
				]}
			],
			"properties": {},
			"instance": {}
		}
	}`

	resp, err := svc.Import(vaultID, userID, []byte(exportJSON))
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedContacts != 1 {
		t.Fatalf("expected 1 imported contact, got %d (errors=%v)", resp.ImportedContacts, resp.Errors)
	}

	var alice models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "Alice").First(&alice).Error; err != nil {
		t.Fatalf("Alice not found: %v", err)
	}
	var cvu models.ContactVaultUser
	if err := svc.DB.Where("contact_id = ? AND vault_id = ? AND user_id = ?", alice.ID, vaultID, userID).First(&cvu).Error; err != nil {
		t.Fatalf("contact_vault_user not found: %v", err)
	}
	if cvu.NumberOfViews != 7 {
		t.Errorf("expected number_of_views=7, got %d", cvu.NumberOfViews)
	}
}

func TestMonicaImport_AssignsCompany(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)

	exportJSON := `{
		"version": "1.0-preview.1",
		"account": {
			"uuid": "test-account",
			"data": [
				{"count": 2, "type": "contacts", "values": [
					{"uuid": "c1", "properties": {"first_name": "Alice", "job": "Analyst", "company": "Acme Corp"}, "data": []},
					{"uuid": "c2", "properties": {"first_name": "Bob", "job": "Designer", "company": "Acme Corp"}, "data": []}
				]}
			],
			"properties": {},
			"instance": {}
		}
	}`

	resp, err := svc.Import(vaultID, userID, []byte(exportJSON))
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedContacts != 2 {
		t.Fatalf("expected 2 imported contacts, got %d (errors=%v)", resp.ImportedContacts, resp.Errors)
	}

	var companies []models.Company
	if err := svc.DB.Where("vault_id = ? AND name = ?", vaultID, "Acme Corp").Find(&companies).Error; err != nil {
		t.Fatalf("query companies: %v", err)
	}
	if len(companies) != 1 {
		t.Fatalf("expected one reused company, got %d", len(companies))
	}

	for _, name := range []string{"Alice", "Bob"} {
		var contact models.Contact
		if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, name).First(&contact).Error; err != nil {
			t.Fatalf("%s not found: %v", name, err)
		}
		if contact.CompanyID == nil || *contact.CompanyID != companies[0].ID {
			t.Errorf("%s company_id: want %d, got %v", name, companies[0].ID, contact.CompanyID)
		}

		companySvc := NewCompanyService(svc.DB)
		contactCompanies, err := companySvc.ListForContact(contact.ID, vaultID)
		if err != nil {
			t.Fatalf("list companies for %s: %v", name, err)
		}
		if len(contactCompanies) != 1 {
			t.Fatalf("expected one current company relation for %s, got %d", name, len(contactCompanies))
		}
		if contactCompanies[0].ID != companies[0].ID {
			t.Errorf("%s current company relation: want %d, got %d", name, companies[0].ID, contactCompanies[0].ID)
		}
	}

	companySvc := NewCompanyService(svc.DB)
	company, err := companySvc.Get(companies[0].ID, vaultID, userID)
	if err != nil {
		t.Fatalf("get company: %v", err)
	}
	if len(company.Contacts) != 2 {
		t.Fatalf("expected imported company to list 2 employees, got %d", len(company.Contacts))
	}
}

func TestMonicaImport_SanitizesCompanyImportErrors(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)

	forcedErr := errors.New("forced database failure: SELECT * FROM companies")
	callbackName := "monica_import_company_query_failure"
	if err := svc.DB.Callback().Query().Before("gorm:query").Register(callbackName, func(db *gorm.DB) {
		if db.Statement != nil && db.Statement.Table == "companies" {
			db.AddError(forcedErr)
		}
	}); err != nil {
		t.Fatalf("register query callback: %v", err)
	}
	t.Cleanup(func() { _ = svc.DB.Callback().Query().Remove(callbackName) })

	exportJSON := `{
		"version": "1.0-preview.1",
		"account": {
			"uuid": "test-account",
			"data": [
				{"count": 1, "type": "contacts", "values": [
					{"uuid": "c1", "properties": {"first_name": "Alice", "company": "Acme Corp"}, "data": []}
				]}
			],
			"properties": {},
			"instance": {}
		}
	}`

	resp, err := svc.Import(vaultID, userID, []byte(exportJSON))
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedContacts != 1 {
		t.Fatalf("expected contact to import despite company error, got %d (errors=%v)", resp.ImportedContacts, resp.Errors)
	}

	foundSanitizedError := false
	for _, importErr := range resp.Errors {
		if strings.Contains(importErr, "forced database failure") || strings.Contains(importErr, "SELECT * FROM companies") {
			t.Fatalf("raw database error leaked into import response: %q", importErr)
		}
		if importErr == `company "Acme Corp": could not import company` {
			foundSanitizedError = true
		}
	}
	if !foundSanitizedError {
		t.Fatalf("expected sanitized company import error, got %v", resp.Errors)
	}
}

func TestMonicaImport_BestfriendMapsToBestFriend(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)

	exportJSON := `{
		"version": "1.0-preview.1",
		"account": {
			"uuid": "test-account",
			"data": [
				{"count": 2, "type": "contacts", "values": [
					{"uuid": "c1", "properties": {"first_name": "Alice"}, "data": []},
					{"uuid": "c2", "properties": {"first_name": "Bob"}, "data": []}
				]},
				{"count": 1, "type": "relationships", "values": [
					{"uuid": "r1", "properties": {"type": "bestfriend", "contact_is": "c1", "of_contact": "c2"}}
				]}
			],
			"properties": {},
			"instance": {}
		}
	}`

	resp, err := svc.Import(vaultID, userID, []byte(exportJSON))
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedRelationships != 1 {
		t.Fatalf("expected 1 imported relationship, got %d (errors=%v)", resp.ImportedRelationships, resp.Errors)
	}

	var alice models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "Alice").First(&alice).Error; err != nil {
		t.Fatalf("Alice not found: %v", err)
	}
	var rel models.Relationship
	if err := svc.DB.Where("contact_id = ?", alice.ID).First(&rel).Error; err != nil {
		t.Fatalf("relationship not found: %v", err)
	}
	var rt models.RelationshipType
	if err := svc.DB.First(&rt, rel.RelationshipTypeID).Error; err != nil {
		t.Fatalf("relationship type lookup: %v", err)
	}
	if rt.NameTranslationKey == nil || *rt.NameTranslationKey != "seed.relationship_types.best_friend" {
		t.Errorf("expected translation key best_friend, got %v", rt.NameTranslationKey)
	}
}

func TestMonicaImport_PreservesContactMetadata(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)

	exportJSON := `{
		"version": "1.0-preview.1",
		"account": {
			"uuid": "test-account",
			"data": [
				{"count": 2, "type": "contacts", "values": [
					{
						"uuid": "c1",
						"properties": {
							"first_name": "Alice",
							"description": "Short contextual note about Alice",
							"food_preferences": "Vegetarian",
							"last_talked_to": "2025-07-06T00:00:00.000000Z",
							"last_consulted_at": "2026-05-31T16:59:12.000000Z",
							"first_met_date": {"date": "2024-12-24T00:00:00.000000Z", "is_age_based": false, "is_year_unknown": false},
							"first_met_through": "c2",
							"stay_in_touch_frequency": 60,
							"stay_in_touch_trigger_date": "2025-12-02T19:01:58.000000Z"
						},
						"data": []
					},
					{"uuid": "c2", "properties": {"first_name": "Bob"}, "data": []}
				]}
			],
			"properties": {},
			"instance": {}
		}
	}`

	resp, err := svc.Import(vaultID, userID, []byte(exportJSON))
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedContacts != 2 {
		t.Fatalf("expected 2 imported contacts, got %d (errors=%v)", resp.ImportedContacts, resp.Errors)
	}

	var alice models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "Alice").First(&alice).Error; err != nil {
		t.Fatalf("Alice not found: %v", err)
	}
	var bob models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "Bob").First(&bob).Error; err != nil {
		t.Fatalf("Bob not found: %v", err)
	}

	if alice.Description == nil || *alice.Description != "Short contextual note about Alice" {
		t.Errorf("expected description to be preserved, got %v", alice.Description)
	}
	if alice.FoodPreferences == nil || *alice.FoodPreferences != "Vegetarian" {
		t.Errorf("expected food preferences to be preserved, got %v", alice.FoodPreferences)
	}
	wantLastTalked, _ := time.Parse(time.RFC3339, "2025-07-06T00:00:00Z")
	if alice.LastTalkedTo == nil || !alice.LastTalkedTo.Equal(wantLastTalked) {
		t.Errorf("expected last_talked_to=%v, got %v", wantLastTalked, alice.LastTalkedTo)
	}
	wantFirstMet, _ := time.Parse(time.RFC3339, "2024-12-24T00:00:00Z")
	if alice.FirstMetAt == nil || !alice.FirstMetAt.Equal(wantFirstMet) {
		t.Errorf("expected first_met_at=%v, got %v", wantFirstMet, alice.FirstMetAt)
	}
	if alice.FirstMetThroughContactID == nil || *alice.FirstMetThroughContactID != bob.ID {
		t.Errorf("expected first_met_through_contact_id=%s, got %v", bob.ID, alice.FirstMetThroughContactID)
	}
	if alice.StayInTouchFrequencyDays == nil || *alice.StayInTouchFrequencyDays != 60 {
		t.Errorf("expected stay_in_touch_frequency_days=60, got %v", alice.StayInTouchFrequencyDays)
	}
	wantStayTrigger, _ := time.Parse(time.RFC3339, "2025-12-02T19:01:58Z")
	if alice.StayInTouchTriggerDate == nil || !alice.StayInTouchTriggerDate.Equal(wantStayTrigger) {
		t.Errorf("expected stay_in_touch_trigger_date=%v, got %v", wantStayTrigger, alice.StayInTouchTriggerDate)
	}

	var cvu models.ContactVaultUser
	if err := svc.DB.Where("contact_id = ? AND vault_id = ? AND user_id = ?", alice.ID, vaultID, userID).First(&cvu).Error; err != nil {
		t.Fatalf("contact_vault_user not found: %v", err)
	}
	wantLastConsulted, _ := time.Parse(time.RFC3339, "2026-05-31T16:59:12Z")
	if cvu.LastConsultedAt == nil || !cvu.LastConsultedAt.Equal(wantLastConsulted) {
		t.Errorf("expected last_consulted_at=%v, got %v", wantLastConsulted, cvu.LastConsultedAt)
	}
}

func TestMonicaImport_PreservesStringFirstMetDate(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)

	exportJSON := `{
		"version": "1.0-preview.1",
		"account": {
			"uuid": "test-account",
			"data": [
				{"count": 1, "type": "contacts", "values": [
					{"uuid": "c1", "properties": {"first_name": "Alice", "first_met_date": "2024-12-24T00:00:00.000000Z"}, "data": []}
				]}
			],
			"properties": {},
			"instance": {}
		}
	}`

	resp, err := svc.Import(vaultID, userID, []byte(exportJSON))
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedContacts != 1 {
		t.Fatalf("expected 1 imported contact, got %d (errors=%v)", resp.ImportedContacts, resp.Errors)
	}

	var alice models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "Alice").First(&alice).Error; err != nil {
		t.Fatalf("Alice not found: %v", err)
	}
	wantFirstMet, _ := time.Parse(time.RFC3339, "2024-12-24T00:00:00Z")
	if alice.FirstMetAt == nil || !alice.FirstMetAt.Equal(wantFirstMet) {
		t.Errorf("expected string first_met_date to import as %v, got %v", wantFirstMet, alice.FirstMetAt)
	}
}

func TestMonicaImport_PreservesAgeBasedBirthdate(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)

	exportJSON := `{
		"version": "1.0-preview.1",
		"account": {
			"uuid": "test-account",
			"data": [
				{"count": 1, "type": "contacts", "values": [
					{"uuid": "c1", "properties": {"first_name": "Alice", "birthdate": {"uuid": "birthdate-1", "is_age_based": true, "is_year_unknown": false, "date": "2011-01-01T00:00:00.000000Z"}}, "data": []}
				]}
			],
			"properties": {},
			"instance": {}
		}
	}`

	resp, err := svc.Import(vaultID, userID, []byte(exportJSON))
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedContacts != 1 {
		t.Fatalf("expected 1 imported contact, got %d (errors=%v)", resp.ImportedContacts, resp.Errors)
	}

	var alice models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "Alice").First(&alice).Error; err != nil {
		t.Fatalf("Alice not found: %v", err)
	}
	var birthdate models.ContactImportantDate
	if err := svc.DB.Joins("JOIN contact_important_date_types ON contact_important_date_types.id = contact_important_dates.contact_important_date_type_id").
		Where("contact_important_dates.contact_id = ? AND contact_important_date_types.internal_type = ?", alice.ID, "birthdate").
		First(&birthdate).Error; err != nil {
		t.Fatalf("birthdate not found: %v", err)
	}
	if !birthdate.IsAgeBased {
		t.Error("expected age-based Monica birthdate flag to be preserved")
	}
	if birthdate.IsYearUnknown {
		t.Error("expected is_year_unknown=false to be preserved")
	}
	if birthdate.Year == nil || *birthdate.Year != 2011 {
		t.Errorf("expected birthdate year=2011, got %v", birthdate.Year)
	}
	if birthdate.Month == nil || *birthdate.Month != 1 {
		t.Errorf("expected birthdate month=1, got %v", birthdate.Month)
	}
	if birthdate.Day == nil || *birthdate.Day != 1 {
		t.Errorf("expected birthdate day=1, got %v", birthdate.Day)
	}
}

// Regression for #83: imported notes/contacts must preserve the source
// created_at timestamps from the Monica export rather than recording the
// time of import. Otherwise users lose the chronology of their data.
func TestMonicaImport_PreservesSourceCreatedAt(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)

	exportJSON := `{
		"version": "1.0-preview.1",
		"account": {
			"uuid": "test-account",
			"data": [
				{"count": 1, "type": "contacts", "values": [
					{
						"uuid": "c1",
						"created_at": "2020-03-15T10:30:00Z",
						"properties": {"first_name": "Alice"},
						"data": [
							{"count": 1, "type": "notes", "values": [
								{
									"uuid": "n1",
									"created_at": "2021-07-04T09:15:00Z",
									"properties": {"body": "Old memory"}
								}
							]}
						]
					}
				]}
			],
			"properties": {},
			"instance": {}
		}
	}`

	if _, err := svc.Import(vaultID, userID, []byte(exportJSON)); err != nil {
		t.Fatalf("Import failed: %v", err)
	}

	var alice models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "Alice").First(&alice).Error; err != nil {
		t.Fatalf("Alice not found: %v", err)
	}
	wantContact, _ := time.Parse(time.RFC3339, "2020-03-15T10:30:00Z")
	if !alice.CreatedAt.Equal(wantContact) {
		t.Errorf("contact created_at: want %v, got %v", wantContact, alice.CreatedAt)
	}

	var note models.Note
	if err := svc.DB.Where("contact_id = ?", alice.ID).First(&note).Error; err != nil {
		t.Fatalf("note not found: %v", err)
	}
	wantNote, _ := time.Parse(time.RFC3339, "2021-07-04T09:15:00Z")
	if !note.CreatedAt.Equal(wantNote) {
		t.Errorf("note created_at: want %v, got %v", wantNote, note.CreatedAt)
	}
}

// End-to-end regression for #83 using the anonymized export attached to the
// issue (testdata/monica_export_real.json). Contains 5 contacts/relationships
// /activities and per-contact calls/gifts/notes/reminders — all emitted with
// singular Monica type names.
func TestMonicaImport_RealAnonymizedExport(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)

	data, err := os.ReadFile("../testdata/monica_export_real.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	resp, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedContacts != 5 {
		t.Fatalf("expected 5 imported contacts, got %d (errors=%v)", resp.ImportedContacts, resp.Errors)
	}

	var count int64
	svc.DB.Model(&models.Contact{}).Where("vault_id = ?", vaultID).Count(&count)
	if count < 5 {
		t.Fatalf("expected at least 5 contacts in DB, got %d", count)
	}
}

func setupMonicaImportTest(t *testing.T) (*MonicaImportService, string, string, string) {
	return setupMonicaImportTestWithLocale(t, "en")
}

func setupMonicaImportTestWithLocale(t *testing.T, locale string) (*MonicaImportService, string, string, string) {
	t.Helper()
	db := testutil.SetupTestDB(t)
	cfg := testutil.TestJWTConfig()
	authSvc := NewAuthService(db, cfg)
	vaultSvc := NewVaultService(db)

	resp, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "Test",
		LastName:  "User",
		Email:     "monica-test@example.com",
		Password:  "password123",
	}, locale)
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	vault, err := vaultSvc.CreateVault(resp.User.AccountID, resp.User.ID, dto.CreateVaultRequest{Name: "Test Vault"}, locale)
	if err != nil {
		t.Fatalf("CreateVault failed: %v", err)
	}

	svc := NewMonicaImportService(db, "")
	return svc, vault.ID, resp.User.ID, resp.User.AccountID
}

func readMonicaFixture(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("../testdata/monica_export.json")
	if err != nil {
		t.Fatalf("failed to read fixture: %v", err)
	}
	return data
}

func TestMonicaImportContacts_Basic(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	resp, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedContacts != 3 {
		t.Errorf("expected 3 imported contacts, got %d", resp.ImportedContacts)
	}

	var john models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "John").First(&john).Error; err != nil {
		t.Fatalf("John not found in database: %v", err)
	}
	if john.DistantUUID == nil || *john.DistantUUID != "550e8400-e29b-41d4-a716-446655440001" {
		t.Errorf("expected John DistantUUID=550e8400-e29b-41d4-a716-446655440001, got %v", john.DistantUUID)
	}
	if john.LastName == nil || *john.LastName != "Doe" {
		t.Errorf("expected John LastName=Doe, got %v", john.LastName)
	}
	if john.MiddleName == nil || *john.MiddleName != "Michael" {
		t.Errorf("expected John MiddleName=Michael, got %v", john.MiddleName)
	}
	if john.Nickname == nil || *john.Nickname != "Johnny" {
		t.Errorf("expected John Nickname=Johnny, got %v", john.Nickname)
	}
	if john.JobPosition == nil || *john.JobPosition != "Software Engineer" {
		t.Errorf("expected John JobPosition=Software Engineer, got %v", john.JobPosition)
	}
}

func TestMonicaImportContacts_Gender(t *testing.T) {
	svc, vaultID, userID, accountID := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	_, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}

	var john models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "John").First(&john).Error; err != nil {
		t.Fatalf("John not found: %v", err)
	}
	if john.GenderID == nil {
		t.Fatal("expected John.GenderID to be set")
	}

	var gender models.Gender
	if err := svc.DB.First(&gender, *john.GenderID).Error; err != nil {
		t.Fatalf("Gender not found: %v", err)
	}
	if gender.AccountID != accountID {
		t.Errorf("expected gender account_id=%s, got %s", accountID, gender.AccountID)
	}
	if gender.Name == nil || *gender.Name != "Male" {
		t.Errorf("expected gender name=Male, got %v", gender.Name)
	}
}

func TestMonicaImportContacts_GenderFallsBackToType(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTestWithLocale(t, "zh")

	exportJSON := `{
		"version": "1.0-preview.1",
		"account": {
			"uuid": "test-account",
			"data": [
				{"count": 1, "type": "contacts", "values": [
					{
						"uuid": "contact-jane",
						"properties": {"first_name": "Jane", "gender": "gender-f"},
						"data": []
					}
				]}
			],
			"instance": {
				"genders": [
					{
						"uuid": "gender-f",
						"properties": {"name": "Item 50", "type": "F"}
					}
				]
			}
		}
	}`

	if _, err := svc.Import(vaultID, userID, []byte(exportJSON)); err != nil {
		t.Fatalf("Import failed: %v", err)
	}

	var jane models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "Jane").First(&jane).Error; err != nil {
		t.Fatalf("Jane not found: %v", err)
	}
	if jane.GenderID == nil {
		t.Fatal("expected Jane.GenderID to be set")
	}

	var gender models.Gender
	if err := svc.DB.First(&gender, *jane.GenderID).Error; err != nil {
		t.Fatalf("Gender not found: %v", err)
	}
	if gender.NameTranslationKey == nil || *gender.NameTranslationKey != "seed.genders.female" {
		t.Errorf("expected gender name translation key seed.genders.female, got %v", gender.NameTranslationKey)
	}
}

func TestMonicaImportContacts_Tags(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	_, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}

	var labels []models.Label
	if err := svc.DB.Where("vault_id = ?", vaultID).Find(&labels).Error; err != nil {
		t.Fatalf("failed to query labels: %v", err)
	}
	if len(labels) != 2 {
		t.Errorf("expected 2 labels (friend, college), got %d", len(labels))
	}

	var john models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "John").First(&john).Error; err != nil {
		t.Fatalf("John not found: %v", err)
	}
	var contactLabels []models.ContactLabel
	if err := svc.DB.Where("contact_id = ?", john.ID).Find(&contactLabels).Error; err != nil {
		t.Fatalf("failed to query contact_labels: %v", err)
	}
	if len(contactLabels) != 2 {
		t.Errorf("expected 2 contact-label pivots for John, got %d", len(contactLabels))
	}

	labelBySlug := make(map[string]bool)
	for _, l := range labels {
		if labelBySlug[l.Slug] {
			t.Errorf("duplicate label slug: %s", l.Slug)
		}
		labelBySlug[l.Slug] = true
	}
}

func TestMonicaImportContacts_Birthdate(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	_, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}

	var john models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "John").First(&john).Error; err != nil {
		t.Fatalf("John not found: %v", err)
	}

	var dates []models.ContactImportantDate
	if err := svc.DB.Preload("ContactImportantDateType").Where("contact_id = ?", john.ID).Find(&dates).Error; err != nil {
		t.Fatalf("failed to query important dates: %v", err)
	}

	var birthdate *models.ContactImportantDate
	for i := range dates {
		if dates[i].ContactImportantDateType != nil &&
			dates[i].ContactImportantDateType.InternalType != nil &&
			*dates[i].ContactImportantDateType.InternalType == "birthdate" {
			birthdate = &dates[i]
			break
		}
	}
	if birthdate == nil {
		t.Fatal("expected John to have a birthdate ImportantDate")
	}
	if birthdate.Year == nil || *birthdate.Year != 1990 {
		t.Errorf("expected birthdate year=1990, got %v", birthdate.Year)
	}
	if birthdate.Month == nil || *birthdate.Month != 5 {
		t.Errorf("expected birthdate month=5, got %v", birthdate.Month)
	}
	if birthdate.Day == nil || *birthdate.Day != 15 {
		t.Errorf("expected birthdate day=15, got %v", birthdate.Day)
	}
}

func TestMonicaImportContacts_DeceasedDate(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	_, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}

	var jane models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "Jane").First(&jane).Error; err != nil {
		t.Fatalf("Jane not found: %v", err)
	}

	var dates []models.ContactImportantDate
	if err := svc.DB.Preload("ContactImportantDateType").Where("contact_id = ?", jane.ID).Find(&dates).Error; err != nil {
		t.Fatalf("failed to query important dates: %v", err)
	}

	var deceased *models.ContactImportantDate
	for i := range dates {
		if dates[i].ContactImportantDateType != nil &&
			dates[i].ContactImportantDateType.InternalType != nil &&
			*dates[i].ContactImportantDateType.InternalType == "deceased_date" {
			deceased = &dates[i]
			break
		}
	}
	if deceased == nil {
		t.Fatal("expected Jane to have a deceased_date ImportantDate")
	}
	if deceased.Year == nil || *deceased.Year != 2024 {
		t.Errorf("expected deceased year=2024, got %v", deceased.Year)
	}
	if deceased.Month == nil || *deceased.Month != 1 {
		t.Errorf("expected deceased month=1, got %v", deceased.Month)
	}
	if deceased.Day == nil || *deceased.Day != 10 {
		t.Errorf("expected deceased day=10, got %v", deceased.Day)
	}
}

func TestMonicaImportContacts_IsPartial(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	_, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}

	var bob models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "Bob").First(&bob).Error; err != nil {
		t.Fatalf("Bob not found: %v", err)
	}
	if bob.Listed {
		t.Error("expected Bob.Listed=false (is_partial=true in Monica)")
	}
}

func TestMonicaImportContacts_IsFavorite(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	_, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}

	var john models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "John").First(&john).Error; err != nil {
		t.Fatalf("John not found: %v", err)
	}

	var cvu models.ContactVaultUser
	if err := svc.DB.Where("contact_id = ? AND vault_id = ?", john.ID, vaultID).First(&cvu).Error; err != nil {
		t.Fatalf("ContactVaultUser not found: %v", err)
	}
	if !cvu.IsFavorite {
		t.Error("expected John's ContactVaultUser.IsFavorite=true")
	}
}

func TestMonicaImportNotes(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	resp, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedNotes != 3 {
		t.Errorf("expected 3 imported notes (activity is an activity), got %d", resp.ImportedNotes)
	}

	var john models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "John").First(&john).Error; err != nil {
		t.Fatalf("John not found: %v", err)
	}
	var notes []models.Note
	if err := svc.DB.Where("contact_id = ?", john.ID).Find(&notes).Error; err != nil {
		t.Fatalf("failed to query notes: %v", err)
	}
	if len(notes) != 3 {
		t.Fatalf("expected 3 notes, got %d", len(notes))
	}
	foundOriginal := false
	for _, n := range notes {
		if n.Body == "Met at the reunion last week. He looks great!" {
			foundOriginal = true
			break
		}
	}
	if !foundOriginal {
		t.Error("expected to find original note body")
	}
	var reminderDescription models.Note
	if err := svc.DB.Where("contact_id = ? AND source_type = ? AND source_uuid = ?", john.ID, "monica_reminder_description", "550e8400-e29b-41d4-a716-446655440053").First(&reminderDescription).Error; err != nil {
		t.Fatalf("expected source-linked reminder description note: %v", err)
	}
	if reminderDescription.Body != "Don't forget to call!" {
		t.Errorf("reminder description note body: want %q, got %q", "Don't forget to call!", reminderDescription.Body)
	}
}

func TestMonicaImportCalls(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	resp, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedCalls != 1 {
		t.Errorf("expected 1 imported call, got %d", resp.ImportedCalls)
	}

	var john models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "John").First(&john).Error; err != nil {
		t.Fatalf("John not found: %v", err)
	}
	var calls []models.Call
	if err := svc.DB.Where("contact_id = ?", john.ID).Find(&calls).Error; err != nil {
		t.Fatalf("failed to query calls: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("expected 1 call, got %d", len(calls))
	}
	if calls[0].WhoInitiated != "user" {
		t.Errorf("expected who_initiated=user (contact_called=false), got %s", calls[0].WhoInitiated)
	}
	if calls[0].Description == nil || *calls[0].Description != "Discussed weekend plans\n\nMonica emotions: happy" {
		t.Errorf("unexpected call description: %v", calls[0].Description)
	}
}

func TestMonicaImportTasks(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	resp, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedTasks != 1 {
		t.Errorf("expected 1 imported task, got %d", resp.ImportedTasks)
	}

	var john models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "John").First(&john).Error; err != nil {
		t.Fatalf("John not found: %v", err)
	}
	var tasks []models.ContactTask
	if err := svc.DB.
		Joins("JOIN task_contacts tc ON tc.contact_task_id = contact_tasks.id").
		Where("tc.contact_id = ?", john.ID).
		Find(&tasks).Error; err != nil {
		t.Fatalf("failed to query tasks: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}
	if tasks[0].Label != "Buy birthday gift" {
		t.Errorf("expected task label=Buy birthday gift, got %s", tasks[0].Label)
	}
	if tasks[0].Completed {
		t.Error("expected task to not be completed")
	}
}

func TestMonicaImportReminders(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	resp, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedReminders != 1 {
		t.Errorf("expected 1 imported reminder, got %d", resp.ImportedReminders)
	}

	var john models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "John").First(&john).Error; err != nil {
		t.Fatalf("John not found: %v", err)
	}
	var reminders []models.ContactReminder
	if err := svc.DB.Where("contact_id = ?", john.ID).Find(&reminders).Error; err != nil {
		t.Fatalf("failed to query reminders: %v", err)
	}
	if len(reminders) != 1 {
		t.Fatalf("expected 1 reminder, got %d", len(reminders))
	}
	if reminders[0].Type != "recurring_year" {
		t.Errorf("expected reminder type=recurring_year, got %s", reminders[0].Type)
	}
	if reminders[0].Label != "John's birthday" {
		t.Errorf("expected reminder label=John's birthday, got %s", reminders[0].Label)
	}
	if reminders[0].Day == nil || *reminders[0].Day != 15 {
		t.Errorf("expected reminder day=15, got %v", reminders[0].Day)
	}
	if reminders[0].Month == nil || *reminders[0].Month != 5 {
		t.Errorf("expected reminder month=5, got %v", reminders[0].Month)
	}
}

func TestMonicaImportAddresses(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	resp, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedAddresses != 1 {
		t.Errorf("expected 1 imported address, got %d", resp.ImportedAddresses)
	}

	var john models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "John").First(&john).Error; err != nil {
		t.Fatalf("John not found: %v", err)
	}
	var cas []models.ContactAddress
	if err := svc.DB.Where("contact_id = ?", john.ID).Find(&cas).Error; err != nil {
		t.Fatalf("failed to query contact_address: %v", err)
	}
	if len(cas) != 1 {
		t.Fatalf("expected 1 contact_address pivot, got %d", len(cas))
	}
	var addr models.Address
	if err := svc.DB.First(&addr, cas[0].AddressID).Error; err != nil {
		t.Fatalf("address not found: %v", err)
	}
	if addr.City == nil || *addr.City != "Springfield" {
		t.Errorf("expected city=Springfield, got %v", addr.City)
	}
}

func TestMonicaImportContactInfo(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	_, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}

	var john models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "John").First(&john).Error; err != nil {
		t.Fatalf("John not found: %v", err)
	}
	var cis []models.ContactInformation
	if err := svc.DB.Where("contact_id = ?", john.ID).Find(&cis).Error; err != nil {
		t.Fatalf("failed to query contact_information: %v", err)
	}
	found := false
	for _, ci := range cis {
		if ci.Data == "john.doe@example.com" {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected contact information with data=john.doe@example.com")
	}
}

func TestMonicaImportPets(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	_, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}

	var john models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "John").First(&john).Error; err != nil {
		t.Fatalf("John not found: %v", err)
	}
	var pets []models.Pet
	if err := svc.DB.Where("contact_id = ?", john.ID).Find(&pets).Error; err != nil {
		t.Fatalf("failed to query pets: %v", err)
	}
	if len(pets) != 1 {
		t.Fatalf("expected 1 pet, got %d", len(pets))
	}
	if pets[0].Name == nil || *pets[0].Name != "Buddy" {
		t.Errorf("expected pet name=Buddy, got %v", pets[0].Name)
	}
}

func TestMonicaImportGifts(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	_, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}

	var john models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "John").First(&john).Error; err != nil {
		t.Fatalf("John not found: %v", err)
	}
	var gifts []models.Gift
	if err := svc.DB.Where("contact_id = ?", john.ID).Find(&gifts).Error; err != nil {
		t.Fatalf("failed to query gifts: %v", err)
	}
	if len(gifts) != 1 {
		t.Fatalf("expected 1 gift, got %d", len(gifts))
	}
	if gifts[0].Type != "given" {
		t.Errorf("expected gift direction type=given, got %s", gifts[0].Type)
	}
	if gifts[0].GiftStateID == nil {
		t.Fatal("expected Monica gift status to set gift_state_id")
	}
	var state models.GiftState
	if err := svc.DB.First(&state, *gifts[0].GiftStateID).Error; err != nil {
		t.Fatalf("gift state not found: %v", err)
	}
	if state.LabelTranslationKey == nil || *state.LabelTranslationKey != "seed.gift_states.offered" {
		t.Errorf("expected gift state offered, got %v", state.LabelTranslationKey)
	}
	wantGiftDate, _ := time.Parse(time.RFC3339, "2023-12-25T00:00:00Z")
	if gifts[0].StatusDate == nil || !gifts[0].StatusDate.Equal(wantGiftDate) {
		t.Errorf("expected status_date=%v, got %v", wantGiftDate, gifts[0].StatusDate)
	}
	if gifts[0].GivenAt == nil || !gifts[0].GivenAt.Equal(wantGiftDate) {
		t.Errorf("expected offered gift date to populate given_at=%v, got %v", wantGiftDate, gifts[0].GivenAt)
	}
	if gifts[0].Name != "Book: Clean Code" {
		t.Errorf("expected gift name=Book: Clean Code, got %s", gifts[0].Name)
	}
	if gifts[0].EstimatedPrice == nil || *gifts[0].EstimatedPrice != 3599 {
		t.Errorf("expected gift estimated_price=3599 (35.99*100), got %v", gifts[0].EstimatedPrice)
	}
}

func TestMonicaImportSkipsDebtsThatWouldCoupleUserToContact(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	resp, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}

	var loans []models.Loan
	if err := svc.DB.Where("vault_id = ?", vaultID).Find(&loans).Error; err != nil {
		t.Fatalf("failed to query loans: %v", err)
	}
	if len(loans) != 0 {
		t.Fatalf("expected Monica user/contact debt to be skipped, got %d loans", len(loans))
	}
	foundSkipReason := false
	for _, importError := range resp.Errors {
		if strings.Contains(importError, "system user is not a contact") {
			foundSkipReason = true
			break
		}
	}
	if !foundSkipReason {
		t.Fatalf("expected a user/contact debt skip reason, got %v", resp.Errors)
	}
}

func TestMonicaImportLegacyLifeEventsAsActivities(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	resp, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedActivities != 2 {
		t.Errorf("expected one legacy life event and one activity, got %d", resp.ImportedActivities)
	}

	var john models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "John").First(&john).Error; err != nil {
		t.Fatalf("John not found: %v", err)
	}
	var participants []models.ActivityParticipant
	if err := svc.DB.Where("contact_id = ?", john.ID).Find(&participants).Error; err != nil {
		t.Fatalf("failed to query activity_participants: %v", err)
	}
	if len(participants) != 2 {
		t.Fatalf("expected legacy-event and activity participants, got %d", len(participants))
	}
	var le models.Activity
	if err := svc.DB.Where("title = ?", "Got promoted").First(&le).Error; err != nil {
		t.Fatalf("activity not found: %v", err)
	}
	if le.Title != "Got promoted" {
		t.Errorf("expected activity title=Got promoted, got %v", le.Title)
	}
}

func TestMonicaImportContacts_Duplicate(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	resp1, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("first Import failed: %v", err)
	}
	if resp1.ImportedContacts != 3 {
		t.Errorf("first import: expected 3 imported, got %d", resp1.ImportedContacts)
	}

	resp2, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("second Import failed: %v", err)
	}
	if resp2.ImportedContacts != 0 {
		t.Errorf("second import: expected 0 imported (all duplicates), got %d", resp2.ImportedContacts)
	}
	if resp2.SkippedCount < 3 {
		t.Errorf("second import: expected >=3 skipped, got %d", resp2.SkippedCount)
	}

	var contacts []models.Contact
	if err := svc.DB.Where("vault_id = ?", vaultID).Find(&contacts).Error; err != nil {
		t.Fatalf("failed to query contacts: %v", err)
	}
	expectedCount := 3
	if len(contacts) != expectedCount {
		t.Errorf("expected %d imported contacts in vault, got %d", expectedCount, len(contacts))
	}
}

func TestMonicaImportRelationships_Basic(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	resp, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedRelationships != 2 {
		t.Errorf("expected 2 imported relationships, got %d", resp.ImportedRelationships)
	}

	var john models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "John").First(&john).Error; err != nil {
		t.Fatalf("John not found: %v", err)
	}
	var jane models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "Jane").First(&jane).Error; err != nil {
		t.Fatalf("Jane not found: %v", err)
	}

	var rels []models.Relationship
	if err := svc.DB.Where("contact_id = ? AND related_contact_id = ?", john.ID, jane.ID).Find(&rels).Error; err != nil {
		t.Fatalf("failed to query relationships: %v", err)
	}
	if len(rels) != 1 {
		t.Fatalf("expected 1 relationship John->Jane, got %d", len(rels))
	}

	var relType models.RelationshipType
	if err := svc.DB.First(&relType, rels[0].RelationshipTypeID).Error; err != nil {
		t.Fatalf("relationship type not found: %v", err)
	}
	if relType.Name == nil || strings.ToLower(*relType.Name) != "spouse" {
		t.Errorf("expected relationship type name=spouse, got %v", relType.Name)
	}
	wantCreatedAt := time.Date(2023, time.March, 1, 0, 0, 0, 0, time.UTC)
	if !rels[0].CreatedAt.Equal(wantCreatedAt) {
		t.Errorf("expected relationship created_at=%s, got %s", wantCreatedAt, rels[0].CreatedAt)
	}
	if !rels[0].UpdatedAt.Equal(wantCreatedAt) {
		t.Errorf("expected relationship updated_at=%s, got %s", wantCreatedAt, rels[0].UpdatedAt)
	}
}

func TestMonicaImportRelationships_PreservesDistinctTimestamps(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	exportJSON := `{
		"version": "1.0-preview.1",
		"account": {
			"uuid": "test-account",
			"data": [
				{"count": 2, "type": "contacts", "values": [
					{"uuid": "c1", "properties": {"first_name": "Alice"}, "data": []},
					{"uuid": "c2", "properties": {"first_name": "Bob"}, "data": []}
				]},
				{"count": 1, "type": "relationships", "values": [
					{
						"uuid": "r1",
						"created_at": "2024-01-24T14:11:00.000000Z",
						"updated_at": "2024-02-15T03:45:00.123456Z",
						"properties": {"type": "friend", "contact_is": "c1", "of_contact": "c2"}
					}
				]}
			],
			"properties": {},
			"instance": {}
		}
	}`

	resp, err := svc.Import(vaultID, userID, []byte(exportJSON))
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedRelationships != 1 {
		t.Fatalf("expected 1 imported relationship, got %d (errors=%v)", resp.ImportedRelationships, resp.Errors)
	}

	var rel models.Relationship
	if err := svc.DB.First(&rel).Error; err != nil {
		t.Fatalf("relationship not found: %v", err)
	}
	wantCreatedAt := time.Date(2024, time.January, 24, 14, 11, 0, 0, time.UTC)
	wantUpdatedAt := time.Date(2024, time.February, 15, 3, 45, 0, 123456000, time.UTC)
	if !rel.CreatedAt.Equal(wantCreatedAt) {
		t.Errorf("expected relationship created_at=%s, got %s", wantCreatedAt, rel.CreatedAt)
	}
	if !rel.UpdatedAt.Equal(wantUpdatedAt) {
		t.Errorf("expected relationship updated_at=%s, got %s", wantUpdatedAt, rel.UpdatedAt)
	}
}

func TestMonicaImportRelationships_UnresolvedContact(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)

	exportJSON := `{
		"version": "1.0-preview.1",
		"account": {
			"uuid": "test-account",
			"data": [
				{"count": 1, "type": "contacts", "values": [
					{"uuid": "c1", "properties": {"first_name": "Alice"}, "data": []}
				]},
				{"count": 1, "type": "relationships", "values": [
					{"uuid": "r1", "properties": {"type": "friend", "contact_is": "c1", "of_contact": "nonexistent-uuid"}}
				]}
			],
			"properties": {},
			"instance": {}
		}
	}`

	resp, err := svc.Import(vaultID, userID, []byte(exportJSON))
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedRelationships != 0 {
		t.Errorf("expected 0 imported relationships, got %d", resp.ImportedRelationships)
	}

	foundUnresolved := false
	for _, e := range resp.Errors {
		if strings.Contains(e, "unresolved contacts") {
			foundUnresolved = true
			break
		}
	}
	if !foundUnresolved {
		t.Error("expected error about unresolved contacts")
	}
}

func TestMonicaImportRelationships_UnknownType(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)

	exportJSON := `{
		"version": "1.0-preview.1",
		"account": {
			"uuid": "test-account",
			"data": [
				{"count": 2, "type": "contacts", "values": [
					{"uuid": "c1", "properties": {"first_name": "Alice"}, "data": []},
					{"uuid": "c2", "properties": {"first_name": "Bob"}, "data": []}
				]},
				{"count": 1, "type": "relationships", "values": [
					{"uuid": "r1", "properties": {"type": "soulmate", "contact_is": "c1", "of_contact": "c2"}}
				]}
			],
			"properties": {},
			"instance": {}
		}
	}`

	resp, err := svc.Import(vaultID, userID, []byte(exportJSON))
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedRelationships != 0 {
		t.Errorf("expected 0 imported relationships, got %d", resp.ImportedRelationships)
	}

	foundTypeError := false
	for _, e := range resp.Errors {
		if strings.Contains(e, "relationship type not found: soulmate") {
			foundTypeError = true
			break
		}
	}
	if !foundTypeError {
		t.Errorf("expected error about unknown relationship type, errors: %v", resp.Errors)
	}
}

func TestMonicaImportActivities(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	resp, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}

	var john models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "John").First(&john).Error; err != nil {
		t.Fatalf("John not found: %v", err)
	}

	var event models.Activity
	if err := svc.DB.Preload("Participants").Preload("ActivityType").Where("vault_id = ? AND source_type = ?", vaultID, "monica_activity").First(&event).Error; err != nil {
		t.Fatalf("imported activity event not found: %v", err)
	}
	if event.Title != "Dinner at Italian restaurant" || event.Description == nil || !strings.Contains(*event.Description, "great time") {
		t.Fatalf("unexpected imported activity: %#v", event)
	}
	if event.SourceUUID == nil || *event.SourceUUID != "550e8400-e29b-41d4-a716-446655440010" {
		t.Fatalf("source UUID not preserved: %v", event.SourceUUID)
	}
	wantStartDate, _ := time.Parse(time.RFC3339, "2024-01-03T00:00:00Z")
	if event.StartDate == nil || !event.StartDate.Equal(wantStartDate) {
		t.Fatalf("start_date=%v, want %v", event.StartDate, wantStartDate)
	}
	if len(event.Participants) != 1 || event.Participants[0].ID != john.ID {
		t.Fatalf("participants=%v", event.Participants)
	}
	if event.ActivityType == nil || event.ActivityType.Label == nil || *event.ActivityType.Label != "Ate together" {
		t.Fatalf("activity type not preserved: %#v", event.ActivityType)
	}
	if resp.ImportedActivities == 0 {
		t.Fatal("expected imported activity count")
	}
}

func TestMonicaImportConversations(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	resp, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	_ = resp

	var john models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "John").First(&john).Error; err != nil {
		t.Fatalf("John not found: %v", err)
	}

	var notes []models.Note
	if err := svc.DB.Where("contact_id = ?", john.ID).Find(&notes).Error; err != nil {
		t.Fatalf("failed to query notes: %v", err)
	}

	foundConversation := false
	for _, n := range notes {
		if n.Title != nil && strings.Contains(*n.Title, "Conversation") {
			if !strings.Contains(n.Body, "contact_field_type") {
				t.Errorf("expected conversation fallback note to preserve contact field type metadata, got: %s", n.Body)
			}
			if !strings.Contains(n.Body, "Me: Hey, how are you?") {
				t.Errorf("expected conversation note body to contain message, got: %s", n.Body)
			}
			if !strings.Contains(n.Body, "550e8400-e29b-41d4-a716-446655440061") {
				t.Errorf("expected conversation fallback note to preserve message UUID, got: %s", n.Body)
			}
			if n.SourceType == nil || *n.SourceType != "monica_conversation" {
				t.Errorf("expected conversation note source type monica_conversation, got %v", n.SourceType)
			}
			if n.SourceUUID == nil || *n.SourceUUID != "550e8400-e29b-41d4-a716-446655440060" {
				t.Errorf("expected conversation note source UUID to be preserved, got %v", n.SourceUUID)
			}
			wantHappenedAt, _ := time.Parse(time.RFC3339, "2024-01-05T14:00:00Z")
			if n.HappenedAt == nil || !n.HappenedAt.Equal(wantHappenedAt) {
				t.Errorf("expected conversation happened_at=%v, got %v", wantHappenedAt, n.HappenedAt)
			}
			foundConversation = true
			break
		}
	}
	if !foundConversation {
		t.Error("expected to find conversation degraded as note with title containing 'Conversation'")
	}
}

func TestMonicaImportConversations_PreservesContactFieldType(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)

	exportJSON := `{
		"version": "1.0-preview.1",
		"account": {
			"uuid": "test-account",
			"data": [
				{"count": 1, "type": "contacts", "values": [
					{
						"uuid": "c1",
						"properties": {"first_name": "Alice"},
						"data": [
							{"count": 1, "type": "conversations", "values": [
								{
									"uuid": "conversation-1",
									"properties": {
										"happened_at": "2024-01-05T14:00:00Z",
										"contact_field_type": "contact-field-type-001",
										"messages": [
											{"uuid": "message-1", "properties": {"content": "Hello", "written_at": "2024-01-05T14:01:00Z", "written_by_me": true}}
										]
									}
								}
							]}
						]
					}
				]}
			],
			"properties": {},
			"instance": {}
		}
	}`

	resp, err := svc.Import(vaultID, userID, []byte(exportJSON))
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedNotes != 1 {
		t.Fatalf("expected 1 conversation fallback note, got %d (errors=%v)", resp.ImportedNotes, resp.Errors)
	}

	var alice models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "Alice").First(&alice).Error; err != nil {
		t.Fatalf("Alice not found: %v", err)
	}
	var note models.Note
	if err := svc.DB.Where("contact_id = ?", alice.ID).First(&note).Error; err != nil {
		t.Fatalf("conversation note not found: %v", err)
	}
	if !strings.Contains(note.Body, "[contact_field_type: contact-field-type-001]") {
		t.Fatalf("expected contact_field_type metadata in conversation fallback note, got: %s", note.Body)
	}
	if !strings.Contains(note.Body, "message_uuid: message-1") {
		t.Fatalf("expected message UUID metadata in conversation fallback note, got: %s", note.Body)
	}
}

func setupMonicaImportWithStorageTest(t *testing.T) (*MonicaImportService, string, string, string) {
	t.Helper()
	svc, vaultID, userID, accountID := setupMonicaImportTest(t)
	svc.UploadDir = t.TempDir()
	return svc, vaultID, userID, accountID
}

func TestMonicaImportPhotos(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportWithStorageTest(t)
	data := readMonicaFixture(t)

	resp, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedPhotos != 1 {
		t.Errorf("expected 1 imported photo, got %d", resp.ImportedPhotos)
	}

	var files []models.File
	if err := svc.DB.Where("vault_id = ?", vaultID).Where("type IN ?", []string{"photo", "avatar"}).Find(&files).Error; err != nil {
		t.Fatalf("failed to query files: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("expected 1 photo file record, got %d", len(files))
	}
	if files[0].MimeType != "image/png" {
		t.Errorf("expected mime_type=image/png, got %s", files[0].MimeType)
	}
	if files[0].Name != "john-profile.png" {
		t.Errorf("expected name=john-profile.png, got %s", files[0].Name)
	}
	if files[0].OriginalURL != nil {
		t.Fatalf("canonical imported file must not store local original_url: %v", files[0].OriginalURL)
	}
	if _, err := os.Stat(filepath.Join(svc.UploadDir, files[0].UUID)); err != nil {
		t.Errorf("expected canonical file to exist: %v", err)
	}
}

func TestMonicaImportPhotos_Avatar(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportWithStorageTest(t)
	data := readMonicaFixture(t)

	_, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}

	var john models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "John").First(&john).Error; err != nil {
		t.Fatalf("John not found: %v", err)
	}
	if john.FileID == nil {
		t.Fatal("expected John.FileID to be set (first photo as avatar)")
	}

	var file models.File
	if err := svc.DB.First(&file, *john.FileID).Error; err != nil {
		t.Fatalf("avatar file not found: %v", err)
	}
	if file.Type != "avatar" {
		t.Errorf("expected avatar file type=avatar, got %s", file.Type)
	}
	if file.FileableType == nil || *file.FileableType != "Contact" {
		t.Errorf("expected Contact fileable type, got %v", file.FileableType)
	}
	if file.UfileableID == nil || *file.UfileableID != john.ID {
		t.Errorf("expected photo UfileableID=%s, got %v", john.ID, file.UfileableID)
	}
}

func TestMonicaImportDocuments(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportWithStorageTest(t)
	data := readMonicaFixture(t)

	resp, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedDocuments != 1 {
		t.Errorf("expected 1 imported document, got %d", resp.ImportedDocuments)
	}

	var files []models.File
	if err := svc.DB.Where("vault_id = ? AND type = ?", vaultID, "document").Find(&files).Error; err != nil {
		t.Fatalf("failed to query files: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("expected 1 document file record, got %d", len(files))
	}
	if files[0].MimeType != "application/pdf" {
		t.Errorf("expected mime_type=application/pdf, got %s", files[0].MimeType)
	}
	if files[0].Name != "resume.pdf" {
		t.Errorf("expected name=resume.pdf, got %s", files[0].Name)
	}

	var john models.Contact
	if err := svc.DB.Where("vault_id = ? AND first_name = ?", vaultID, "John").First(&john).Error; err != nil {
		t.Fatalf("John not found: %v", err)
	}
	if files[0].UfileableID == nil || *files[0].UfileableID != john.ID {
		t.Errorf("expected document UfileableID=%s, got %v", john.ID, files[0].UfileableID)
	}
}

func TestMonicaImportPhotos_InvalidBase64(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportWithStorageTest(t)

	exportJSON := `{
		"version": "1.0-preview.1",
		"account": {
			"uuid": "test-account",
			"data": [
				{"count": 1, "type": "contacts", "values": [
					{"uuid": "c1", "properties": {"first_name": "Alice"}, "data": [
						{"count": 1, "type": "photos", "values": ["photo-bad"]}
					]}
				]},
				{"count": 1, "type": "photos", "values": [
					{"uuid": "photo-bad", "properties": {
						"original_filename": "bad.png",
						"mime_type": "image/png",
						"dataUrl": "data:image/png;base64,!!!INVALID!!!"
					}}
				]}
			],
			"properties": {},
			"instance": {}
		}
	}`

	resp, err := svc.Import(vaultID, userID, []byte(exportJSON))
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedPhotos != 0 {
		t.Errorf("expected 0 imported photos, got %d", resp.ImportedPhotos)
	}

	foundBase64Error := false
	for _, e := range resp.Errors {
		if strings.Contains(e, "base64 decode failed") {
			foundBase64Error = true
			break
		}
	}
	if !foundBase64Error {
		t.Errorf("expected error about base64 decode, errors: %v", resp.Errors)
	}

	var files []models.File
	svc.DB.Where("vault_id = ? AND type = ?", vaultID, "photo").Find(&files)
	if len(files) != 0 {
		t.Errorf("expected no file records for invalid base64, got %d", len(files))
	}
}

func TestMonicaImportPhotos_NoUploadDir(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	data := readMonicaFixture(t)

	resp, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedPhotos != 0 {
		t.Errorf("expected 0 imported photos when UploadDir is empty, got %d", resp.ImportedPhotos)
	}
	if resp.ImportedDocuments != 0 {
		t.Errorf("expected 0 imported documents when UploadDir is empty, got %d", resp.ImportedDocuments)
	}

	foundSkipError := false
	for _, e := range resp.Errors {
		if strings.Contains(e, "no upload directory configured") {
			foundSkipError = true
			break
		}
	}
	if !foundSkipError {
		t.Errorf("expected error about no upload directory, errors: %v", resp.Errors)
	}
}

func TestMonicaImport_FeedRecords(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	svc.SetFeedRecorder(NewFeedRecorder(svc.DB))
	svc.SetSearchService(NewSearchService(&search.NoopEngine{}))

	data := readMonicaFixture(t)
	resp, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedContacts != 3 {
		t.Errorf("expected 3 contacts, got %d", resp.ImportedContacts)
	}

	var feedItems []models.ContactFeedItem
	if err := svc.DB.Where("action = ?", ActionContactCreated).Find(&feedItems).Error; err != nil {
		t.Fatalf("failed to query feed items: %v", err)
	}
	if len(feedItems) != 3 {
		t.Errorf("expected 3 feed items, got %d", len(feedItems))
	}
	for _, item := range feedItems {
		if item.ContactID == "" {
			t.Error("expected non-empty ContactID")
		}
		if item.AuthorID == nil || *item.AuthorID != userID {
			t.Errorf("expected AuthorID %s, got %v", userID, item.AuthorID)
		}
	}
}

func TestMonicaImport_SearchIndex(t *testing.T) {
	svc, vaultID, userID, _ := setupMonicaImportTest(t)
	svc.SetFeedRecorder(nil)
	svc.SetSearchService(NewSearchService(&search.NoopEngine{}))

	data := readMonicaFixture(t)
	resp, err := svc.Import(vaultID, userID, data)
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if resp.ImportedContacts != 3 {
		t.Errorf("expected 3 contacts, got %d", resp.ImportedContacts)
	}
}

func TestMonicaImportMiddleNameSearch(t *testing.T) {
	svc, vault, user, _ := setupMonicaImportTest(t)
	engine, err := search.NewBleveEngine(t.TempDir() + "/names.bleve")
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	raw := []byte(`{"version":"1.0-preview.1","account":{"uuid":"garden","data":[{"count":1,"type":"contacts","values":[{"uuid":"rose","properties":{"middle_name":"Rose"},"data":[]}]}]}}`)
	index := NewSearchServiceWithDB(svc.DB, engine)
	svc.SetSearchService(index)
	for _, want := range []int{1, 0} {
		resp, err := svc.Import(vault, user, raw)
		if err != nil || resp.ImportedContacts != want {
			t.Fatalf("import %+v %v", resp, err)
		}
		hits, err := index.SearchForUser(vault, user, "Rose", 1, 10)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("created=%d hits=%d", want, hits.Total)
		if hits.Total != 1 || len(hits.Contacts) != 1 || hits.Contacts[0].Name != "Rose" {
			t.Error("middle name not indexed")
		}
	}
}
