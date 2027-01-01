package services

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
)

func TestDavPullAfterDeferredPublication(t *testing.T) {
	for _, mode := range []string{"remote-edit", "disabled", "unchanged", "local-edit"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			book := createPushSubscription(t, books, vault, user, SyncWayBoth)
			check := func(err error) { t.Helper(); checkDavPublication(t, err) }
			_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
			check(err)
			check(books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("start"), time.Now()))
			path := "/people/" + id + ".vcf"
			check(upsertContactSubscriptionState(db, id, book.ID, path, "old"))
			push := NewDavPushService(db, books, cards)
			_, err = push.requestDavPushes([]string{id}, vault)
			check(err)
			if mode == "local-edit" {
				_, err := NewContactService(db).UpdateContact(id, vault, user, dto.UpdateContactRequest{FirstName: "Local"})
				check(err)
			}
			puts, reports := 0, 0
			remote := carddav.AddressObject{Path: path, ETag: "remote", Card: makeVCard("Remote", "", id)}
			remote.Card.SetValue("NOTE", "remote notes")
			if mode == "unchanged" {
				remote.ETag = "old"
			}
			client := &mockCardDAVClient{
				putAddrObjFn: func(ctx context.Context, p string, card vcard.Card) (*carddav.AddressObject, error) {
					puts++
					c := ctx.Value(davConditionKey{}).(*davWriteCondition)
					if p != path || c.etag == "" {
						t.Fatal("unconditional update")
					}
					if puts == 1 {
						if mode == "disabled" {
							_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{Active: new(false)})
							check(err)
						}
						c.sent, c.status = true, 429
						return nil, errors.New("rate limited")
					}
					if mode == "remote-edit" && c.etag != "remote" {
						t.Error("wrong accepted revision")
					}
					remote = carddav.AddressObject{Path: path, ETag: "published", Card: card}
					return &remote, nil
				},
				syncCollFn: func(_ context.Context, _ string, q *carddav.SyncQuery) (*carddav.SyncResponse, error) {
					reports++
					if mode == "disabled" {
						return &carddav.SyncResponse{SyncToken: "next", Deleted: []string{path}}, nil
					}
					return &carddav.SyncResponse{SyncToken: "next", Updated: []carddav.AddressObject{remote}}, nil
				},
				multiGetFn: func(context.Context, string, *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
					return []carddav.AddressObject{remote}, nil
				},
			}
			factory := &mockCardDAVClientFactory{client: client}
			syncBook := func(scheduled bool) *dto.TriggerSyncResponse {
				svc := NewDavSyncService(db, books, cards)
				svc.SetClientFactory(factory)
				r, e := svc.syncSubscription(context.Background(), book.ID, vault, scheduled)
				check(e)
				return r
			}
			first := syncBook(true)
			if puts != 1 || first.Errors != 1 {
				t.Fatalf("PUT=%d result=%+v", puts, first)
			}
			if mode == "disabled" {
				var sub models.AddressBookSubscription
				check(db.First(&sub, "id=?", book.ID).Error)
				var count int64
				check(db.Model(&models.Contact{}).Where("id=?", id).Count(&count).Error)
				t.Logf("disabled REPORT=%d batch=%t contacts=%d", reports, sub.LastBatch != nil, count)
				if reports != 0 || sub.LastBatch != nil || count != 1 || ptrToStr(sub.DistantSyncToken) != "start" {
					t.Fatal("started a new scheduled pull after disable")
				}
				manual := syncBook(false)
				check(db.Model(&models.Contact{}).Where("id=?", id).Count(&count).Error)
				if reports != 1 || manual.Errors != 0 || count != 0 {
					t.Fatal("manual deletion failed")
				}
				return
			}
			var accepted models.ContactSubscriptionState
			check(db.First(&accepted, "contact_id=?", id).Error)
			second := syncBook(true)
			t.Logf("first=%+v queued=%v restart=%+v PUT=%d NOTE=%q", first, accepted.PushRequested, second, puts, remote.Card.Value("NOTE"))
			if second.Errors != 0 {
				t.Fatal("failed restart")
			}
			if mode != "remote-edit" {
				if !accepted.PushRequested || puts != 2 || mode == "local-edit" && remote.Card.Name().GivenName != "Local" {
					t.Fatal("lost legitimate pending edit")
				}
				return
			}
			if first.Updated != 1 || accepted.PushRequested || puts != 1 || remote.Card.Value("NOTE") != "remote notes" {
				t.Fatal("overwrote accepted revision")
			}
			_, err = NewContactService(db).UpdateContact(id, vault, user, dto.UpdateContactRequest{FirstName: "Later"})
			check(err)
			push.SetClientFactory(factory)
			push.PushContactChange(id, vault)
			if puts != 2 || remote.Card.Name().GivenName != "Later" {
				t.Fatal("lost subsequent edit")
			}
		})
	}
}

