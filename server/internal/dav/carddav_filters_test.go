package dav

import (
	"encoding/xml"
	"fmt"
	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav"
	"github.com/naiba/bonds/internal/models"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/emersion/go-webdav/carddav"
)

func TestCardDAVFiltersExcludeWithoutArchiving(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCardDAVTest(t)
	included := createTestContact(t, db, vaultID, userID, "Has", "Surname")
	excluded := createTestContact(t, db, vaultID, userID, "Name only", " ")
	if err := setMembersPresenceFilter(db, vaultID, "all", []string{"last_name"}); err != nil {
		t.Fatal(err)
	}
	book := fmt.Sprintf("/dav/addressbooks/%s/%s/", userID, vaultID)
	for name, read := range map[string]func() ([]carddav.AddressObject, error){
		"list": func() ([]carddav.AddressObject, error) { return backend.ListAddressObjects(ctx, book, nil) },
		"query": func() ([]carddav.AddressObject, error) {
			return backend.QueryAddressObjects(ctx, book, &carddav.AddressBookQuery{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			objects, err := read()
			if err != nil {
				t.Fatal(err)
			}
			if len(objects) != 1 || objects[0].Path != book+included.ID+".vcf" {
				t.Fatalf("expected only matching contact, got %+v", objects)
			}
		})
	}
	if _, err := backend.GetAddressObject(ctx, book+excluded.ID+".vcf", nil); err == nil {
		t.Error("GET exposed excluded contact")
	}
	if err := db.First(excluded, "id = ?", excluded.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !excluded.Listed || excluded.DeletedAt.Valid {
		t.Fatal("filter changed contact lifecycle")
	}
}

func TestCardDAVFilterPresenceAndCombinations(t *testing.T) {
	value, blank, phone, email := " value ", "\t \n", "phone", "email"
	populated := models.Contact{Listed: true, FirstName: &value, LastName: &value, Nickname: &value, JobPosition: &value,
		Company: &models.Company{Name: value}, Addresses: []models.Address{{City: &value}},
		ContactInformations: []models.ContactInformation{
			{Data: value, ContactInformationType: models.ContactInformationType{Type: &phone}},
			{Data: value, ContactInformationType: models.ContactInformationType{Type: &email}},
		},
	}
	empty := models.Contact{Listed: true, FirstName: &blank, LastName: &blank, Nickname: &blank, JobPosition: &blank, Company: &models.Company{Name: blank}, Addresses: []models.Address{{City: &blank}}, ContactInformations: []models.ContactInformation{{Data: blank, ContactInformationType: models.ContactInformationType{Type: &phone}}}}
	fields := []string{"phone", "email", "first_name", "last_name", "nickname", "organization", "job_title", "address"}
	for _, field := range fields {
		t.Run(field, func(t *testing.T) {
			filter := presenceSync("all", field)
			if !matchesCardDAVMemberSync(&populated, filter) {
				t.Error("populated field rejected")
			}
			if matchesCardDAVMemberSync(&empty, filter) {
				t.Error("blank field included")
			}
			if matchesCardDAVMemberSync(&models.Contact{Listed: true}, filter) {
				t.Error("missing field included")
			}
		})
	}
	filter := presenceSync("all", "phone", "last_name")
	partial := models.Contact{Listed: true, LastName: &value}
	if matchesCardDAVMemberSync(&partial, filter) {
		t.Error("all accepted partial match")
	}
	filter.Match = "any"
	if !matchesCardDAVMemberSync(&partial, filter) || matchesCardDAVMemberSync(&empty, filter) {
		t.Error("any semantics incorrect")
	}
	if !matchesCardDAVMemberSync(&empty, nil) || !matchesCardDAVMemberSync(&empty, &models.CardDAVMemberSync{Match: "all", SyncFields: []string{"phone"}}) {
		t.Error("default should include active contacts")
	}
	filter.Match = "unknown"
	if matchesCardDAVMemberSync(&populated, filter) {
		t.Error("unknown combinator widened the address book")
	}
	filter.Match = "any"
	populated.Listed = false
	if matchesCardDAVMemberSync(&populated, nil) || matchesCardDAVMemberSync(&populated, filter) {
		t.Error("archived contact included")
	}
}

// Label and field conditions combine under one all/any rule.
func TestCardDAVLabelAndFieldConditionCombinations(t *testing.T) {
	family, work, deleted := uint(1), uint(2), uint(99)
	surname, phone := "Surname", "phone"
	hasLabel := func(id *uint) models.CardDAVSyncCondition {
		return models.CardDAVSyncCondition{Type: models.CardDAVConditionHasLabel, LabelID: id}
	}
	lastNameFilled := models.CardDAVSyncCondition{Type: models.CardDAVConditionFieldFilled, Field: "last_name"}
	phoneFilled := models.CardDAVSyncCondition{Type: models.CardDAVConditionFieldFilled, Field: "phone"}
	familyWithSurname := models.Contact{Listed: true, LastName: &surname, Labels: []models.Label{{ID: family}}}
	familyOnly := models.Contact{Listed: true, Labels: []models.Label{{ID: family}}}
	workWithPhone := models.Contact{Listed: true, Labels: []models.Label{{ID: work}}, ContactInformations: []models.ContactInformation{{Data: "+1 555", ContactInformationType: models.ContactInformationType{Type: &phone}}}}
	unlabeled := models.Contact{Listed: true, LastName: &surname}
	cases := []struct {
		name       string
		sync       models.CardDAVMemberSync
		contact    models.Contact
		wantListed bool
	}{
		{"all label+field both met", models.CardDAVMemberSync{Match: "all", Conditions: []models.CardDAVSyncCondition{hasLabel(&family), lastNameFilled}}, familyWithSurname, true},
		{"all label+field only label", models.CardDAVMemberSync{Match: "all", Conditions: []models.CardDAVSyncCondition{hasLabel(&family), lastNameFilled}}, familyOnly, false},
		{"all label+field only field", models.CardDAVMemberSync{Match: "all", Conditions: []models.CardDAVSyncCondition{hasLabel(&family), lastNameFilled}}, unlabeled, false},
		{"all two labels one present", models.CardDAVMemberSync{Match: "all", Conditions: []models.CardDAVSyncCondition{hasLabel(&family), hasLabel(&work)}}, familyOnly, false},
		{"any two labels one present", models.CardDAVMemberSync{Match: "any", Conditions: []models.CardDAVSyncCondition{hasLabel(&family), hasLabel(&work)}}, workWithPhone, true},
		{"any label or field via field", models.CardDAVMemberSync{Match: "any", Conditions: []models.CardDAVSyncCondition{hasLabel(&work), lastNameFilled}}, unlabeled, true},
		{"any label or field via label", models.CardDAVMemberSync{Match: "any", Conditions: []models.CardDAVSyncCondition{hasLabel(&work), lastNameFilled}}, workWithPhone, true},
		{"any label or field neither", models.CardDAVMemberSync{Match: "any", Conditions: []models.CardDAVSyncCondition{hasLabel(&work), phoneFilled}}, familyOnly, false},
		{"deleted label matches nothing", models.CardDAVMemberSync{Match: "all", Conditions: []models.CardDAVSyncCondition{hasLabel(&deleted)}}, familyWithSurname, false},
		{"deleted label under any keeps other conditions", models.CardDAVMemberSync{Match: "any", Conditions: []models.CardDAVSyncCondition{hasLabel(&deleted), hasLabel(&family)}}, familyOnly, true},
		{"label condition without id", models.CardDAVMemberSync{Match: "any", Conditions: []models.CardDAVSyncCondition{hasLabel(nil)}}, familyOnly, false},
		{"unknown condition type", models.CardDAVMemberSync{Match: "any", Conditions: []models.CardDAVSyncCondition{{Type: "secret"}}}, familyWithSurname, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchesCardDAVMemberSync(&tc.contact, &tc.sync); got != tc.wantListed {
				t.Fatalf("matches = %v, want %v", got, tc.wantListed)
			}
		})
	}
}

func TestCardDAVFilterWritesAndRecovery(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCardDAVTest(t)
	contact := createTestContact(t, db, vaultID, userID, "Kept", "Surname")
	hidden := createTestContact(t, db, vaultID, userID, "Hidden", "")

	if err := setMembersPresenceFilter(db, vaultID, "all", []string{"last_name"}); err != nil {
		t.Fatal(err)
	}
	book := fmt.Sprintf("/dav/addressbooks/%s/%s/", userID, vaultID)
	card := vcard.Card{}
	card.SetValue(vcard.FieldVersion, "3.0")
	card.SetName(&vcard.Name{GivenName: "Changed"})
	assertStatus := func(err error, status int) {
		t.Helper()
		if err == nil || !strings.HasPrefix(err.Error(), webdav.NewHTTPError(status, nil).Error()+":") {
			t.Fatalf("expected HTTP %d, got %v", status, err)
		}
	}
	if _, err := backend.PutAddressObject(ctx, book+contact.ID+".vcf", card, nil); err != nil {
		assertStatus(err, 409)
	} else {
		t.Fatal("PUT removing required field succeeded")
	}
	var persisted models.Contact
	if err := db.First(&persisted, "id = ?", contact.ID).Error; err != nil {
		t.Fatal(err)
	}
	if ptrToStr(persisted.FirstName) != "Kept" || ptrToStr(persisted.LastName) != "Surname" {
		t.Fatal("rejected PUT changed contact")
	}
	var before, after int64
	if err := db.Model(&models.Contact{}).Count(&before).Error; err != nil {
		t.Fatal(err)
	}
	_, err := backend.PutAddressObject(ctx, book+"new-contact.vcf", card, nil)
	assertStatus(err, 409)
	if err := db.Model(&models.Contact{}).Count(&after).Error; err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatal("rejected create left a contact")
	}
	card.SetName(&vcard.Name{GivenName: "Changed", FamilyName: "Surname"})
	_, err = backend.PutAddressObject(ctx, book+hidden.ID+".vcf", card, nil)
	assertStatus(err, 404)
	assertStatus(backend.DeleteAddressObject(ctx, book+hidden.ID+".vcf"), 404)
	if _, err = backend.PutAddressObject(ctx, book+contact.ID+".vcf", card, nil); err != nil {
		t.Fatalf("matching update failed: %v", err)
	}
	created, err := backend.PutAddressObject(ctx, book+"new-matching-contact.vcf", card, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = backend.GetAddressObject(ctx, created.Path, nil); err != nil {
		t.Fatal("successful PUT was not readable", err)
	}
	if err = setMembersPresenceFilter(db, vaultID, "all", []string{}); err != nil {
		t.Fatal(err)
	}
	object, err := backend.GetAddressObject(ctx, book+hidden.ID+".vcf", nil)
	if err != nil {
		t.Fatal(err)
	}
	if object.Card.Value(vcard.FieldFormattedName) != "Hidden" {
		t.Fatal("hidden contact mutated by stale client")
	}
	if err = backend.DeleteAddressObject(ctx, created.Path); err != nil {
		t.Fatal("matching deletion failed", err)
	}
	if _, err = backend.GetAddressObject(ctx, created.Path, nil); err == nil {
		t.Fatal("deleted contact still readable")
	}
}

func TestCardDAVFilterHTTPMultigetAndPhoneData(t *testing.T) {
	e, db := setupDAVHTTPTestWithDB(t)
	userID, email, password := createDAVHTTPTestUser(t, db)
	vaultID, contactID := createDAVHTTPTestContact(t, db, userID, "Phone", "Contact")
	var vault models.Vault
	if err := db.First(&vault, "id = ?", vaultID).Error; err != nil {
		t.Fatal(err)
	}
	phoneType := models.ContactInformationType{AccountID: vault.AccountID, Type: strPtrOrNil("phone")}
	if err := db.Create(&phoneType).Error; err != nil {
		t.Fatal(err)
	}
	info := models.ContactInformation{ContactID: contactID, TypeID: phoneType.ID, Data: "  "}
	if err := db.Create(&info).Error; err != nil {
		t.Fatal(err)
	}
	if err := setMembersPresenceFilter(db, vaultID, "all", []string{"phone"}); err != nil {
		t.Fatal(err)
	}
	book := fmt.Sprintf("/dav/addressbooks/%s/%s/", userID, vaultID)
	href := book + contactID + ".vcf"
	report := `<C:addressbook-multiget xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><D:prop><D:getetag/><C:address-data/></D:prop><D:href>` + href + `</D:href></C:addressbook-multiget>`
	perform := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.SetBasicAuth(email, password)
		req.Header.Set("Content-Type", "application/xml")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	hidden := perform("REPORT", book, report)
	if hidden.Code != 207 {
		t.Fatalf("multiget failed: %d %s", hidden.Code, hidden.Body.String())
	}
	var multistatus struct {
		Responses []struct {
			Href   string `xml:"href"`
			Status string `xml:"status"`
		} `xml:"response"`
	}
	if err := xml.Unmarshal(hidden.Body.Bytes(), &multistatus); err != nil {
		t.Fatal(err)
	}
	if len(multistatus.Responses) != 1 || multistatus.Responses[0].Href != href || !strings.Contains(multistatus.Responses[0].Status, "404") {
		t.Fatalf("multiget exposed filtered contact: %s", hidden.Body.String())
	}
	if rec := perform("DELETE", href, ""); rec.Code != 404 {
		t.Fatalf("stale delete status %d", rec.Code)
	}
	if err := db.Model(&info).Update("data", "+12025550123").Error; err != nil {
		t.Fatal(err)
	}
	visible := perform("REPORT", book, report)
	var decoded cardDAVMultigetReport
	if err := xml.Unmarshal(visible.Body.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if visible.Code != 207 || len(decoded.Responses) != 1 || decoded.Responses[0].Propstat.Status != "HTTP/1.1 200 OK" || !strings.Contains(decoded.Responses[0].Propstat.Prop.AddressData, "+12025550123") {
		t.Fatalf("phone update did not restore visibility: %s", visible.Body.String())
	}
	if rec := perform("GET", href, ""); rec.Code != 200 {
		t.Fatalf("GET did not restore contact: %d", rec.Code)
	}
}
