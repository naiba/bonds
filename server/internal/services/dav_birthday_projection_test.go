package services

import (
	"context"
	"testing"
	"time"

	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

// These edits are real local changes, but none adds a BDAY to the card.
// Pull the same revision twice: a mistaken rejection survives the checkpoint.
func TestDavUnexportedBirthday(t *testing.T) {
	for _, mode := range []string{"create", "month", "delete", "reclassify", "profile", "complete", "reduce"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			check := func(err error) { t.Helper(); checkDavPublication(t, err) }
			svc := NewContactService(db)
			c, err := svc.CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Local"})
			check(err)
			var birth models.ContactImportantDateType
			check(db.First(&birth, "vault_id=? AND internal_type=?", vault, "birthdate").Error)
			dates := NewImportantDateService(db)
			req := dto.CreateImportantDateRequest{ContactImportantDateTypeID: &birth.ID, Label: "Known year", Year: new(1990), DatePrecision: "year"}
			full := req
			full.DatePrecision, full.Month, full.Day = "full", new(2), new(10)
			var date *dto.ImportantDateResponse
			if mode != "create" {
				initial := req
				if mode == "reduce" {
					initial = full
				}
				date, err = dates.Create(c.ID, vault, initial)
				check(err)
			}
			book := createPushSubscription(t, books, vault, user, SyncWayPull)
			_, err = books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
			check(err)
			check(books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("start"), time.Now()))
			const path = "/people/person.vcf"
			check(upsertContactSubscriptionState(db, c.ID, book.ID, path, "old"))
			req.Year = new(1991)
			switch mode {
			case "create":
				date, err = dates.Create(c.ID, vault, req)
			case "delete":
				err = dates.Delete(date.ID, c.ID, vault)
			case "profile":
				_, err = svc.UpdateContact(c.ID, vault, user, dto.UpdateContactRequest{ChangedFields: &[]string{}, ImportantDateChanges: &dto.ImportantDateChangesRequest{Update: []dto.UpdateImportantDateWithIDRequest{{ID: date.ID, ImportantDate: dto.UpdateImportantDateRequest(req)}}}})
			default:
				if mode == "month" {
					req.Month, req.DatePrecision = new(5), "month"
				}
				if mode == "reclassify" {
					req.ContactImportantDateTypeID = nil
				}
				if mode == "complete" {
					req = full
				}
				_, err = dates.Update(date.ID, c.ID, vault, dto.UpdateImportantDateRequest(req))
			}
			check(err)
			card, err := cards.ExportContactToVCard(c.ID, vault)
			check(err)
			bday := card.Value("BDAY")
			if (bday != "") != (mode == "complete") {
				t.Fatalf("BDAY=%q", bday)
			}
			obj := carddav.AddressObject{Path: path, ETag: "remote", Card: makeVCard("Remote", "", c.ID)}
			client := &mockCardDAVClient{
				syncCollFn: func(context.Context, string, *carddav.SyncQuery) (*carddav.SyncResponse, error) {
					return &carddav.SyncResponse{SyncToken: "next", Updated: []carddav.AddressObject{obj}}, nil
				},
				multiGetFn: func(context.Context, string, *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
					return []carddav.AddressObject{obj}, nil
				},
			}
			pull.SetClientFactory(&mockCardDAVClientFactory{client: client})
			for range 2 {
				result, err := pull.SyncSubscription(context.Background(), book.ID, vault)
				check(err)
				if result.Errors != 0 {
					t.Fatal(result)
				}
			}
			var person models.Contact
			var state models.ContactSubscriptionState
			check(db.First(&person, "id=?", c.ID).Error)
			check(db.First(&state, "contact_id=?", c.ID).Error)
			var saved []models.ContactImportantDate
			check(db.Where("contact_id=?", c.ID).Find(&saved).Error)
			name := ptrToStr(person.FirstName)
			t.Logf("BDAY=%q name=%s accepted=%s rejected=%s dates=%d", bday, name, state.DistantEtag, state.RejectedEtag, len(saved))
			if mode == "complete" || mode == "reduce" {
				if name != "Local" || state.RejectedEtag != "remote" {
					t.Error("exported birthday change lost")
				}
			} else if name != "Remote" || state.DistantEtag != "remote" || state.RejectedEtag != "" || state.RejectedDigest != "" {
				t.Error("no BDAY change, but remote name rejected")
			}
			if mode == "delete" {
				if len(saved) != 0 {
					t.Error("deleted date restored")
				}
			} else if len(saved) != 1 || saved[0].ID != date.ID || saved[0].Year == nil || *saved[0].Year != *req.Year || saved[0].DatePrecision != req.DatePrecision || !sameOptionalUint(saved[0].ContactImportantDateTypeID, req.ContactImportantDateTypeID) {
				t.Errorf("local date overwritten: %+v", saved)
			}
		})
	}
}
