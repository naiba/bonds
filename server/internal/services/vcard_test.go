package services

import (
	"strings"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
)

func setupVCardTest(t *testing.T) (*VCardService, string, string, string) {
	t.Helper()
	db := testutil.SetupTestDB(t)
	owner := createCalendarTestOwner(t, db, "vcard-test@example.com")
	vaultSvc := NewVaultService(db)
	vault, err := vaultSvc.CreateVault(owner.AccountID, owner.ID, dto.CreateVaultRequest{Name: "Test Vault"}, "en")
	if err != nil {
		t.Fatalf("CreateVault failed: %v", err)
	}

	contactSvc := NewContactService(db)
	contact, err := contactSvc.CreateContact(vault.ID, owner.ID, dto.CreateContactRequest{
		FirstName: "John",
		LastName:  "Doe",
		Nickname:  "JD",
	})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	return NewVCardService(db), contact.ID, vault.ID, owner.ID
}

func TestExportContact(t *testing.T) {
	svc, contactID, vaultID, _ := setupVCardTest(t)

	data, err := svc.ExportContact(contactID, vaultID)
	if err != nil {
		t.Fatalf("ExportContact failed: %v", err)
	}

	card := mustDecodeVCard(t, data)
	if got := card.Value(vcard.FieldVersion); got != "4.0" {
		t.Fatalf("expected VERSION 4.0, got %q", got)
	}
	if got := card.Kind(); got != vcard.KindIndividual {
		t.Fatalf("expected KIND individual, got %q", got)
	}
	if got := card.Value(vcard.FieldUID); got != contactID {
		t.Fatalf("expected UID %q, got %q", contactID, got)
	}
	if got := card.Value(vcard.FieldFormattedName); got != "John Doe" {
		t.Fatalf("expected FN John Doe, got %q", got)
	}
	if got := card.Value(vcard.FieldNickname); got != "JD" {
		t.Fatalf("expected nickname JD, got %q", got)
	}
}

func TestExportContactNotFound(t *testing.T) {
	svc, _, vaultID, _ := setupVCardTest(t)

	_, err := svc.ExportContact("nonexistent-id", vaultID)
	if err != ErrContactNotFound {
		t.Errorf("Expected ErrContactNotFound, got %v", err)
	}
}

func TestImportSingleVCard(t *testing.T) {
	svc, _, vaultID, userID := setupVCardTest(t)

	vcardData := "BEGIN:VCARD\r\nVERSION:3.0\r\nN:Smith;Jane;;;\r\nFN:Jane Smith\r\nNICKNAME:JS\r\nEND:VCARD\r\n"
	reader := strings.NewReader(vcardData)

	result, err := svc.ImportVCard(vaultID, userID, reader)
	if err != nil {
		t.Fatalf("ImportVCard failed: %v", err)
	}
	if result.ImportedCount != 1 {
		t.Errorf("Expected 1 imported, got %d", result.ImportedCount)
	}
	if len(result.Contacts) != 1 {
		t.Fatalf("Expected 1 contact, got %d", len(result.Contacts))
	}
	if result.Contacts[0].FirstName != "Jane" {
		t.Errorf("Expected first name 'Jane', got '%s'", result.Contacts[0].FirstName)
	}
	if result.Contacts[0].LastName != "Smith" {
		t.Errorf("Expected last name 'Smith', got '%s'", result.Contacts[0].LastName)
	}
	if result.Contacts[0].Nickname != "JS" {
		t.Errorf("Expected nickname 'JS', got '%s'", result.Contacts[0].Nickname)
	}
}

