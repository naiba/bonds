package services

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

// Exercise the actual HTTP preconditions and start a fresh publisher every
// time. No in-memory state is available after the server accepts a lost PUT.
func TestDavBirthdayRevisionRecovery(t *testing.T) {
	for _, mode := range []string{"unchanged", "changed", "changed_delete", "unchanged_delete", "changed_pull", "changed_after_loss", "changed_tagless_conflict", "lost_update", "moved_update", "moved_independent", "moved_missing", "moved_reused", "moved_reused_changed", "moved_reused_ambiguous", "moved_reused_delete", "local_wins", "local_wins_new_path", "legacy_null_etag", "assigned_retry", "interrupted_retry"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			movedUpdate := strings.HasPrefix(mode, "moved_")
			localWins := mode == "local_wins" || mode == "local_wins_new_path"
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			path := "/people/" + id + ".vcf"
			assigned := "/people/assigned.vcf"
			var mu sync.Mutex
			var remote carddav.AddressObject
			var writes, rejected, removed int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.Method == "REPORT" && movedUpdate && r.URL.Path == "/people/" {
					w.Header().Set("Content-Type", "application/xml")
					w.WriteHeader(http.StatusMultiStatus)
					fmt.Fprint(w, `<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav">`)
					for i := 0; i < 2 && mode != "moved_missing"; i++ {
						if i == 1 && mode != "moved_reused_ambiguous" {
							break
						}
						href := remote.Path
						if i == 1 {
							href = "/people/duplicate.vcf"
						}
						fmt.Fprintf(w, `<d:response><d:href>%s</d:href><d:propstat><d:prop><d:getetag>"%s"</d:getetag><c:address-data>`, href, remote.ETag)
						if err := vcard.NewEncoder(w).Encode(remote.Card); err != nil {
							t.Error(err)
						}
						fmt.Fprint(w, `</c:address-data></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
					}
					fmt.Fprint(w, `</d:multistatus>`)
					return
				}
				if r.Method == "REPORT" && mode == "assigned_retry" && r.URL.Path == "/people/" {
					w.Header().Set("Content-Type", "application/xml")
					w.WriteHeader(http.StatusMultiStatus)
					fmt.Fprintf(w, `<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav"><d:response><d:href>%s</d:href><d:propstat><d:prop><d:getetag>"published-1"</d:getetag><c:address-data>BEGIN:VCARD
VERSION:4.0
UID:%s
FN:River
BDAY:19920409
END:VCARD
</c:address-data></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`, assigned, id)
					return
				}
				if r.Method == "GET" {
					if r.URL.Path == path && remote.Path == assigned && strings.HasPrefix(mode, "moved_reused") {
						w.Header().Set("ETag", `"replacement"`)
						w.Header().Set("Content-Type", "text/vcard")
						fmt.Fprint(w, "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:other\r\nFN:Fern\r\nBDAY:19930507\r\nEND:VCARD\r\n")
						return
					}
					if r.URL.Path != remote.Path {
						w.WriteHeader(404)
						return
					}
					w.Header().Set("Content-Type", "text/vcard")
					w.Header().Set("ETag", fmt.Sprintf("%q", remote.ETag))
					if err := vcard.NewEncoder(w).Encode(remote.Card); err != nil {
						t.Error(err)
					}
					return
				}
				if writes == 0 {
					if r.URL.Path != path || r.Header.Get("If-None-Match") != "*" {
						t.Error("missing create precondition")
					}
				} else if r.URL.Path != remote.Path || r.Header.Get("If-Match") != fmt.Sprintf("%q", remote.ETag) {
					rejected++
					w.WriteHeader(412)
					return
				}
				if r.Method == "DELETE" {
					removed++
					w.WriteHeader(204)
					return
				}
				card, err := vcard.NewDecoder(r.Body).Decode()
				if r.Method != "PUT" || err != nil || card.Value("UID") != id {
					t.Errorf("unexpected request %s %v", r.Method, err)
					w.WriteHeader(400)
					return
				}
				writes++
				remote = carddav.AddressObject{Path: r.URL.Path, Card: card, ETag: fmt.Sprintf("published-%d", writes)}
				if movedUpdate && writes == 2 {
					remote.Path = assigned
					if mode == "moved_independent" || mode == "moved_reused_changed" {
						remote.Card.SetValue("BDAY", "19920413")
					}
					panic(http.ErrAbortHandler)
				}
				if mode == "interrupted_retry" && writes == 1 {
					// The server commits the retried creation but drops the acknowledgement.
					panic(http.ErrAbortHandler)
				}
				if mode == "assigned_retry" && writes == 1 {
					remote.Path = assigned
					w.WriteHeader(503)
					return
				}
				if mode == "lost_update" && writes == 2 || mode == "changed_after_loss" && writes == 1 {
					w.WriteHeader(503)
					return
				}
				if mode == "local_wins_new_path" && writes == 2 {
					remote.Path = assigned
					w.Header().Set("Location", assigned)
				}
				if movedUpdate || writes > 1 || mode == "lost_update" || localWins {
					w.Header().Set("ETag", fmt.Sprintf("%q", remote.ETag))
				}
				w.WriteHeader(201)
			}))
			defer server.Close()
			way := uint8(SyncWayBoth)
			if movedUpdate || mode == "lost_update" || mode == "assigned_retry" {
				way = SyncWayPush
			}
			book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: server.URL + "/", AddressBookPath: "/people/", Username: "calendar", Password: "synthetic", SyncWay: way})
			checkDavPublication(t, err)
			if mode == "interrupted_retry" {
				// The first process stopped after reserving the path, before sending the card.
				checkDavPublication(t, db.Create(&models.ContactSubscriptionState{
					ContactID: id, AddressBookSubscriptionID: book.ID, DistantURI: path, PendingCreate: true,
				}).Error)
			}
			publish := func() { NewDavPushService(db, books, cards).PushContactChange(id, vault) }
			publish()
			checkDavPublication(t, books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, nil, time.Now()))
			mu.Lock()
			if writes != 1 || remote.Card.Value(vcard.FieldBirthday) == "" {
				mu.Unlock()
				t.Fatal("first birthday missing")
			}
			if strings.HasPrefix(mode, "changed") || localWins {
				remote.Card.SetValue(vcard.FieldBirthday, "1992-04-10")
				remote.ETag = "external"
				if mode == "changed_tagless_conflict" {
					remote.ETag = ""
				}
			}
			mu.Unlock()
			edit := func(day int) {
				var date models.ContactImportantDate
				checkDavPublication(t, db.First(&date, "contact_id=?", id).Error)
				_, err := NewImportantDateService(db).Update(date.ID, id, vault, dto.UpdateImportantDateRequest{
					Label: date.Label, ContactImportantDateTypeID: date.ContactImportantDateTypeID, CalendarType: "gregorian", DatePrecision: "full", Year: date.Year, Month: date.Month, Day: &day, RemindMe: new(true)})
				checkDavPublication(t, err)
			}
			syncTwice := func() {
				// This pull worker cannot verify pending PUTs. Only the real
				// publisher below can issue the required GET.
				failedLookups := 0
				pull.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{getAddrObjFn: func(context.Context, string) (*carddav.AddressObject, error) {
					failedLookups++
					return nil, fmt.Errorf("verification unavailable")
				}, queryFn: func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
					mu.Lock()
					defer mu.Unlock()
					return []carddav.AddressObject{remote}, nil
				}}})
				for range 2 {
					failedLookups = 0
					result, err := pull.SyncSubscription(context.Background(), book.ID, vault)
					checkDavPublication(t, err)
					if result.Errors != failedLookups || result.Created+result.Deleted != 0 || way == SyncWayPush && result.Updated != 0 {
						t.Fatalf("unexpected pull %+v", result)
					}
				}
			}
			wantWrites, wantRemoved, wantRejected, wantDay, wantLocal := 1, 0, 0, 9, 9
			switch mode {
			case "changed_tagless_conflict":
				edit(11)
				syncTwice()
				wantDay, wantLocal = 10, 11
			case "changed_pull", "changed_after_loss":
				syncTwice()
				wantDay, wantLocal = 10, 10
			case "lost_update", "moved_update", "moved_independent", "moved_missing", "moved_reused", "moved_reused_changed", "moved_reused_ambiguous", "moved_reused_delete":
				edit(10)
				publish()
				syncTwice()
				if mode == "moved_reused_delete" {
					NewDavPushService(db, books, cards).PushContactDelete(id, vault)
					wantWrites, wantDay, wantLocal, wantRemoved = 2, 10, 10, 1
					break
				}
				edit(11)
				publish()
				wantWrites, wantDay, wantLocal = 3, 11, 11
				if mode == "moved_independent" || mode == "moved_reused_changed" {
					wantWrites, wantDay = 2, 13
				}
				if mode == "moved_missing" || mode == "moved_reused_ambiguous" {
					wantWrites, wantDay = 2, 10
				}
				if mode == "moved_update" || mode == "moved_reused" {
					var state models.ContactSubscriptionState
					checkDavPublication(t, db.First(&state, "contact_id=?", id).Error)
					if state.DistantURI != assigned || state.DistantEtag != "published-3" || state.CardDigest != "" {
						t.Errorf("wrong recovered mapping %+v", state)
					}
				}
			case "legacy_null_etag":
				// Older mappings allow a SQL NULL when no revision was available.
				checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Where("contact_id = ?", id).
					UpdateColumns(map[string]any{"distant_etag": nil, "card_digest": ""}).Error)
				publish()
				wantWrites = 2
			case "local_wins", "local_wins_new_path":
				edit(11)
				publish()
				syncTwice()
				edit(12)
				publish()
				wantWrites, wantRejected, wantDay, wantLocal = 2, 1, 12, 12
				if mode == "local_wins_new_path" {
					syncTwice()
					// The new resource can assign an ETag rejected at the old href.
					mu.Lock()
					remote.Card.SetValue(vcard.FieldBirthday, "19920413")
					remote.ETag = "external"
					mu.Unlock()
					syncTwice()
					wantDay, wantLocal = 13, 13
				}
			case "changed_delete", "unchanged_delete":
				NewDavPushService(db, books, cards).PushContactDelete(id, vault)
				if mode == "unchanged_delete" {
					wantRemoved = 1
				} else {
					wantDay = 10
				}
			case "changed":
				publish()
				wantDay = 10
			default:
				publish()
				wantWrites = 2
			}
			mu.Lock()
			defer mu.Unlock()
			if writes != wantWrites || removed != wantRemoved || rejected != wantRejected || strings.ReplaceAll(remote.Card.Value(vcard.FieldBirthday), "-", "") != fmt.Sprintf("199204%02d", wantDay) {
				t.Fatalf("writes=%d deletes=%d rejected=%d remote birthday=%s", writes, removed, rejected, remote.Card.Value(vcard.FieldBirthday))
			}
			var events []models.DavSyncLog
			checkDavPublication(t, db.Where("action IN ?", []string{"pushed", "push_deleted"}).Find(&events).Error)
			expected := wantWrites + wantRemoved
			if movedUpdate || mode == "lost_update" || mode == "assigned_retry" || mode == "changed_after_loss" || mode == "interrupted_retry" {
				expected--
			}
			if len(events) != expected {
				t.Fatalf("logged successful writes %d, want %d", len(events), expected)
			}
			if mode == "assigned_retry" {
				assertPublishedBirthday(t, db, id, book.ID, assigned, "published-2")
			}
			var dates []models.ContactImportantDate
			var pending []models.ContactReminderScheduled
			checkDavPublication(t, db.Find(&dates).Error)
			checkDavPublication(t, db.Where("triggered_at IS NULL").Find(&pending).Error)
			if len(dates) != 1 || dates[0].ContactID != id || *dates[0].Day != wantLocal || len(pending) != 1 || !strings.HasSuffix(ptrToStr(pending[0].StartDate), fmt.Sprintf("-04-%02d", wantLocal)) {
				t.Fatalf("wrong local birthday or pending delivery: %+v %+v", dates, pending)
			}
		})
	}
}

// The server may reuse the name of a different, retired card at the same
// time that it moves the surviving one. Its new path alone is ambiguous.
func TestDavBirthdayRenameReusesPath(t *testing.T) {
	for _, mode := range []string{"incremental", "full", "pull_only", "same_tag_new_birthday"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, _, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			way := uint8(SyncWayBoth)
			if mode == "pull_only" {
				way = SyncWayPull
			}
			book := createPushSubscription(t, books, vault, user, way)
			_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
			checkDavPublication(t, err)
			original := createPublishedBirthday(t, db, vault, user)
			other, err := NewContactService(db).CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Forest"})
			checkDavPublication(t, err)
			const old, destination = "/people/old.vcf", "/people/assigned.vcf"
			checkDavPublication(t, upsertContactSubscriptionState(db, original, book.ID, old, "river"))
			checkDavPublication(t, upsertContactSubscriptionState(db, other.ID, book.ID, destination, "forest"))
			checkDavPublication(t, books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("start"), time.Now()))
			moved := carddav.AddressObject{Path: destination, ETag: "forest", Card: makeVCard("River", "", original)}
			day := 9
			if mode == "same_tag_new_birthday" {
				// The destination uses its own revision sequence.
				moved.ETag, day = "river", 10
			}
			moved.Card.SetValue(vcard.FieldBirthday, fmt.Sprintf("199204%02d", day))
			pull.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{
				syncCollFn: func(_ context.Context, _ string, q *carddav.SyncQuery) (*carddav.SyncResponse, error) {
					if mode == "full" && q.SyncToken != "" {
						return nil, errDavSyncTokenExpired
					}
					out := &carddav.SyncResponse{Updated: []carddav.AddressObject{moved}, SyncToken: "next"}
					if q.SyncToken != "" {
						out.Deleted = []string{old}
					}
					return out, nil
				},
				multiGetFn: func(context.Context, string, *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
					return []carddav.AddressObject{moved}, nil
				},
			}})
			var initial models.ContactReminder
			checkDavPublication(t, db.First(&initial).Error)
			for range 2 {
				result, err := pull.SyncSubscription(context.Background(), book.ID, vault)
				checkDavPublication(t, err)
				if result.Errors+result.Created+result.Deleted != 0 {
					t.Fatalf("rename changed identity %+v", result)
				}
				var states []models.ContactSubscriptionState
				var pending []models.ContactReminderScheduled
				var dates []models.ContactImportantDate
				var owner models.Contact
				checkDavPublication(t, db.First(&owner, "id=?", original).Error)
				checkDavPublication(t, db.Find(&states).Error)
				checkDavPublication(t, db.Where("triggered_at IS NULL").Find(&pending).Error)
				checkDavPublication(t, db.Find(&dates).Error)
				if len(states) != 1 || states[0].DistantURI != destination || states[0].ContactID != original || states[0].DistantEtag != moved.ETag ||
					len(dates) != 1 || dates[0].ContactID != original || dates[0].ID != *initial.ImportantDateID || *dates[0].Day != day || len(pending) != 1 || pending[0].ContactReminderID != initial.ID || !strings.HasSuffix(ptrToStr(pending[0].StartDate), fmt.Sprintf("-04-%02d", day)) {
					t.Fatalf("rename lost original mapping or reminder %+v %+v %+v", states, pending, dates)
				}
			}
		})
	}
}

func TestDavBirthdayRevisionPrecision(t *testing.T) {
	card := makeVCard("River", "", "river")
	card.SetValue(vcard.FieldBirthday, "--02-29")
	digest := davCardDigest(card)
	if digest == "" || card.Value(vcard.FieldBirthday) != "--02-29" {
		t.Fatal("digest must preserve the supplied card")
	}
	for _, date := range []string{"--0229", "00000229", "20000229", "--0228", ""} {
		card.SetValue(vcard.FieldBirthday, date)
		if same := digest == davCardDigest(card); same != (date == "--0229") {
			t.Errorf("comparing a yearless leap birthday to %q, same=%v", date, same)
		}
	}
}