func TestDavUnconfirmedCreateDeletionProgress(t *testing.T) {
	testExhaustedDavCreate(t, false)
}

func TestDavUnconfirmedCreateReplacementProgress(t *testing.T) {
	testExhaustedDavCreate(t, true)
}

func testExhaustedDavCreate(t *testing.T, replaced bool) {
	t.Helper()
	pull, books, cards, vault, user, _ := setupDavSyncTest(t)
	db := pull.db
	id := createPublishedBirthday(t, db, vault, user)
	other := createPublishedBirthday(t, db, vault, user)
	book := createPushSubscription(t, books, vault, user, SyncWayBoth)
	check := func(err error) { t.Helper(); checkDavPublication(t, err) }
	_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
	check(err)
	check(books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("start"), time.Now()))
	path := "/people/" + id + ".vcf"
	check(upsertContactSubscriptionState(db, other, book.ID, "/people/other.vcf", "old"))
	puts, gets := 0, 0
	failed := true
	var sent vcard.Card
	occupant := carddav.AddressObject{Path: path, ETag: "replacement", Card: makeVCard("Replacement", "", "another")}
	client := &mockCardDAVClient{
		putAddrObjFn: func(ctx context.Context, p string, card vcard.Card) (*carddav.AddressObject, error) {
			puts++
			c := ctx.Value(davConditionKey{}).(*davWriteCondition)
			if p != path || c.etag != "" {
				t.Fatal("bad reservation")
			}
			sent = card
			c.sent = true
			return nil, errors.New("lost create response")
		},
		getAddrObjFn: func(_ context.Context, p string) (*carddav.AddressObject, error) {
			gets++
			return nil, errors.New("lookup offline")
		},
		syncCollFn: func(_ context.Context, _ string, q *carddav.SyncQuery) (*carddav.SyncResponse, error) {
			if failed {
				return nil, errors.New("report offline")
			}
			if q.SyncToken == "next" {
				return &carddav.SyncResponse{SyncToken: "next"}, nil
			}
			if replaced {
				return &carddav.SyncResponse{SyncToken: "next", Updated: []carddav.AddressObject{occupant}, Deleted: []string{"/people/other.vcf"}}, nil
			}
			return &carddav.SyncResponse{SyncToken: "next", Deleted: []string{path, "/people/other.vcf"}}, nil
		},
		multiGetFn: func(context.Context, string, *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
			return []carddav.AddressObject{occupant}, nil
		},
	}
	factory := &mockCardDAVClientFactory{client: client}
	push := NewDavPushService(db, books, cards)
	push.SetClientFactory(factory)
	push.PushContactChange(id, vault)
	run := func() {
		svc := NewDavSyncService(db, books, cards)
		svc.SetClientFactory(factory)
		_, err := svc.syncSubscription(context.Background(), book.ID, vault, true)
		check(err)
	}
	for range maxScheduledDavAttempts {
		run()
	}
	var pending models.ContactSubscriptionState
	check(db.First(&pending, "contact_id=?", id).Error)
	t.Logf("attempts=%d reads=%d puts=%d", pending.ScheduledAttempts, gets, puts)
	if pending.ScheduledAttempts != maxScheduledDavAttempts || !pending.PendingCreate || !pending.PushRequested || pending.CardDigest == "" || puts != 1 {
		t.Fatal("expected uncertain exhausted reservation")
	}
	failed = false
	run()
	run()
	var current models.AddressBookSubscription
	check(db.First(&current, "id=?", book.ID).Error)
	var live []models.Contact
	check(db.Find(&live).Error)
	var after models.ContactSubscriptionState
	check(db.First(&after, "contact_id=?", id).Error)
	t.Logf("token=%s contacts=%d PUT=%d", ptrToStr(current.DistantSyncToken), len(live), puts)
	if replaced {
		var replacement models.Contact
		check(db.First(&replacement, "distant_uuid=?", "another").Error)
		if len(live) != 2 || replacement.ID == id || replacement.ID == other || after.DistantURI == path || !after.PushRequested {
			t.Fatal("replacement displaced the unconfirmed owner or inherited its queued PUT")
		}
	} else if len(live) != 1 || live[0].ID != id {
		t.Fatal("deleted the wrong contact")
	}
	if ptrToStr(current.DistantSyncToken) != "next" || puts != 1 || !after.PendingCreate || after.CardDigest != pending.CardDigest {
		t.Fatal("one ambiguous deletion blocked the collection or lost confirmation evidence")
	}
	if replaced {
		client.getAddrObjFn = func(ctx context.Context, p string) (*carddav.AddressObject, error) {
			if p != after.DistantURI {
				t.Fatal("read the replacement as our own card")
			}
			ctx.Value(davConditionKey{}).(*davWriteCondition).status = 404
			return nil, errors.New("new reservation empty")
		}
		client.queryFn = func(_ context.Context, _ string, q *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
			if q.PropFilters[0].TextMatches[0].Text != id {
				t.Fatal("wrong UID lookup")
			}
			return []carddav.AddressObject{{Path: "/people/assigned.vcf", Card: sent, ETag: "saved"}}, nil
		}
		pull.SetClientFactory(factory)
		result, err := pull.SyncSubscription(context.Background(), book.ID, vault)
		check(err)
		var recovered models.ContactSubscriptionState
		check(db.First(&recovered, "contact_id=?", id).Error)
		t.Logf("manual recovery errors=%d PUT=%d accepted=%s", result.Errors, puts, recovered.DistantEtag)
		if result.Errors != 0 || puts != 1 || recovered.PendingCreate || recovered.PushRequested || recovered.DistantURI != "/people/assigned.vcf" || recovered.DistantEtag != "saved" {
			t.Fatal("lost staged creation receipt")
		}
	}
}