func TestImportMultipleVCards(t *testing.T) {
	svc, _, vaultID, userID := setupVCardTest(t)

	vcardData := "BEGIN:VCARD\r\nVERSION:3.0\r\nN:One;Contact;;;\r\nFN:Contact One\r\nEND:VCARD\r\n" +
		"BEGIN:VCARD\r\nVERSION:3.0\r\nN:Two;Contact;;;\r\nFN:Contact Two\r\nEND:VCARD\r\n" +
		"BEGIN:VCARD\r\nVERSION:3.0\r\nN:Three;Contact;;;\r\nFN:Contact Three\r\nEND:VCARD\r\n"
	reader := strings.NewReader(vcardData)

	result, err := svc.ImportVCard(vaultID, userID, reader)
	if err != nil {
		t.Fatalf("ImportVCard failed: %v", err)
	}
	if result.ImportedCount != 3 {
		t.Errorf("Expected 3 imported, got %d", result.ImportedCount)
	}
	if len(result.Contacts) != 3 {
		t.Errorf("Expected 3 contacts, got %d", len(result.Contacts))
	}
}

func TestExportVault(t *testing.T) {
	svc, _, vaultID, userID := setupVCardTest(t)

	contactSvc := NewContactService(svc.db)
	_, err := contactSvc.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Alice"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	data, err := svc.ExportVault(vaultID)
	if err != nil {
		t.Fatalf("ExportVault failed: %v", err)
	}

	vcardStr := string(data)
	count := strings.Count(vcardStr, "BEGIN:VCARD")
	if count != 2 {
		t.Errorf("Expected 2 vCards in vault export, got %d", count)
	}
}

func TestImportVCardWithContactInfo(t *testing.T) {
	svc, _, vaultID, userID := setupVCardTest(t)

	vcardData := "BEGIN:VCARD\r\nVERSION:3.0\r\nN:Doe;Jane;;;\r\nFN:Jane Doe\r\n" +
		"TEL;TYPE=VOICE:+1-555-1234\r\nTEL;TYPE=VOICE:+1-555-5678\r\n" +
		"EMAIL;TYPE=INTERNET:jane@example.com\r\n" +
		"END:VCARD\r\n"

	result, err := svc.ImportVCard(vaultID, userID, strings.NewReader(vcardData))
	if err != nil {
		t.Fatalf("ImportVCard failed: %v", err)
	}
	if result.ImportedCount != 1 {
		t.Fatalf("Expected 1 imported, got %d", result.ImportedCount)
	}

	contactID := result.Contacts[0].ID

	var infos []models.ContactInformation
	svc.db.Preload("ContactInformationType").Where("contact_id = ?", contactID).Find(&infos)

	phoneCount := 0
	emailCount := 0
	for _, info := range infos {
		typeName := ptrToStr(info.ContactInformationType.Type)
		switch typeName {
		case "phone":
			phoneCount++
			if info.Data != "+1-555-1234" && info.Data != "+1-555-5678" {
				t.Errorf("Unexpected phone: %s", info.Data)
			}
		case "email":
			emailCount++
			if info.Data != "jane@example.com" {
				t.Errorf("Expected email 'jane@example.com', got '%s'", info.Data)
			}
		}
	}
	if phoneCount != 2 {
		t.Errorf("Expected 2 phone records, got %d", phoneCount)
	}
	if emailCount != 1 {
		t.Errorf("Expected 1 email record, got %d", emailCount)
	}
}

func TestImportVCardWithAddress(t *testing.T) {
	svc, _, vaultID, userID := setupVCardTest(t)

	vcardData := "BEGIN:VCARD\r\nVERSION:3.0\r\nN:Doe;John;;;\r\nFN:John Doe\r\n" +
		"ADR;TYPE=HOME:;;123 Main St;Springfield;IL;62701;US\r\n" +
		"END:VCARD\r\n"

	result, err := svc.ImportVCard(vaultID, userID, strings.NewReader(vcardData))
	if err != nil {
		t.Fatalf("ImportVCard failed: %v", err)
	}
	if result.ImportedCount != 1 {
		t.Fatalf("Expected 1 imported, got %d", result.ImportedCount)
	}

	contactID := result.Contacts[0].ID

	var pivots []models.ContactAddress
	svc.db.Where("contact_id = ?", contactID).Find(&pivots)
	if len(pivots) != 1 {
		t.Fatalf("Expected 1 ContactAddress pivot, got %d", len(pivots))
	}

	var addr models.Address
	if err := svc.db.First(&addr, "id = ?", pivots[0].AddressID).Error; err != nil {
		t.Fatalf("Address not found: %v", err)
	}
	if ptrToStr(addr.Line1) != "123 Main St" {
		t.Errorf("Expected Line1 '123 Main St', got '%s'", ptrToStr(addr.Line1))
	}
	if ptrToStr(addr.City) != "Springfield" {
		t.Errorf("Expected City 'Springfield', got '%s'", ptrToStr(addr.City))
	}
	if ptrToStr(addr.Province) != "IL" {
		t.Errorf("Expected Province 'IL', got '%s'", ptrToStr(addr.Province))
	}
	if ptrToStr(addr.PostalCode) != "62701" {
		t.Errorf("Expected PostalCode '62701', got '%s'", ptrToStr(addr.PostalCode))
	}
	if ptrToStr(addr.Country) != "US" {
		t.Errorf("Expected Country 'US', got '%s'", ptrToStr(addr.Country))
	}
}

