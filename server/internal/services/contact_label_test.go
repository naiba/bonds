package services

import (
	"errors"
	"testing"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

func setupContactLabelTest(t *testing.T) (*ContactLabelService, string, string, *gorm.DB) {
	t.Helper()
	db := testutil.SetupTestDB(t)
	cfg := testutil.TestJWTConfig()
	authSvc := NewAuthService(db, cfg)
	vaultSvc := NewVaultService(db)

	resp, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "Test",
		LastName:  "User",
		Email:     "contact-label-test@example.com",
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

	return NewContactLabelService(db), contact.ID, vault.ID, db
}

func createTestLabel(t *testing.T, db *gorm.DB, vaultID string) models.Label {
	t.Helper()
	label := models.Label{
		VaultID:   vaultID,
		Name:      "Test Label",
		Slug:      "test-label",
		BgColor:   "bg-blue-200",
		TextColor: "text-blue-700",
	}
	if err := db.Create(&label).Error; err != nil {
		t.Fatalf("Create label failed: %v", err)
	}
	return label
}

func TestContactLabelAdd(t *testing.T) {
	svc, contactID, vaultID, db := setupContactLabelTest(t)
	label := createTestLabel(t, db, vaultID)

	resp, err := svc.Add(contactID, vaultID, dto.AddContactLabelRequest{LabelID: label.ID})
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}
	if resp.LabelID != label.ID {
		t.Errorf("Expected label_id %d, got %d", label.ID, resp.LabelID)
	}
	if resp.Name != "Test Label" {
		t.Errorf("Expected name 'Test Label', got '%s'", resp.Name)
	}
	if resp.ID == 0 {
		t.Error("Expected contact label ID to be non-zero")
	}
}

func TestContactLabelList(t *testing.T) {
	svc, contactID, vaultID, db := setupContactLabelTest(t)
	label := createTestLabel(t, db, vaultID)

	_, err := svc.Add(contactID, vaultID, dto.AddContactLabelRequest{LabelID: label.ID})
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}

	labels, err := svc.List(contactID, vaultID)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(labels) != 1 {
		t.Errorf("Expected 1 label, got %d", len(labels))
	}
}

func TestContactLabelRemove(t *testing.T) {
	svc, contactID, vaultID, db := setupContactLabelTest(t)
	label := createTestLabel(t, db, vaultID)

	added, err := svc.Add(contactID, vaultID, dto.AddContactLabelRequest{LabelID: label.ID})
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}

	if err := svc.Remove(contactID, vaultID, added.ID); err != nil {
		t.Fatalf("Remove failed: %v", err)
	}

	labels, err := svc.List(contactID, vaultID)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(labels) != 0 {
		t.Errorf("Expected 0 labels after remove, got %d", len(labels))
	}
}

func TestContactLabelRemoveNotFound(t *testing.T) {
	svc, contactID, vaultID, _ := setupContactLabelTest(t)

	err := svc.Remove(contactID, vaultID, 9999)
	if err != ErrContactLabelNotFound {
		t.Errorf("Expected ErrContactLabelNotFound, got %v", err)
	}
}

func TestContactLabelAddLabelNotFound(t *testing.T) {
	svc, contactID, vaultID, _ := setupContactLabelTest(t)

	_, err := svc.Add(contactID, vaultID, dto.AddContactLabelRequest{LabelID: 9999})
	if err != ErrLabelNotFound {
		t.Errorf("Expected ErrLabelNotFound, got %v", err)
	}
}