func TestDavBookEscapedPath(t *testing.T) {
	for _, tc := range []struct {
		name, initial, next string
		keep                bool
	}{
		{"trailing", "/books/a%40b/", "/books/a%40b", true},
		{"encoded-slash", "/books/a%2Fb/", "/books/a/b/", false},
		{"encoded-end", "/books/end%2F", "/books/end", false},
		{"hex-case", "/books/a%2fb", "/books/a%2Fb", true},
		{"unreserved", "/books/%7Eteam/", "/books/~team", true},
	} {
		for _, entry := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/endpoint=%t", tc.name, entry), func(t *testing.T) {
				pull, books, _, vault, user, _ := setupDavSyncTest(t)
				id := createPublishedBirthday(t, pull.db, vault, user)
				book := createPushSubscription(t, books, vault, user, SyncWayBoth)
				set := func(path string) {
					req := dto.UpdateDavSubscriptionRequest{AddressBookPath: path}
					if entry {
						req = dto.UpdateDavSubscriptionRequest{URI: "https://dav.example.com" + path}
					}
					_, err := books.Update(book.ID, vault, req)
					checkDavPublication(t, err)
				}
				set(tc.initial)
				checkDavPublication(t, books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("start"), time.Now()))
				checkDavPublication(t, upsertContactSubscriptionState(pull.db, id, book.ID, strings.TrimSuffix(tc.initial, "/")+"/person.vcf", "old"))
				set(tc.next)
				var current models.AddressBookSubscription
				checkDavPublication(t, pull.db.First(&current, "id=?", book.ID).Error)
				var n int64
				checkDavPublication(t, pull.db.Model(&models.ContactSubscriptionState{}).Where("contact_id=?", id).Count(&n).Error)
				match := matchesDavBook(strings.TrimSuffix(tc.initial, "/")+"/person.vcf", &current)
				t.Logf("token=%s mappings=%d match=%v", ptrToStr(current.DistantSyncToken), n, match)
				if (n == 1) != tc.keep || (ptrToStr(current.DistantSyncToken) == "start") != tc.keep || (current.LastSynchronizedAt != nil) != tc.keep || match != tc.keep {
					t.Fatal("incorrect address book identity")
				}
			})
		}
	}
}