func TestImportVCardWithBirthday(t *testing.T) {
	svc, _, vaultID, userID := setupVCardTest(t)

	vcardData := "BEGIN:VCARD\r\nVERSION:3.0\r\nN:Doe;Jane;;;\r\nFN:Jane Doe\r\n" +
		"BDAY:1990-01-15\r\n" +
		"END:VCARD\r\n"

	result, err := svc.ImportVCard(vaultID, userID, strings.NewReader(vcardData))
	if err != nil {
		t.Fatalf("ImportVCard failed: %v", err)
	}
	if result.ImportedCount != 1 {
		t.Fatalf("Expected 1 imported, got %d", result.ImportedCount)
	}

	contactID := result.Contacts[0].ID

	var dates []models.ContactImportantDate
	svc.db.Where("contact_id = ?", contactID).Find(&dates)
	if len(dates) != 1 {
		t.Fatalf("Expected 1 important date, got %d", len(dates))
	}

	d := dates[0]
	if d.Label != "Birthdate" {
		t.Errorf("Expected label 'Birthdate', got '%s'", d.Label)
	}
	if d.Year == nil || *d.Year != 1990 {
		t.Errorf("Expected year 1990, got %v", d.Year)
	}
	if d.Month == nil || *d.Month != 1 {
		t.Errorf("Expected month 1, got %v", d.Month)
	}
	if d.Day == nil || *d.Day != 15 {
		t.Errorf("Expected day 15, got %v", d.Day)
	}
}

func TestImportVCardWithJobTitle(t *testing.T) {
	svc, _, vaultID, userID := setupVCardTest(t)

	vcardData := "BEGIN:VCARD\r\nVERSION:3.0\r\nN:Doe;Jane;;;\r\nFN:Jane Doe\r\n" +
		"TITLE:Software Engineer\r\n" +
		"END:VCARD\r\n"

	result, err := svc.ImportVCard(vaultID, userID, strings.NewReader(vcardData))
	if err != nil {
		t.Fatalf("ImportVCard failed: %v", err)
	}
	if result.ImportedCount != 1 {
		t.Fatalf("Expected 1 imported, got %d", result.ImportedCount)
	}

	if result.Contacts[0].JobPosition != "Software Engineer" {
		t.Errorf("Expected JobPosition 'Software Engineer', got '%s'", result.Contacts[0].JobPosition)
	}
}

func TestImportVCardSkipsBadCards(t *testing.T) {
	svc, _, vaultID, userID := setupVCardTest(t)

	vcardData := "BEGIN:VCARD\r\nVERSION:3.0\r\nN:Good;First;;;\r\nFN:First Good\r\nEND:VCARD\r\n" +
		"BEGIN:NOTAVCARD\r\nFN:Bad\r\nEND:NOTAVCARD\r\n" +
		"BEGIN:VCARD\r\nVERSION:3.0\r\nN:Good;Second;;;\r\nFN:Second Good\r\nEND:VCARD\r\n"

	result, err := svc.ImportVCard(vaultID, userID, strings.NewReader(vcardData))
	if err != nil {
		t.Fatalf("ImportVCard failed: %v", err)
	}
	if result.ImportedCount != 2 {
		t.Errorf("Expected 2 imported, got %d", result.ImportedCount)
	}
	if result.SkippedCount < 1 {
		t.Errorf("Expected at least 1 skipped, got %d", result.SkippedCount)
	}
	if len(result.Errors) < 1 {
		t.Errorf("Expected at least 1 error message, got %d", len(result.Errors))
	}
}

