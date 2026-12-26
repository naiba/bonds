package dav

import (
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
)

func TestCardDAVProfileBeforeDelayedEditor(t *testing.T) {
	for _, entry := range []string{"device", "subscription", "nochange", "partial", "control"} {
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
			old, err := services.NewContactService(db).PrepareContactEdit(c.ID, vault, user, dto.PrepareProfileSubmissionRequest{Kind: "profile"})
			check(err)
			path := "/dav/addressbooks/" + user + "/" + vault + "/" + c.ID + ".vcf"
			obj, err := b.GetAddressObject(ctx, path, &carddav.AddressDataRequest{AllProp: true})
			check(err)
			if entry == "partial" || entry == "control" {
				req := dto.UpdateContactRequest{ChangedFields: &[]string{"first_met_at"}, FirstMetAt: new(time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)), SubmissionID: old.SubmissionID}
				if entry == "control" {
					req.FirstName = "Cedar"
				}
				_, err = services.NewContactService(db).UpdateContact(c.ID, vault, user, req)
				var actual models.Contact
				check(db.First(&actual, "id=?", c.ID).Error)
				t.Logf("existing %s first met %v result %v", *actual.FirstName, actual.FirstMetAt, err)
				if err != nil || actual.FirstMetAt == nil || actual.FirstMetAt.Day() != 2 || *actual.FirstName != "Cedar" {
					t.Error("calendar-only partial save did not merge existing name")
				}
				return
			}
			if entry != "nochange" {
				obj.Card.SetName(&vcard.Name{GivenName: "Juniper", FamilyName: "Tree"})
				obj.Card.SetValue(vcard.FieldFormattedName, "Juniper Tree")
			}
			if entry == "device" {
				_, err = b.PutAddressObject(ctx, path, obj.Card, nil)
			} else {
				err = db.Transaction(func(tx *gorm.DB) error {
					_, _, err := services.NewVCardService(tx).UpsertContactFromVCard(tx, obj.Card, vault, user, AccountIDFromContext(ctx), c.ID, "/contacts/cedar.vcf", "rescheduled", nil)
					return err
				})
			}
			check(err)

			var current models.Contact
			check(db.First(&current, "id=?", c.ID).Error)
			t.Logf("committed CardDAV name %s", *current.FirstName)
			if entry != "nochange" && *current.FirstName != "Juniper" {
				t.Fatal("missing CardDAV change")
			}
			req := dto.UpdateContactRequest{FirstName: "Larch", LastName: "Tree", SubmissionID: old.SubmissionID, ChangedFields: &[]string{"first_name"}, ImportantDateChanges: &dto.ImportantDateChangesRequest{Update: []dto.UpdateImportantDateWithIDRequest{{ID: d.ID, ImportantDate: dto.UpdateImportantDateRequest{ContactImportantDateTypeID: &birth.ID, Month: new(1), Day: new(2), RemindMe: new(true)}}}}}
			_, err = services.NewContactService(db).UpdateContact(c.ID, vault, user, req)
			var final models.Contact
			check(db.First(&final, "id=?", c.ID).Error)
			var pending []models.ContactReminderScheduled
			check(db.Where("triggered_at IS NULL").Find(&pending).Error)
			if len(pending) != 1 {
				t.Fatalf("schedules %d", len(pending))
			}
			day := pending[0].ScheduledAt.UTC().Day()
			t.Logf("late result=%v name=%s scheduled=%v", err, *final.FirstName, pending[0].ScheduledAt)
			if entry == "nochange" {
				if err != nil || *final.FirstName != "Larch" || day != 2 {
					t.Error("unmodified profile incorrectly blocked")
				}
			} else if err != services.ErrProfileSubmissionConflict || *final.FirstName != "Juniper" || day != 1 {
				t.Error("late mixed update displaced a committed profile")
			}
		})
	}
}
