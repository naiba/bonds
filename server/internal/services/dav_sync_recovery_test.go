package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

func TestDavDiscoveryRecoversCreation(t *testing.T) {
	for _, mode := range []string{"scheduled", "edit", "late_discovery"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			id := createPublishedBirthday(t, pull.db, vault, user)
			book := createPushSubscription(t, books, vault, user, SyncWayBoth)
			const actual = "/addressbooks/user/default/"
			discoveries, refused, created := 0, 0, 0
			client := &mockCardDAVClient{
				findAddrBooksFn: func(context.Context, string) ([]carddav.AddressBook, error) {
					discoveries++
					if mode == "late_discovery" && discoveries < 3 {
						return nil, errors.New("discovery unavailable")
					}
					return []carddav.AddressBook{{Path: actual}}, nil
				},
				queryFn: func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
					return nil, nil
				},
				putAddrObjFn: func(ctx context.Context, path string, card vcard.Card) (*carddav.AddressObject, error) {
					cond := ctx.Value(davConditionKey{}).(*davWriteCondition)
					cond.sent = true
					if cond.etag != "" || card.Value("UID") != id {
						t.Fatal("creation lost its identity")
					}
					if path == "https://dav.example.com/contacts/"+id+".vcf" {
						refused++
						cond.status = 404
						return nil, errors.New("no collection here")
					}
					want := "1992-04-09"
					if mode == "edit" {
						want = "1992-04-10"
					}
					if path != actual+id+".vcf" || card.Value("BDAY") != want {
						t.Fatalf("wrong creation %s %s", path, card.Value("BDAY"))
					}
					created++
					return &carddav.AddressObject{Path: path, ETag: "created", Card: card}, nil
				},
			}
			factory := &mockCardDAVClientFactory{client: client}
			publish := func() {
				push := NewDavPushService(pull.db, books, cards)
				push.SetClientFactory(factory)
				push.PushContactChange(id, vault)
			}
			publish()
			if refused != 1 {
				t.Fatal("missing initial 404")
			}
			scan := func() error {
				syncer := NewDavSyncService(pull.db, books, cards)
				syncer.SetClientFactory(factory)
				_, err := syncer.syncSubscription(context.Background(), book.ID, vault, true)
				return err
			}
			if mode == "late_discovery" {
				for range 2 {
					if scan() == nil {
						t.Fatal("failed discovery not reported")
					}
				}
			}
			checkDavPublication(t, scan())
			var sub models.AddressBookSubscription
			checkDavPublication(t, pull.db.First(&sub, "id=?", book.ID).Error)
			if sub.AddressBookPath != actual {
				t.Fatal("book was not discovered")
			}
			attempts := refused
			if mode == "edit" {
				editPublishedBirthday(t, pull.db, id, vault, 10)
				publish()
			}
			checkDavPublication(t, scan())
			checkDavPublication(t, scan())
			var state models.ContactSubscriptionState
			checkDavPublication(t, pull.db.First(&state, "contact_id=?", id).Error)
			t.Logf("discoveries=%d entry PUTs=%d -> %d actual creations=%d pending=%t", discoveries, attempts, refused, created, state.PendingCreate)
			if refused != attempts || created != 1 || state.DistantURI != actual+id+".vcf" || state.PendingCreate || state.PushRequested || state.DistantEtag != "created" {
				t.Fatal("discovered book did not receive exactly one creation")
			}
		})
	}
}

func TestDavDiscoveryPreservesReservations(t *testing.T) {
	const entry = "https://dav.example.com/people/"
	for _, tc := range []struct {
		name, book, path, digest, etag string
		reset                          bool
	}{
		{"entry_point", "/actual/", "/people/new.vcf", "", "", true},
		{"same_collection", "/people", entry + "alternative.vcf", "", "", false},
		{"absolute_collection", entry, "/people/alternative.vcf", "", "", false},
		{"reserved_in_book", "/actual/", "/actual/alternative.vcf", "", "", false},
		{"unknown_receipt", "/actual/", entry + "pending.vcf", "pending", "", false},
		{"known_version", "/actual/", entry + "original.vcf", "", "known", false},
		{"other_collection", "/actual/", entry + "archive/original.vcf", "", "", false},
		{"unresolved", "", entry + "new.vcf", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			book := models.AddressBookSubscription{URI: entry, AddressBookPath: tc.book}
			state := models.ContactSubscriptionState{PendingCreate: true, DistantURI: tc.path, CardDigest: tc.digest, DistantEtag: tc.etag}
			if provisionalDavReservation(&book, state) != tc.reset {
				t.Fatal("incorrect decision for", tc.path)
			}
			state.PendingCreate = false
			if provisionalDavReservation(&book, state) {
				t.Fatal("established mapping lost")
			}
		})
	}
}