func TestExportContactWithContactInfo(t *testing.T) {
	svc, contactID, vaultID, _ := setupVCardTest(t)

	var vault models.Vault
	svc.db.First(&vault, "id = ?", vaultID)

	var phoneType models.ContactInformationType
	svc.db.Where("account_id = ? AND type = ?", vault.AccountID, "phone").First(&phoneType)

	var emailType models.ContactInformationType
	svc.db.Where("account_id = ? AND type = ?", vault.AccountID, "email").First(&emailType)

	var socialType models.ContactInformationType
	svc.db.Where("account_id = ? AND type = ?", vault.AccountID, "social").First(&socialType)

	svc.db.Create(&models.ContactInformation{ContactID: contactID, TypeID: phoneType.ID, Data: "+1-555-9999"})
	svc.db.Create(&models.ContactInformation{ContactID: contactID, TypeID: emailType.ID, Data: "john@example.com"})
	svc.db.Create(&models.ContactInformation{ContactID: contactID, TypeID: socialType.ID, Data: "https://twitter.com/john_doe"})

	var birthdateType models.ContactImportantDateType
	svc.db.Where("vault_id = ? AND internal_type = ?", vaultID, "birthdate").First(&birthdateType)
	svc.db.Create(&models.ContactImportantDate{
		ContactID:                  contactID,
		ContactImportantDateTypeID: &birthdateType.ID,
		Label:                      "Birthdate",
		Day:                        intPtr(15),
		Month:                      intPtr(1),
		Year:                       intPtr(1990),
	})

	addr := models.Address{VaultID: vaultID, Line1: strPtrOrNil("456 Oak Ave"), City: strPtrOrNil("Chicago"), Province: strPtrOrNil("IL"), PostalCode: strPtrOrNil("60601"), Country: strPtrOrNil("US")}
	svc.db.Create(&addr)
	svc.db.Create(&models.ContactAddress{ContactID: contactID, AddressID: addr.ID})

	photoURL := "https://example.com/avatar.jpg"
	svc.db.Create(&models.File{VaultID: vaultID, UUID: "photo-uuid", OriginalURL: &photoURL, MimeType: "image/jpeg", Name: "avatar.jpg", Type: "image", Size: 1234})
	var photo models.File
	svc.db.Where("uuid = ?", "photo-uuid").First(&photo)
	svc.db.Model(&models.Contact{}).Where("id = ?", contactID).Update("file_id", photo.ID)
	svc.db.Model(&models.Contact{}).Where("id = ?", contactID).Update("description", "Trusted friend")
	svc.db.Model(&models.Contact{}).Where("id = ?", contactID).Update("job_position", "Software Engineer")

	data, err := svc.ExportContact(contactID, vaultID)
	if err != nil {
		t.Fatalf("ExportContact failed: %v", err)
	}

	card := mustDecodeVCard(t, data)
	if got := card.Value(vcard.FieldVersion); got != "4.0" {
		t.Fatalf("expected VERSION 4.0, got %q", got)
	}
	if got := card.Kind(); got != vcard.KindIndividual {
		t.Fatalf("expected KIND individual, got %q", got)
	}
	if got := card.Value(vcard.FieldUID); got != contactID {
		t.Fatalf("expected UID %q, got %q", contactID, got)
	}
	if got := card.Value(vcard.FieldTitle); got != "Software Engineer" {
		t.Fatalf("expected TITLE Software Engineer, got %q", got)
	}
	if got := card.Value(vcard.FieldNote); got != "Trusted friend" {
		t.Fatalf("expected NOTE Trusted friend, got %q", got)
	}
	if got := card.Value(vcard.FieldBirthday); got != "1990-01-15" {
		t.Fatalf("expected BDAY 1990-01-15, got %q", got)
	}
	if got := card.Value(vcard.FieldFormattedName); got != "John Doe" {
		t.Fatalf("expected FN John Doe, got %q", got)
	}
	if got := card.Value(vcard.FieldNickname); got != "JD" {
		t.Fatalf("expected nickname JD, got %q", got)
	}
	if got := card.Value(vcard.FieldTelephone); got != "+1-555-9999" {
		t.Fatalf("expected phone +1-555-9999, got %q", got)
	}
	if got := card.Value(vcard.FieldEmail); got != "john@example.com" {
		t.Fatalf("expected email john@example.com, got %q", got)
	}
	if got := card.Value(vcard.FieldURL); got != "https://twitter.com/john_doe" {
		t.Fatalf("expected URL https://twitter.com/john_doe, got %q", got)
	}
	if got := card.Value(vcard.FieldIMPP); got != "https://twitter.com/john_doe" {
		t.Fatalf("expected IMPP https://twitter.com/john_doe, got %q", got)
	}
	socialFields := card["X-SOCIALPROFILE"]
	if len(socialFields) != 1 {
		t.Fatalf("expected one X-SOCIALPROFILE field, got %d", len(socialFields))
	}
	if got := socialFields[0].Value; got != "https://twitter.com/john_doe" {
		t.Fatalf("expected X-SOCIALPROFILE value https://twitter.com/john_doe, got %q", got)
	}
	if len(card[vcard.FieldPhoto]) != 1 {
		t.Fatalf("expected one PHOTO field, got %d", len(card[vcard.FieldPhoto]))
	}
	if got := card[vcard.FieldPhoto][0].Value; got != photoURL {
		t.Fatalf("expected PHOTO %q, got %q", photoURL, got)
	}
	if got := card[vcard.FieldPhoto][0].Params.Get(vcard.ParamMediaType); got != "image/jpeg" {
		t.Fatalf("expected PHOTO media type image/jpeg, got %q", got)
	}
	if len(card[vcard.FieldTelephone]) != 1 {
		t.Fatalf("expected one TEL field, got %d", len(card[vcard.FieldTelephone]))
	}
	if len(card[vcard.FieldEmail]) != 1 {
		t.Fatalf("expected one EMAIL field, got %d", len(card[vcard.FieldEmail]))
	}
	if len(card[vcard.FieldAddress]) != 1 {
		t.Fatalf("expected one ADR field, got %d", len(card[vcard.FieldAddress]))
	}
	address := card.Address()
	if address == nil {
		t.Fatal("expected preferred ADR field to be present")
	}
	if got := address.StreetAddress; got != "456 Oak Ave" {
		t.Fatalf("expected ADR street 456 Oak Ave, got %q", got)
	}
	if got := address.Locality; got != "Chicago" {
		t.Fatalf("expected ADR city Chicago, got %q", got)
	}
	if got := address.Region; got != "IL" {
		t.Fatalf("expected ADR region IL, got %q", got)
	}
	if got := address.PostalCode; got != "60601" {
		t.Fatalf("expected ADR postal code 60601, got %q", got)
	}
	if got := address.Country; got != "US" {
		t.Fatalf("expected ADR country US, got %q", got)
	}
}

