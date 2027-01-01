package dav

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

func setupCardDAVTest(t *testing.T) (*CardDAVBackend, *gorm.DB, context.Context, string, string) {
	t.Helper()
	db := testutil.SetupTestDB(t)
	cfg := testutil.TestJWTConfig()
	authSvc := services.NewAuthService(db, cfg)
	vaultSvc := services.NewVaultService(db)

	resp, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "Test",
		LastName:  "User",
		Email:     "dav-test@example.com",
		Password:  "password123",
	}, "en")
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	vault, err := vaultSvc.CreateVault(resp.User.AccountID, resp.User.ID, dto.CreateVaultRequest{Name: "Test Vault"}, "en")
	if err != nil {
		t.Fatalf("CreateVault failed: %v", err)
	}

	backend := NewCardDAVBackend(db, t.TempDir())
	ctx := WithUserID(context.Background(), resp.User.ID)
	ctx = WithAccountID(ctx, resp.User.AccountID)

	return backend, db, ctx, vault.ID, resp.User.ID
}

func createTestContact(t *testing.T, db *gorm.DB, vaultID, userID, firstName, lastName string) *models.Contact {
	t.Helper()
	now := time.Now()
	fn := firstName
	ln := lastName
	contact := models.Contact{
		VaultID:       vaultID,
		FirstName:     &fn,
		LastName:      &ln,
		LastUpdatedAt: &now,
	}
	if err := db.Create(&contact).Error; err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	cvu := models.ContactVaultUser{
		ContactID: contact.ID,
		UserID:    userID,
		VaultID:   vaultID,
	}
	if err := db.Create(&cvu).Error; err != nil {
		t.Fatalf("CreateContactVaultUser failed: %v", err)
	}

	return &contact
}

func mustDecodeAddressObjectCard(t *testing.T, obj carddav.AddressObject) vcard.Card {
	t.Helper()
	return obj.Card
}

// Verify the CardDAVBackend implements the carddav.Backend interface at compile time.
var _ carddav.Backend = (*CardDAVBackend)(nil)

func TestListAddressBooks(t *testing.T) {
	backend, _, ctx, _, _ := setupCardDAVTest(t)

	books, err := backend.ListAddressBooks(ctx)
	if err != nil {
		t.Fatalf("ListAddressBooks failed: %v", err)
	}
	if len(books) != 1 {
		t.Fatalf("Expected 1 address book, got %d", len(books))
	}
	if books[0].Name != "Test Vault" {
		t.Errorf("Expected name 'Test Vault', got '%s'", books[0].Name)
	}
}

func TestGetAddressBook(t *testing.T) {
	backend, _, ctx, vaultID, userID := setupCardDAVTest(t)

	path := "/dav/addressbooks/" + userID + "/" + vaultID + "/"
	book, err := backend.GetAddressBook(ctx, path)
	if err != nil {
		t.Fatalf("GetAddressBook failed: %v", err)
	}
	if book.Name != "Test Vault" {
		t.Errorf("Expected name 'Test Vault', got '%s'", book.Name)
	}
}

