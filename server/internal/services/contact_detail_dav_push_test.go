package services

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

type contactDetailPush struct {
	card       vcard.Card
	path, etag string
}

type contactDetailPushFixture struct {
	push                                       *DavPushService
	vaultID, userID, contactID, subscriptionID string
	received                                   chan contactDetailPush
}

// Contact information, addresses, important dates and avatars are stored
// outside the contacts row but are exported in the vCard. Their local writes
// must push the contact, or a bidirectional sync keeps the stale remote card.
func setupContactDetailPush(t *testing.T) *contactDetailPushFixture {
	t.Helper()
	push, clients, _, contacts, vaultID, userID, _ := setupDavPushTest(t)
	contact, err := contacts.CreateContact(vaultID, userID, dto.CreateContactRequest{FirstName: "Remote"})
	if err != nil {
		t.Fatal(err)
	}
	sub := createPushSubscription(t, clients, vaultID, userID, SyncWayBoth)
	f := &contactDetailPushFixture{push: push, vaultID: vaultID, userID: userID, contactID: contact.ID, subscriptionID: sub.ID, received: make(chan contactDetailPush, 16)}
	var sequence atomic.Int64
	push.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{putAddrObjFn: func(ctx context.Context, path string, card vcard.Card) (*carddav.AddressObject, error) {
		etag := fmt.Sprintf("detail-revision-%d", sequence.Add(1))
		f.received <- contactDetailPush{card: card, path: path, etag: etag}
		return &carddav.AddressObject{Path: path, ETag: etag}, nil
	}}})
	return f
}

// expectPush waits for one remote PUT and checks that its ETag was stored,
// so the next sync compares against the pushed revision.
func (f *contactDetailPushFixture) expectPush(t *testing.T, operation string) vcard.Card {
	t.Helper()
	select {
	case got := <-f.received:
		f.assertStoredPush(t, operation, f.contactID, got)
		return got.card
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not push the contact to the DAV subscription", operation)
		return nil
	}
}