func TestExportContactOrgAnniversaryAndTypes(t *testing.T) {
	svc, contactID, vaultID, _ := setupVCardTest(t)

	var vault models.Vault
	svc.db.First(&vault, "id = ?", vaultID)

	company := models.Company{VaultID: vaultID, Name: "Acme Corp"}
	svc.db.Create(&company)
	svc.db.Model(&models.Contact{}).Where("id = ?", contactID).Update("company_id", company.ID)

	var anniversaryType models.ContactImportantDateType
	svc.db.Where("vault_id = ? AND internal_type = ?", vaultID, "anniversary").First(&anniversaryType)
	svc.db.Create(&models.ContactImportantDate{
		ContactID:                  contactID,
		ContactImportantDateTypeID: &anniversaryType.ID,
		Label:                      "Anniversary",
		Day:                        intPtr(20),
		Month:                      intPtr(6),
		Year:                       intPtr(2015),
	})

	var phoneType models.ContactInformationType
	svc.db.Where("account_id = ? AND type = ?", vault.AccountID, "phone").First(&phoneType)
	var emailType models.ContactInformationType
	svc.db.Where("account_id = ? AND type = ?", vault.AccountID, "email").First(&emailType)

	svc.db.Create(&models.ContactInformation{ContactID: contactID, TypeID: phoneType.ID, Data: "+1-555-1111", Kind: strPtrOrNil("mobile")})
	svc.db.Create(&models.ContactInformation{ContactID: contactID, TypeID: emailType.ID, Data: "work@example.com", Kind: strPtrOrNil("work")})

	data, err := svc.ExportContact(contactID, vaultID)
	if err != nil {
		t.Fatalf("ExportContact failed: %v", err)
	}

	card := mustDecodeVCard(t, data)
	if got := card.Value(vcard.FieldOrganization); got != "Acme Corp" {
		t.Fatalf("expected ORG Acme Corp, got %q", got)
	}
	if got := card.Value(vcard.FieldAnniversary); got != "2015-06-20" {
		t.Fatalf("expected ANNIVERSARY 2015-06-20, got %q", got)
	}

	tel := card[vcard.FieldTelephone]
	if len(tel) != 1 {
		t.Fatalf("expected one TEL field, got %d", len(tel))
	}
	telTypes := tel[0].Params[vcard.ParamType]
	if !containsString(telTypes, vcard.TypeCell) || !containsString(telTypes, vcard.TypeVoice) {
		t.Fatalf("expected TEL TYPE to include cell and voice, got %v", telTypes)
	}

	email := card[vcard.FieldEmail]
	if len(email) != 1 {
		t.Fatalf("expected one EMAIL field, got %d", len(email))
	}
	if got := email[0].Params[vcard.ParamType]; !containsString(got, vcard.TypeWork) {
		t.Fatalf("expected EMAIL TYPE to include work, got %v", got)
	}
}