func TestListAddressObjects(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCardDAVTest(t)

	createTestContact(t, db, vaultID, userID, "Alice", "Smith")
	bob := createTestContact(t, db, vaultID, userID, "Bob", "Jones")

	var vault models.Vault
	if err := db.First(&vault, "id = ?", vaultID).Error; err != nil {
		t.Fatalf("load vault: %v", err)
	}
	var phoneType models.ContactInformationType
	if err := db.Where("account_id = ? AND type = ?", vault.AccountID, "phone").First(&phoneType).Error; err != nil {
		t.Fatalf("load phone type: %v", err)
	}
	var socialType models.ContactInformationType
	if err := db.Where("account_id = ? AND type = ?", vault.AccountID, "social").First(&socialType).Error; err != nil {
		t.Fatalf("load social type: %v", err)
	}
	var birthdateType models.ContactImportantDateType
	if err := db.Where("vault_id = ? AND internal_type = ?", vaultID, "birthdate").First(&birthdateType).Error; err != nil {
		t.Fatalf("load birthdate type: %v", err)
	}
	phoneValue := "+1-555-2222"
	socialValue := "https://twitter.com/bob_jones"
	photoURL := "https://example.com/bob.jpg"
	if err := db.Create(&models.ContactInformation{ContactID: bob.ID, TypeID: phoneType.ID, Data: phoneValue}).Error; err != nil {
		t.Fatalf("create phone info: %v", err)
	}
	if err := db.Create(&models.ContactInformation{ContactID: bob.ID, TypeID: socialType.ID, Data: socialValue}).Error; err != nil {
		t.Fatalf("create social info: %v", err)
	}
	if err := db.Create(&models.ContactImportantDate{
		ContactID:                  bob.ID,
		ContactImportantDateTypeID: &birthdateType.ID,
		Label:                      "Birthdate",
		Day:                        intPtr(2),
		Month:                      intPtr(3),
		Year:                       intPtr(1988),
	}).Error; err != nil {
		t.Fatalf("create birthday: %v", err)
	}
	if err := db.Create(&models.File{VaultID: vaultID, UUID: "bob-photo", OriginalURL: &photoURL, MimeType: "image/jpeg", Name: "bob.jpg", Type: "image", Size: 2345}).Error; err != nil {
		t.Fatalf("create photo: %v", err)
	}
	var storedPhoto models.File
	if err := db.Where("uuid = ?", "bob-photo").First(&storedPhoto).Error; err != nil {
		t.Fatalf("reload photo: %v", err)
	}
	if err := db.Model(&models.Contact{}).Where("id = ?", bob.ID).Updates(map[string]any{
		"file_id":      storedPhoto.ID,
		"job_position": "Architect",
		"description":  "Long-time friend",
	}).Error; err != nil {
		t.Fatalf("update bob contact: %v", err)
	}

	path := "/dav/addressbooks/" + userID + "/" + vaultID + "/"
	objects, err := backend.ListAddressObjects(ctx, path, &carddav.AddressDataRequest{AllProp: true})
	if err != nil {
		t.Fatalf("ListAddressObjects failed: %v", err)
	}
	if len(objects) != 2 {
		t.Fatalf("Expected 2 address objects, got %d", len(objects))
	}

	// Check vCard content
	foundAlice := false
	foundBob := false
	for _, obj := range objects {
		card := mustDecodeAddressObjectCard(t, obj)
		if card.Value(vcard.FieldVersion) != "3.0" {
			t.Fatalf("expected VERSION 3.0, got %q", card.Value(vcard.FieldVersion))
		}
		if card.Value(vcard.FieldKind) != "" {
			t.Fatalf("expected KIND to be absent, got %q", card.Value(vcard.FieldKind))
		}
		if card.Value(vcard.FieldUID) == "" {
			t.Fatal("expected UID to be set")
		}
		fn := card.Value(vcard.FieldFormattedName)
		if fn == "Alice Smith" {
			foundAlice = true
		}
		if fn == "Bob Jones" {
			foundBob = true
			if card.Value(vcard.FieldTitle) != "Architect" {
				t.Fatalf("expected TITLE Architect, got %q", card.Value(vcard.FieldTitle))
			}
			if card.Value(vcard.FieldNote) != "Long-time friend" {
				t.Fatalf("expected NOTE Long-time friend, got %q", card.Value(vcard.FieldNote))
			}
			if card.Value(vcard.FieldBirthday) != "1988-03-02" {
				t.Fatalf("expected BDAY 1988-03-02, got %q", card.Value(vcard.FieldBirthday))
			}
			if card.Value(vcard.FieldTelephone) != phoneValue {
				t.Fatalf("expected TEL %q, got %q", phoneValue, card.Value(vcard.FieldTelephone))
			}
			if card.Value(vcard.FieldIMPP) != socialValue {
				t.Fatalf("expected IMPP %q, got %q", socialValue, card.Value(vcard.FieldIMPP))
			}
			if card.Value(vcard.FieldURL) != socialValue {
				t.Fatalf("expected URL %q, got %q", socialValue, card.Value(vcard.FieldURL))
			}
			if got := card["X-SOCIALPROFILE"]; len(got) != 1 || got[0].Value != socialValue {
				t.Fatalf("expected X-SOCIALPROFILE %q, got %#v", socialValue, got)
			}
			if card.Value(vcard.FieldPhoto) != photoURL {
				t.Fatalf("expected PHOTO %q, got %q", photoURL, card.Value(vcard.FieldPhoto))
			}
		}
		if obj.ETag == "" {
			t.Error("Expected non-empty ETag")
		}
		if !strings.HasPrefix(obj.ETag, "v3-") {
			t.Errorf("Expected v3 ETag marker, got %q", obj.ETag)
		}
		if obj.Path == "" {
			t.Error("Expected non-empty Path")
		}
	}
	if !foundAlice {
		t.Error("Expected to find Alice Smith in address objects")
	}
	if !foundBob {
		t.Error("Expected to find Bob Jones in address objects")
	}
}

func TestListAddressObjects_ExcludesArchivedContacts(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCardDAVTest(t)

	activeContact := createTestContact(t, db, vaultID, userID, "Active", "Person")
	archivedContact := createTestContact(t, db, vaultID, userID, "Archived", "Person")
	if err := db.Model(&models.Contact{}).Where("id = ?", archivedContact.ID).Update("listed", false).Error; err != nil {
		t.Fatalf("archive contact: %v", err)
	}

	path := "/dav/addressbooks/" + userID + "/" + vaultID + "/"

	// Given an active contact and an archived contact in the same vault.
	// When CardDAV lists the address book.
	objects, err := backend.ListAddressObjects(ctx, path, &carddav.AddressDataRequest{AllProp: true})
	if err != nil {
		t.Fatalf("ListAddressObjects failed: %v", err)
	}

	// Then only the active contact should be synced.
	if len(objects) != 1 {
		t.Fatalf("expected 1 address object after excluding archived contacts, got %d", len(objects))
	}
	card := mustDecodeAddressObjectCard(t, objects[0])
	if got := card.Value(vcard.FieldUID); got != activeContact.ID {
		t.Fatalf("expected active contact UID %q, got %q", activeContact.ID, got)
	}
	if got := card.Value(vcard.FieldFormattedName); got != "Active Person" {
		t.Fatalf("expected active contact FN, got %q", got)
	}
}