// The client reports a PUT before the asynchronous worker commits its
// receipt. Wait for each contact before assertions or database teardown.
func (f *contactDetailPushFixture) assertStoredPush(t *testing.T, operation, contactID string, got contactDetailPush) {
	t.Helper()
	release := f.push.operationLocks.lock(contactID)
	defer release()
	var state models.ContactSubscriptionState
	if err := f.push.db.Where("contact_id = ? AND address_book_subscription_id = ?", contactID, f.subscriptionID).First(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state.DistantEtag != got.etag || state.DistantURI != got.path || state.PushLeaseUntil != nil || state.PendingCreate || state.PushRequested {
		t.Fatalf("%s: subscription state %+v does not match pushed revision %s %s", operation, state, got.path, got.etag)
	}
}

func (f *contactDetailPushFixture) expectNoPush(t *testing.T, operation string) {
	t.Helper()
	select {
	case got := <-f.received:
		t.Fatalf("%s pushed after a rejected change: %+v", operation, got.card)
	case <-time.After(100 * time.Millisecond):
	}
}

func cardFieldValues(card vcard.Card, field string) []string {
	var values []string
	for _, item := range card[field] {
		values = append(values, item.Value)
	}
	return values
}

func TestContactInformationChangesPushToDavSubscription(t *testing.T) {
	f := setupContactDetailPush(t)
	svc := NewContactInformationService(f.push.db)
	svc.SetDavPushService(f.push)
	var phoneType models.ContactInformationType
	if err := f.push.db.Where("type = ?", "phone").First(&phoneType).Error; err != nil {
		t.Fatal(err)
	}

	created, err := svc.Create(f.contactID, f.vaultID, dto.CreateContactInformationRequest{TypeID: phoneType.ID, Data: "+1 555 0100"})
	if err != nil {
		t.Fatal(err)
	}
	if got := cardFieldValues(f.expectPush(t, "create phone"), vcard.FieldTelephone); len(got) != 1 || got[0] != "+1 555 0100" {
		t.Fatalf("pushed TEL after create = %v", got)
	}

	if _, err := svc.Update(created.ID, f.contactID, f.vaultID, dto.UpdateContactInformationRequest{TypeID: phoneType.ID, Data: "+1 555 0199"}); err != nil {
		t.Fatal(err)
	}
	if got := cardFieldValues(f.expectPush(t, "update phone"), vcard.FieldTelephone); len(got) != 1 || got[0] != "+1 555 0199" {
		t.Fatalf("pushed TEL after update = %v", got)
	}

	if _, err := svc.Update(created.ID+100, f.contactID, f.vaultID, dto.UpdateContactInformationRequest{TypeID: phoneType.ID, Data: "ignored"}); err == nil {
		t.Fatal("expected update of a missing record to fail")
	}
	f.expectNoPush(t, "update missing phone")

	if err := svc.Delete(created.ID, f.contactID, f.vaultID); err != nil {
		t.Fatal(err)
	}
	if got := cardFieldValues(f.expectPush(t, "delete phone"), vcard.FieldTelephone); len(got) != 0 {
		t.Fatalf("pushed TEL after delete = %v", got)
	}
}

func TestAddressChangesPushToDavSubscription(t *testing.T) {
	f := setupContactDetailPush(t)
	svc := NewAddressService(f.push.db)
	svc.SetDavPushService(f.push)

	created, err := svc.Create(f.contactID, f.vaultID, dto.CreateAddressRequest{Line1: "1 Ring Road", City: "Vienna", Country: "AT"})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cardFieldValues(f.expectPush(t, "create address"), vcard.FieldAddress), "|"); !strings.Contains(got, "Vienna") {
		t.Fatalf("pushed ADR after create = %q", got)
	}

	if _, err := svc.Update(created.ID, f.contactID, f.vaultID, dto.UpdateAddressRequest{Line1: "2 Main Square", City: "Graz", Country: "AT"}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cardFieldValues(f.expectPush(t, "update address"), vcard.FieldAddress), "|"); !strings.Contains(got, "Graz") || strings.Contains(got, "Vienna") {
		t.Fatalf("pushed ADR after update = %q", got)
	}

	if err := svc.Delete(created.ID, f.contactID, f.vaultID); err != nil {
		t.Fatal(err)
	}
	if got := cardFieldValues(f.expectPush(t, "delete address"), vcard.FieldAddress); len(got) != 0 {
		t.Fatalf("pushed ADR after delete = %v", got)
	}
}

func TestImportantDateChangesPushToDavSubscription(t *testing.T) {
	f := setupContactDetailPush(t)
	svc := NewImportantDateService(f.push.db)
	svc.SetDavPushService(f.push)
	var birthdate models.ContactImportantDateType
	if err := f.push.db.Where("vault_id = ? AND internal_type = ?", f.vaultID, "birthdate").First(&birthdate).Error; err != nil {
		t.Fatal(err)
	}
	day, month, year, newDay := 15, 6, 1990, 16

	created, err := svc.Create(f.contactID, f.vaultID, dto.CreateImportantDateRequest{Label: "Birthday", Day: &day, Month: &month, Year: &year, ContactImportantDateTypeID: &birthdate.ID})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.expectPush(t, "create birthday").Value(vcard.FieldBirthday); got != "1990-06-15" {
		t.Fatalf("pushed BDAY after create = %q", got)
	}

	if _, err := svc.Update(created.ID, f.contactID, f.vaultID, dto.UpdateImportantDateRequest{Label: "Birthday", Day: &newDay, Month: &month, Year: &year, ContactImportantDateTypeID: &birthdate.ID}); err != nil {
		t.Fatal(err)
	}
	if got := f.expectPush(t, "update birthday").Value(vcard.FieldBirthday); got != "1990-06-16" {
		t.Fatalf("pushed BDAY after update = %q", got)
	}

	if err := svc.Delete(created.ID, f.contactID, f.vaultID); err != nil {
		t.Fatal(err)
	}
	if got := f.expectPush(t, "delete birthday").Value(vcard.FieldBirthday); got != "" {
		t.Fatalf("pushed BDAY after delete = %q", got)
	}
}

