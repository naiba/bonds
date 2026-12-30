package services

import (
	"strings"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/database"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func TestVCardComponentEdits(t *testing.T) {
	svc, target, vault, user := setupVCardTest(t)
	const name = `N:Tree;Jane;Ann,Marie\,Jo;Dr,Prof;`
	const address = `ADR:;;East\,West,North;City,Center;;Z;UK`
	const single = `ADR:;;East\,West\,North;City,Center;;Z;UK`
	const body = "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Jane Tree\r\n" + name + "\r\n" + address + "\r\nEND:VCARD\r\n"
	check := func(id string, lines ...string) {
		t.Helper()
		wire, err := NewVCardService(svc.db).ExportContact(id, vault)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range lines {
			if !strings.Contains(string(wire), "\r\n"+line+"\r\n") {
				t.Fatalf("missing %q in %q", line, wire)
			}
		}
		t.Log(lines)
	}
	imported, err := svc.ImportVCard(vault, user, strings.NewReader(body))
	if err != nil || imported.ImportedCount != 1 {
		t.Fatal(imported, err)
	}
	id := imported.Contacts[0].ID
	check(id, name, address)
	profile := NewContactService(svc.db)
	fields := []string{"middle_name"}
	if _, err := profile.UpdateContact(id, vault, user, dto.UpdateContactRequest{ChangedFields: &fields, MiddleName: "New,Name"}); err != nil {
		t.Fatal(err)
	}
	var pivot models.ContactAddress
	if err := svc.db.Where("contact_id = ?", id).First(&pivot).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := NewAddressService(svc.db).Update(pivot.AddressID, id, vault, dto.UpdateAddressRequest{Line1: "East,West,North", City: "Town,Center", PostalCode: "Z", Country: "UK"}); err != nil {
		t.Fatal(err)
	}
	const edited = `ADR:;;East\,West,North;Town\,Center;;Z;UK`
	check(id, `N:Tree;Jane;New\,Name;Dr,Prof;`, edited)
	if _, err := profile.MergeContacts(vault, user, reviewedContactMerge(t, profile, vault, user, target, id)); err != nil {
		t.Fatal(err)
	}
	check(target, `N:Doe;John;New\,Name;Dr,Prof;`, edited)

	var owner models.User
	if err := svc.db.First(&owner, "id = ?", user).Error; err != nil {
		t.Fatal(err)
	}
	remote := ""
	apply := func(wire, tag, want string) {
		t.Helper()
		card, err := vcard.NewDecoder(strings.NewReader(wire)).Decode()
		if err != nil {
			t.Fatal(err)
		}
		var action string
		err = svc.db.Transaction(func(tx *gorm.DB) error {
			remote, action, err = svc.UpsertContactFromVCard(tx, card, vault, user, owner.AccountID, remote, "/remote/lists.vcf", tag, nil)
			return err
		})
		if err != nil || action != want {
			t.Fatal(action, err)
		}
	}
	apply(body, "initial", "created")
	check(remote, name, address)
	var shared models.ContactAddress
	if err := svc.db.Where("contact_id = ?", remote).First(&shared).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.db.Create(&models.ContactAddress{ContactID: target, AddressID: shared.AddressID}).Error; err != nil {
		t.Fatal(err)
	}
	const flat = `N:Tree;Jane;Ann\,Marie\,Jo;Dr\,Prof;`
	changed := strings.NewReplacer(name, flat, address, single).Replace(body)
	apply(changed, "replacement", "updated")
	apply(changed, "replacement", "skipped")
	check(remote, flat, single)
	check(target, address, edited)
	var restored models.ContactAddress
	if err := svc.db.First(&restored, shared.ID).Error; err != nil || restored.AddressID == shared.AddressID || restored.ContactID != remote {
		t.Fatalf("shared association %+v: %v", restored, err)
	}
}

func TestVCardListUpgrade(t *testing.T) {
	svc, id, vault, _ := setupVCardTest(t)
	db := svc.db
	if err := db.Model(&models.Contact{}).Where("id = ?", id).Update("middle_name", "Ann,Marie").Error; err != nil {
		t.Fatal(err)
	}
	addr := models.Address{VaultID: vault, Line1: strPtrOrNil("East,West")}
	if err := db.Create(&addr).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.ContactAddress{ContactID: id, AddressID: addr.ID}).Error; err != nil {
		t.Fatal(err)
	}
	// Reproduce the old schema on the isolated fixture. Its commas are
	// ordinary text, even after a second startup.
	for _, sql := range []string{"ALTER TABLE contacts DROP COLUMN name_lists", "ALTER TABLE addresses DROP COLUMN component_lists"} {
		if err := db.Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	if db.Dialector.Name() == "postgres" {
		// A real upgrade starts on fresh connections. Discard SELECT * plans
		// cached when seeding the fixture before the columns were dropped.
		pool, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		pool.SetMaxIdleConns(0)
		pool.SetMaxIdleConns(2)
	}
	for range 2 {
		if err := database.AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		wire, err := svc.ExportContact(id, vault)
		if err != nil || !strings.Contains(string(wire), `N:Doe;John;Ann\,Marie;;`) || !strings.Contains(string(wire), `ADR:;;East\,West;;;;`) {
			t.Fatalf("upgrade: %s %v", wire, err)
		}
	}
}