func TestContactLabelUpdate(t *testing.T) {
	svc, contactID, vaultID, db := setupContactLabelTest(t)
	label1 := createTestLabel(t, db, vaultID)
	label2 := models.Label{
		VaultID:   vaultID,
		Name:      "Updated Label",
		Slug:      "updated-label",
		BgColor:   "bg-red-200",
		TextColor: "text-red-700",
	}
	if err := db.Create(&label2).Error; err != nil {
		t.Fatalf("Create label2 failed: %v", err)
	}

	added, err := svc.Add(contactID, vaultID, dto.AddContactLabelRequest{LabelID: label1.ID})
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}

	updated, err := svc.Update(contactID, vaultID, added.ID, dto.UpdateContactLabelRequest{LabelID: label2.ID})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	if updated.LabelID != label2.ID {
		t.Errorf("Expected label_id %d, got %d", label2.ID, updated.LabelID)
	}
	if updated.Name != "Updated Label" {
		t.Errorf("Expected name 'Updated Label', got '%s'", updated.Name)
	}
}

func TestContactLabelUpdateNotFound(t *testing.T) {
	svc, contactID, vaultID, _ := setupContactLabelTest(t)

	_, err := svc.Update(contactID, vaultID, 9999, dto.UpdateContactLabelRequest{LabelID: 1})
	if err != ErrContactLabelNotFound {
		t.Errorf("Expected ErrContactLabelNotFound, got %v", err)
	}
}

func TestContactLabelUpdateLabelNotFound(t *testing.T) {
	svc, contactID, vaultID, db := setupContactLabelTest(t)
	label := createTestLabel(t, db, vaultID)

	added, err := svc.Add(contactID, vaultID, dto.AddContactLabelRequest{LabelID: label.ID})
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}

	_, err = svc.Update(contactID, vaultID, added.ID, dto.UpdateContactLabelRequest{LabelID: 9999})
	if err != ErrLabelNotFound {
		t.Errorf("Expected ErrLabelNotFound, got %v", err)
	}
}

func countVaultLabelsBySlug(t *testing.T, db *gorm.DB, vaultID, slug string) int64 {
	t.Helper()
	var count int64
	if err := db.Model(&models.Label{}).Where("vault_id = ? AND slug = ?", vaultID, slug).Count(&count).Error; err != nil {
		t.Fatalf("count labels: %v", err)
	}
	return count
}

func TestContactLabelAssignByNameCreatesLabelAndAssignment(t *testing.T) {
	svc, contactID, vaultID, db := setupContactLabelTest(t)

	resp, err := svc.AssignByName(contactID, vaultID, dto.AssignContactLabelByNameRequest{Name: "  Climbing buddies  "})
	if err != nil {
		t.Fatalf("AssignByName failed: %v", err)
	}
	var label models.Label
	if err := db.Where("vault_id = ? AND slug = ?", vaultID, "climbing-buddies").First(&label).Error; err != nil {
		t.Fatalf("label was not stored: %v", err)
	}
	if label.Name != "Climbing buddies" || label.BgColor != "bg-zinc-200" || label.TextColor != "text-zinc-700" {
		t.Fatalf("unexpected stored label: %+v", label)
	}
	if resp.LabelID != label.ID || resp.Name != "Climbing buddies" || resp.ID == 0 {
		t.Fatalf("unexpected response: %+v", resp)
	}
	assigned, err := svc.List(contactID, vaultID)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(assigned) != 1 || assigned[0].ID != resp.ID || assigned[0].LabelID != label.ID {
		t.Fatalf("unexpected assignments: %+v", assigned)
	}
}

func TestContactLabelAssignByNameReusesExistingLabelAndAssignment(t *testing.T) {
	svc, contactID, vaultID, db := setupContactLabelTest(t)
	existing := createTestLabel(t, db, vaultID)

	first, err := svc.AssignByName(contactID, vaultID, dto.AssignContactLabelByNameRequest{Name: "test label"})
	if err != nil {
		t.Fatalf("first AssignByName failed: %v", err)
	}
	second, err := svc.AssignByName(contactID, vaultID, dto.AssignContactLabelByNameRequest{Name: "Test Label"})
	if err != nil {
		t.Fatalf("second AssignByName failed: %v", err)
	}
	if first.LabelID != existing.ID || second.ID != first.ID {
		t.Fatalf("expected reuse of label %d and assignment %d, got %+v / %+v", existing.ID, first.ID, first, second)
	}
	// The existing label keeps its name and colors; only the assignment is added.
	if first.Name != "Test Label" || first.BgColor != "bg-blue-200" {
		t.Fatalf("existing label appearance changed: %+v", first)
	}
	if count := countVaultLabelsBySlug(t, db, vaultID, "test-label"); count != 1 {
		t.Fatalf("expected 1 label, got %d", count)
	}
	var assignments int64
	if err := db.Model(&models.ContactLabel{}).Where("contact_id = ?", contactID).Count(&assignments).Error; err != nil {
		t.Fatal(err)
	}
	if assignments != 1 {
		t.Fatalf("expected 1 assignment, got %d", assignments)
	}
}

