package dav

import (
	"fmt"
	"strings"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
)

func TestCardDAVLabelFilterFollowsContactLabels(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCardDAVTest(t)
	label, err := services.NewVaultLabelService(db).Create(vaultID, dto.CreateLabelRequest{Name: "Phone Sync"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := services.NewVaultLabelService(db).Create(vaultID, dto.CreateLabelRequest{Name: "Work"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := services.NewVaultSettingsService(db).Update(vaultID, dto.UpdateVaultSettingsRequest{Name: "Family", CardDAVFilter: &models.CardDAVFilter{LabelID: &label.ID}}); err != nil {
		t.Fatal(err)
	}
	book := fmt.Sprintf("/dav/addressbooks/%s/%s/", userID, vaultID)
	tagged := createTestContact(t, db, vaultID, userID, "Tagged", "Person")
	untagged := createTestContact(t, db, vaultID, userID, "Other", "Person")
	labels := services.NewContactLabelService(db)
	pivot, err := labels.Add(tagged.ID, vaultID, dto.AddContactLabelRequest{LabelID: label.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := labels.Add(untagged.ID, vaultID, dto.AddContactLabelRequest{LabelID: other.ID}); err != nil {
		t.Fatal(err)
	}
	paths := func() []string {
		t.Helper()
		objects, err := backend.ListAddressObjects(ctx, book, nil)
		if err != nil {
			t.Fatal(err)
		}
		var result []string
		for _, object := range objects {
			result = append(result, object.Path)
		}
		return result
	}
	if got := paths(); len(got) != 1 || got[0] != book+tagged.ID+".vcf" {
		t.Fatalf("label filter listed %v", got)
	}
	if _, err := backend.GetAddressObject(ctx, book+untagged.ID+".vcf", nil); err == nil {
		t.Fatal("GET exposed contact without the filter label")
	}
	card := vcard.Card{}
	card.SetValue(vcard.FieldVersion, "3.0")
	card.SetName(&vcard.Name{GivenName: "Stale", FamilyName: "Write"})
	if _, err := backend.PutAddressObject(ctx, book+untagged.ID+".vcf", card, nil); err == nil || !strings.HasPrefix(err.Error(), webdav.NewHTTPError(404, nil).Error()) {
		t.Fatalf("PUT to untagged contact: %v", err)
	}

	if err := labels.Remove(tagged.ID, vaultID, pivot.ID); err != nil {
		t.Fatal(err)
	}
	if got := paths(); len(got) != 0 {
		t.Fatalf("removing the label kept contact in address book: %v", got)
	}
	var kept models.Contact
	if err := db.First(&kept, "id = ?", tagged.ID).Error; err != nil || !kept.Listed || ptrToStr(kept.FirstName) != "Tagged" {
		t.Fatalf("removing the label changed the Bonds contact: %+v %v", kept, err)
	}
	if _, err := labels.Add(untagged.ID, vaultID, dto.AddContactLabelRequest{LabelID: label.ID}); err != nil {
		t.Fatal(err)
	}
	if got := paths(); len(got) != 1 || got[0] != book+untagged.ID+".vcf" {
		t.Fatalf("adding the label did not publish contact: %v", got)
	}

	// Deleting the label must not widen the restricted book to the whole vault.
	if err := services.NewVaultLabelService(db).Delete(label.ID, vaultID); err != nil {
		t.Fatal(err)
	}
	if got := paths(); len(got) != 0 {
		t.Fatalf("deleted filter label exposed contacts: %v", got)
	}
	var before, after int64
	db.Model(&models.Contact{}).Count(&before)
	_, err = backend.PutAddressObject(ctx, book+"created-after-label-deletion.vcf", card, nil)
	if err == nil || !strings.HasPrefix(err.Error(), webdav.NewHTTPError(409, nil).Error()) {
		t.Fatalf("create with deleted filter label: %v", err)
	}
	db.Model(&models.Contact{}).Count(&after)
	if before != after {
		t.Fatal("rejected create left a contact behind")
	}
}

func TestCardDAVSyncFieldsProjectAndPreserveHiddenData(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCardDAVTest(t)
	label, err := services.NewVaultLabelService(db).Create(vaultID, dto.CreateLabelRequest{Name: "Phone Sync"})
	if err != nil {
		t.Fatal(err)
	}
	book := fmt.Sprintf("/dav/addressbooks/%s/%s/", userID, vaultID)

	// Create a full CRM record before restricting the book.
	full := vcard.Card{}
	full.SetValue(vcard.FieldVersion, "3.0")
	full.SetName(&vcard.Name{GivenName: "Ada", FamilyName: "Lovelace"})
	full.SetValue(vcard.FieldNickname, "Countess")
	full.SetValue(vcard.FieldBirthday, "1815-12-10")
	full.Add(vcard.FieldTelephone, &vcard.Field{Value: "+44 20 7946 0000", Params: vcard.Params{vcard.ParamType: {"cell"}}})
	full.Add(vcard.FieldEmail, &vcard.Field{Value: "ada@example.com"})
	full.SetValue(vcard.FieldOrganization, "Analytical Engines")
	full.AddAddress(&vcard.Address{StreetAddress: "1 Old Street", Locality: "London", Country: "UK"})
	created, err := backend.PutAddressObject(ctx, book+"ada.vcf", full, nil)
	if err != nil {
		t.Fatal(err)
	}
	contactID := strings.TrimSuffix(strings.TrimPrefix(created.Path, book), ".vcf")
	note := "Private CRM note"
	if err := db.Model(&models.Contact{}).Where("id = ?", contactID).Update("description", note).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := services.NewContactLabelService(db).Add(contactID, vaultID, dto.AddContactLabelRequest{LabelID: label.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := services.NewVaultSettingsService(db).Update(vaultID, dto.UpdateVaultSettingsRequest{Name: "Family", CardDAVFilter: &models.CardDAVFilter{
		LabelID: &label.ID, SyncFields: []string{"birthday", "address"},
	}}); err != nil {
		t.Fatal(err)
	}

	assertProjected := func(card vcard.Card) {
		t.Helper()
		for _, hidden := range []string{vcard.FieldTelephone, vcard.FieldEmail, vcard.FieldNickname, vcard.FieldOrganization, vcard.FieldNote} {
			if len(card[hidden]) != 0 {
				t.Fatalf("excluded %s exposed: %v", hidden, card[hidden])
			}
		}
		if card.Value(vcard.FieldFormattedName) != "Ada Lovelace" || card.Value(vcard.FieldUID) != contactID || card.Value(vcard.FieldBirthday) == "" || len(card.Addresses()) != 1 {
			t.Fatalf("selected fields missing: %v", card)
		}
	}
	object, err := backend.GetAddressObject(ctx, created.Path, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertProjected(object.Card)
	v4, err := backend.GetAddressObject(ctx, created.Path, &carddav.AddressDataRequest{Version: "4.0", AllProp: true})
	if err != nil {
		t.Fatal(err)
	}
	assertProjected(v4.Card)
	if v4.ETag != object.ETag {
		t.Fatal("v4 projection changed the resource ETag")
	}

	if err := db.Model(&models.Contact{}).Where("id = ?", contactID).Update("description", "Another private note").Error; err != nil {
		t.Fatal(err)
	}
	object, err = backend.GetAddressObject(ctx, created.Path, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertProjected(object.Card)

	// The device edits only what it sees: the address. Excluded fields are
	// absent from its card and must survive the full replacement PUT.
	edited := vcard.Card{}
	for name, fields := range object.Card {
		edited[name] = fields
	}
	delete(edited, vcard.FieldAddress)
	edited.AddAddress(&vcard.Address{StreetAddress: "12 St James's Square", Locality: "London", Country: "UK"})
	updated, err := backend.PutAddressObject(ctx, created.Path, edited, &carddav.PutAddressObjectOptions{IfMatch: webdav.ConditionalMatch(`"` + object.ETag + `"`)})
	if err != nil {
		t.Fatal(err)
	}
	assertProjected(updated.Card)
	if updated.Card.Addresses()[0].StreetAddress != "12 St James's Square" {
		t.Fatalf("visible address edit not applied: %v", updated.Card.Addresses())
	}
	var stored models.Contact
	if err := preloadContactForCardDAV(db).First(&stored, "id = ?", contactID).Error; err != nil {
		t.Fatal(err)
	}
	storedCard := services.BuildContactVCard(&stored)
	if storedCard.Value(vcard.FieldTelephone) != "+44 20 7946 0000" || storedCard.Value(vcard.FieldEmail) != "ada@example.com" ||
		ptrToStr(stored.Nickname) != "Countess" || ptrToStr(stored.Description) != "Another private note" ||
		len(services.ContactVCardEmployments(&stored)) != 1 || len(stored.Addresses) != 1 || ptrToStr(stored.Addresses[0].Line1) != "12 St James's Square" {
		t.Fatalf("hidden fields were overwritten by the device: %v", storedCard)
	}

	// Removing a visible field on the device still deletes it in Bonds.
	delete(edited, vcard.FieldBirthday)
	if _, err := backend.PutAddressObject(ctx, created.Path, edited, nil); err != nil {
		t.Fatal(err)
	}
	if err := preloadContactForCardDAV(db).First(&stored, "id = ?", contactID).Error; err != nil {
		t.Fatal(err)
	}
	if services.BuildContactVCard(&stored).Value(vcard.FieldBirthday) != "" || ptrToStr(stored.Nickname) != "Countess" {
		t.Fatal("visible birthday removal not applied or hidden nickname lost")
	}

	// New device contacts join the labelled book and import only visible fields.
	fresh := vcard.Card{}
	for name, fields := range full {
		fresh[name] = fields
	}
	fresh.SetName(&vcard.Name{GivenName: "Charles", FamilyName: "Babbage"})
	newObject, err := backend.PutAddressObject(ctx, book+"charles.vcf", fresh, nil)
	if err != nil {
		t.Fatal(err)
	}
	newID := strings.TrimSuffix(strings.TrimPrefix(newObject.Path, book), ".vcf")
	var newContact models.Contact
	if err := preloadContactForCardDAV(db).First(&newContact, "id = ?", newID).Error; err != nil {
		t.Fatal(err)
	}
	if len(newContact.Labels) != 1 || newContact.Labels[0].ID != label.ID {
		t.Fatalf("device-created contact not tagged: %+v", newContact.Labels)
	}
	if len(newContact.ContactInformations) != 0 || newContact.Nickname != nil || len(services.ContactVCardEmployments(&newContact)) != 0 || len(newContact.Addresses) != 1 {
		t.Fatalf("excluded fields imported on create: %+v", newContact)
	}
}