func TestGetAddressObject(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCardDAVTest(t)

	contact := createTestContact(t, db, vaultID, userID, "Charlie", "Brown")
	var vault models.Vault
	if err := db.First(&vault, "id = ?", vaultID).Error; err != nil {
		t.Fatalf("load vault: %v", err)
	}
	var emailType models.ContactInformationType
	if err := db.Where("account_id = ? AND type = ?", vault.AccountID, "email").First(&emailType).Error; err != nil {
		t.Fatalf("load email type: %v", err)
	}
	if err := db.Create(&models.ContactInformation{ContactID: contact.ID, TypeID: emailType.ID, Data: "charlie@example.com"}).Error; err != nil {
		t.Fatalf("create email: %v", err)
	}
	if err := db.Model(&models.Contact{}).Where("id = ?", contact.ID).Updates(map[string]any{
		"job_position": "Engineer",
		"description":  "Enjoys hiking",
	}).Error; err != nil {
		t.Fatalf("update contact: %v", err)
	}

	path := "/dav/addressbooks/" + userID + "/" + vaultID + "/" + contact.ID + ".vcf"
	obj, err := backend.GetAddressObject(ctx, path, &carddav.AddressDataRequest{AllProp: true})
	if err != nil {
		t.Fatalf("GetAddressObject failed: %v", err)
	}
	card := mustDecodeAddressObjectCard(t, *obj)
	if got := card.Value(vcard.FieldVersion); got != "3.0" {
		t.Fatalf("expected VERSION 3.0, got %q", got)
	}
	if got := card.Value(vcard.FieldKind); got != "" {
		t.Fatalf("expected KIND to be absent, got %q", got)
	}
	if got := card.Value(vcard.FieldUID); got != contact.ID {
		t.Fatalf("expected UID %q, got %q", contact.ID, got)
	}
	if got := card.Value(vcard.FieldTitle); got != "Engineer" {
		t.Fatalf("expected TITLE Engineer, got %q", got)
	}
	if got := card.Value(vcard.FieldNote); got != "Enjoys hiking" {
		t.Fatalf("expected NOTE Enjoys hiking, got %q", got)
	}
	if got := card.Value(vcard.FieldEmail); got != "charlie@example.com" {
		t.Fatalf("expected EMAIL charlie@example.com, got %q", got)
	}
	fn := card.Value(vcard.FieldFormattedName)
	if fn != "Charlie Brown" {
		t.Errorf("Expected FN 'Charlie Brown', got '%s'", fn)
	}

	name := card.Name()
	if name == nil {
		t.Fatal("Expected N field to be set")
	}
	if name.GivenName != "Charlie" {
		t.Errorf("Expected given name 'Charlie', got '%s'", name.GivenName)
	}
	if name.FamilyName != "Brown" {
		t.Errorf("Expected family name 'Brown', got '%s'", name.FamilyName)
	}
}

func TestGetAddressObject_ReturnsNotFoundForArchivedContact(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCardDAVTest(t)

	archivedContact := createTestContact(t, db, vaultID, userID, "Archived", "Person")
	if err := db.Model(&models.Contact{}).Where("id = ?", archivedContact.ID).Update("listed", false).Error; err != nil {
		t.Fatalf("archive contact: %v", err)
	}

	path := "/dav/addressbooks/" + userID + "/" + vaultID + "/" + archivedContact.ID + ".vcf"

	// Given an archived contact path.
	// When CardDAV fetches the address object directly.
	obj, err := backend.GetAddressObject(ctx, path, &carddav.AddressDataRequest{AllProp: true})

	// Then archived contacts should not be exposed through direct DAV fetches.
	if err == nil {
		t.Fatalf("expected archived contact fetch to fail, got object %+v", obj)
	}
}

func TestPutAddressObject(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCardDAVTest(t)

	card := make(vcard.Card)
	card.SetValue(vcard.FieldVersion, "3.0")
	card.SetValue(vcard.FieldFormattedName, "Dave Wilson")
	card.SetName(&vcard.Name{
		GivenName:  "Dave",
		FamilyName: "Wilson",
	})
	card.SetValue(vcard.FieldNickname, "Davey")

	path := "/dav/addressbooks/" + userID + "/" + vaultID + "/new-contact.vcf"
	obj, err := backend.PutAddressObject(ctx, path, card, nil)
	if err != nil {
		t.Fatalf("PutAddressObject failed: %v", err)
	}
	if obj.ETag == "" {
		t.Error("Expected non-empty ETag")
	}

	// Verify in DB
	var contacts []models.Contact
	if err := db.Where("vault_id = ?", vaultID).Find(&contacts).Error; err != nil {
		t.Fatalf("DB query failed: %v", err)
	}
	found := false
	for _, c := range contacts {
		if c.FirstName != nil && *c.FirstName == "Dave" {
			found = true
			if c.LastName == nil || *c.LastName != "Wilson" {
				t.Error("Expected last name 'Wilson'")
			}
			if c.Nickname == nil || *c.Nickname != "Davey" {
				t.Error("Expected nickname 'Davey'")
			}
		}
	}
	if !found {
		t.Error("Expected to find contact 'Dave' in database")
	}
}