// Names that differ only by case or "-" vs " " share a slug, which is the
// label uniqueness key. AssignByName must resolve them to the existing label
// (the dropdown offers that label instead of "Create") and never add a second
// label or assignment.
func TestContactLabelAssignByNameSlugVariantResolvesToExistingLabel(t *testing.T) {
	svc, contactID, vaultID, db := setupContactLabelTest(t)
	existing := createTestLabel(t, db, vaultID)
	var labelsBefore int64
	if err := db.Model(&models.Label{}).Where("vault_id = ?", vaultID).Count(&labelsBefore).Error; err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"test-label", "TEST-label"} {
		resp, err := svc.AssignByName(contactID, vaultID, dto.AssignContactLabelByNameRequest{Name: name})
		if err != nil {
			t.Fatalf("AssignByName(%q) failed: %v", name, err)
		}
		if resp.LabelID != existing.ID || resp.Name != "Test Label" {
			t.Fatalf("AssignByName(%q) expected existing label %d, got %+v", name, existing.ID, resp)
		}
	}
	var labels int64
	if err := db.Model(&models.Label{}).Where("vault_id = ?", vaultID).Count(&labels).Error; err != nil {
		t.Fatal(err)
	}
	if labels != labelsBefore {
		t.Fatalf("expected label count to stay %d, got %d", labelsBefore, labels)
	}
	var assignments int64
	if err := db.Model(&models.ContactLabel{}).Where("contact_id = ?", contactID).Count(&assignments).Error; err != nil {
		t.Fatal(err)
	}
	if assignments != 1 {
		t.Fatalf("expected 1 assignment, got %d", assignments)
	}
}

func TestContactLabelAssignByNameRejectsBlankName(t *testing.T) {
	svc, contactID, vaultID, db := setupContactLabelTest(t)

	if _, err := svc.AssignByName(contactID, vaultID, dto.AssignContactLabelByNameRequest{Name: "   "}); !errors.Is(err, ErrContactLabelNameRequired) {
		t.Fatalf("expected ErrContactLabelNameRequired, got %v", err)
	}
	var labels int64
	if err := db.Model(&models.Label{}).Where("vault_id = ?", vaultID).Count(&labels).Error; err != nil {
		t.Fatal(err)
	}
	if labels != 0 {
		t.Fatalf("blank name created %d labels", labels)
	}
}

func TestContactLabelAssignByNameRejectsContactFromOtherVaultWithoutCreatingLabel(t *testing.T) {
	svc, contactID, vaultID, db := setupContactLabelTest(t)
	var ownerVault models.Vault
	if err := db.First(&ownerVault, "id = ?", vaultID).Error; err != nil {
		t.Fatal(err)
	}
	otherVault := models.Vault{AccountID: ownerVault.AccountID, Name: "Other"}
	if err := db.Create(&otherVault).Error; err != nil {
		t.Fatalf("create other vault: %v", err)
	}

	_, err := svc.AssignByName(contactID, otherVault.ID, dto.AssignContactLabelByNameRequest{Name: "Leaked"})
	if !errors.Is(err, ErrContactNotFound) {
		t.Fatalf("expected ErrContactNotFound, got %v", err)
	}
	if count := countVaultLabelsBySlug(t, db, otherVault.ID, "leaked"); count != 0 {
		t.Fatalf("rejected request created %d labels", count)
	}
}
