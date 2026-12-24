package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func TestDavSyncBirthdayChanges(t *testing.T) {
	for _, edit := range []string{
		"module_create", "module_update", "module_delete", "profile_create", "profile_update", "profile_delete",
		"calendar_update", "calendar_delete", "reclassify", "anniversary_create", "remote_update",
	} {
		checkSnapshot := func(t *testing.T, snapshot string) {
			svc, subscriptions, _, vault, user, _ := setupDavSyncTest(t)
			db := svc.db
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			sub, err := subscriptions.Create(vault, user, dto.CreateDavSubscriptionRequest{
				URI: "https://dav.example.com/contacts/", Username: "user", Password: "pwd", SyncWay: SyncWayPull,
			})
			check(err)
			const path = "/contacts/birthday.vcf"
			card := makeVCard("Calendar", "Reader", "person")
			if !strings.HasSuffix(edit, "_create") {
				card.SetValue(vcard.FieldBirthday, "1990-01-10")
			}
			obj := carddav.AddressObject{Path: path, ETag: "initial", Card: card}
			client := &mockCardDAVClient{
				syncCollFn: func(context.Context, string, *carddav.SyncQuery) (*carddav.SyncResponse, error) {
					return &carddav.SyncResponse{SyncToken: obj.ETag, Updated: []carddav.AddressObject{obj}}, nil
				},
				multiGetFn: func(context.Context, string, *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
					return []carddav.AddressObject{obj}, nil
				},
			}
			svc.SetClientFactory(&mockCardDAVClientFactory{client: client})
			pull := func(created, updated, skipped int) {
				t.Helper()
				r, err := svc.SyncSubscription(context.Background(), sub.ID, vault)
				check(err)
				if r.Created != created || r.Updated != updated || r.Skipped != skipped || r.Errors != 0 {
					t.Fatalf("pull %s: %+v", obj.ETag, r)
				}
			}
			pull(1, 0, 0)
			var c models.Contact
			check(db.First(&c, "vault_id = ? AND distant_uri = ?", vault, path).Error)
			var birth models.ContactImportantDateType
			check(db.First(&birth, "vault_id = ? AND internal_type = ?", vault, "birthdate").Error)
			dates := NewImportantDateService(db)
			req := dto.CreateImportantDateRequest{Label: "Birthday", ContactImportantDateTypeID: &birth.ID, Year: new(1990), Month: new(1), Day: new(11), DatePrecision: "full", CalendarType: "gregorian", RemindMe: new(true)}
			var date models.ContactImportantDate
			if !strings.HasSuffix(edit, "_create") {
				check(db.First(&date, "contact_id = ?", c.ID).Error)
				// Turning on a reminder alone does not change the BDAY projection.
				enable := dto.UpdateImportantDateRequest(req)
				enable.Day = new(10)
				_, err = dates.Update(date.ID, c.ID, vault, enable)
				check(err)
				check(db.First(&date, date.ID).Error)
			}
			applyEdit := func() {
				var changes dto.ImportantDateChangesRequest
				switch edit {
				case "module_create", "anniversary_create":
					if edit == "anniversary_create" {
						req.Label = "Anniversary"
						req.ContactImportantDateTypeID = nil
					}
					_, err = dates.Create(c.ID, vault, req)
				case "module_update", "reclassify":
					if edit == "reclassify" {
						req.ContactImportantDateTypeID = nil
						req.Day = new(10)
					}
					_, err = dates.Update(date.ID, c.ID, vault, dto.UpdateImportantDateRequest(req))
				case "module_delete":
					err = dates.Delete(date.ID, c.ID, vault)
				case "profile_create":
					changes.Create = []dto.CreateImportantDateRequest{req}
				case "profile_update":
					changes.Update = []dto.UpdateImportantDateWithIDRequest{{ID: date.ID, ImportantDate: dto.UpdateImportantDateRequest(req)}}
				case "profile_delete":
					changes.Delete = []uint{date.ID}
				case "calendar_update", "calendar_delete":
					err = CalendarWriteTransaction(db, func(tx *gorm.DB) error {
						if err := lockContactsBelongToVault(tx, []string{c.ID}, vault); err != nil {
							return err
						}
						if edit == "calendar_delete" {
							_, err := NewImportantDateService(tx).DeleteCalendarEvent(&date, vault)
							return err
						}
						_, err := NewImportantDateService(tx).UpdateCalendarFields(&date, vault, date.Label, time.Date(1990, 1, 11, 0, 0, 0, 0, time.UTC))
						return err
					})
				}
				if strings.HasPrefix(edit, "profile_") {
					_, err = NewContactService(db).UpdateContact(c.ID, vault, user, dto.UpdateContactRequest{FirstName: "Calendar", LastName: "Reader", ImportantDateChanges: &changes})
				}
				check(err)
			}
			if snapshot == "direct" {
				applyEdit()
			} else {
				// The remote response is already fixed when the local writer commits.
				original := *client
				*client = birthdaySnapshotClient(snapshot, obj, applyEdit)
				switch snapshot {
				case "empty":
					pull(0, 0, 0)
				case "other":
					pull(1, 0, 0)
				default:
					pull(0, 0, 1)
				}
				*client = original
				var checkpoint models.AddressBookSubscription
				check(db.First(&checkpoint, "id = ?", sub.ID).Error)
				if snapshot == "query" {
					if checkpoint.DistantSyncToken != nil {
						t.Fatal("query fallback retained expired token")
					}
				} else if ptrToStr(checkpoint.DistantSyncToken) != "snapshot" {
					t.Fatal("missing snapshot token")
				}
			}
			var dateID, reminderID uint
			verify := func(name string, day int) {
				t.Helper()
				var owner models.Contact
				check(db.First(&owner, "id = ?", c.ID).Error)
				if ptrToStr(owner.FirstName) != name {
					t.Fatalf("name = %q, want %q", ptrToStr(owner.FirstName), name)
				}
				var stored []models.ContactImportantDate
				var linked []models.ContactReminder
				var pending []models.ContactReminderScheduled
				check(db.Where("contact_id = ?", c.ID).Find(&stored).Error)
				check(db.Where("contact_id = ?", c.ID).Find(&linked).Error)
				check(db.Where("triggered_at IS NULL").Find(&pending).Error)
				if day == 0 {
					if len(stored)+len(linked)+len(pending) != 0 {
						t.Fatalf("deleted birthday returned: dates=%d linked=%d pending=%d", len(stored), len(linked), len(pending))
					}
					return
				}
				if len(stored) != 1 || len(linked) != 1 || len(pending) != 1 {
					t.Fatalf("dates=%d linked=%d pending=%d", len(stored), len(linked), len(pending))
				}
				d, r, p := stored[0], linked[0], pending[0]
				if dateID == 0 {
					dateID, reminderID = d.ID, r.ID
				}
				if d.ID != dateID || r.ID != reminderID || !sameOptionalUint(d.ContactImportantDateTypeID, req.ContactImportantDateTypeID) || !d.RemindMe || d.Day == nil || *d.Day != day || r.Day == nil || *r.Day != day ||
					r.ImportantDateID == nil || *r.ImportantDateID != dateID || p.ContactReminderID != reminderID || !strings.HasSuffix(ptrToStr(p.StartDate), fmt.Sprintf("-01-%02d", day)) {
					t.Fatalf("expected linked birthday on Jan %d: date=%+v reminder=%+v pending=%+v", day, d, r, p)
				}
			}
			day := *req.Day
			if strings.HasSuffix(edit, "_delete") {
				day = 0
			}
			if edit == "remote_update" {
				day = 10
			}
			verify("Calendar", day)
			obj.ETag = "renamed"
			obj.Card = makeVCard("Remote", "Reader", "person")
			if !strings.HasSuffix(edit, "_create") {
				obj.Card.SetValue(vcard.FieldBirthday, "1990-01-10")
			}
			name := "Calendar"
			if edit == "remote_update" || edit == "anniversary_create" {
				name = "Remote"
				if edit == "remote_update" {
					obj.Card.SetValue(vcard.FieldBirthday, "1990-01-12")
					day = 12
				}
				pull(0, 1, 0)
			} else {
				pull(0, 0, 1)
			}
			verify(name, day)
			pull(0, 0, 1)
			verify(name, day)
			if edit == "module_update" {
				// A rejected ETag must not prevent a distinct subsequent revision.
				obj.ETag = "later"
				obj.Card.SetValue(vcard.FieldBirthday, "1990-01-12")
				pull(0, 1, 0)
				verify("Remote", 12)
			}
			if edit == "remote_update" {
				obj.ETag = "removed"
				obj.Card = makeVCard("Remote", "Reader", "person")
				pull(0, 1, 0)
				verify(name, 0)
			}
		}
		for _, snapshot := range []string{"direct", "empty", "other", "full", "query"} {
			t.Run(edit+"/"+snapshot, func(t *testing.T) { checkSnapshot(t, snapshot) })
		}
	}
}