func TestPutAddressObjectRejectsExistingContactFromDifferentVault(t *testing.T) {
	backend, db, ctx, sourceVaultID, userID := setupCardDAVTest(t)
	vaultSvc := services.NewVaultService(db)
	targetVault, err := vaultSvc.CreateVault(AccountIDFromContext(ctx), userID, dto.CreateVaultRequest{Name: "Target Vault"}, "en")
	if err != nil {
		t.Fatalf("Create target vault failed: %v", err)
	}

	contact := createTestContact(t, db, sourceVaultID, userID, "Alice", "Original")

	card := make(vcard.Card)
	card.SetValue(vcard.FieldVersion, "4.0")
	card.SetValue(vcard.FieldFormattedName, "Mallory Overwrite")
	card.SetName(&vcard.Name{
		GivenName:  "Mallory",
		FamilyName: "Overwrite",
	})

	path := "/dav/addressbooks/" + userID + "/" + targetVault.ID + "/" + contact.ID + ".vcf"
	_, err = backend.PutAddressObject(ctx, path, card, nil)
	if err == nil {
		t.Error("expected cross-vault contact update to be rejected")
	}

	var stored models.Contact
	if err := db.First(&stored, "id = ?", contact.ID).Error; err != nil {
		t.Fatalf("reload source contact: %v", err)
	}
	if stored.FirstName == nil || *stored.FirstName != "Alice" {
		t.Fatalf("expected source contact first name to remain Alice, got %v", stored.FirstName)
	}
	if stored.LastName == nil || *stored.LastName != "Original" {
		t.Fatalf("expected source contact last name to remain Original, got %v", stored.LastName)
	}

	var targetContactCount int64
	if err := db.Model(&models.Contact{}).
		Where("vault_id = ? AND first_name = ?", targetVault.ID, "Mallory").
		Count(&targetContactCount).Error; err != nil {
		t.Fatalf("count target contacts: %v", err)
	}
	if targetContactCount != 0 {
		t.Fatalf("expected no Mallory contact in target vault, got %d", targetContactCount)
	}
}

func TestDeleteAddressObject(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCardDAVTest(t)

	contact := createTestContact(t, db, vaultID, userID, "Eve", "Delete")

	path := "/dav/addressbooks/" + userID + "/" + vaultID + "/" + contact.ID + ".vcf"

	if err := backend.DeleteAddressObject(ctx, path); err != nil {
		t.Fatalf("DeleteAddressObject failed: %v", err)
	}

	// Verify deleted
	var c models.Contact
	err := db.First(&c, "id = ?", contact.ID).Error
	if err == nil {
		t.Error("Expected contact to be deleted")
	}
}