// Only URL avatars (for example pulled from CardDAV) are exported as PHOTO.
// Uploading or deleting an avatar replaces that PHOTO, so both must push.
func TestContactAvatarChangesPushToDavSubscription(t *testing.T) {
	f := setupContactDetailPush(t)
	files := NewVaultFileService(f.push.db, t.TempDir())
	files.SetDavPushService(f.push)
	const remotePhoto = "https://photos.example.com/remote.jpg"
	setRemoteAvatar := func() {
		t.Helper()
		file := models.File{VaultID: f.vaultID, UUID: fmt.Sprintf("remote-%d", time.Now().UnixNano()), Name: "remote.jpg", MimeType: "image/jpeg", Type: "avatar", OriginalURL: strPtrOrNil(remotePhoto)}
		if err := f.push.db.Create(&file).Error; err != nil {
			t.Fatal(err)
		}
		if err := f.push.db.Model(&models.Contact{}).Where("id = ?", f.contactID).Update("file_id", file.ID).Error; err != nil {
			t.Fatal(err)
		}
	}
	var avatar bytes.Buffer
	if err := png.Encode(&avatar, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}

	setRemoteAvatar()
	if _, err := files.UploadContactAvatar(f.contactID, f.vaultID, f.userID, "avatar.png", "image/png", int64(avatar.Len()), &avatar); err != nil {
		t.Fatal(err)
	}
	if got := f.expectPush(t, "upload avatar").Value(vcard.FieldPhoto); got == remotePhoto {
		t.Fatalf("pushed PHOTO after avatar upload still %q", got)
	}

	setRemoteAvatar()
	if _, err := files.DeleteContactAvatar(f.contactID, f.vaultID, f.userID); err != nil {
		t.Fatal(err)
	}
	if got := f.expectPush(t, "delete avatar").Value(vcard.FieldPhoto); got != "" {
		t.Fatalf("pushed PHOTO after avatar delete = %q", got)
	}

	if _, err := files.DeleteContactAvatar("missing-contact", f.vaultID, f.userID); err == nil {
		t.Fatal("expected deleting the avatar of a missing contact to fail")
	}
	f.expectNoPush(t, "delete missing avatar")
}

