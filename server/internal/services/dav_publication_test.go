package services

import (
	"context"
	"errors"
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
	"gorm.io/gorm"
)

func checkDavPublication(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func createPublishedBirthday(t *testing.T, db *gorm.DB, vault, user string) string {
	t.Helper()
	c, err := NewContactService(db).CreateContact(vault, user, dto.CreateContactRequest{FirstName: "River"})
	checkDavPublication(t, err)
	var birth models.ContactImportantDateType
	checkDavPublication(t, db.First(&birth, "vault_id=? AND internal_type=?", vault, "birthdate").Error)
	_, err = NewImportantDateService(db).Create(c.ID, vault, dto.CreateImportantDateRequest{
		Label: "Birthday", ContactImportantDateTypeID: &birth.ID, DatePrecision: "full", Year: new(1992), Month: new(4), Day: new(9), RemindMe: new(true),
	})
	checkDavPublication(t, err)
	return c.ID
}

func assertPublishedBirthday(t *testing.T, db *gorm.DB, id, book, path, tag string) {
	t.Helper()
	var mappings []models.ContactSubscriptionState
	var contacts []models.Contact
	var dates []models.ContactImportantDate
	var reminders []models.ContactReminder
	var schedules []models.ContactReminderScheduled
	checkDavPublication(t, db.Where("address_book_subscription_id=?", book).Find(&mappings).Error)
	checkDavPublication(t, db.Find(&contacts).Error)
	checkDavPublication(t, db.Find(&dates).Error)
	checkDavPublication(t, db.Find(&reminders).Error)
	checkDavPublication(t, db.Where("triggered_at IS NULL").Find(&schedules).Error)
	if len(contacts) != 1 || contacts[0].ID != id || len(mappings) != 1 || mappings[0].PendingCreate || mappings[0].ContactID != id || mappings[0].DistantURI != path || mappings[0].DistantEtag != tag {
		t.Fatalf("contacts %d, expected original %s mapped to %s at %s, got %+v", len(contacts), id, path, tag, mappings)
	}
	if len(dates) != 1 || dates[0].ContactID != id || !dates[0].RemindMe || *dates[0].Day != 9 ||
		len(reminders) != 1 || reminders[0].ContactID != id || reminders[0].ImportantDateID == nil || *reminders[0].ImportantDateID != dates[0].ID ||
		len(schedules) != 1 || schedules[0].ContactReminderID != reminders[0].ID || !strings.HasSuffix(ptrToStr(schedules[0].StartDate), "-04-09") {
		t.Fatalf("dates %+v, reminders %+v, pending %+v", dates, reminders, schedules)
	}
}

func TestDavFirstPublicationRecovery(t *testing.T) {
	for _, scenario := range []string{"during_put", "during_confirmation", "after_commit", "assigned_during_put", "lost_response_assigned", "lost_response_pull", "lost_response_retry"} {
		t.Run(scenario, func(t *testing.T) {
			pull, books, cards, vault, user, account := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			book := createPushSubscription(t, books, vault, user, SyncWayBoth)
			_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/contacts/"})
			checkDavPublication(t, err)
			var remote carddav.AddressObject
			client := &mockCardDAVClient{queryFn: func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
				return []carddav.AddressObject{remote}, nil
			}}
			if strings.Contains(scenario, "assigned") {
				checkDavPublication(t, books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("known"), time.Now()))
				client.syncCollFn = func(_ context.Context, _ string, q *carddav.SyncQuery) (*carddav.SyncResponse, error) {
					if q.SyncToken == "" {
						t.Fatal("expected incremental pull")
					}
					return &carddav.SyncResponse{SyncToken: "after", Updated: []carddav.AddressObject{remote}}, nil
				}
				client.multiGetFn = func(context.Context, string, *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
					return []carddav.AddressObject{remote}, nil
				}
			}
			factory := &mockCardDAVClientFactory{client: client}
			pull.SetClientFactory(factory)
			syncNow := func() {
				t.Helper()
				r, err := pull.SyncSubscription(context.Background(), book.ID, vault)
				checkDavPublication(t, err)
				if r.Skipped != 1 || r.Created+r.Updated+r.Deleted+r.Errors != 0 {
					t.Fatalf("unexpected echo %+v", r)
				}
			}
			calls, originalLookups := 0, 0
			var confirming *models.AddressBookSubscription
			client.getAddrObjFn = func(ctx context.Context, path string) (*carddav.AddressObject, error) {
				if scenario == "lost_response_assigned" && path == "/contacts/"+id+".vcf" {
					originalLookups++
					ctx.Value(davConditionKey{}).(*davWriteCondition).status = http.StatusNotFound
					return nil, errors.New("server assigned a different href")
				}
				if path != remote.Path {
					t.Fatalf("retry changed path %s", path)
				}
				return &remote, nil
			}
			client.putAddrObjFn = func(ctx context.Context, path string, c vcard.Card) (*carddav.AddressObject, error) {
				calls++
				if c.Value(vcard.FieldUID) != id || strings.ReplaceAll(c.Value(vcard.FieldBirthday), "-", "") != "19920409" {
					t.Fatal("missing UID or birthday")
				}
				if calls == 2 && ctx.Value(davConditionKey{}).(*davWriteCondition).etag != remote.ETag {
					t.Fatal("unconditional retry")
				}
				remote = carddav.AddressObject{Path: path, Card: c, ETag: fmt.Sprintf("published-%d", calls)}
				if strings.Contains(scenario, "assigned") {
					remote.Path = "/contacts/assigned.vcf"
				}
				if scenario == "during_confirmation" {
					// Start after staging so this reader still owns a live batch
					// when the confirmation transaction takes the book lock.
					confirming, _, err = books.beginPull(book.ID, vault, false)
					checkDavPublication(t, err)
				}
				if scenario == "during_put" || scenario == "assigned_during_put" {
					syncNow()
				}
				return &remote, nil
			}
			publish := func() {
				push := NewDavPushService(db, books, cards)
				push.SetClientFactory(factory)
				push.PushContactChange(id, vault)
			}
			if scenario == "during_confirmation" {
				// Reservation and staging both write the mapping before PUT.
				// Interleave the pull at the first update after the server accepts it.
				const hook = "dav:overlap_confirmation"
				var echo chan dto.TriggerSyncResponse
				checkDavPublication(t, db.Callback().Update().Before("gorm:update").Register(hook, func(tx *gorm.DB) {
					if calls == 0 || tx.Statement.Table != "contact_subscription_states" || echo != nil {
						return
					}
					if remote.Card == nil || remote.ETag == "" {
						t.Fatal("no published card at confirmation")
					}
					wait := waitForPublicationReader(t, db, tx)
					echo = make(chan dto.TriggerSyncResponse, 1)
					go func() {
						var result dto.TriggerSyncResponse
						pull.upsertFromObject(remote, confirming, account, &result)
						echo <- result
					}()
					checkDavPublication(t, wait())
				}))
				publish()
				if echo == nil {
					t.Fatal("confirmation did not interleave with the pull")
				}
				result := <-echo
				checkDavPublication(t, db.Callback().Update().Remove(hook))
				if result.Skipped != 1 || result.Created+result.Updated+result.Deleted+result.Errors != 0 {
					t.Fatalf("racing pull %+v", result)
				}
				assertPublishedBirthday(t, db, id, book.ID, remote.Path, remote.ETag)
			} else if strings.HasPrefix(scenario, "lost_response") {
				// The remote accepted the PUT. Lose its acknowledgement and
				// restart with no in-memory operation locks or cached state.
				const hook = "dav:interrupt_confirmation"
				interrupted := false
				checkDavPublication(t, db.Callback().Update().Before("gorm:update").Register(hook, func(tx *gorm.DB) {
					if calls == 1 && tx.Statement.Table == "contact_subscription_states" {
						interrupted = true
						tx.AddError(errors.New("interrupted confirmation"))
					}
				}))
				publish()
				checkDavPublication(t, db.Callback().Update().Remove(hook))
				if !interrupted || calls != 1 || remote.ETag == "" {
					t.Fatal("expected interruption after exactly one accepted PUT")
				}
				var pending models.ContactSubscriptionState
				checkDavPublication(t, db.First(&pending, "contact_id=?", id).Error)
				if !pending.PendingCreate || pending.DistantEtag != "" || pending.DistantURI != "/contacts/"+id+".vcf" || !pending.PushRequested || pending.PushLeaseUntil != nil || pending.CardDigest == "" || pending.CardDigest != davCardDigest(remote.Card) {
					t.Fatalf("lost claim %+v", pending)
				}
				if scenario == "lost_response_assigned" {
					// The takeover never reached a second PUT. Preserve the
					// evidence of the previous one, including its original href.
					checkDavPublication(t, db.Model(&pending).UpdateColumns(map[string]any{
						"push_requested": false, "push_lease_until": time.Now().UTC().Add(-time.Minute),
					}).Error)
					recovery := NewDavPushService(db, books, cards)
					recovery.scheduled = true
					recovery.SetClientFactory(&mockCardDAVClientFactory{err: errors.New("client preparation unavailable")})
					failures, err := recovery.resumeDavPushes(context.Background(), book.ID, vault)
					checkDavPublication(t, err)
					if failures != 1 {
						t.Fatalf("preparation errors %d want 1", failures)
					}
					var retained models.ContactSubscriptionState
					checkDavPublication(t, db.First(&retained, pending.ID).Error)
					if !retained.PushRequested || retained.PushLeaseUntil != nil || retained.ScheduledAttempts != 1 || retained.DistantURI != pending.DistantURI || retained.CardDigest != pending.CardDigest || !retained.PendingCreate || retained.DistantEtag != "" || calls != 1 {
						t.Errorf("lost evidence after takeover %+v", retained)
					}
				}
				if scenario == "lost_response_retry" {
					publish()
					if calls != 2 {
						t.Fatal("retry failed")
					}
				}
			} else {
				publish()
			}
			syncNow()
			syncNow()
			if scenario == "lost_response_assigned" && (originalLookups != 1 || calls != 1 || remote.ETag != "published-1") {
				t.Fatalf("expected one lookup and one publication, got %d, %d, %q", originalLookups, calls, remote.ETag)
			}
			assertPublishedBirthday(t, db, id, book.ID, remote.Path, remote.ETag)
		})
	}
}