func TestDavProfileConflictProjection(t *testing.T) {
	for _, mode := range []string{"caught-up", "journal", "empty", "label", "event", "unchanged", "name", "remove-birthday", "add-birthday"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, _, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			check := func(err error) { t.Helper(); checkDavPublication(t, err) }
			id := createPublishedBirthday(t, db, vault, user)
			var birth models.ContactImportantDate
			check(db.First(&birth, "contact_id=?", id).Error)
			if mode == "add-birthday" {
				check(NewImportantDateService(db).Delete(birth.ID, id, vault))
			}
			book := createPushSubscription(t, books, vault, user, SyncWayPull)
			_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
			check(err)
			check(books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("start"), time.Now()))
			path := "/people/person.vcf"
			check(upsertContactSubscriptionState(db, id, book.ID, path, "old"))
			svc := NewContactService(db)
			reservation, err := svc.PrepareContactEdit(id, vault, user, dto.PrepareProfileSubmissionRequest{})
			check(err)
			req := dto.UpdateContactRequest{SubmissionID: reservation.SubmissionID, ChangedFields: &[]string{}}
			date := dto.CreateImportantDateRequest{Label: "Event", DatePrecision: "full", Year: new(2018), Month: new(7), Day: new(1)}
			local := false
			switch mode {
			case "name", "unchanged":
				req.ChangedFields = &[]string{"first_name"}
				req.FirstName = "River"
				if mode == "name" {
					req.FirstName = "Local"
					local = true
				}
			case "event", "add-birthday":
				if mode == "add-birthday" {
					date.ContactImportantDateTypeID = birth.ContactImportantDateTypeID
					local = true
				}
				req.ImportantDateChanges = &dto.ImportantDateChangesRequest{Create: []dto.CreateImportantDateRequest{date}}
			case "remove-birthday":
				req.ImportantDateChanges = &dto.ImportantDateChangesRequest{Delete: []uint{birth.ID}}
				local = true
			}
			switch mode {
			case "caught-up":
				_, err = svc.MarkCaughtUp(id, vault, user)
			case "journal":
				journal, e := NewJournalService(db).Create(vault, dto.CreateJournalRequest{Name: "Visits"})
				check(e)
				_, err = NewPostService(db).Create(journal.ID, vault, dto.CreatePostRequest{Title: "Lunch", WrittenAt: time.Now(), ContactIDs: []string{id}, UpdateLastContacted: true})
			default:
				_, err = svc.UpdateContact(id, vault, user, req)
			}
			check(err)
			if mode == "label" {
				label := createTestLabel(t, db, vault)
				_, err := NewContactLabelService(db).Add(id, vault, dto.AddContactLabelRequest{LabelID: label.ID})
				check(err)
			}
			obj := carddav.AddressObject{Path: path, ETag: "remote", Card: makeVCard("Remote", "", id)}
			obj.Card.SetValue("BDAY", "1992-04-10")
			client := &mockCardDAVClient{
				syncCollFn: func(context.Context, string, *carddav.SyncQuery) (*carddav.SyncResponse, error) {
					return &carddav.SyncResponse{SyncToken: "changed", Updated: []carddav.AddressObject{obj}}, nil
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
					t.Fatalf("pull=%+v", result)
				}
			}
			var person models.Contact
			check(db.First(&person, "id=?", id).Error)
			if (mode == "caught-up" || mode == "journal") && person.LastTalkedTo == nil {
				t.Error("last contact lost")
			}
			var state models.ContactSubscriptionState
			check(db.First(&state, "contact_id=?", id).Error)
			var dates []models.ContactImportantDate
			check(db.Where("contact_id=? AND contact_important_date_type_id=?", id, *birth.ContactImportantDateTypeID).Find(&dates).Error)
			t.Logf("name=%s accepted=%s rejected=%s birthdays=%d", ptrToStr(person.FirstName), state.DistantEtag, state.RejectedEtag, len(dates))
			if local {
				if ptrToStr(person.FirstName) == "Remote" || state.RejectedEtag != "remote" || mode == "remove-birthday" && len(dates) != 0 {
					t.Fatal("real local edit lost")
				}
			} else if ptrToStr(person.FirstName) != "Remote" || state.DistantEtag != "remote" || state.RejectedEtag != "" || len(dates) != 1 || *dates[0].Day != 10 {
				t.Fatal("local-only save rejected remote birthday")
			}
		})
	}
}

