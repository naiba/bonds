package services

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func TestDavSubscriptionBirthdayOwnership(t *testing.T) {
	for _, scenario := range []string{"same_tag", "missing_birthday", "other_birthday", "unmapped_delete", "unlink_then_reuse", "replace_uid", "replace_typed_uid", "push_then_delete", "change_book", "remove_book", "same_book"} {
		t.Run(scenario, func(t *testing.T) {
			svc, subs, cards, vault, user, _ := setupDavSyncTest(t)
			db := svc.db
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			book := func(host string, way uint8) string {
				s, err := subs.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: "https://" + host + ".example.test/contacts/", AddressBookPath: "/contacts/", Username: "reader", Password: "synthetic", SyncWay: way})
				check(err)
				return s.ID
			}
			first := book("maple", SyncWayPull)
			const path = "/contacts/person.vcf"
			card := func(name, tag string, day int) carddav.AddressObject {
				c := makeVCard(name, "Reader", "uid-"+name)
				if day != 0 {
					c.SetValue(vcard.FieldBirthday, fmt.Sprintf("1990-01-%02d", day))
				}
				return carddav.AddressObject{Path: path, ETag: tag, Card: c}
			}
			pull := func(id string, o carddav.AddressObject) dto.TriggerSyncResponse {
				t.Helper()
				client := &mockCardDAVClient{
					syncCollFn: func(_ context.Context, _ string, q *carddav.SyncQuery) (*carddav.SyncResponse, error) {
						r := &carddav.SyncResponse{SyncToken: "next"}
						if o.Card == nil {
							if q.SyncToken == "" {
								t.Fatal("expected incremental deletion")
							}
							r.Deleted = []string{o.Path}
						} else {
							r.Updated = []carddav.AddressObject{o}
						}
						return r, nil
					},
					multiGetFn: func(context.Context, string, *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
						return []carddav.AddressObject{o}, nil
					},
				}
				svc.SetClientFactory(&mockCardDAVClientFactory{client: client})
				result, err := svc.SyncSubscription(context.Background(), id, vault)
				check(err)
				if result.Errors != 0 {
					t.Fatalf("sync: %+v", result)
				}
				return *result
			}
			mapping := func(id, uri string) models.ContactSubscriptionState {
				t.Helper()
				var rows []models.ContactSubscriptionState
				check(db.Where("address_book_subscription_id=? AND distant_uri=?", id, uri).Find(&rows).Error)
				if len(rows) != 1 {
					t.Fatalf("expected one mapping, got %+v", rows)
				}
				return rows[0]
			}
			verify := func(id, name string, day int, enabled bool) {
				t.Helper()
				var owner models.Contact
				check(db.First(&owner, "id=? AND vault_id=?", id, vault).Error)
				if ptrToStr(owner.FirstName) != name {
					t.Fatalf("contact changed: %s", ptrToStr(owner.FirstName))
				}
				var dates []models.ContactImportantDate
				var reminders []models.ContactReminder
				var pending []models.ContactReminderScheduled
				check(db.Where("contact_id=?", id).Find(&dates).Error)
				check(db.Where("contact_id=?", id).Find(&reminders).Error)
				check(db.Where("triggered_at IS NULL AND contact_reminder_id IN (?)", db.Model(&models.ContactReminder{}).Select("id").Where("contact_id=?", id)).Find(&pending).Error)
				if day == 0 && len(dates) != 0 || day != 0 && (len(dates) != 1 || dates[0].Day == nil || *dates[0].Day != day) {
					t.Fatalf("%s birthday: %+v", name, dates)
				}
				if !enabled {
					if len(reminders)+len(pending) != 0 {
						t.Fatal("unexpected reminder")
					}
					return
				}
				if len(reminders) != 1 || reminders[0].ImportantDateID == nil || *reminders[0].ImportantDateID != dates[0].ID || reminders[0].Day == nil || *reminders[0].Day != day || len(pending) != 1 || !strings.HasSuffix(ptrToStr(pending[0].StartDate), fmt.Sprintf("-01-%02d", day)) {
					t.Fatalf("wrong reminders or pending days: %+v %+v", reminders, pending)
				}
			}
			initial := card("Maple", "first", 10)
			if scenario == "replace_typed_uid" {
				initial.Card.SetValue("VERSION", "4.0")
				initial.Card.Get("UID").Params = vcard.Params{"VALUE": {"text"}}
			}
			if pull(first, initial).Created != 1 {
				t.Fatal("initial import failed")
			}
			original := mapping(first, path).ContactID
			var date models.ContactImportantDate
			check(db.First(&date, "contact_id=?", original).Error)
			_, err := NewImportantDateService(db).Update(date.ID, original, vault, dto.UpdateImportantDateRequest{Label: date.Label, DatePrecision: "full", CalendarType: "gregorian", Year: date.Year, Month: date.Month, Day: date.Day, ContactImportantDateTypeID: date.ContactImportantDateTypeID, RemindMe: new(true)})
			check(err)
			verify(original, "Maple", 10, true)
			second := book("cedar", SyncWayBoth)
			other := card("Cedar", "other", 18)
			switch scenario {
			case "same_book":
				_, err := subs.Update(first, vault, dto.UpdateDavSubscriptionRequest{URI: "https://MAPLE.example.test/contacts", Frequency: 60})
				check(err)
				if mapping(first, path).ContactID != original || pull(first, initial).Skipped != 1 {
					t.Fatal("equivalent settings lost the existing mapping")
				}
			case "unmapped_delete":
				other.Path = "/contacts/another.vcf"
				pull(second, other)
				if got := pull(second, carddav.AddressObject{Path: path}); got.Deleted != 0 {
					t.Fatalf("foreign deletion: %+v", got)
				}
				verify(mapping(second, other.Path).ContactID, "Cedar", 18, false)
			case "push_then_delete":
				push := NewDavPushService(db, subs, cards)
				var sent carddav.AddressObject
				push.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{putAddrObjFn: func(_ context.Context, p string, c vcard.Card) (*carddav.AddressObject, error) {
					sent = carddav.AddressObject{Path: p, ETag: "published", Card: c}
					return &sent, nil
				}}})
				push.PushContactChange(original, vault)
				if sent.Path != "/contacts/"+original+".vcf" || sent.Card.Value(vcard.FieldBirthday) == "" || mapping(second, sent.Path).ContactID != original {
					t.Fatalf("incorrect PUT: %s", sent.Path)
				}
				if pull(second, sent).Skipped != 1 {
					t.Fatal("echo changed contact")
				}
				// No remote URI on the contact row points to this subscription.
				if pull(second, carddav.AddressObject{Path: sent.Path}).Deleted != 1 {
					t.Fatal("mapped delete missed")
				}
				for _, row := range []any{&models.Contact{}, &models.ContactSubscriptionState{}, &models.ContactReminderScheduled{}} {
					var count int64
					check(db.Model(row).Count(&count).Error)
					if count != 0 {
						t.Fatalf("after deletion: %d %T", count, row)
					}
				}
				return
			default:
				day := 18
				switch scenario {
				case "same_tag":
					other.ETag = initial.ETag
				case "missing_birthday":
					day = 0
					other = card("Cedar", "other", 0)
				case "unlink_then_reuse":
					second = first
					if pull(first, carddav.AddressObject{Path: path}).Skipped != 1 {
						t.Fatal("pull-only deletion should unlink")
					}
					verify(original, "Maple", 10, true)
				case "replace_uid":
					second = first
					other.ETag = initial.ETag
				case "replace_typed_uid":
					second = first
					if state := mapping(first, path); state.UIDIsText == nil || !*state.UIDIsText {
						t.Fatal("initial text UID missing")
					}
					other.Card.SetValue("VERSION", "4.0")
					other.Card.Get("UID").Params = vcard.Params{"VALUE": {"uri"}}
					other.Card.Get("UID").Value = "https://directory.example.org/cedar"
					other.ETag = initial.ETag
				case "change_book":
					_, err := subs.Update(first, vault, dto.UpdateDavSubscriptionRequest{URI: "https://oak.example.test/contacts/", Password: "synthetic", AddressBookPath: "/contacts/"})
					check(err)
					second = first
				case "remove_book":
					check(subs.Delete(first, vault))
				}
				if r := pull(second, other); r.Created != 1 {
					t.Fatalf("expected separate birthday owner: %+v", r)
				}
				mapped := mapping(second, path)
				if mapped.ContactID == original || mapped.DistantEtag != other.ETag || pull(second, other).Skipped != 1 {
					t.Fatal("mapping or replay mismatch")
				}
				verify(mapped.ContactID, "Cedar", day, false)
				later := card("Cedar", "later", 20)
				if scenario == "replace_typed_uid" {
					if mapped.UIDIsText == nil || *mapped.UIDIsText {
						t.Fatal("new owner inherited previous UID type")
					}
					later.Card.SetValue("VERSION", "4.0")
					later.Card.Set("UID", other.Card.Get("UID"))
				}
				if pull(second, later).Updated != 1 {
					t.Fatal("normal remote change was lost")
				}
				verify(mapped.ContactID, "Cedar", 20, false)
			}
			verify(original, "Maple", 10, true)
			var states []models.ContactSubscriptionState
			check(db.Where("contact_id=?", original).Find(&states).Error)
			if second == first || scenario == "remove_book" {
				if len(states) != 0 {
					t.Fatalf("stale mapping %+v", states)
				}
			} else if len(states) != 1 || states[0].AddressBookSubscriptionID != first || states[0].DistantEtag != "first" {
				t.Fatalf("original mappings: %+v", states)
			}
		})
	}
}