func TestDavDeletionCheckpoint(t *testing.T) {
	for _, mode := range []string{"unavailable", "expired", "nested", "truncated", "missing_token", "range", "partial", "duplicate_href", "equivalent_href", "conflicting_status", "invalid_text", "malformed_status", "foreign_status", "foreign_token"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, _, vault, user, _ := setupDavSyncTest(t)
			id := createPublishedBirthday(t, pull.db, vault, user)
			path := "/people/birthday.vcf"
			if mode == "equivalent_href" {
				path = "/%70eople/birthday.vcf"
			}
			var recovered atomic.Bool
			var incremental, full atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || r.Method != "REPORT" || r.URL.Path != "/people/" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/xml")
				delta := strings.Contains(string(body), "previous")
				if delta {
					incremental.Add(1)
				} else {
					full.Add(1)
				}
				if delta && !recovered.Load() {
					switch mode {
					case "expired", "nested", "truncated":
						w.WriteHeader(403)
						condition := "<valid-sync-token/>"
						if mode == "nested" {
							condition = "<detail>" + condition + "</detail>"
						}
						doc := "<error xmlns=\"DAV:\">" + condition + "</error>"
						if mode == "truncated" {
							doc = strings.TrimSuffix(doc, "</error>")
						}
						fmt.Fprint(w, doc)
						return
					case "range":
						w.Header().Set("Content-Range", "bytes 0-7/500")
					case "missing_token", "partial", "duplicate_href", "equivalent_href", "conflicting_status", "invalid_text", "malformed_status", "foreign_status", "foreign_token":
					default:
						w.WriteHeader(503)
						return
					}
				}
				w.WriteHeader(207)
				fmt.Fprint(w, "<multistatus xmlns=\"DAV:\">")
				if delta {
					if !recovered.Load() && mode == "partial" {
						fmt.Fprint(w, "<response><href>/people/other.vcf</href><status>HTTP/1.1 200 OK</status></response>")
					}
					deletion := "<response><href>" + path + "</href><status>HTTP/1.1 404 Not Found</status></response>"
					if !recovered.Load() {
						switch mode {
						case "duplicate_href":
							fmt.Fprint(w, deletion)
						case "equivalent_href":
							fmt.Fprint(w, strings.Replace(deletion, "%70", "p", 1))
						case "conflicting_status":
							deletion = strings.Replace(deletion, "<status>", "<status>HTTP/1.1 200 OK</status><status>", 1)
						case "malformed_status":
							deletion = strings.Replace(deletion, "HTTP/1.1 404 Not Found", "unknown 404 status", 1)
						case "foreign_status":
							deletion = strings.Replace(deletion, "<status>", "<status>HTTP/1.1 200 OK</status><status xmlns='urn:extension'>", 1)
						case "invalid_text":
							fmt.Fprint(w, "incomplete batch")
						}
					}
					fmt.Fprint(w, deletion)
					if recovered.Load() || mode != "missing_token" {
						fmt.Fprint(w, "<sync-token>next</sync-token>")
						if mode == "foreign_token" && !recovered.Load() {
							fmt.Fprint(w, "<sync-token xmlns='urn:extension'>other</sync-token>")
						}
					}
				}
				fmt.Fprint(w, "</multistatus>")
			}))
			defer server.Close()
			book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: server.URL + "/", Username: "test", Password: "test", AddressBookPath: "/people/", SyncWay: SyncWayBoth})
			checkDavPublication(t, err)
			checkDavPublication(t, upsertContactSubscriptionState(pull.db, id, book.ID, path, "old"))
			checkpoint := time.Now().Add(-time.Hour).UTC().Truncate(time.Microsecond)
			checkDavPublication(t, books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("previous"), checkpoint))
			run := func(want int, token string, remaining int64) {
				t.Helper()
				result, err := pull.SyncSubscription(context.Background(), book.ID, vault)
				checkDavPublication(t, err)
				var sub models.AddressBookSubscription
				checkDavPublication(t, pull.db.First(&sub, "id=?", book.ID).Error)
				t.Logf("incremental=%d full=%d token=%q result=%+v", incremental.Load(), full.Load(), ptrToStr(sub.DistantSyncToken), result)
				if result.Errors != want || ptrToStr(sub.DistantSyncToken) != token || want > 0 && !sub.LastSynchronizedAt.Equal(checkpoint) || result.Deleted != int(1-remaining) {
					t.Error("wrong deletion or checkpoint")
				}
				// Soft deletion keeps reminder history, but hides it and removes future sends.
				var history, visible int64
				checkDavPublication(t, pull.db.Model(&models.ContactReminder{}).Where("contact_id=?", id).Count(&history).Error)
				checkDavPublication(t, pull.db.Model(&models.ContactReminder{}).Joins("JOIN contacts ON contacts.id=contact_reminders.contact_id AND contacts.deleted_at IS NULL").Where("contact_id=?", id).Count(&visible).Error)
				if history != 1 || visible != remaining {
					t.Errorf("history=%d visible=%d want 1 and %d", history, visible, remaining)
				}
				for _, row := range []any{&models.Contact{}, &models.ContactReminderScheduled{}, &models.ContactSubscriptionState{}} {
					var count int64
					checkDavPublication(t, pull.db.Model(row).Count(&count).Error)
					if count != remaining {
						t.Errorf("%T remaining=%d want %d", row, count, remaining)
					}
				}
			}
			if mode == "expired" {
				run(0, "", 1)
				if full.Load() != 2 {
					t.Fatal("expected full REPORT and query")
				}
				return
			}
			run(1, "previous", 1)
			recovered.Store(true)
			run(0, "next", 0)
			if incremental.Load() != 2 {
				t.Error("deletion was not replayed")
			}
		})
	}
}