// Measure retained data between requests, not transient decoder allocations.
// The last response changes version, so even the first card must stay unapplied.
func TestDavPhotoSnapshot(t *testing.T) {
	pull, books, _, vault, user, _ := setupDavSyncTest(t)
	book := createPushSubscription(t, books, vault, user, SyncWayPull)
	check := func(err error) { t.Helper(); checkDavPublication(t, err) }
	_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
	check(err)
	check(books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("start"), time.Now()))
	const count = 301
	listing := make([]carddav.AddressObject, count)
	for i := range listing {
		listing[i] = carddav.AddressObject{Path: fmt.Sprintf("/people/%d.vcf", i), ETag: "listed"}
	}
	var start, end runtime.MemStats
	batch := 0
	client := &mockCardDAVClient{
		syncCollFn: func(context.Context, string, *carddav.SyncQuery) (*carddav.SyncResponse, error) {
			return &carddav.SyncResponse{SyncToken: "end", Updated: listing}, nil
		},
		multiGetFn: func(_ context.Context, _ string, q *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
			batch++
			if batch == 1 {
				runtime.GC()
				runtime.ReadMemStats(&start)
			}
			result := make([]carddav.AddressObject, len(q.Paths))
			for i, path := range q.Paths {
				card := makeVCard("Photo", "", path)
				card.SetValue("PHOTO", strings.Repeat("A", 256<<10))
				result[i] = carddav.AddressObject{Path: path, ETag: "listed", Card: card}
			}
			if len(result) == 1 {
				runtime.GC()
				runtime.ReadMemStats(&end)
				result[0].ETag = "changed"
			}
			return result, nil
		},
	}
	pull.SetClientFactory(&mockCardDAVClientFactory{client: client})
	result, err := pull.SyncSubscription(context.Background(), book.ID, vault)
	check(err)
	var current models.AddressBookSubscription
	check(pull.db.First(&current, "id=?", book.ID).Error)
	var n int64
	check(pull.db.Model(&models.Contact{}).Count(&n).Error)
	growth := int64(end.HeapAlloc) - int64(start.HeapAlloc)
	t.Logf("batches=%d live heap growth=%d contacts=%d token=%s errors=%d", batch, growth, n, ptrToStr(current.DistantSyncToken), result.Errors)
	if batch != 7 || n != 0 || result.Errors != 1 || ptrToStr(current.DistantSyncToken) != "start" {
		t.Fatal("partial snapshot applied")
	}
	if growth > 40<<20 {
		t.Error("retained earlier batches of photo payloads")
	}
}

func TestDavSnapshotStagingRecovery(t *testing.T) {
	pull, books, cards, vault, user, _ := setupDavSyncTest(t)
	db := pull.db
	check := func(err error) { t.Helper(); checkDavPublication(t, err) }
	book := createPushSubscription(t, books, vault, user, SyncWayPull)
	_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
	check(err)
	// The first and last changed cards trade hrefs. They must both use
	// the verified snapshot when replaying deferred replacements.
	listing := make([]carddav.AddressObject, 51)
	occupants := make(map[string]string)
	for i := range listing {
		path := fmt.Sprintf("/people/%d.vcf", i)
		contact, err := NewContactService(db).CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Initial"})
		check(err)
		check(upsertContactSubscriptionState(db, contact.ID, book.ID, path, "prior"))
		listing[i] = carddav.AddressObject{Path: path, ETag: "new"}
		occupants[path] = contact.ID
	}
	first, last := listing[0].Path, listing[50].Path
	occupants[first], occupants[last] = occupants[last], occupants[first]
	check(books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("start"), time.Now()))
	client := &mockCardDAVClient{
		syncCollFn: func(context.Context, string, *carddav.SyncQuery) (*carddav.SyncResponse, error) {
			return &carddav.SyncResponse{SyncToken: "end", Updated: listing}, nil
		},
		multiGetFn: func(_ context.Context, _ string, q *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
			var rows []carddav.AddressObject
			for _, path := range q.Paths {
				card := makeVCard("Updated", "", occupants[path])
				card.SetValue("BDAY", "2000-02-29")
				rows = append(rows, carddav.AddressObject{Path: path, Card: card, ETag: "new"})
			}
			return rows, nil
		},
	}
	dir := t.TempDir()
	for i := range 3 {
		location := dir
		if i == 0 {
			location = filepath.Join(dir, "missing")
		}
		t.Setenv("TMPDIR", location)
		svc := NewDavSyncService(db, books, cards)
		svc.SetClientFactory(&mockCardDAVClientFactory{client: client})
		result, err := svc.SyncSubscription(context.Background(), book.ID, vault)
		check(err)
		var current models.AddressBookSubscription
		check(db.First(&current, "id=?", book.ID).Error)
		var states []models.ContactSubscriptionState
		check(db.Where("address_book_subscription_id=?", book.ID).Find(&states).Error)
		var count int64
		check(db.Model(&models.ContactImportantDate{}).Where("year=? AND month=2 AND day=29", 2000).Count(&count).Error)
		files, err := os.ReadDir(dir)
		check(err)
		t.Logf("run=%d token=%s result=%+v bindings=%d birthdays=%d files=%d", i, ptrToStr(current.DistantSyncToken), result, len(states), count, len(files))
		if len(files) != 0 || len(states) != 51 {
			t.Fatal("unexpected residue")
		}
		if i == 0 {
			if result.Errors != 1 || ptrToStr(current.DistantSyncToken) != "start" || count != 0 {
				t.Fatal("staging failure advanced state")
			}
			continue
		}
		if result.Errors != 0 || result.Created != 0 || ptrToStr(current.DistantSyncToken) != "end" || count != 51 || i == 1 && result.Updated != 51 || i == 2 && result.Skipped != 51 {
			t.Fatal("incomplete recovery")
		}
		for _, state := range states {
			if occupants[state.DistantURI] != state.ContactID || state.DistantEtag != "new" {
				t.Fatal("wrong owner after swap")
			}
		}
	}
}