// A legacy URI can identify an object only when the address book is unambiguous.
// Equal ETags from two servers must also be independent for a shared contact.
func TestDavLegacySubscriptionIdentity(t *testing.T) {
	for _, scenario := range []string{"relative", "absolute", "ambiguous", "mapped", "other_tag", "missing_owner"} {
		t.Run(scenario, func(t *testing.T) {
			svc, subs, _, vault, user, _ := setupDavSyncTest(t)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			create := func(host string) string {
				sub, err := subs.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: "https://" + host + ".example.test/", AddressBookPath: "/people/", Username: "reader", Password: "synthetic", SyncWay: SyncWayBoth})
				check(err)
				return sub.ID
			}
			first := create("first")
			path := "/people/legacy.vcf"
			if scenario == "absolute" {
				path = "https://first.example.test" + path
			}
			contact := models.Contact{VaultID: vault, FirstName: new("Original"), DistantURI: &path, DistantUUID: new("legacy"), DistantEtag: new("same")}
			check(svc.db.Create(&contact).Error)
			target := first
			if scenario != "relative" {
				second := create("second")
				if scenario != "absolute" {
					target = second
				}
				if scenario == "mapped" || scenario == "other_tag" || scenario == "missing_owner" {
					check(upsertContactSubscriptionState(svc.db, contact.ID, first, path, "same"))
				}
				if scenario == "other_tag" {
					check(upsertContactSubscriptionState(svc.db, contact.ID, second, path, "another"))
				}
				if scenario == "missing_owner" {
					check(upsertContactSubscriptionState(svc.db, "deleted", second, path, "same"))
				}
			}
			tag := "later"
			if scenario == "other_tag" || scenario == "missing_owner" {
				tag = "same"
			}
			svc.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{queryFn: func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
				return []carddav.AddressObject{{Path: path, ETag: tag, Card: makeVCard("Updated", "Reader", "legacy")}}, nil
			}}})
			r, err := svc.SyncSubscription(context.Background(), target, vault)
			check(err)
			var stored models.Contact
			check(svc.db.First(&stored, "id=?", contact.ID).Error)
			var state models.ContactSubscriptionState
			check(svc.db.First(&state, "address_book_subscription_id=? AND distant_uri=?", target, path).Error)
			if r.Errors != 0 || state.DistantEtag != tag {
				t.Fatalf("pull %+v, state %+v", r, state)
			}
			if scenario == "relative" || scenario == "absolute" || scenario == "other_tag" {
				if r.Updated != 1 || ptrToStr(stored.FirstName) != "Updated" || state.ContactID != contact.ID {
					t.Fatalf("lost legitimate update: %+v", r)
				}
			} else if r.Created != 1 || ptrToStr(stored.FirstName) != "Original" || state.ContactID == contact.ID {
				t.Fatalf("borrowed mapping: %+v", r)
			}
		})
	}
}