func containsString(values []string, target string) bool {
	for _, v := range values {
		if strings.EqualFold(v, target) {
			return true
		}
	}
	return false
}

func mustDecodeVCard(t *testing.T, data []byte) vcard.Card {
	t.Helper()
	card, err := vcard.NewDecoder(strings.NewReader(string(data))).Decode()
	if err != nil {
		t.Fatalf("decode vCard: %v", err)
	}
	return card
}

func TestImportVCardParameterLists(t *testing.T) {
	svc, _, vault, user := setupVCardTest(t)
	const first = "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Cedar\r\nitem.EMAIL;X-SOURCE=\"one\",\"two\":extra@example.org\r\nBDAY;X-SOURCE=\"north,south\",\r\n \"west\":19920412\r\nEND:VCARD\r\n"
	for _, invalid := range []bool{false, true} {
		data := first
		if invalid {
			data = strings.Replace(first, "north,south\",", "north,south,", 1)
		}
		result, err := svc.ImportVCard(vault, user, strings.NewReader(data+willowResource))
		if err != nil {
			t.Fatal(err)
		}
		if invalid {
			if result.ImportedCount != 1 || result.SkippedCount != 1 || result.Contacts[0].FirstName != "Willow" {
				t.Errorf("partial import: %+v", result)
			}
			continue
		}
		if result.ImportedCount != 2 || result.SkippedCount != 0 {
			t.Fatal(result)
		}
		card, err := svc.ExportContactToVCard(result.Contacts[0].ID, vault)
		if err != nil || len(card["EMAIL"]) != 1 || card.Value("EMAIL") != "extra@example.org" || strings.ReplaceAll(card.Value("BDAY"), "-", "") != "19920412" {
			t.Errorf("import lost data: %v %v", card, err)
		}
	}
}