func TestDavReplacementApplicationRollback(t *testing.T) {
	for _, mode := range []string{"reuse", "swap", "full"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			check := func(err error) { t.Helper(); checkDavPublication(t, err) }
			book := createPushSubscription(t, books, vault, user, SyncWayPull)
			_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
			check(err)
			const a, b = "/people/a.vcf", "/people/b.vcf"
			original := []carddav.AddressObject{
				{Path: a, ETag: "one", Card: makeVCard("Aster", "", "aster")},
				{Path: b, ETag: "two", Card: makeVCard("Birch", "", "birch")},
			}
			remote := original
			token := "initial"
			var deleted []string
			client := &mockCardDAVClient{
				syncCollFn: func(context.Context, string, *carddav.SyncQuery) (*carddav.SyncResponse, error) {
					if mode == "full" {
						return nil, errors.New("sync unavailable")
					}
					return &carddav.SyncResponse{SyncToken: token, Updated: remote, Deleted: deleted}, nil
				},
				multiGetFn: func(context.Context, string, *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
					return remote, nil
				},
				queryFn: func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
					return remote, nil
				},
			}
			syncBook := func() *dto.TriggerSyncResponse {
				svc := NewDavSyncService(db, books, cards)
				svc.SetClientFactory(&mockCardDAVClientFactory{client: client})
				result, err := svc.SyncSubscription(t.Context(), book.ID, vault)
				check(err)
				return result
			}
			if r := syncBook(); r.Created != 2 || r.Errors != 0 {
				t.Fatalf("initial imports: %+v", r)
			}
			var before models.AddressBookSubscription
			check(db.First(&before, "id=?", book.ID).Error)
			var left, right models.Contact
			check(db.Where("distant_uuid=?", "aster").First(&left).Error)
			check(db.Where("distant_uuid=?", "birch").First(&right).Error)
			note := models.Note{ContactID: right.ID, VaultID: vault, Body: "Local note"}
			check(db.Create(&note).Error)
			invalid := makeVCard("Renamed", "", "aster")
			invalid.Set(vcard.FieldTelephone, &vcard.Field{Value: "sip:aster@example.org", Params: vcard.Params{"VALUE": {"uri"}}})
			remote = []carddav.AddressObject{{Path: b, ETag: "renamed", Card: invalid}}
			token = "replacement"
			if mode == "swap" {
				// The first card has already changed the other contact when the second fails.
				remote = append([]carddav.AddressObject{{Path: a, ETag: "changed", Card: makeVCard("Changed", "", "birch")}}, remote...)
			} else {
				deleted = []string{a}
			}
			for attempt := range 3 {
				if attempt > 0 {
					remote, deleted, token = original, nil, "restored"
				}
				result := syncBook()
				var current models.AddressBookSubscription
				check(db.First(&current, "id=?", book.ID).Error)
				var contacts []models.Contact
				var states []models.ContactSubscriptionState
				check(db.Where("vault_id=?", vault).Find(&contacts).Error)
				check(db.Where("address_book_subscription_id=?", book.ID).Find(&states).Error)
				owners := map[string]string{}
				for _, state := range states {
					owners[state.DistantURI] = state.ContactID
				}
				t.Logf("attempt=%d contacts=%d mappings=%d token=%q result=%+v", attempt, len(contacts), len(states), ptrToStr(current.DistantSyncToken), result)
				if len(contacts) != 2 || len(states) != 2 || owners[a] != left.ID || owners[b] != right.ID || result.Created+result.Deleted+result.Updated != 0 {
					t.Error("partially committed replacement or split original identities")
				}
				if attempt == 0 {
					if result.Errors != 1 || ptrToStr(current.DistantSyncToken) != ptrToStr(before.DistantSyncToken) || !current.LastSynchronizedAt.Equal(*before.LastSynchronizedAt) {
						t.Error("failure lost checkpoint")
					}
				} else if result.Errors != 0 || result.Skipped != 2 || mode != "full" && ptrToStr(current.DistantSyncToken) != "restored" {
					t.Error("failed to recover original revisions")
				}
				for _, c := range contacts {
					if c.ID == left.ID && (ptrToStr(c.FirstName) != "Aster" || ptrToStr(c.DistantUUID) != "aster") || c.ID == right.ID && (ptrToStr(c.FirstName) != "Birch" || ptrToStr(c.DistantUUID) != "birch") {
						t.Error("original content changed")
					}
				}
				calendarRowCount(t, db.Where("id=? AND contact_id=?", note.ID, right.ID), &models.Note{}, 1)
			}
		})
	}
}