func TestDavPushDuringBookChange(t *testing.T) {
	for _, mode := range []string{"remove", "change", "settings", "unlink", "reuse"} {
		t.Run(mode, func(t *testing.T) {
			syncer, subs, cards, vault, user, _ := setupDavSyncTest(t)
			db := syncer.db
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			book := createPushSubscription(t, subs, vault, user, SyncWayBoth)
			owner := models.Contact{VaultID: vault, FirstName: new("Original"), DistantURI: new("/contacts/reader.vcf"), DistantUUID: new("reader")}
			check(db.Create(&owner).Error)
			check(upsertContactSubscriptionState(db, owner.ID, book.ID, *owner.DistantURI, "before"))
			push := NewDavPushService(db, subs, cards)
			calls := 0
			push.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{putAddrObjFn: func(_ context.Context, path string, _ vcard.Card) (*carddav.AddressObject, error) {
				calls++
				if path != *owner.DistantURI {
					t.Fatalf("wrong path %s", path)
				}
				switch mode {
				case "remove":
					check(subs.Delete(book.ID, vault))
				case "change":
					_, err := subs.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{URI: "https://other.example.test/", Password: "synthetic"})
					check(err)
				case "settings":
					_, err := subs.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{Frequency: 480})
					check(err)
				case "unlink", "reuse":
					check(db.Where("contact_id = ?", owner.ID).Delete(&models.ContactSubscriptionState{}).Error)
					check(db.Model(&owner).UpdateColumns(map[string]any{"distant_uri": nil, "distant_uuid": nil}).Error)
					if mode == "reuse" {
						other := models.Contact{VaultID: vault, FirstName: new("Replacement")}
						check(db.Create(&other).Error)
						check(upsertContactSubscriptionState(db, other.ID, book.ID, path, "replacement"))
					}
				}
				return &carddav.AddressObject{Path: path, ETag: "after"}, nil
			}}})
			push.PushContactChange(owner.ID, vault)
			var states []models.ContactSubscriptionState
			check(db.Find(&states).Error)
			if calls != 1 {
				t.Fatalf("calls=%d", calls)
			}
			if mode == "settings" {
				if len(states) != 1 || states[0].DistantEtag != "after" || states[0].ContactID != owner.ID {
					t.Fatalf("missed PUT: %+v", states)
				}
			} else if mode == "reuse" {
				if len(states) != 1 || states[0].DistantEtag != "replacement" || states[0].ContactID == owner.ID {
					t.Fatalf("stale PUT: %+v", states)
				}
			} else if len(states) != 0 {
				t.Fatalf("orphaned PUT: %+v", states)
			}
		})
	}
}