// Wait for a real competing transaction. The in-memory SQLite fixture
// serializes writers through a single connection, PostgreSQL through the book.
func waitForPublicationReader(t *testing.T, db, tx *gorm.DB) func() error {
	t.Helper()
	if db.Dialector.Name() == "postgres" {
		var pid int
		checkDavPublication(t, tx.Session(&gorm.Session{NewDB: true}).Raw("SELECT pg_backend_pid()").Scan(&pid).Error)
		return func() error { return waitForReminderLockConflict(db, pid) }
	}
	pool, err := db.DB()
	checkDavPublication(t, err)
	before := pool.Stats().WaitCount
	return func() error {
		deadline := time.Now().Add(10 * time.Second)
		for pool.Stats().WaitCount == before {
			if time.Now().After(deadline) {
				return errors.New("pull did not wait for publication")
			}
			time.Sleep(time.Millisecond)
		}
		return nil
	}
}

func TestDavPublicationRechecksSubscriptions(t *testing.T) {
	for _, change := range []string{"pause", "switch", "pull", "remove", "frequency"} {
		t.Run(change, func(t *testing.T) {
			push, books, _, _, vault, user, _ := setupDavPushTest(t)
			id := createPublishedBirthday(t, push.db, vault, user)
			ids := map[string]string{}
			for _, path := range []string{"/birch/", "/pine/"} {
				b, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: "https://dav.example.test/", AddressBookPath: path, Username: "reader", Password: "synthetic", SyncWay: SyncWayBoth})
				checkDavPublication(t, err)
				ids[path] = b.ID
			}
			calls := 0
			push.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{putAddrObjFn: func(_ context.Context, path string, c vcard.Card) (*carddav.AddressObject, error) {
				if c.Value(vcard.FieldBirthday) == "" {
					t.Fatal("missing BDAY")
				}
				calls++
				if calls == 1 {
					for prefix, book := range ids {
						if strings.HasPrefix(path, prefix) {
							continue
						}
						if change == "remove" {
							checkDavPublication(t, books.Delete(book, vault))
							continue
						}
						req := dto.UpdateDavSubscriptionRequest{}
						switch change {
						case "pause":
							req.Active = new(false)
						case "switch":
							req.AddressBookPath = "/other/"
						case "pull":
							req.SyncWay = SyncWayPull
						case "frequency":
							req.Frequency = 360
						}
						_, err := books.Update(book, vault, req)
						checkDavPublication(t, err)
					}
				}
				return &carddav.AddressObject{Path: path, ETag: "first"}, nil
			}}})
			push.PushContactChange(id, vault)
			want := 1
			if change == "frequency" {
				want = 2
			}
			if calls != want {
				t.Fatalf("sent %d birthdays, expected %d", calls, want)
			}
		})
	}
}