func TestImportLegacySocialReferences(t *testing.T) {
	svc, _, vault, user := setupVCardTest(t)
	const link = "https://example.org/示例"
	const core = "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Willow\r\nN:;Willow;;;\r\nTEL:12345\r\nADR:;;Orchard;Lake;;;\r\n"
	const social = "IMPP;TYPE=other:" + link + "\r\nURL;TYPE=other:" + link + "\r\nX-SOCIALPROFILE;TYPE=other:" + link + "\r\n"
	const end = "END:VCARD\r\n"
	if _, err := vcard.NewDecoder(strings.NewReader(core + social + end)).Decode(); err == nil {
		t.Fatal("invalid replacement accepted")
	}
	got, err := svc.ImportVCard(vault, user, strings.NewReader(core+social+end))
	if err != nil || got.ImportedCount != 1 || got.SkippedCount != 0 || len(got.Contacts) != 1 {
		t.Fatalf("legacy import %+v %v", got, err)
	}
	data, err := svc.ExportContact(got.Contacts[0].ID, vault)
	if err != nil {
		t.Fatal(err)
	}
	card := mustDecodeVCard(t, data)
	if card.Value("FN") != "Willow" || !strings.Contains(card.Value("TEL"), "12345") || !strings.Contains(card.Value("ADR"), "Orchard") {
		t.Fatalf("lost core fields: %s", data)
	}
	// A lone optional, unparseable birthday is ignored by the importer.
	// A damaged transfer or competing values must roll back the entire batch.
	optional, err := svc.ImportVCard(vault, user, strings.NewReader(core+social+"BDAY:20260231\r\n"+end))
	if err != nil || optional.ImportedCount != 1 {
		t.Fatalf("optional birthday: %+v %v", optional, err)
	}
	unmatched, err := svc.ImportVCard(vault, user, strings.NewReader(core+"URL:"+link+"\r\n"+end))
	if err != nil || unmatched.ImportedCount != 0 || unmatched.SkippedCount != 1 {
		t.Fatalf("unmatched reference: %+v %v", unmatched, err)
	}
	for _, bad := range []string{"BDAY;ENCODING=QUOTED-PRINTABLE:=GG", "BDAY:19901214\r\nBDAY:20000415", "TEL;VALUE=uri:invalid"} {
		_, err = svc.ImportVCard(vault, user, strings.NewReader(core+end+core+social+bad+"\r\n"+end))
		if err == nil {
			t.Errorf("accepted %s", bad)
		}
		calendarRowCount(t, svc.db, &models.Contact{}, 3)
	}
}

func TestVCardPartialNameRoundTrip(t *testing.T) {
	svc, _, vault, user := setupVCardTest(t)
	for _, tc := range []struct{ n, fn, export, parts string }{
		{";;Middle;;", "Given Middle Family", "Given Middle Family", "Family;Given;Middle;;"},
		{";;Middle;;", "Middle Family", "Middle Family", "Family;;Middle;;"},
		{";;Middle;;", "Given Middle Middle Family", "Given Middle Middle Family", "Family;Given Middle;Middle;;"},
		{";;Middle;;", "Given Middleton", "Given Middleton Middle", ";Given Middleton;Middle;;"},
		{";;Blue Rose;Dr;II", "Dr June Blue Rose Green II", "Dr June Blue Rose Green II", "Green;June;Blue Rose;Dr;II"},
		{"Family;Middle;Middle;;", "Middle Family", "Middle Middle Family", "Family;Middle;Middle;;"},
	} {
		t.Run(tc.fn+tc.n, func(t *testing.T) {
			data := "BEGIN:VCARD\r\nVERSION:4.0\r\nN:" + tc.n + "\r\nFN:" + tc.fn + "\r\nEND:VCARD\r\n"
			result, err := svc.ImportVCard(vault, user, strings.NewReader(data))
			if err != nil || result.ImportedCount != 1 {
				t.Fatal("import", err)
			}
			for range 2 {
				wire, err := svc.ExportContact(result.Contacts[0].ID, vault)
				if err != nil {
					t.Fatal(err)
				}
				card := mustDecodeVCard(t, wire)
				t.Logf("FN=%q N=%q", card.Value("FN"), card.Value("N"))
				if card.Value("FN") != tc.export || card.Value("N") != tc.parts {
					t.Fatalf("want FN=%q N=%q", tc.export, tc.parts)
				}
				result, err = svc.ImportVCard(vault, user, strings.NewReader(string(wire)))
				if err != nil || result.ImportedCount != 1 {
					t.Fatal("reimport", err)
				}
			}
		})
	}
}