func TestDavCapturedDeleteOwnership(t *testing.T) {
	for _, mode := range []string{"unchanged", "change", "reuse", "legacy_reuse"} {
		t.Run(mode, func(t *testing.T) {
			syncer, subs, cards, vault, user, _ := setupDavSyncTest(t)
			db := syncer.db
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			sub := createPushSubscription(t, subs, vault, user, SyncWayBoth)
			original := models.Contact{VaultID: vault, FirstName: new("Maple")}
			check(db.Create(&original).Error)
			path := "/contacts/maple.vcf"
			check(upsertContactSubscriptionState(db, original.ID, sub.ID, path, "first"))
			push := NewDavPushService(db, subs, cards)
			service := NewContactService(db)
			service.SetDavPushService(push)
			var work contactDeletionWork
			check(db.Transaction(func(tx *gorm.DB) error {
				var err error
				work, err = service.deleteContactInTransaction(tx, &original)
				return err
			}))
			if len(work.remoteDeleteTargets) != 1 {
				t.Fatal("missing captured delete")
			}
			switch mode {
			case "change":
				_, err := subs.Update(sub.ID, vault, dto.UpdateDavSubscriptionRequest{URI: "https://cedar.example.test/contacts/", Password: "synthetic"})
				check(err)
			case "legacy_reuse":
				check(db.Create(&models.Contact{VaultID: vault, FirstName: new("Cedar"), DistantURI: &path, DistantUUID: new("cedar-uid")}).Error)
			case "reuse":
				other := models.Contact{VaultID: vault, FirstName: new("Cedar")}
				check(db.Create(&other).Error)
				check(upsertContactSubscriptionState(db, other.ID, sub.ID, path, "new"))
			}
			calls := 0
			push.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{removeAllFn: func(_ context.Context, p string) error {
				if p != path {
					t.Fatalf("unexpected path %s", p)
				}
				calls++
				return nil
			}}})
			push.pushCapturedContactDelete(work.remoteDeleteTargets)
			want := 0
			if mode == "unchanged" {
				want = 1
			}
			if calls != want {
				t.Fatalf("DELETEs=%d want %d", calls, want)
			}
		})
	}
}