func TestDavRemoteRevisionPreconditions(t *testing.T) {
	for _, mode := range []string{"new", "occupied", "reserved_missing", "update", "replaced", "delete", "replaced_delete", "weak", "legacy_wrong_uid"} {
		t.Run(mode, func(t *testing.T) {
			push, books, _, _, vault, user, _ := setupDavPushTest(t)
			id := createPublishedBirthday(t, push.db, vault, user)
			var mu sync.Mutex
			var writes, accepted int
			creating := mode == "new" || mode == "occupied" || mode == "reserved_missing"
			deleting := strings.HasSuffix(mode, "delete")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.URL.Path != "/people/"+id+".vcf" {
					t.Error("wrong path", r.URL.Path)
				}
				if r.Method == http.MethodGet {
					if mode == "reserved_missing" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					w.Header().Set("ETag", `"replacement"`)
					w.Header().Set("Content-Type", "text/vcard")
					fmt.Fprint(w, "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:replacement\r\nFN:Other\r\nEND:VCARD\r\n")
					return
				}
				writes++
				method := http.MethodPut
				if deleting {
					method = http.MethodDelete
				}
				if r.Method != method {
					t.Errorf("got %s, want %s", r.Method, method)
				}
				if creating {
					if r.Header.Get("If-None-Match") != "*" {
						t.Error("unprotected creation")
					}
				} else if r.Header.Get("If-Match") != `"first"` {
					t.Errorf("wrong revision %q", r.Header.Get("If-Match"))
				}
				if mode == "occupied" || strings.HasPrefix(mode, "replaced") {
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
				accepted++
				w.Header().Set("ETag", `"next"`)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()
			book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: server.URL + "/", AddressBookPath: "/people/", Username: "reader", Password: "synthetic", SyncWay: SyncWayBoth})
			checkDavPublication(t, err)
			if mode == "reserved_missing" {
				// A process stopped after reserving the path, before sending the PUT.
				checkDavPublication(t, push.db.Create(&models.ContactSubscriptionState{
					AddressBookSubscriptionID: book.ID, ContactID: id, DistantURI: "/people/" + id + ".vcf", PendingCreate: true,
				}).Error)
			}
			if !creating {
				revision := "first"
				if mode == "weak" {
					revision = `W/"first"`
				}
				if mode == "legacy_wrong_uid" {
					revision = ""
				}
				checkDavPublication(t, upsertContactSubscriptionState(push.db, id, book.ID, "/people/"+id+".vcf", revision))
			}
			if deleting {
				targets, err := captureDavDeleteTargets(push.db, []string{id}, vault)
				checkDavPublication(t, err)
				checkDavPublication(t, push.db.Where("contact_id=?", id).Delete(&models.ContactSubscriptionState{}).Error)
				push.pushCapturedContactDelete(targets)
			} else {
				push.PushContactChange(id, vault)
			}
			mu.Lock()
			defer mu.Unlock()
			var success int64
			checkDavPublication(t, push.db.Model(&models.DavSyncLog{}).Where("action IN ?", []string{"pushed", "push_deleted"}).Count(&success).Error)
			wantWrites, wantAccepted := 1, 0
			if mode == "weak" || mode == "legacy_wrong_uid" {
				wantWrites = 0
			}
			if mode == "new" || mode == "reserved_missing" || mode == "update" || mode == "delete" {
				wantAccepted = 1
			}
			if mode == "reserved_missing" {
				assertPublishedBirthday(t, push.db, id, book.ID, "/people/"+id+".vcf", "next")
			}
			if writes != wantWrites || accepted != wantAccepted || int(success) != wantAccepted {
				t.Fatalf("writes=%d accepted=%d success logs=%d", writes, accepted, success)
			}
		})
	}
}