func TestQueryAddressObjects(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCardDAVTest(t)

	createTestContact(t, db, vaultID, userID, "Alice", "Smith")
	createTestContact(t, db, vaultID, userID, "Bob", "Jones")

	path := "/dav/addressbooks/" + userID + "/" + vaultID + "/"

	// Query for all
	objects, err := backend.QueryAddressObjects(ctx, path, &carddav.AddressBookQuery{})
	if err != nil {
		t.Fatalf("QueryAddressObjects failed: %v", err)
	}
	if len(objects) != 2 {
		t.Fatalf("Expected 2 objects, got %d", len(objects))
	}

	// Query with filter
	objects, err = backend.QueryAddressObjects(ctx, path, &carddav.AddressBookQuery{
		PropFilters: []carddav.PropFilter{
			{
				Name: vcard.FieldFormattedName,
				TextMatches: []carddav.TextMatch{
					{Text: "Alice", MatchType: carddav.MatchContains},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("QueryAddressObjects with filter failed: %v", err)
	}
	if len(objects) != 1 {
		t.Fatalf("Expected 1 filtered object, got %d", len(objects))
	}
}

func intPtr(value int) *int {
	return &value
}

func TestCurrentUserPrincipal(t *testing.T) {
	backend, _, ctx, _, userID := setupCardDAVTest(t)

	path, err := backend.CurrentUserPrincipal(ctx)
	if err != nil {
		t.Fatalf("CurrentUserPrincipal failed: %v", err)
	}
	expected := "/dav/principals/" + userID + "/"
	if path != expected {
		t.Errorf("Expected '%s', got '%s'", expected, path)
	}
}

func TestAddressBookHomeSetPath(t *testing.T) {
	backend, _, ctx, _, userID := setupCardDAVTest(t)

	path, err := backend.AddressBookHomeSetPath(ctx)
	if err != nil {
		t.Fatalf("AddressBookHomeSetPath failed: %v", err)
	}
	expected := "/dav/addressbooks/" + userID + "/"
	if path != expected {
		t.Errorf("Expected '%s', got '%s'", expected, path)
	}
}

func TestCreateAddressBookNotSupported(t *testing.T) {
	backend, _, ctx, _, _ := setupCardDAVTest(t)

	err := backend.CreateAddressBook(ctx, &carddav.AddressBook{})
	if err == nil {
		t.Error("Expected error for CreateAddressBook")
	}
}

func TestDeleteAddressBookNotSupported(t *testing.T) {
	backend, _, ctx, _, _ := setupCardDAVTest(t)

	err := backend.DeleteAddressBook(ctx, "/dav/addressbooks/x/y/")
	if err == nil {
		t.Error("Expected error for DeleteAddressBook")
	}
}

func TestCardDAVMergeRejectsStaleSourceAndTargetWrites(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCardDAVTest(t)
	target := createTestContact(t, db, vaultID, userID, "Alice", "Chen")
	source := createTestContact(t, db, vaultID, userID, "Alicia", "Chen")
	path := "/dav/addressbooks/" + userID + "/" + vaultID + "/" + target.ID + ".vcf"
	original, err := backend.GetAddressObject(ctx, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := services.NewContactService(db)
	req := dto.MergeContactsRequest{TargetContactID: target.ID, SourceContactIDs: []string{source.ID}, FieldChoices: map[string]string{"first_name": source.ID}}
	preview, err := svc.PreviewContactMerge(vaultID, userID, req)
	if err != nil {
		t.Fatal(err)
	}
	req.ReviewToken = preview.ReviewToken
	if _, err := svc.MergeContacts(vaultID, userID, req); err != nil {
		t.Fatal(err)
	}
	sourcePath := "/dav/addressbooks/" + userID + "/" + vaultID + "/" + source.ID + ".vcf"
	if _, err := backend.GetAddressObject(ctx, sourcePath, nil); err == nil {
		t.Fatal("deleted source remains in DAV")
	}
	if err := backend.DeleteAddressObject(ctx, sourcePath); err == nil {
		t.Fatal("stale delete unexpectedly succeeded")
	}
	if _, err := backend.PutAddressObject(ctx, sourcePath, original.Card, nil); err == nil {
		t.Error("stale source PUT recreated a duplicate")
	}
	options := &carddav.PutAddressObjectOptions{IfMatch: webdav.ConditionalMatch(`"` + original.ETag + `"`)}
	if _, err := backend.PutAddressObject(ctx, path, original.Card, options); err == nil {
		t.Error("stale target PUT overwrote merged profile")
	}
	var retained models.Contact
	if err := db.First(&retained, "id = ?", target.ID).Error; err != nil {
		t.Fatal(err)
	}
	if retained.FirstName == nil || *retained.FirstName != "Alicia" {
		t.Fatal("merged value lost to stale DAV write")
	}
	var count int64
	if err := db.Model(&models.Contact{}).Where("vault_id = ?", vaultID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("stale DAV write recreated duplicates: %d", count)
	}
	current, err := backend.GetAddressObject(ctx, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	options.IfMatch = webdav.ConditionalMatch(`"` + current.ETag + `"`)
	if _, err := backend.PutAddressObject(ctx, path, current.Card, options); err != nil {
		t.Fatalf("fresh DAV update rejected: %v", err)
	}
}

func TestCardDAVMergeRoundTripPreservesDatesAndReminderLinks(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCardDAVTest(t)
	target := createTestContact(t, db, vaultID, userID, "Alice", "Chen")
	source := createTestContact(t, db, vaultID, userID, "Alice", "Chen")
	year, month, day := 1990, 3, 2
	date := models.ContactImportantDate{ContactID: source.ID, Label: "Birthday from another source", Year: &year, Month: &month, Day: &day, DatePrecision: "full"}
	if err := db.Create(&date).Error; err != nil {
		t.Fatal(err)
	}
	reminder := models.ContactReminder{ContactID: source.ID, Label: "Remember", Type: "recurring_year", ImportantDateID: &date.ID}
	if err := db.Create(&reminder).Error; err != nil {
		t.Fatal(err)
	}
	var phoneType models.ContactInformationType
	if err := db.Where("type = ?", "phone").First(&phoneType).Error; err != nil {
		t.Fatal(err)
	}
	kind := "mobile"
	phone := models.ContactInformation{ContactID: source.ID, TypeID: phoneType.ID, Data: "+15550101010", Kind: &kind, Pref: true}
	address := models.Address{VaultID: vaultID, Line1: strPtrOrNil("Synthetic garden road"), Line2: strPtrOrNil("Apartment A")}
	for _, row := range []any{&phone, &address} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2025, 3, 2, 12, 0, 0, 0, time.UTC)
	addressLink := models.ContactAddress{ContactID: source.ID, AddressID: address.ID, DateFrom: &now}
	if err := db.Create(&addressLink).Error; err != nil {
		t.Fatal(err)
	}

	svc := services.NewContactService(db)
	req := dto.MergeContactsRequest{TargetContactID: target.ID, SourceContactIDs: []string{source.ID}}
	preview, err := svc.PreviewContactMerge(vaultID, userID, req)
	if err != nil {
		t.Fatal(err)
	}
	req.ReviewToken = preview.ReviewToken
	if _, err := svc.MergeContacts(vaultID, userID, req); err != nil {
		t.Fatal(err)
	}
	path := "/dav/addressbooks/" + userID + "/" + vaultID + "/" + target.ID + ".vcf"
	object, err := backend.GetAddressObject(ctx, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.PutAddressObject(ctx, path, object.Card, &carddav.PutAddressObjectOptions{IfMatch: webdav.ConditionalMatch(`"` + object.ETag + `"`)}); err != nil {
		t.Fatal(err)
	}
	if err := db.First(&date, date.ID).Error; err != nil {
		t.Fatalf("DAV round trip deleted a merged important date: %v", err)
	}
	if err := db.First(&reminder, reminder.ID).Error; err != nil {
		t.Fatal(err)
	}
	if date.ContactID != target.ID || date.Year == nil || *date.Year != year || reminder.ImportantDateID == nil || *reminder.ImportantDateID != date.ID {
		t.Fatal("merged date or reminder link changed")
	}
	if err := db.First(&phone, phone.ID).Error; err != nil {
		t.Fatal(err)
	}
	if phone.ContactID != target.ID || phone.Kind == nil || *phone.Kind != "mobile" || phone.Data != "+15550101010" {
		t.Fatal("typed phone metadata changed on roundtrip")
	}
	if err := db.First(&addressLink, addressLink.ID).Error; err != nil {
		t.Fatal(err)
	}
	if addressLink.ContactID != target.ID || addressLink.DateFrom == nil || !addressLink.DateFrom.Equal(now) {
		t.Fatal("address history changed on roundtrip")
	}
	if err := db.First(&address, address.ID).Error; err != nil {
		t.Fatal(err)
	}
	if address.Line2 == nil || *address.Line2 != "Apartment A" {
		t.Fatal("unrepresented address detail lost")
	}
	object.Card.SetValue(vcard.FieldBirthday, "2000-01-01")
	if _, err := backend.PutAddressObject(ctx, path, object.Card, nil); err != nil {
		t.Fatalf("adding a birthday beside a merged date failed: %v", err)
	}
	var birthday models.ContactImportantDate
	if err := db.Where("contact_id = ? AND label = ?", target.ID, "Birthdate").First(&birthday).Error; err != nil || birthday.Year == nil || *birthday.Year != 2000 {
		t.Fatalf("birthday not saved: %+v, %v", birthday, err)
	}
	if err := db.Model(&birthday).Update("calendar_type", "lunar").Error; err != nil {
		t.Fatal(err)
	}
	object.Card.SetValue(vcard.FieldBirthday, "2001-01-01")
	if _, err := backend.PutAddressObject(ctx, path, object.Card, nil); err == nil {
		t.Fatal("Gregorian DAV edit overwrote lunar birthday")
	}
	if err := db.First(&birthday, birthday.ID).Error; err != nil || birthday.Year == nil || *birthday.Year != 2000 {
		t.Fatalf("rejected edit changed birthday: %+v, %v", birthday, err)
	}
	if err := db.First(&date, date.ID).Error; err != nil {
		t.Fatal("rejected write removed date", err)
	}

}

func TestCardDAVPhoneMetadataSurvivesCreationAndEmailEdit(t *testing.T) {
	for _, version := range []string{"3.0", "4.0"} {
		t.Run(version, func(t *testing.T) {
			backend, db, ctx, vaultID, userID := setupCardDAVTest(t)
			card := vcard.Card{}
			card.SetValue(vcard.FieldVersion, version)
			card.SetName(&vcard.Name{GivenName: "Synthetic"})
			card.SetValue(vcard.FieldFormattedName, "Synthetic")
			card.Add(vcard.FieldTelephone, &vcard.Field{Value: "+15550101010", Params: vcard.Params{vcard.ParamType: []string{"CELL", "VOICE"}}})
			path := "/dav/addressbooks/" + userID + "/" + vaultID + "/synthetic-phone.vcf"
			object, err := backend.PutAddressObject(ctx, path, card, nil)
			if err != nil {
				t.Fatal(err)
			}
			var phone models.ContactInformation
			if err := db.Where("data = ?", "+15550101010").First(&phone).Error; err != nil || phone.Kind == nil || *phone.Kind != "mobile" || phone.Pref {
				t.Fatalf("new phone metadata lost: %+v, %v", phone, err)
			}
			path = "/dav/addressbooks/" + userID + "/" + vaultID + "/" + phone.ContactID + ".vcf"
			object.Card.SetValue(vcard.FieldEmail, "synthetic@example.test")
			if _, err := backend.PutAddressObject(ctx, path, object.Card, nil); err != nil {
				t.Fatalf("email edit blocked by typed phone: %v", err)
			}
			var saved models.ContactInformation
			if err := db.First(&saved, phone.ID).Error; err != nil || saved.Kind == nil || *saved.Kind != "mobile" || saved.Pref || saved.Data != phone.Data {
				t.Fatalf("email edit replaced phone: %+v, %v", saved, err)
			}
			var count int64
			if err := db.Model(&models.ContactInformation{}).Where("contact_id = ? AND data = ?", phone.ContactID, "synthetic@example.test").Count(&count).Error; err != nil || count != 1 {
				t.Fatalf("email not saved: %d, %v", count, err)
			}
		})
	}
}

func TestVCardBirthdaySyncReplacesLinkedLunarSchedule(t *testing.T) {
	for _, entry := range []string{"CardDAV", "subscription"} {
		t.Run(entry, func(t *testing.T) {
			b, db, ctx, vault, user := setupCardDAVTest(t)
			c := createTestContact(t, db, vault, user, "Alex", "Bell")
			var birthdate models.ContactImportantDateType
			if err := db.First(&birthdate, "vault_id = ? AND internal_type = ?", vault, "birthdate").Error; err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				advance := func(month time.Month, day int) {
					time.Sleep(time.Date(2026, month, day, 10, 0, 0, 0, time.UTC).Sub(time.Now()))
				}
				advance(time.January, 1)
				d, err := services.NewImportantDateService(db).Create(c.ID, vault, dto.CreateImportantDateRequest{
					ContactImportantDateTypeID: &birthdate.ID, Month: new(3), Day: new(2), RemindMe: new(true),
				})
				if err != nil {
					t.Fatal(err)
				}
				var r models.ContactReminder
				if err := db.First(&r, "important_date_id = ?", d.ID).Error; err != nil {
					t.Fatal(err)
				}
				const label = "Send a card"
				var originalYear *int
				if entry == "subscription" {
					originalYear = new(1990)
				}
				_, err = services.NewReminderService(db).Update(r.ID, c.ID, vault, dto.UpdateReminderRequest{
					Label: label, Type: r.Type, CalendarType: "lunar", OriginalDay: new(15), OriginalMonth: new(8), OriginalYear: originalYear,
					Audience: new(models.ReminderAudienceSelectedUsers), SelectedUserIDs: &[]string{user},
				})
				if err != nil {
					t.Fatal(err)
				}
				checkPending := func(want string) {
					t.Helper()
					var rows []models.ContactReminderScheduled
					if err := db.Where("contact_reminder_id = ? AND triggered_at IS NULL", r.ID).Find(&rows).Error; err != nil {
						t.Fatal(err)
					}
					if len(rows) != 1 || rows[0].ScheduledAt.UTC().Format(time.DateOnly) != want {
						t.Errorf("want a single pending %s, got %v", want, rows)
					}
				}
				checkPending("2026-09-25")
				path := "/dav/addressbooks/" + user + "/" + vault + "/" + c.ID + ".vcf"
				card, err := b.GetAddressObject(ctx, path, &carddav.AddressDataRequest{AllProp: true})
				if err != nil {
					t.Fatal(err)
				}
				bday := card.Card.Get(vcard.FieldBirthday)
				if bday == nil || bday.Value != "1604-03-02" || bday.Params.Get("X-APPLE-OMIT-YEAR") != "1604" {
					t.Fatalf("birthday: %v", bday)
				}
				bday.Value = "1604-04-05"
				if entry == "CardDAV" {
					_, err = b.PutAddressObject(ctx, path, card.Card, nil)
				} else {
					err = db.Transaction(func(tx *gorm.DB) error {
						_, _, err := services.NewVCardService(tx).UpsertContactFromVCard(tx, card.Card, vault, user, AccountIDFromContext(ctx), c.ID, "/contacts/alex.vcf", "birthday-edit", nil)
						return err
					})
				}
				if err != nil {
					t.Fatal(err)
				}
				var saved models.ContactReminder
				if err := db.Preload("SelectedUsers").First(&saved, r.ID).Error; err != nil {
					t.Fatal(err)
				}
				if saved.ImportantDateID == nil || *saved.ImportantDateID != d.ID || saved.Label != label || saved.Type != r.Type ||
					saved.Audience != models.ReminderAudienceSelectedUsers || len(saved.SelectedUsers) != 1 || saved.SelectedUsers[0].UserID != user {
					t.Fatalf("sync replaced linked reminder settings: %+v", saved)
				}
				if saved.CalendarType != "gregorian" || saved.OriginalYear != nil || saved.OriginalMonth != nil || saved.OriginalDay != nil ||
					saved.Year != nil || saved.Month == nil || *saved.Month != 4 || saved.Day == nil || *saved.Day != 5 {
					t.Errorf("wrong source calendar: %+v", saved)
				}
				checkPending("2026-04-05")
				scheduler := services.NewReminderSchedulerService(db, &services.NoopMailer{}, nil)
				for _, scan := range []struct {
					month time.Month
					day   int
				}{{time.April, 5}, {time.September, 25}} {
					advance(scan.month, scan.day)
					scheduler.ProcessDueReminders()
					var sent []models.UserNotificationSent
					if err := db.Find(&sent).Error; err != nil {
						t.Fatal(err)
					}
					if len(sent) != 1 || sent[0].Error != nil || sent[0].SentAt.UTC().Format(time.DateOnly) != "2026-04-05" {
						t.Errorf("deliveries through %s: %v", scan.month, sent)
					}
					checkPending("2027-04-05")
				}
			})
		})
	}
}

// A gateway can still be holding a browser request when the birthday is
// rescheduled via a device or a pull. Both paths edit the same reminder.
func TestCardDAVBirthdayBeforeDelayedEditor(t *testing.T) {
	for _, entry := range []string{"device", "subscription"} {
		t.Run(entry, func(t *testing.T) {
			b, db, ctx, vault, user := setupCardDAVTest(t)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			c := createTestContact(t, db, vault, user, "Cedar", "Tree")
			var birth models.ContactImportantDateType
			check(db.First(&birth, "vault_id = ? AND internal_type = ?", vault, "birthdate").Error)
			dates := services.NewImportantDateService(db)
			d, err := dates.Create(c.ID, vault, dto.CreateImportantDateRequest{ContactImportantDateTypeID: &birth.ID, Month: new(1), Day: new(1), RemindMe: new(true)})
			check(err)
			old, err := services.NewContactService(db).PrepareContactEdit(c.ID, vault, user, dto.PrepareProfileSubmissionRequest{Kind: "date", TargetID: d.ID})
			check(err)
			path := "/dav/addressbooks/" + user + "/" + vault + "/" + c.ID + ".vcf"
			obj, err := b.GetAddressObject(ctx, path, &carddav.AddressDataRequest{AllProp: true})
			check(err)
			obj.Card.Get(vcard.FieldBirthday).Value = "1604-01-03"
			if entry == "device" {
				_, err = b.PutAddressObject(ctx, path, obj.Card, nil)
			} else {
				err = db.Transaction(func(tx *gorm.DB) error {
					_, _, err := services.NewVCardService(tx).UpsertContactFromVCard(tx, obj.Card, vault, user, AccountIDFromContext(ctx), c.ID, "/contacts/cedar.vcf", "rescheduled", nil)
					return err
				})
			}
			check(err)
			_, err = dates.Update(d.ID, c.ID, vault, dto.UpdateImportantDateRequest{SubmissionID: old.SubmissionID, SubmissionUserID: user, ContactImportantDateTypeID: &birth.ID, Month: new(1), Day: new(2), RemindMe: new(true)})
			if err != services.ErrProfileSubmissionConflict {
				t.Errorf("delayed editor: %v", err)
			}
			var pending []models.ContactReminderScheduled
			check(db.Where("triggered_at IS NULL").Find(&pending).Error)
			if len(pending) != 1 {
				t.Fatalf("expected a single schedule, got %d", len(pending))
			}
			if at := pending[0].ScheduledAt.UTC(); at.Month() != time.January || at.Day() != 3 {
				t.Fatalf("expected January 3, got %v", at)
			}
		})
	}
}

func TestCardDAVPeerAnniversaryProtection(t *testing.T) {
	backend, db, ctx, vault, user := setupCardDAVTest(t)
	peer := context.WithValue(ctx, cardDAVPublicationSource{}, "peer")
	person := createTestContact(t, db, vault, user, "Oak", "Branch")
	path := "/dav/addressbooks/" + user + "/" + vault + "/" + person.ID + ".vcf"
	dates := services.NewImportantDateService(db)
	date, err := dates.Create(person.ID, vault, dto.CreateImportantDateRequest{Label: "Anniversary", Month: new(5), Day: new(14), Year: new(2001), DatePrecision: "full", RemindMe: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	obj, err := backend.GetAddressObject(ctx, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	card := obj.Card
	if card.Value("X-ANNIVERSARY") != "2001-05-14" {
		t.Fatalf("expected v3 date, got %q", card.Value("X-ANNIVERSARY"))
	}
	card.SetValue("X-ANNIVERSARY", "2002-02-30")
	if _, err := backend.PutAddressObject(peer, path, card, nil); err == nil {
		t.Error("accepted invalid date")
	}
	card.SetValue("X-ANNIVERSARY", "2002-06-11")
	card.AddValue("ANNIVERSARY", "2011-03-02")
	if _, err := backend.PutAddressObject(peer, path, card, nil); err == nil {
		t.Error("accepted conflicting dates")
	}
	delete(card, "ANNIVERSARY")
	if _, err := backend.PutAddressObject(peer, path, card, nil); err != nil {
		t.Fatal(err)
	}
	var r models.ContactReminder
	if err := db.First(&r, "important_date_id=?", date.ID).Error; err != nil || r.Month == nil || *r.Month != 6 || r.Day == nil || *r.Day != 11 {
		t.Fatalf("linked reminder not updated: %v", err)
	}
	other, err := dates.Create(person.ID, vault, dto.CreateImportantDateRequest{Label: "Anniversary", Month: new(8), Day: new(17), Year: new(2003), DatePrecision: "full"})
	if err != nil {
		t.Fatal(err)
	}
	delete(card, "X-ANNIVERSARY")
	for range 2 {
		if _, err := backend.PutAddressObject(peer, path, card, nil); err == nil {
			t.Error("accepted ambiguous anniversary deletion")
		}
		var count int64
		if err := db.Model(&models.ContactImportantDate{}).Where("id IN ?", []uint{date.ID, other.ID}).Count(&count).Error; err != nil || count != 2 {
			t.Fatalf("ambiguous deletion left %d dates: %v", count, err)
		}
	}
	if err := dates.Delete(other.ID, person.ID, vault); err != nil {
		t.Fatal(err)
	}
	card.SetValue("X-ANNIVERSARY", "2002-06-11")
	if err := db.Model(&models.ContactImportantDate{}).Where("id=?", date.ID).Update("distant_uri", "calendar/event.ics").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := backend.PutAddressObject(peer, path, card, nil); err != nil {
		t.Fatal("protected echo", err)
	}
	card.SetValue("X-ANNIVERSARY", "2002-07-11")
	if _, err := backend.PutAddressObject(peer, path, card, nil); err == nil {
		t.Error("overwrote protected date")
	}
	delete(card, "X-ANNIVERSARY")
	if _, err := backend.PutAddressObject(ctx, path, card, nil); err != nil {
		t.Fatal("ordinary device omission", err)
	}
	if _, err := backend.PutAddressObject(peer, path, card, nil); err == nil {
		t.Error("removed protected date")
	}
	if _, err := services.NewCardDAVMemberSyncService(db).Update(vault, user, dto.UpdateCardDAVMemberSyncRequest{Match: "all", SyncFields: []string{"phone"}}); err != nil {
		t.Fatal(err)
	}
	card.SetValue("X-ANNIVERSARY", "2002-08-11")
	if _, err := backend.PutAddressObject(peer, path, card, nil); err == nil {
		t.Error("acknowledged excluded date")
	}
	delete(card, "X-ANNIVERSARY")
	if _, err := backend.PutAddressObject(peer, path, card, nil); err != nil {
		t.Fatal("excluded omission", err)
	}
	var kept models.ContactImportantDate
	if err := db.First(&kept, date.ID).Error; err != nil || kept.Month == nil || *kept.Month != 6 || kept.DistantURI == nil {
		t.Fatal("lost external anniversary", err)
	}
}