func TestDavLegacyCardRevisions(t *testing.T) {
	for _, mode := range []string{"same_tag", "updated", "different_book", "alternate_href"} {
		t.Run(mode, func(t *testing.T) {
			syncer, subs, _, vault, user, _ := setupDavSyncTest(t)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			book, err := subs.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: "https://remote.example.test/dav/", AddressBookPath: "/dav/team/", Username: "reader", Password: "synthetic", SyncWay: SyncWayBoth})
			check(err)
			path := "/dav/team/person.vcf"
			if mode == "different_book" {
				path = "/dav/other/person.vcf"
			}
			owner := models.Contact{VaultID: vault, FirstName: new("Original"), DistantURI: &path, DistantEtag: new("first")}
			check(syncer.db.Create(&owner).Error)
			tag := "next"
			if mode == "same_tag" {
				tag = "first"
			}
			obj := carddav.AddressObject{Path: path, ETag: tag, Card: makeVCard("Known", "Reader", "legacy-uid")}
			if mode == "alternate_href" {
				obj.Path = "https://remote.example.test" + path
			}
			syncer.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{queryFn: func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
				return []carddav.AddressObject{obj}, nil
			}}})
			pull := func(created, updated, skipped int) {
				t.Helper()
				result, err := syncer.SyncSubscription(context.Background(), book.ID, vault)
				check(err)
				if result.Errors != 0 || result.Created != created || result.Updated != updated || result.Skipped != skipped {
					t.Fatalf("pull=%+v want created=%d updated=%d skipped=%d", result, created, updated, skipped)
				}
			}
			if mode == "different_book" {
				pull(1, 0, 0)
			} else {
				if mode == "same_tag" {
					pull(0, 0, 1)
				} else {
					pull(0, 1, 0)
				}
				obj.Path = path
				pull(0, 0, 1)
				obj.Card = makeVCard("New", "Reader", "replacement-uid")
				pull(1, 0, 0)
			}
			var original models.Contact
			check(syncer.db.First(&original, "id = ?", owner.ID).Error)
			if ptrToStr(original.FirstName) == "New" || (mode == "different_book" && ptrToStr(original.FirstName) != "Original") {
				t.Fatal("unrelated revision modified legacy contact")
			}
			var states []models.ContactSubscriptionState
			check(syncer.db.Where("address_book_subscription_id = ?", book.ID).Find(&states).Error)
			if len(states) != 1 || states[0].ContactID == owner.ID {
				t.Fatalf("replacement mapping %+v", states)
			}
		})
	}
}