func TestDavBirthdayRename(t *testing.T) {
	for _, mode := range []string{"legacy_delta", "legacy_full", "pull", "both", "full", "query", "same_revision", "retry", "omitted", "empty_card"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, _, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			direction := uint8(SyncWayBoth)
			if mode == "pull" {
				direction = SyncWayPull
			}
			book := createPushSubscription(t, books, vault, user, direction)
			const old = "/contacts/before.vcf"
			remote := carddav.AddressObject{Card: makeVCard("River", "Reader", "remote-river"), Path: old, ETag: "initial"}
			remote.Card.SetValue(vcard.FieldBirthday, "1992-04-09")
			fail := false
			client := &mockCardDAVClient{
				syncCollFn: func(_ context.Context, _ string, q *carddav.SyncQuery) (*carddav.SyncResponse, error) {
					if mode == "query" || (mode == "full" || mode == "legacy_full") && q.SyncToken != "" {
						return nil, errDavSyncTokenExpired
					}
					resp := &carddav.SyncResponse{Updated: []carddav.AddressObject{remote}, SyncToken: "next"}
					if q.SyncToken != "" {
						resp.Deleted = []string{old}
					}
					return resp, nil
				},
				multiGetFn: func(context.Context, string, *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
					if fail {
						if mode == "omitted" {
							return nil, nil
						}
						if mode == "empty_card" {
							return []carddav.AddressObject{{Path: remote.Path}}, nil
						}
						return nil, errors.New("interrupted multiget")
					}
					return []carddav.AddressObject{remote}, nil
				},
				queryFn: func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
					return []carddav.AddressObject{remote}, nil
				},
			}
			pull.SetClientFactory(&mockCardDAVClientFactory{client: client})
			syncNow := func() *dto.TriggerSyncResponse {
				t.Helper()
				r, err := pull.SyncSubscription(context.Background(), book.ID, vault)
				checkDavPublication(t, err)
				return r
			}
			if r := syncNow(); r.Created != 1 || r.Errors != 0 {
				t.Fatalf("initial pull %+v", r)
			}
			var date models.ContactImportantDate
			checkDavPublication(t, db.First(&date).Error)
			_, err := NewImportantDateService(db).Update(date.ID, date.ContactID, vault, dto.UpdateImportantDateRequest{Label: date.Label, ContactImportantDateTypeID: date.ContactImportantDateTypeID, CalendarType: "gregorian", DatePrecision: "full", Day: date.Day, Month: date.Month, Year: date.Year, RemindMe: new(true)})
			checkDavPublication(t, err)
			assertPublishedBirthday(t, db, date.ContactID, book.ID, old, "initial")
			if strings.HasPrefix(mode, "legacy_") {
				// Before per-book state, this contact's UID and href were
				// recorded only on the contact itself.
				checkDavPublication(t, db.Where("contact_id=?", date.ContactID).Delete(&models.ContactSubscriptionState{}).Error)
			}
			remote.Path = "/contacts/after.vcf"
			if mode != "same_revision" {
				remote.ETag = "renamed"
			}
			if mode == "retry" || mode == "omitted" || mode == "empty_card" {
				fail = true
				if r := syncNow(); r.Errors != 1 || r.Deleted != 0 {
					t.Fatalf("lost old path during failure %+v", r)
				}
				assertPublishedBirthday(t, db, date.ContactID, book.ID, old, "initial")
				fail = false
			}
			for round := range 2 {
				if r := syncNow(); r.Created+r.Deleted+r.Errors != 0 || round == 1 && r.Skipped != 1 {
					t.Fatalf("rename round %d: %+v", round, r)
				}
				assertPublishedBirthday(t, db, date.ContactID, book.ID, remote.Path, remote.ETag)
			}
		})
	}
}