func TestDavManualRecoveryResult(t *testing.T) {
	for _, way := range []uint8{SyncWayPush, SyncWayBoth} {
		t.Run(fmt.Sprint(way), func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			id := createPublishedBirthday(t, pull.db, vault, user)
			book := createPushSubscription(t, books, vault, user, way)
			_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
			checkDavPublication(t, err)
			checkDavPublication(t, books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("start"), time.Now()))
			checkDavPublication(t, pull.db.Create(&models.ContactSubscriptionState{ContactID: "departed", AddressBookSubscriptionID: book.ID, DistantURI: "/people/departed.vcf", DistantEtag: "known", RetiringUID: new("departed")}).Error)
			push := NewDavPushService(pull.db, books, cards)
			_, err = push.requestDavPushes([]string{id}, vault)
			checkDavPublication(t, err)
			puts, deletes, pulls := 0, 0, 0
			client := &mockCardDAVClient{
				putAddrObjFn: func(ctx context.Context, path string, card vcard.Card) (*carddav.AddressObject, error) {
					puts++
					c := ctx.Value(davConditionKey{}).(*davWriteCondition)
					if c.etag != "" || path != "/people/"+id+".vcf" {
						t.Fatal("incorrect create")
					}
					if puts == 1 {
						c.sent, c.status = true, 429
						return nil, errors.New("rate limited")
					}
					return &carddav.AddressObject{Path: path, Card: card, ETag: "published"}, nil
				},
				removeAllFn: func(ctx context.Context, path string) error {
					deletes++
					c := ctx.Value(davConditionKey{}).(*davWriteCondition)
					if c.etag != "known" || path != "/people/departed.vcf" {
						t.Fatal("incorrect withdrawal")
					}
					if deletes == 1 {
						c.status = 503
						return errors.New("offline")
					}
					return nil
				},
				syncCollFn: func(_ context.Context, _ string, q *carddav.SyncQuery) (*carddav.SyncResponse, error) {
					pulls++
					if way == SyncWayPush || pulls == 1 && q.SyncToken != "start" || pulls > 1 && q.SyncToken != "advanced" {
						t.Fatal("invalid pull checkpoint")
					}
					return &carddav.SyncResponse{SyncToken: "advanced"}, nil
				},
			}
			for index, want := range []int{2, 0, 0} {
				syncer := NewDavSyncService(pull.db, books, cards)
				syncer.SetClientFactory(&mockCardDAVClientFactory{client: client})
				result, err := syncer.SyncSubscription(context.Background(), book.ID, vault)
				checkDavPublication(t, err)
				t.Logf("errors=%d PUT=%d DELETE=%d pull=%d", result.Errors, puts, deletes, pulls)
				if result.Errors != want || puts != min(index+1, 2) || deletes != puts || way == SyncWayBoth && pulls != index+1 {
					t.Error("wrong operation counts")
				}
			}
			assertPublishedBirthday(t, pull.db, id, book.ID, "/people/"+id+".vcf", "published")
		})
	}
}