func TestDavPushOccupiedFilename(t *testing.T) {
	for _, mode := range []string{"mapped", "legacy", "encodedMapped", "encodedLegacy"} {
		t.Run(mode, func(t *testing.T) {
			push, subs, _, _, vault, user, _ := setupDavPushTest(t)
			book := createPushSubscription(t, subs, vault, user, SyncWayBoth)
			local := models.Contact{VaultID: vault, FirstName: new("Cedar")}
			if err := push.db.Create(&local).Error; err != nil {
				t.Fatal(err)
			}
			occupied := "/contacts/" + local.ID + ".vcf"
			stored := occupied
			if strings.HasPrefix(mode, "encoded") {
				stored = "/%63ontacts/" + local.ID + ".vcf"
			}
			other := models.Contact{VaultID: vault, FirstName: new("Maple"), DistantUUID: new("maple-uid"), DistantURI: &stored, DistantEtag: new("existing")}
			if err := push.db.Create(&other).Error; err != nil {
				t.Fatal(err)
			}
			if mode == "mapped" || mode == "encodedMapped" {
				if err := upsertContactSubscriptionState(push.db, other.ID, book.ID, stored, "existing"); err != nil {
					t.Fatal(err)
				}
			}
			var paths []string
			push.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{putAddrObjFn: func(_ context.Context, path string, c vcard.Card) (*carddav.AddressObject, error) {
				if c.Value(vcard.FieldUID) != local.ID {
					t.Fatal("wrong UID sent")
				}
				if !strings.HasPrefix(path, "https://dav.example.com/contacts/") || strings.HasSuffix(path, occupied) {
					t.Fatalf("wrong destination or occupied filename: %q", path)
				}
				paths = append(paths, path)
				return &carddav.AddressObject{Path: path, ETag: "saved"}, nil
			}}})
			push.PushContactChange(local.ID, vault)
			push.PushContactChange(local.ID, vault)
			var state models.ContactSubscriptionState
			if err := push.db.Where("contact_id=? AND address_book_subscription_id=?", local.ID, book.ID).Take(&state).Error; err != nil {
				t.Fatal(err)
			}
			if len(paths) != 2 || paths[0] != paths[1] || state.DistantURI != paths[0] || state.DistantEtag != "saved" {
				t.Fatalf("PUT paths=%v, mapping=%+v", paths, state)
			}
		})
	}
}

func TestDavEncodedMappingCollision(t *testing.T) {
	pull, books, _, vault, user, _ := setupDavSyncTest(t)
	book := createPushSubscription(t, books, vault, user, SyncWayBoth)
	var sub models.AddressBookSubscription
	checkDavPublication(t, pull.db.First(&sub, "id=?", book.ID).Error)
	for _, prefix := range []string{"/contacts/", "/%63ontacts/"} {
		id := createPublishedBirthday(t, pull.db, vault, user)
		checkDavPublication(t, upsertContactSubscriptionState(pull.db, id, book.ID, prefix+"birthday.vcf", "same"))
	}
	pull.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{
		syncCollFn: func(context.Context, string, *carddav.SyncQuery) (*carddav.SyncResponse, error) {
			return &carddav.SyncResponse{Deleted: []string{"/contacts/birthday.vcf"}, SyncToken: "next"}, nil
		},
	}})
	checkDavPublication(t, pull.db.Model(&sub).Update("distant_sync_token", "prior").Error)
	result, err := pull.SyncSubscription(t.Context(), book.ID, vault)
	checkDavPublication(t, err)
	checkDavPublication(t, pull.db.First(&sub, "id=?", book.ID).Error)
	var contacts, mappings int64
	checkDavPublication(t, pull.db.Model(&models.Contact{}).Where("vault_id=?", vault).Count(&contacts).Error)
	checkDavPublication(t, pull.db.Model(&models.ContactSubscriptionState{}).Where("address_book_subscription_id=?", book.ID).Count(&mappings).Error)
	if result.Errors != 1 || result.Deleted != 0 || ptrToStr(sub.DistantSyncToken) != "prior" || contacts != 2 || mappings != 2 {
		t.Fatalf("ambiguous deletion: result=%+v token=%q contacts=%d mappings=%d", result, ptrToStr(sub.DistantSyncToken), contacts, mappings)
	}
}