// The source may have replaced its old card, and the destination may
// already contain an unrelated card at our preferred filename.
func TestDavMoveBirthdayConditionalWrites(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(fmt.Sprintf("occupied=%t", conflict), func(t *testing.T) {
			push, books, _, _, src, user, account := setupDavPushTest(t)
			db := push.db
			id := createPublishedBirthday(t, db, src, user)
			dest, err := NewVaultService(db).CreateVault(account, user, dto.CreateVaultRequest{Name: "Destination"}, "en")
			checkDavPublication(t, err)
			const source = "/source/original.vcf"
			target := "/destination/" + id + ".vcf"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodDelete:
					if r.URL.Path != source || r.Header.Get("If-Match") != `"original"` {
						t.Error("unprotected source deletion", r.URL.Path)
					}
				case http.MethodPut:
					card, err := vcard.NewDecoder(r.Body).Decode()
					if r.URL.Path != target || r.Header.Get("If-None-Match") != "*" || err != nil || card.Value(vcard.FieldUID) != id || strings.ReplaceAll(card.Value(vcard.FieldBirthday), "-", "") != "19920409" {
						t.Error("wrong destination object or condition", r.URL.Path, err)
					}
				default:
					t.Errorf("unexpected request %s", r.Method)
				}
				if conflict {
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
				w.Header().Set("ETag", `"published"`)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()
			subscribe := func(vault, path string) string {
				book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: server.URL + "/", AddressBookPath: path, Username: "reader", Password: "synthetic", SyncWay: SyncWayBoth})
				checkDavPublication(t, err)
				return book.ID
			}
			from, to := subscribe(src, "/source/"), subscribe(dest.ID, "/destination/")
			checkDavPublication(t, upsertContactSubscriptionState(db, id, from, source, "original"))
			move := NewContactMoveService(db)
			move.SetDavPushService(push)
			_, err = move.Move(id, src, dest.ID, user)
			checkDavPublication(t, err)
			var logs []models.DavSyncLog
			checkDavPublication(t, db.Order("id").Find(&logs).Error)
			if len(logs) != 2 || logs[0].AddressBookSubscriptionID != from || logs[1].AddressBookSubscriptionID != to {
				t.Fatalf("move logs %+v", logs)
			}
			if !conflict {
				if logs[0].Action != "push_deleted" || logs[1].Action != "pushed" {
					t.Fatalf("publication failed %+v", logs)
				}
				assertPublishedBirthday(t, db, id, to, target, "published")
				return
			}
			var mappings int64
			checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Count(&mappings).Error)
			if logs[0].Action != "error" || logs[1].Action != "error" || !strings.Contains(ptrToStr(logs[0].ErrorMessage), "412") || !strings.Contains(ptrToStr(logs[1].ErrorMessage), "412") || mappings != 0 {
				t.Fatalf("conflict acknowledged: logs=%+v mappings=%d", logs, mappings)
			}
			var pending []models.ContactReminderScheduled
			checkDavPublication(t, db.Where("triggered_at IS NULL").Find(&pending).Error)
			if len(pending) != 1 || !strings.HasSuffix(ptrToStr(pending[0].StartDate), "-04-09") {
				t.Fatalf("conflict affected local schedule %+v", pending)
			}
		})
	}
}

