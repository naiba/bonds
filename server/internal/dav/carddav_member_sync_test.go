package dav

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

// addCardDAVTestMember registers another user and adds them to the vault.
func addCardDAVTestMember(t *testing.T, db *gorm.DB, vaultID, email string, permission int) (string, string) {
	t.Helper()
	resp, err := services.NewAuthService(db, testutil.TestJWTConfig()).Register(dto.RegisterRequest{
		FirstName: "Member", LastName: email, Email: email, Password: "password123",
	}, "en")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.UserVault{VaultID: vaultID, UserID: resp.User.ID, Permission: permission}).Error; err != nil {
		t.Fatal(err)
	}
	return resp.User.ID, resp.User.AccountID
}

func TestCardDAVMemberSyncAppliesPerMember(t *testing.T) {
	backend, db, ownerCtx, vaultID, ownerID := setupCardDAVTest(t)
	partnerID, partnerAccountID := addCardDAVTestMember(t, db, vaultID, "partner@example.com", models.PermissionEditor)
	guestID, guestAccountID := addCardDAVTestMember(t, db, vaultID, "guest@example.com", models.PermissionViewer)
	partnerCtx := WithAccountID(WithUserID(ownerCtx, partnerID), partnerAccountID)
	guestCtx := WithAccountID(WithUserID(ownerCtx, guestID), guestAccountID)
	books := map[string]string{
		ownerID:   fmt.Sprintf("/dav/addressbooks/%s/%s/", ownerID, vaultID),
		partnerID: fmt.Sprintf("/dav/addressbooks/%s/%s/", partnerID, vaultID),
		guestID:   fmt.Sprintf("/dav/addressbooks/%s/%s/", guestID, vaultID),
	}

	labels := services.NewVaultLabelService(db)
	ownerLabel, err := labels.Create(vaultID, dto.CreateLabelRequest{Name: "Owner phone"})
	if err != nil {
		t.Fatal(err)
	}
	partnerLabel, err := labels.Create(vaultID, dto.CreateLabelRequest{Name: "Partner phone"})
	if err != nil {
		t.Fatal(err)
	}
	full := vcard.Card{}
	full.SetValue(vcard.FieldVersion, "3.0")
	full.SetName(&vcard.Name{GivenName: "Shared", FamilyName: "Friend"})
	full.SetValue(vcard.FieldNickname, "Buddy")
	full.Add(vcard.FieldTelephone, &vcard.Field{Value: "+1 555 0100", Params: vcard.Params{vcard.ParamType: {"cell"}}})
	full.Add(vcard.FieldEmail, &vcard.Field{Value: "shared@example.com"})
	sharedObject, err := backend.PutAddressObject(ownerCtx, books[ownerID]+"shared.vcf", full, nil)
	if err != nil {
		t.Fatal(err)
	}
	sharedID := sharedObject.Card.Value(vcard.FieldUID)
	ownerOnly := createTestContact(t, db, vaultID, ownerID, "Owner", "Only")
	contactLabels := services.NewContactLabelService(db)
	for _, assignment := range []struct {
		contactID string
		labelID   uint
	}{{sharedID, ownerLabel.ID}, {sharedID, partnerLabel.ID}, {ownerOnly.ID, ownerLabel.ID}} {
		if _, err := contactLabels.Add(assignment.contactID, vaultID, dto.AddContactLabelRequest{LabelID: assignment.labelID}); err != nil {
			t.Fatal(err)
		}
	}
	unconfigured, err := backend.GetAddressObject(guestCtx, books[guestID]+sharedID+".vcf", nil)
	if err != nil {
		t.Fatal(err)
	}

	sync := services.NewCardDAVMemberSyncService(db)
	if _, err := sync.Update(vaultID, ownerID, dto.UpdateCardDAVMemberSyncRequest{Match: "all", Conditions: hasLabelConditions(ownerLabel.ID), SyncFields: []string{"phone"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := sync.Update(vaultID, partnerID, dto.UpdateCardDAVMemberSyncRequest{Match: "all", Conditions: hasLabelConditions(partnerLabel.ID), SyncFields: []string{"email"}}); err != nil {
		t.Fatal(err)
	}

	listed := func(ctx context.Context, userID string) []string {
		t.Helper()
		objects, err := backend.ListAddressObjects(ctx, books[userID], nil)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, object := range objects {
			ids = append(ids, object.Card.Value(vcard.FieldUID))
		}
		return ids
	}
	if got := listed(ownerCtx, ownerID); len(got) != 2 {
		t.Fatalf("owner label book listed %v", got)
	}
	if got := listed(partnerCtx, partnerID); len(got) != 1 || got[0] != sharedID {
		t.Fatalf("partner label book listed %v", got)
	}
	if got := listed(guestCtx, guestID); len(got) != 2 {
		t.Fatalf("member without config lost contacts: %v", got)
	}
	if _, err := backend.GetAddressObject(partnerCtx, books[partnerID]+ownerOnly.ID+".vcf", nil); err == nil {
		t.Fatal("partner GET exposed a contact outside their label")
	}

	ownerCard, err := backend.GetAddressObject(ownerCtx, books[ownerID]+sharedID+".vcf", nil)
	if err != nil {
		t.Fatal(err)
	}
	partnerCard, err := backend.GetAddressObject(partnerCtx, books[partnerID]+sharedID+".vcf", nil)
	if err != nil {
		t.Fatal(err)
	}
	guestCard, err := backend.GetAddressObject(guestCtx, books[guestID]+sharedID+".vcf", nil)
	if err != nil {
		t.Fatal(err)
	}
	if ownerCard.Card.Value(vcard.FieldTelephone) == "" || ownerCard.Card.Value(vcard.FieldEmail) != "" || ownerCard.Card.Value(vcard.FieldNickname) != "" {
		t.Fatalf("owner projection wrong: %v", ownerCard.Card)
	}
	if partnerCard.Card.Value(vcard.FieldEmail) == "" || partnerCard.Card.Value(vcard.FieldTelephone) != "" {
		t.Fatalf("partner projection wrong: %v", partnerCard.Card)
	}
	if ownerCard.ETag == partnerCard.ETag || ownerCard.ETag == guestCard.ETag || partnerCard.ETag == guestCard.ETag {
		t.Fatal("different member projections share an ETag")
	}
	if guestCard.ETag != unconfigured.ETag || guestCard.Card.Value(vcard.FieldNickname) != "Buddy" ||
		guestCard.Card.Value(vcard.FieldTelephone) == "" || guestCard.Card.Value(vcard.FieldEmail) == "" {
		t.Fatalf("other members' configuration changed the unconfigured member's card: %v", guestCard.Card)
	}

	// The partner never received the phone number the owner synchronizes;
	// their full-replacement PUT must keep it and the nickname nobody else edits.
	edited := vcard.Card{}
	for name, fields := range partnerCard.Card {
		edited[name] = fields
	}
	delete(edited, vcard.FieldEmail)
	edited.Add(vcard.FieldEmail, &vcard.Field{Value: "renamed@example.com"})
	if _, err := backend.PutAddressObject(partnerCtx, books[partnerID]+sharedID+".vcf", edited, nil); err != nil {
		t.Fatal(err)
	}
	ownerAfter, err := backend.GetAddressObject(ownerCtx, books[ownerID]+sharedID+".vcf", nil)
	if err != nil {
		t.Fatal(err)
	}
	if ownerAfter.Card.Value(vcard.FieldTelephone) != "+1 555 0100" {
		t.Fatalf("partner PUT removed the owner's synchronized phone: %v", ownerAfter.Card)
	}
	guestAfter, err := backend.GetAddressObject(guestCtx, books[guestID]+sharedID+".vcf", nil)
	if err != nil {
		t.Fatal(err)
	}
	if guestAfter.Card.Value(vcard.FieldEmail) != "renamed@example.com" || guestAfter.Card.Value(vcard.FieldNickname) != "Buddy" {
		t.Fatalf("partner edit not applied or hidden nickname lost: %v", guestAfter.Card)
	}

	// Each member's new device contacts receive that member's own label.
	fresh := vcard.Card{}
	fresh.SetValue(vcard.FieldVersion, "3.0")
	fresh.SetName(&vcard.Name{GivenName: "Partner", FamilyName: "Device"})
	created, err := backend.PutAddressObject(partnerCtx, books[partnerID]+"partner-device.vcf", fresh, nil)
	if err != nil {
		t.Fatal(err)
	}
	var stored models.Contact
	if err := preloadContactForCardDAV(db).First(&stored, "id = ?", created.Card.Value(vcard.FieldUID)).Error; err != nil {
		t.Fatal(err)
	}
	if len(stored.Labels) != 1 || stored.Labels[0].ID != partnerLabel.ID {
		t.Fatalf("partner device contact labels: %+v", stored.Labels)
	}

	// A presence condition only narrows the member who chose it; there is no
	// vault-level filter any more that could narrow other members' books.
	presence := []models.CardDAVSyncCondition{{Type: models.CardDAVConditionFieldFilled, Field: "email"}}
	if _, err := sync.Update(vaultID, ownerID, dto.UpdateCardDAVMemberSyncRequest{Match: "all", Conditions: presence}); err != nil {
		t.Fatal(err)
	}
	if got := listed(ownerCtx, ownerID); len(got) != 1 || got[0] != sharedID {
		t.Fatalf("owner presence condition not applied: %v", got)
	}
	if got := listed(partnerCtx, partnerID); len(got) != 2 {
		t.Fatalf("owner presence condition changed partner book: %v", got)
	}
	if got := listed(guestCtx, guestID); len(got) != 3 {
		t.Fatalf("owner presence condition changed unconfigured member: %v", got)
	}
}

// Device-created contacts receive every label condition under "all" and the
// first one under "any", so they stay in the book that created them.
func TestCardDAVDeviceContactLabelsFollowConditionCombinator(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCardDAVTest(t)
	book := fmt.Sprintf("/dav/addressbooks/%s/%s/", userID, vaultID)
	labels := services.NewVaultLabelService(db)
	family, err := labels.Create(vaultID, dto.CreateLabelRequest{Name: "Family"})
	if err != nil {
		t.Fatal(err)
	}
	phone, err := labels.Create(vaultID, dto.CreateLabelRequest{Name: "Phone Sync"})
	if err != nil {
		t.Fatal(err)
	}
	conditions := append(hasLabelConditions(family.ID), hasLabelConditions(phone.ID)...)
	sync := services.NewCardDAVMemberSyncService(db)
	for _, tc := range []struct {
		match string
		want  []uint
	}{{"all", []uint{family.ID, phone.ID}}, {"any", []uint{family.ID}}} {
		t.Run(tc.match, func(t *testing.T) {
			if _, err := sync.Update(vaultID, userID, dto.UpdateCardDAVMemberSyncRequest{Match: tc.match, Conditions: conditions}); err != nil {
				t.Fatal(err)
			}
			card := vcard.Card{}
			card.SetValue(vcard.FieldVersion, "3.0")
			card.SetName(&vcard.Name{GivenName: "Device", FamilyName: tc.match})
			created, err := backend.PutAddressObject(ctx, book+"device-"+tc.match+".vcf", card, nil)
			if err != nil {
				t.Fatal(err)
			}
			var stored models.Contact
			if err := preloadContactForCardDAV(db).First(&stored, "id = ?", created.Card.Value(vcard.FieldUID)).Error; err != nil {
				t.Fatal(err)
			}
			var got []uint
			for _, label := range stored.Labels {
				got = append(got, label.ID)
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("labels %v, want %v", got, tc.want)
			}
		})
	}
}

// A label deleted after a member configured "any" conditions only counts as an
// unmet condition, on reads and on device creates alike: creates still succeed
// through the remaining conditions and are rejected only when the new contact
// matches none of them, without leaving a contact or child rows behind.
func TestCardDAVDeviceCreateIgnoresDeletedLabelUnderAny(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCardDAVTest(t)
	book := fmt.Sprintf("/dav/addressbooks/%s/%s/", userID, vaultID)
	labels := services.NewVaultLabelService(db)
	deleted, err := labels.Create(vaultID, dto.CreateLabelRequest{Name: "Removed later"})
	if err != nil {
		t.Fatal(err)
	}
	family, err := labels.Create(vaultID, dto.CreateLabelRequest{Name: "Family"})
	if err != nil {
		t.Fatal(err)
	}
	configure := func(conditions ...models.CardDAVSyncCondition) {
		t.Helper()
		sync := &models.CardDAVMemberSync{Match: "any", Conditions: conditions}
		if err := db.Model(&models.UserVault{}).Where("vault_id = ? AND user_id = ?", vaultID, userID).Select("CardDAVSync").Updates(&models.UserVault{CardDAVSync: sync}).Error; err != nil {
			t.Fatal(err)
		}
	}
	deletedCondition := hasLabelConditions(deleted.ID)[0]
	configure(deletedCondition, hasLabelConditions(family.ID)[0])
	if err := labels.Delete(deleted.ID, vaultID); err != nil {
		t.Fatal(err)
	}
	newCard := func(name, phone string) vcard.Card {
		card := vcard.Card{}
		card.SetValue(vcard.FieldVersion, "3.0")
		card.SetName(&vcard.Name{GivenName: name, FamilyName: "Device"})
		if phone != "" {
			card.Add(vcard.FieldTelephone, &vcard.Field{Value: phone, Params: vcard.Params{vcard.ParamType: {"cell"}}})
		}
		return card
	}
	storedLabels := func(object *carddav.AddressObject) []uint {
		t.Helper()
		var stored models.Contact
		if err := preloadContactForCardDAV(db).First(&stored, "id = ?", object.Card.Value(vcard.FieldUID)).Error; err != nil {
			t.Fatal(err)
		}
		var ids []uint
		for _, label := range stored.Labels {
			ids = append(ids, label.ID)
		}
		return ids
	}

	created, err := backend.PutAddressObject(ctx, book+"deleted-or-family.vcf", newCard("Family", ""), nil)
	if err != nil {
		t.Fatalf("any [deleted, Family] create rejected: %v", err)
	}
	if got := storedLabels(created); !slices.Equal(got, []uint{family.ID}) {
		t.Fatalf("any [deleted, Family] labels %v, want only Family", got)
	}
	if _, err := backend.GetAddressObject(ctx, created.Path, nil); err != nil {
		t.Fatalf("created contact not readable: %v", err)
	}

	configure(deletedCondition, models.CardDAVSyncCondition{Type: models.CardDAVConditionFieldFilled, Field: "phone"})
	withPhone, err := backend.PutAddressObject(ctx, book+"deleted-or-phone.vcf", newCard("Phone", "+1 555 0101"), nil)
	if err != nil {
		t.Fatalf("any [deleted, phone] create with phone rejected: %v", err)
	}
	if got := storedLabels(withPhone); len(got) != 0 {
		t.Fatalf("any [deleted, phone] attached labels %v", got)
	}

	counts := func() [4]int64 {
		var c [4]int64
		for i, model := range []any{&models.Contact{}, &models.ContactLabel{}, &models.ContactVaultUser{}, &models.ContactInformation{}} {
			if err := db.Model(model).Count(&c[i]).Error; err != nil {
				t.Fatal(err)
			}
		}
		return c
	}
	before := counts()
	_, err = backend.PutAddressObject(ctx, book+"deleted-or-phone-missing.vcf", newCard("NoPhone", ""), nil)
	if err == nil || !strings.HasPrefix(err.Error(), webdav.NewHTTPError(409, nil).Error()) {
		t.Fatalf("non-matching create: %v, want 409", err)
	}
	if after := counts(); after != before {
		t.Fatalf("rejected create left rows: before %v after %v", before, after)
	}
}