func birthdaySnapshotClient(mode string, current carddav.AddressObject, edit func()) mockCardDAVClient {
	if mode == "other" {
		current = carddav.AddressObject{Path: "/contacts/other.vcf", ETag: "other", Card: makeVCard("Another", "Person", "other")}
	}
	objects := []carddav.AddressObject{current}
	return mockCardDAVClient{
		syncCollFn: func(_ context.Context, _ string, q *carddav.SyncQuery) (*carddav.SyncResponse, error) {
			if mode == "query" || mode == "full" && q.SyncToken != "" {
				return nil, errors.New("unsupported sync or expired token")
			}
			response := &carddav.SyncResponse{SyncToken: "snapshot"}
			if mode == "empty" {
				edit()
			} else {
				response.Updated = objects
			}
			return response, nil
		},
		multiGetFn: func(context.Context, string, *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
			edit()
			return objects, nil
		},
		queryFn: func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
			edit()
			return objects, nil
		},
	}
}

func TestDavSyncBirthdayChangesRollBackWithMarker(t *testing.T) {
	ctx := setupImportantDateTest(t)
	var birth models.ContactImportantDateType
	if err := ctx.db.First(&birth, "vault_id = ? AND internal_type = ?", ctx.vaultID, "birthdate").Error; err != nil {
		t.Fatal(err)
	}
	rejected := errors.New("contact update rejected")
	if err := ctx.db.Callback().Update().Before("gorm:update").Register("birthday:reject_marker", func(tx *gorm.DB) {
		if tx.Statement.Table == "contacts" {
			tx.AddError(rejected)
		}
	}); err != nil {
		t.Fatal(err)
	}
	result, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		ContactImportantDateTypeID: &birth.ID, DatePrecision: "full",
		Year: new(1990), Month: new(1), Day: new(10), RemindMe: new(true),
	})
	if !errors.Is(err, rejected) || result != nil {
		t.Errorf("expected a rejected birthday with no result, got %+v, %v", result, err)
	}
	for _, record := range []any{&models.ContactImportantDate{}, &models.ContactReminder{}, &models.ContactReminderScheduled{}, &models.ContactReminderStart{}} {
		var count int64
		if err := ctx.db.Model(record).Count(&count).Error; err != nil || count != 0 {
			t.Errorf("after rollback %T count=%d, err=%v", record, count, err)
		}
	}
}