// A pull can commit between the original export and a later subscriber.
// Never authorize an old birthday with the newly imported card's ETag.
func TestDavPublicationDuringRemoteBirthdayChange(t *testing.T) {
	pull, books, cards, vault, user, _ := setupDavSyncTest(t)
	db := pull.db
	id := createPublishedBirthday(t, db, vault, user)
	owners := map[string]string{}
	for _, path := range []string{"/birch/river.vcf", "/pine/river.vcf"} {
		book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{
			URI: "https://dav.example.test/", AddressBookPath: strings.TrimSuffix(path, "river.vcf"),
			Username: "reader", Password: "synthetic", SyncWay: SyncWayBoth,
		})
		checkDavPublication(t, err)
		owners[path] = book.ID
		checkDavPublication(t, upsertContactSubscriptionState(db, id, book.ID, path, "original"))
	}
	push := NewDavPushService(db, books, cards)
	sends := 0
	var changed string
	push.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{
		putAddrObjFn: func(ctx context.Context, path string, card vcard.Card) (*carddav.AddressObject, error) {
			sends++
			if sends > 1 {
				t.Errorf("replayed BDAY %q over remote change using ETag %q", card.Value(vcard.FieldBirthday), ctx.Value(davConditionKey{}).(*davWriteCondition).etag)
				return nil, errors.New("unexpected echo")
			}
			for other, book := range owners {
				if other == path {
					continue
				}
				changed = other
				remote := makeVCard("River", "Reader", id)
				remote.SetValue(vcard.FieldBirthday, "1992-04-10")
				pull.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{
					queryFn: func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
						return []carddav.AddressObject{{Path: other, Card: remote, ETag: "revised"}}, nil
					},
				}})
				got, err := pull.SyncSubscription(context.Background(), book, vault)
				checkDavPublication(t, err)
				if got.Updated != 1 || got.Errors != 0 {
					t.Fatalf("remote change not committed: %+v", got)
				}
			}
			return &carddav.AddressObject{Path: path, ETag: "sent"}, nil
		},
	}})
	push.PushContactChange(id, vault)
	var schedules []models.ContactReminderScheduled
	checkDavPublication(t, db.Where("triggered_at IS NULL").Find(&schedules).Error)
	var state models.ContactSubscriptionState
	checkDavPublication(t, db.Where("contact_id = ? AND distant_uri = ?", id, changed).First(&state).Error)
	if sends != 1 || state.DistantEtag != "revised" || len(schedules) != 1 || !strings.HasSuffix(ptrToStr(schedules[0].StartDate), "-04-10") {
		t.Fatalf("sends=%d mapping=%+v pending=%d", sends, state, len(schedules))
	}
}