// Between listing and reading, the two remote cards can trade paths. A
// partial listing can make that same swap look like a replacement.
func TestDavSwapSnapshot(t *testing.T) {
	for _, mode := range []string{"paged", "page_failure", "page_cycle", "wrong_collection", "resource_failure", "page_error", "delta", "first", "first_missing_version", "blank_token", "expired", "trailing", "duplicate", "fallback", "missing_version", "ambiguous_version", "last_batch"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, _, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			var reminder models.ContactReminder
			checkDavPublication(t, db.First(&reminder).Error)
			other, err := NewContactService(db).CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Forest"})
			checkDavPublication(t, err)
			const a, b = "/people/a.vcf", "/people/b.vcf"
			listing := func(path, tag string) string {
				return fmt.Sprintf(`<d:response><d:href>%s</d:href><d:propstat><d:prop>%s</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`, path, tag)
			}
			tag := func(rev string) string { return `<d:getetag>"` + rev + `"</d:getetag>` }
			card := func(path, rev, uid, day string) string {
				return davAddressResult(path, `"`+rev+`"`, "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:"+uid+"\r\nFN:Reader\r\nBDAY:"+day+"\r\nEND:VCARD\r\n")
			}
			left, right := card(a, "new-a", other.ID, "19950711"), card(b, "new-b", id, "19920410")
			var recovered atomic.Bool
			var empty, queries, multi, continuations atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				if err != nil || r.Method != "REPORT" || r.URL.Path != "/people/" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				body := string(data)
				w.Header().Set("Content-Type", "application/xml")
				switch {
				case strings.Contains(body, "addressbook-query"):
					queries.Add(1)
					if mode == "fallback" || mode == "first_missing_version" {
						writeDavAddressResults(w, right+left)
					} else {
						w.WriteHeader(503)
					}
				case strings.Contains(body, "addressbook-multiget"):
					multi.Add(1)
					if strings.Contains(body, b) && !strings.Contains(body, a) {
						writeDavAddressResults(w, right)
						return
					}
					results := left
					if strings.Contains(body, b) {
						results += right
					}
					if mode == "last_batch" && !recovered.Load() {
						for i := range 49 {
							uid := fmt.Sprintf("tree-%d", i)
							results += card("/people/"+uid+".vcf", uid, uid, "20000101")
						}
					}
					writeDavAddressResults(w, results)
				case strings.Contains(body, "sync-collection"):
					if strings.HasPrefix(mode, "page") || mode == "wrong_collection" || mode == "resource_failure" {
						if strings.Contains(body, "next") {
							writeDavAddressResults(w, listing(a, tag("new-a"))+listing(b, tag("new-b"))+"<d:sync-token>next</d:sync-token>")
							return
						}
						href := "/people/"
						condition := "<d:number-of-matches-within-limits/>"
						if !recovered.Load() {
							switch mode {
							case "wrong_collection":
								href = "/other/"
							case "resource_failure":
								href = "/people/c.vcf"
							case "page_error":
								condition = "<d:quota-not-exceeded/>"
							}
						}
						marker := "<d:response><d:href>" + href + "</d:href><d:status>HTTP/1.1 507 Insufficient Storage</d:status><d:error>" + condition + "</d:error></d:response>"
						if strings.Contains(body, "cursor") {
							continuations.Add(1)
							if !recovered.Load() && mode == "page_failure" {
								w.WriteHeader(503)
								return
							}
							if !recovered.Load() && mode == "page_cycle" {
								writeDavAddressResults(w, marker+"<d:sync-token>start</d:sync-token>")
								return
							}
							writeDavAddressResults(w, listing(b, tag("new-b"))+"<d:sync-token>next</d:sync-token>")
							return
						}
						if !strings.Contains(body, "start") {
							t.Error("lost incremental token")
							w.WriteHeader(400)
							return
						}
						writeDavAddressResults(w, listing(a, tag("new-a"))+marker+"<d:sync-token>cursor</d:sync-token>")
						return
					}
					if mode == "expired" && strings.Contains(body, "start") {
						w.WriteHeader(403)
						fmt.Fprint(w, `<error xmlns="DAV:"><valid-sync-token/></error>`)
						return
					}
					if !strings.Contains(body, "start") && !strings.Contains(body, "next") {
						empty.Add(1)
					}
					results := listing(a, tag("new-a"))
					if recovered.Load() {
						results += listing(b, tag("new-b"))
					} else {
						switch mode {
						case "delta":
							results = listing(a, tag("prior"))
						case "last_batch":
							for i := range 49 {
								uid := fmt.Sprintf("tree-%d", i)
								results += listing("/people/"+uid+".vcf", tag(uid))
							}
							results += listing(b, tag("prior"))
						case "missing_version", "first_missing_version":
							results = listing(a, "")
						case "ambiguous_version":
							results = listing(a, tag("prior")+tag("new-a"))
						case "duplicate":
							results += results
						case "trailing", "blank_token":
						default:
							w.Header().Set("Content-Range", "bytes 0-700/1900")
						}
					}
					token := "next"
					if mode == "blank_token" && !recovered.Load() {
						token = "  "
					}
					writeDavAddressResults(w, results+"<d:sync-token>"+token+"</d:sync-token>")
					if mode == "trailing" && !recovered.Load() {
						fmt.Fprint(w, "<d:response>")
					}
				default:
					t.Errorf("unexpected REPORT")
				}
			}))
			defer server.Close()
			book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: server.URL + "/", Username: "test", Password: "test", AddressBookPath: "/people/", SyncWay: SyncWayBoth})
			checkDavPublication(t, err)
			checkDavPublication(t, upsertContactSubscriptionState(db, id, book.ID, a, "old"))
			checkDavPublication(t, upsertContactSubscriptionState(db, other.ID, book.ID, b, "previous"))
			var token *string
			switch mode {
			case "paged", "page_failure", "page_cycle", "wrong_collection", "resource_failure", "page_error", "delta", "expired", "missing_version", "ambiguous_version", "last_batch":
				token = new("start")
			}
			checkpoint := time.Now().UTC().Truncate(time.Microsecond)
			checkDavPublication(t, books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, token, checkpoint))
			for round := range 3 {
				recovered.Store(round != 0)
				res, err := pull.SyncSubscription(context.Background(), book.ID, vault)
				checkDavPublication(t, err)
				var current models.AddressBookSubscription
				checkDavPublication(t, db.First(&current, "id=?", book.ID).Error)
				got := ptrToStr(current.DistantSyncToken)
				t.Logf("round=%d empty=%d queries=%d reads=%d token=%q result=%+v", round, empty.Load(), queries.Load(), multi.Load(), got, res)
				if round == 0 && (token == nil || mode == "expired") && (empty.Load() != 1 || queries.Load() != 1 || multi.Load() != 0) {
					t.Error("partial initial listing must use an independent query")
				}
				if round == 0 && (strings.HasPrefix(mode, "page") || mode == "wrong_collection" || mode == "resource_failure") {
					var want int32
					if mode == "paged" || mode == "page_failure" || mode == "page_cycle" {
						want = 1
					}
					if continuations.Load() != want || queries.Load() != 0 || mode != "paged" && multi.Load() != 0 {
						t.Errorf("continuations=%d want %d, partial or fallback reads=%d/%d", continuations.Load(), want, multi.Load(), queries.Load())
					}
				}
				if round == 0 && mode != "paged" && mode != "fallback" && mode != "first_missing_version" {
					if res.Errors == 0 || res.Deleted+res.Created+res.Updated != 0 || got != ptrToStr(token) || !current.LastSynchronizedAt.Equal(checkpoint) {
						t.Error("unverified snapshot changed local state or checkpoint")
					}
					if mode == "last_batch" && multi.Load() != 2 {
						t.Error("second batch not reached")
					}
					assertBirthdayPublicationState(t, pull, id, book.ID, a, reminder.ID, 9, 2, 1, false)
					var state models.ContactSubscriptionState
					checkDavPublication(t, db.First(&state, "contact_id=?", other.ID).Error)
					if state.DistantURI != b || state.DistantEtag != "previous" {
						t.Fatal("other binding changed")
					}
					continue
				}
				want := "next"
				if round == 0 && mode != "paged" {
					want = ""
				}
				if res.Errors+res.Deleted+res.Created != 0 || got != want || round == 2 && res.Skipped != 2 {
					t.Errorf("unexpected recovery or replay")
				}
				assertMappedBirthday(t, pull, id, book.ID, b, reminder.ID, 10, 2)
				var state models.ContactSubscriptionState
				checkDavPublication(t, db.First(&state, "contact_id=?", other.ID).Error)
				if state.DistantURI != a || state.DistantEtag != "new-a" {
					t.Fatal("swap lost other owner")
				}
			}
		})
	}
}