func TestSharedAddressUpdatePushesEveryLinkedContact(t *testing.T) {
	f := setupContactDetailPush(t)
	svc := NewAddressService(f.push.db)
	created, err := svc.Create(f.contactID, f.vaultID, dto.CreateAddressRequest{City: "Vienna"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewContactService(f.push.db).CreateContact(f.vaultID, f.userID, dto.CreateContactRequest{FirstName: "Housemate"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.push.db.Create(&models.ContactAddress{ContactID: other.ID, AddressID: created.ID}).Error; err != nil {
		t.Fatal(err)
	}
	svc.SetDavPushService(f.push)

	if _, err := svc.Update(created.ID, f.contactID, f.vaultID, dto.UpdateAddressRequest{City: "Graz"}); err != nil {
		t.Fatal(err)
	}
	pushed := map[string]string{}
	for range 2 {
		select {
		case got := <-f.received:
			id := got.card.Value(vcard.FieldUID)
			f.assertStoredPush(t, "update shared address", id, got)
			pushed[id] = strings.Join(cardFieldValues(got.card, vcard.FieldAddress), "|")
		case <-time.After(5 * time.Second):
			t.Fatalf("shared address update pushed only %v", pushed)
		}
	}
	for _, id := range []string{f.contactID, other.ID} {
		if !strings.Contains(pushed[id], "Graz") {
			t.Fatalf("contact %s pushed ADR %q, all pushes %v", id, pushed[id], pushed)
		}
	}
}

// Deleting the avatar file through the contact photo or vault file endpoints
// also clears contacts.file_id and must push the card without PHOTO.
func TestAvatarFileDeletionPushesToDavSubscription(t *testing.T) {
	f := setupContactDetailPush(t)
	files := NewVaultFileService(f.push.db, t.TempDir())
	files.SetDavPushService(f.push)
	createURLFile := func(fileType string, asAvatar bool) uint {
		t.Helper()
		file := models.File{VaultID: f.vaultID, UUID: fmt.Sprintf("remote-%d", time.Now().UnixNano()), Name: "remote.jpg", MimeType: "image/jpeg", Type: fileType, OriginalURL: strPtrOrNil("https://photos.example.com/remote.jpg"), UfileableID: &f.contactID}
		if err := f.push.db.Create(&file).Error; err != nil {
			t.Fatal(err)
		}
		if asAvatar {
			if err := f.push.db.Model(&models.Contact{}).Where("id = ?", f.contactID).Update("file_id", file.ID).Error; err != nil {
				t.Fatal(err)
			}
		}
		return file.ID
	}
	assertAvatarCleared := func(operation string) {
		t.Helper()
		if got := f.expectPush(t, operation).Value(vcard.FieldPhoto); got != "" {
			t.Fatalf("%s pushed PHOTO %q", operation, got)
		}
		var contact models.Contact
		if err := f.push.db.First(&contact, "id = ?", f.contactID).Error; err != nil {
			t.Fatal(err)
		}
		if contact.FileID != nil {
			t.Fatalf("%s kept file_id %d", operation, *contact.FileID)
		}
	}

	if err := files.DeleteContactPhoto(createURLFile("avatar", true), f.contactID, f.vaultID); err != nil {
		t.Fatal(err)
	}
	assertAvatarCleared("delete avatar via contact photo endpoint")

	if err := files.Delete(createURLFile("avatar", true), f.vaultID); err != nil {
		t.Fatal(err)
	}
	assertAvatarCleared("delete avatar via vault file endpoint")

	if err := files.ForceDeleteFile(createURLFile("avatar", true), f.vaultID); err != nil {
		t.Fatal(err)
	}
	assertAvatarCleared("force delete avatar file")

	if err := files.DeleteContactPhoto(createURLFile("photo", false), f.contactID, f.vaultID); err != nil {
		t.Fatal(err)
	}
	f.expectNoPush(t, "delete non-avatar photo")
}

func TestMonicaReimportSocialPublication(t *testing.T) {
	f := setupContactDetailPush(t)
	db := f.push.db
	if err := db.Model(&models.Contact{}).Where("id=?", f.contactID).Update("distant_uuid", "garden").Error; err != nil {
		t.Fatal(err)
	}
	f.push.PushContactChange(f.contactID, f.vaultID)
	f.expectPush(t, "initial contact")
	importer := NewMonicaImportService(db, "")
	importer.SetDavPushService(f.push)
	// A social profile can change the exported card without changing TEL
	// or EMAIL. Whitespace-only profiles are stored but never exported.
	load := func(data string, count int64) {
		t.Helper()
		input := fmt.Sprintf(`{"version":"1.0-preview.1","account":{"instance":{"contact_field_types":[{"uuid":"profile","properties":{"type":"social"}}]},"data":[{"type":"contacts","values":[{"uuid":"garden","data":[{"type":"contact_fields","values":[{"properties":{"type":"profile","data":%q}}]}]}]}]}}`, data)
		if r, err := importer.Import(f.vaultID, f.userID, []byte(input)); err != nil || len(r.Errors) != 0 || r.SkippedCount != 1 || r.ImportedContacts != 0 {
			t.Fatalf("reimport %+v %v", r, err)
		}
		var n int64
		if err := db.Model(&models.ContactInformation{}).Where("contact_id=?", f.contactID).Count(&n).Error; err != nil || n != count {
			t.Fatalf("contact information rows=%d err=%v", n, err)
		}
	}
	load(" ", 1)
	f.expectNoPush(t, "empty profile")
	load("elm", 2)
	if got := cardFieldValues(f.expectPush(t, "restored profile"), vcardFieldSocialProfile); len(got) != 1 || got[0] != "elm" {
		t.Fatalf("profiles %v", got)
	}
	load("elm", 2)
	f.expectNoPush(t, "replayed profile")
}