func TestDavSwapDuringBulkMove(t *testing.T) {
	pull, books, _, vault, user, account := setupDavSyncTest(t)
	db := pull.db
	if db.Dialector.Name() != "postgres" {
		t.Skip("requires independent row locks")
	}
	target, err := NewVaultService(db).CreateVault(account, user, dto.CreateVaultRequest{Name: "Destination"}, "en")
	checkDavPublication(t, err)
	book := createPushSubscription(t, books, vault, user, SyncWayPull)
	ids := []string{createPublishedBirthday(t, db, vault, user), createPublishedBirthday(t, db, vault, user)}
	if ids[0] < ids[1] {
		ids[0], ids[1] = ids[1], ids[0]
	}
	paths := []string{"/people/oak.vcf", "/people/elm.vcf"}
	changes := davCollectionPaths{paths: make(map[string]bool)}
	for i, id := range ids {
		checkDavPublication(t, upsertContactSubscriptionState(db, id, book.ID, paths[i], "old"))
		incoming := ids[1-i]
		card := makeVCard("River", "", incoming)
		card.SetValue("BDAY", fmt.Sprintf("199204%d", 10+i))
		changes.deferred = append(changes.deferred, davCollectionRevision{
			AddressObject: carddav.AddressObject{Card: card, Path: paths[i], ETag: "new"}, uid: incoming,
		})
	}
	var sub models.AddressBookSubscription
	checkDavPublication(t, db.First(&sub, "id=?", book.ID).Error)
	sub.LastSynchronizedAt = new(time.Now().UTC())
	testutil.RunWithLockContention(t, db, "contacts", "FOR UPDATE", func() error {
		var result dto.TriggerSyncResponse
		pull.finishCollection(&changes, &sub, account, &result)
		if result.Errors != 0 || result.Updated != 2 {
			return fmt.Errorf("swap: %+v", result)
		}
		return nil
	}, func() error {
		_, err := NewContactMoveService(db).MoveMany(ids, vault, target.ID, user)
		return err
	})
	var mappings int64
	checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Where("address_book_subscription_id=?", book.ID).Count(&mappings).Error)
	if mappings != 0 {
		t.Fatalf("source retained %d mappings after move", mappings)
	}
	for i, id := range ids {
		checkDavPublication(t, db.First(&models.Contact{}, "id=? AND vault_id=?", id, target.ID).Error)
		var dates []models.ContactImportantDate
		checkDavPublication(t, db.Find(&dates, "contact_id=?", id).Error)
		if len(dates) != 1 || *dates[0].Day != 11-i {
			t.Fatalf("swapped owner %d dates=%+v", i, dates)
		}
		var pending []models.ContactReminderScheduled
		checkDavPublication(t, db.Where("contact_reminder_id IN (?) AND triggered_at IS NULL", db.Model(&models.ContactReminder{}).Select("id").Where("contact_id=?", id)).Find(&pending).Error)
		if len(pending) != 1 || !strings.HasSuffix(ptrToStr(pending[0].StartDate), fmt.Sprintf("-04-%d", 11-i)) {
			t.Fatalf("swapped owner %d schedules=%+v", i, pending)
		}
	}
}