// A later page can supersede a change that was visible when an earlier
// page was produced. Only the final revision of each href is readable.
func TestDavPagedDeletionAndRecreation(t *testing.T) {
	pull, books, _, vault, user, _ := setupDavSyncTest(t)
	id := createPublishedBirthday(t, pull.db, vault, user)
	const old = "/people/old.vcf"
	const fresh = "/people/new.vcf"
	remove := func(path string) string {
		return "<d:response><d:href>" + path + "</d:href><d:status>HTTP/1.1 404 Not Found</d:status></d:response>"
	}
	update := func(path string) string { return davAddressResult(path, `"v2"`, "") }
	const more = `<d:response><d:href>/people</d:href><d:status>HTTP/1.1 507 Insufficient Storage</d:status></d:response>`
	var pages, reads atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		body := string(data)
		switch {
		case strings.Contains(body, "addressbook-multiget"):
			if strings.Contains(body, old) || !strings.Contains(body, fresh) {
				t.Error("read superseded revision")
			}
			reads.Add(1)
			writeDavAddressResults(w, davAddressResult(fresh, `"v2"`, "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:fir\r\nFN:Fir\r\nBDAY:20000229\r\nEND:VCARD\r\n"))
		case strings.Contains(body, "begin"):
			pages.Add(1)
			writeDavAddressResults(w, update(old)+remove(fresh)+more+"<d:sync-token>middle</d:sync-token>")
		case strings.Contains(body, "middle"):
			pages.Add(1)
			writeDavAddressResults(w, more+remove(old)+"<d:sync-token>last</d:sync-token>")
		case strings.Contains(body, ">last<"):
			pages.Add(1)
			if fail.Load() {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(403)
				fmt.Fprint(w, `<error xmlns="DAV:"><valid-sync-token/></error>`)
				return
			}
			writeDavAddressResults(w, update(fresh)+"<d:sync-token>complete</d:sync-token>")
		case strings.Contains(body, "complete"):
			writeDavAddressResults(w, "<d:sync-token>complete</d:sync-token>")
		default:
			t.Error("unexpected fallback")
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: server.URL + "/", Username: "test", Password: "test", AddressBookPath: "/people/", SyncWay: SyncWayBoth})
	checkDavPublication(t, err)
	checkDavPublication(t, upsertContactSubscriptionState(pull.db, id, book.ID, old, "v1"))
	checkpoint := time.Now().Add(-time.Hour).UTC().Truncate(time.Microsecond)
	checkDavPublication(t, books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("begin"), checkpoint))
	for attempt := range 3 {
		fail.Store(attempt == 0)
		res, err := NewDavSyncService(pull.db, books, NewVCardService(pull.db)).SyncSubscription(t.Context(), book.ID, vault)
		checkDavPublication(t, err)
		var sub models.AddressBookSubscription
		checkDavPublication(t, pull.db.First(&sub, "id=?", book.ID).Error)
		var people []models.Contact
		checkDavPublication(t, pull.db.Preload("ImportantDates").Find(&people).Error)
		t.Logf("attempt=%d pages=%d reads=%d token=%q result=%+v", attempt, pages.Load(), reads.Load(), ptrToStr(sub.DistantSyncToken), res)
		if attempt == 0 {
			if res.Errors != 1 || res.Created+res.Updated+res.Deleted != 0 || len(people) != 1 || people[0].ID != id || !sub.LastSynchronizedAt.Equal(checkpoint) || ptrToStr(sub.DistantSyncToken) != "begin" || pages.Load() != 3 || reads.Load() != 0 {
				t.Fatal("failed continuation did not preserve checkpoint and owner")
			}
			continue
		}
		if res.Errors+res.Updated != 0 || res.Created != 2-attempt || res.Deleted != 2-attempt || pages.Load() != 6 || reads.Load() != 1 || ptrToStr(sub.DistantSyncToken) != "complete" || len(people) != 1 || people[0].ID == id || len(people[0].ImportantDates) != 1 || *people[0].ImportantDates[0].Day != 29 {
			t.Fatal("incorrect final revision or replay")
		}
		var schedules int64
		checkDavPublication(t, pull.db.Model(&models.ContactReminderScheduled{}).Count(&schedules).Error)
		if schedules != 0 {
			t.Fatalf("stale pending schedules=%d", schedules)
		}
	}
}