// A rename and reuse can involve two cards but just one existing owner.
// The renamed card reschedules its anniversary before the new card is created.
func TestDavRenameAndReuseDuringMove(t *testing.T) {
	pull, books, _, vault, user, account := setupDavSyncTest(t)
	db := pull.db
	if db.Dialector.Name() != "postgres" {
		t.Skip("requires independent row locks")
	}
	check := func(err error) { t.Helper(); checkDavPublication(t, err) }
	from, err := NewVaultService(db).CreateVault(account, user, dto.CreateVaultRequest{Name: "Source"}, "en")
	check(err)
	moving := createPublishedBirthday(t, db, from.ID, user)
	owner, err := NewContactService(db).CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Elm"})
	check(err)
	_, err = NewImportantDateService(db).Create(owner.ID, vault, dto.CreateImportantDateRequest{
		Label: "Anniversary", Year: new(2000), Month: new(6), Day: new(10), DatePrecision: "full", RemindMe: new(true),
	})
	check(err)
	book := createPushSubscription(t, books, vault, user, SyncWayPull)
	const old, renamed = "/people/old.vcf", "/people/renamed.vcf"
	check(upsertContactSubscriptionState(db, owner.ID, book.ID, old, "prior"))
	var sub models.AddressBookSubscription
	check(db.First(&sub, "id=?", book.ID).Error)
	sub.LastSynchronizedAt = new(time.Now().UTC())
	first := makeVCard("Elm", "", owner.ID)
	first.SetValue("X-ANNIVERSARY", "2000-06-11")
	next := makeVCard("Oak", "", "oak")
	next.SetValue("BDAY", "2000-02-29")
	changes := davCollectionPaths{paths: make(map[string]bool), updated: map[string]bool{old: true, renamed: true}, peer: davPeerReport{stableID: true}}
	var result dto.TriggerSyncResponse
	for _, obj := range []carddav.AddressObject{
		{Path: renamed, Card: first, ETag: "changed"},
		{Path: old, Card: next, ETag: "changed"},
	} {
		pull.upsertFromObject(obj, &sub, account, &result, &changes)
	}
	if len(changes.deferred) != 2 {
		t.Fatalf("expected both revisions to wait, got %d: %+v", len(changes.deferred), result)
	}
	testutil.RunWithLockContention(t, db, "users", "FOR NO KEY UPDATE", func() error {
		pull.finishCollection(&changes, &sub, account, &result)
		if result.Errors != 0 || result.Created != 1 || result.Updated != 1 {
			return fmt.Errorf("rename and reuse: %+v", result)
		}
		return nil
	}, func() error {
		_, err := NewContactMoveService(db).Move(moving, from.ID, vault, user)
		return err
	})
	var link models.ContactSubscriptionState
	check(db.First(&link, "address_book_subscription_id=? AND distant_uri=?", book.ID, old).Error)
	if link.ContactID == owner.ID {
		t.Fatal("new birthday retained previous owner")
	}
	check(db.First(&models.ContactSubscriptionState{}, "contact_id=? AND distant_uri=?", owner.ID, renamed).Error)
	check(db.First(&models.ContactImportantDate{}, "contact_id=? AND month=2 AND day=29", link.ContactID).Error)
	check(db.First(&models.Contact{}, "id=? AND vault_id=?", moving, vault).Error)
	for id, day := range map[string]string{moving: "-04-09", owner.ID: "-06-11"} {
		var pending []models.ContactReminderScheduled
		check(db.Where("contact_reminder_id IN (?) AND triggered_at IS NULL", db.Model(&models.ContactReminder{}).Select("id").Where("contact_id=?", id)).Find(&pending).Error)
		if len(pending) != 1 || !strings.HasSuffix(ptrToStr(pending[0].StartDate), day) {
			t.Fatalf("expected one %s schedule, got %+v", day, pending)
		}
	}
}
