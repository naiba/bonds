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
)

// A second instance observes the first PUT before the server has committed
// it. An If-None-Match loser must never retire the winner's reservation.
func TestDavOverlappingBirthdayPublication(t *testing.T) {
	for _, edit := range []bool{false, true} {
		t.Run(fmt.Sprintf("edited=%t", edit), func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			var initial models.ContactReminder
			checkDavPublication(t, db.First(&initial).Error)
			started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var mu sync.Mutex
			var remote carddav.AddressObject
			var creates, updates int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					w.WriteHeader(404)
					return
				}
				if r.Method == "REPORT" {
					w.Header().Set("Content-Type", "application/xml")
					w.WriteHeader(207)
					fmt.Fprint(w, `<d:multistatus xmlns:d="DAV:"/>`)
					return
				}
				c, err := vcard.NewDecoder(r.Body).Decode()
				if r.Method != "PUT" || err != nil || c.Value("UID") != id {
					t.Error("invalid request")
					w.WriteHeader(400)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if r.Header.Get("If-None-Match") == "*" {
					creates++
					if creates > 1 {
						w.WriteHeader(412)
						return
					}
					close(started)
					mu.Unlock()
					select {
					case <-release:
					case <-time.After(10 * time.Second):
						t.Error("publisher held a lock over HTTP")
					}
					mu.Lock()
					remote = carddav.AddressObject{Path: r.URL.Path, Card: c, ETag: "initial"}
				} else {
					if r.Header.Get("If-Match") != `"initial"` || r.URL.Path != remote.Path {
						t.Error("wrong follow-up revision")
						w.WriteHeader(412)
						return
					}
					updates++
					remote.Card, remote.ETag = c, "edited"
				}
				w.Header().Set("ETag", fmt.Sprintf("%q", remote.ETag))
				w.WriteHeader(201)
			}))
			defer srv.Close()
			book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: srv.URL + "/", AddressBookPath: "/people/", Username: "calendar", Password: "synthetic", SyncWay: SyncWayBoth})
			checkDavPublication(t, err)
			publish := func() { NewDavPushService(db, books, cards).PushContactChange(id, vault) }
			go func() { defer close(done); publish() }()
			select {
			case <-started:
			case <-done:
				t.Fatal("first publication never started")
			}
			wantDay, wantUpdates := 9, 0
			func() {
				defer close(release)
				if edit {
					var d models.ContactImportantDate
					checkDavPublication(t, db.First(&d).Error)
					_, err := NewImportantDateService(db).Update(d.ID, id, vault, dto.UpdateImportantDateRequest{Label: d.Label, ContactImportantDateTypeID: d.ContactImportantDateTypeID, DatePrecision: "full", CalendarType: "gregorian", Year: d.Year, Month: d.Month, Day: new(10), RemindMe: new(true)})
					checkDavPublication(t, err)
					wantDay, wantUpdates = 10, 1
				}
				publish()
			}()
			<-done
			mu.Lock()
			defer mu.Unlock()
			if creates != 1 || updates != wantUpdates || strings.ReplaceAll(remote.Card.Value("BDAY"), "-", "") != fmt.Sprintf("199204%02d", wantDay) {
				t.Errorf("creates=%d updates=%d birthday=%q", creates, updates, remote.Card.Value("BDAY"))
			}
			pull.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{queryFn: func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
				return []carddav.AddressObject{remote}, nil
			}}})
			for range 2 {
				res, err := pull.SyncSubscription(context.Background(), book.ID, vault)
				checkDavPublication(t, err)
				if res.Skipped != 1 || res.Created+res.Updated+res.Deleted+res.Errors != 0 {
					t.Errorf("echo %+v", res)
				}
			}
			assertMappedBirthday(t, pull, id, book.ID, remote.Path, initial.ID, wantDay, 1)
		})
	}
}

func assertMappedBirthday(t *testing.T, pull *DavSyncService, id, book, path string, reminderID uint, day, count int) {
	t.Helper()
	assertBirthdayPublicationState(t, pull, id, book, path, reminderID, day, count, count, false)
}

func assertBirthdayPublicationState(t *testing.T, pull *DavSyncService, id, book, path string, reminderID uint, day, count, dateCount int, queued bool) {
	t.Helper()
	db := pull.db
	var contacts []models.Contact
	var dates []models.ContactImportantDate
	var states []models.ContactSubscriptionState
	var pending []models.ContactReminderScheduled
	checkDavPublication(t, db.Find(&contacts).Error)
	checkDavPublication(t, db.Find(&dates).Error)
	checkDavPublication(t, db.Where("address_book_subscription_id=?", book).Find(&states).Error)
	checkDavPublication(t, db.Where("triggered_at IS NULL").Find(&pending).Error)
	if len(contacts) != count || len(states) != count || len(dates) != dateCount || len(pending) != 1 || pending[0].ContactReminderID != reminderID || !strings.HasSuffix(ptrToStr(pending[0].StartDate), fmt.Sprintf("-04-%02d", day)) {
		t.Fatalf("contacts=%d mappings=%d birthdays=%d pending=%d, want %d contacts with one pending reminder %d for April %d", len(contacts), len(states), len(dates), len(pending), count, reminderID, day)
	}
	var reminder models.ContactReminder
	checkDavPublication(t, db.First(&reminder, reminderID).Error)
	if reminder.ContactID != id || reminder.ImportantDateID == nil || reminder.Day == nil || *reminder.Day != day {
		t.Fatalf("lost linked reminder %+v", reminder)
	}
	var linked models.ContactImportantDate
	checkDavPublication(t, db.First(&linked, *reminder.ImportantDateID).Error)
	if linked.ContactID != id || linked.Day == nil || *linked.Day != day {
		t.Fatalf("wrong birthday %+v", linked)
	}
	for _, state := range states {
		if state.ContactID == id && state.DistantURI == path && !state.PendingCreate && state.DistantEtag != "" && state.PushLeaseUntil == nil && state.PushRequested == queued {
			return
		}
	}
	t.Fatalf("original contact does not own %s: %+v", path, states)
}

// A rename and reuse can be returned in either order or even in different
// MultiGet batches. Losing one half must leave the old mapping retryable.
func TestDavBirthdayRenameReusesSource(t *testing.T) {
	for _, mode := range []string{"source_first", "destination_first", "swap", "retry", "query", "pull_only", "calendar_swap", "calendar_reuse", "invalid_swap", "invalid_reuse"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, _, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			way := uint8(SyncWayBoth)
			if mode == "pull_only" {
				way = SyncWayPull
			}
			book := createPushSubscription(t, books, vault, user, way)
			const src, dst = "/people/river.vcf", "/people/new.vcf"
			_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
			checkDavPublication(t, err)
			id := createPublishedBirthday(t, db, vault, user)
			var before models.ContactReminder
			checkDavPublication(t, db.First(&before).Error)
			checkDavPublication(t, upsertContactSubscriptionState(db, id, book.ID, src, "old"))
			other := "other"
			swap := strings.HasSuffix(mode, "swap")
			if swap {
				c, err := NewContactService(db).CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Forest"})
				checkDavPublication(t, err)
				other = c.ID
				checkDavPublication(t, upsertContactSubscriptionState(db, other, book.ID, dst, "previous"))
			}
			checkDavPublication(t, books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("start"), time.Now()))
			birthday := func(path, uid, day string) carddav.AddressObject {
				o := carddav.AddressObject{Path: path, ETag: "revision-" + uid, Card: makeVCard("Reader", "", uid)}
				o.Card.SetValue(vcard.FieldBirthday, day)
				return o
			}
			oldPath, newPath := birthday(src, other, "19950711"), birthday(dst, id, "19920410")
			objects := []carddav.AddressObject{oldPath, newPath}
			if mode == "destination_first" || strings.HasPrefix(mode, "invalid_") {
				objects[0], objects[1] = objects[1], objects[0]
			}
			if mode == "retry" {
				objects = objects[:1:1]
				for i := range 49 {
					uid := fmt.Sprintf("reader-%d", i)
					objects = append(objects, birthday("/people/"+uid+".vcf", uid, "20000102"))
				}
				objects = append(objects, newPath)
			}
			fail := mode == "retry"
			damaged := strings.HasPrefix(mode, "invalid_") || strings.HasPrefix(mode, "calendar_")
			if damaged {
				if strings.HasPrefix(mode, "invalid_") {
					newPath.Card.SetValue(vcard.FieldBirthday, "--04--10")
				} else {
					newPath.Card.Get(vcard.FieldBirthday).Params = vcard.Params{"CALSCALE": {"chinese"}}
				}
			}
			pull.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{
				syncCollFn: func(_ context.Context, _ string, q *carddav.SyncQuery) (*carddav.SyncResponse, error) {
					if mode == "query" {
						if q.SyncToken != "" {
							return nil, errDavSyncTokenExpired
						}
						return nil, errors.New("query only")
					}
					return &carddav.SyncResponse{Updated: objects, SyncToken: "next"}, nil
				},
				queryFn: func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
					return objects, nil
				},
				multiGetFn: func(_ context.Context, _ string, q *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
					if len(q.Paths) > 50 {
						t.Fatal("unbounded batch")
					}
					if q.Paths[0] == dst && len(q.Paths) == 1 {
						if fail {
							return nil, errors.New("lost second batch")
						}
						return []carddav.AddressObject{newPath}, nil
					}
					return objects[:len(q.Paths)], nil
				},
			}})
			if damaged {
				res, err := pull.SyncSubscription(context.Background(), book.ID, vault)
				checkDavPublication(t, err)
				var state models.ContactSubscriptionState
				checkDavPublication(t, db.First(&state, "contact_id=?", id).Error)
				var stored models.AddressBookSubscription
				checkDavPublication(t, db.First(&stored, "id=?", book.ID).Error)
				if res.Errors == 0 || res.Deleted != 0 || state.DistantURI != src || state.DistantEtag != "old" || state.RejectedEtag != "" || ptrToStr(stored.DistantSyncToken) != "start" {
					t.Fatalf("invalid replacement affected ownership %+v path=%s accepted=%s rejected=%s token=%s", res, state.DistantURI, state.DistantEtag, state.RejectedEtag, ptrToStr(stored.DistantSyncToken))
				}
				people := 1
				if swap {
					people++
				}
				assertBirthdayPublicationState(t, pull, id, book.ID, src, before.ID, 9, people, 1, false)
				newPath.Card.Get(vcard.FieldBirthday).Params = nil
				newPath.Card.SetValue(vcard.FieldBirthday, "19920410")
			}
			if fail {
				r, err := pull.SyncSubscription(context.Background(), book.ID, vault)
				checkDavPublication(t, err)
				var state models.ContactSubscriptionState
				checkDavPublication(t, db.First(&state, "contact_id = ?", id).Error)
				if r.Errors != 1 || state.DistantURI != src || state.DistantEtag != "old" {
					t.Fatalf("partial rename %+v %+v", r, state)
				}
				fail = false
			}
			for round := range 2 {
				r, err := pull.SyncSubscription(context.Background(), book.ID, vault)
				checkDavPublication(t, err)
				if r.Errors+r.Deleted != 0 || round == 1 && r.Skipped != len(objects) {
					t.Fatalf("sync %d %+v", round, r)
				}
				assertMappedBirthday(t, pull, id, book.ID, dst, before.ID, 10, len(objects))
				var state models.ContactSubscriptionState
				checkDavPublication(t, db.First(&state, "address_book_subscription_id=? AND distant_uri=?", book.ID, src).Error)
				if state.ContactID == id || swap && state.ContactID != other {
					t.Fatal("wrong owner on reused path")
				}
				var d models.ContactImportantDate
				checkDavPublication(t, db.First(&d, "contact_id=?", state.ContactID).Error)
				if *d.Month != 7 || *d.Day != 11 {
					t.Fatalf("replacement birthday %+v", d)
				}
			}
		})
	}
}

// A publisher that exited after claiming a path must not permanently block
// retry. A late completion must not release a successor's ownership either.
func TestDavExpiredBirthdayPublication(t *testing.T) {
	push, books, _, _, vault, user, _ := setupDavPushTest(t)
	id := createPublishedBirthday(t, push.db, vault, user)
	book := createPushSubscription(t, books, vault, user, SyncWayPush)
	path := "/contacts/" + id + ".vcf"
	previous := models.ContactSubscriptionState{
		AddressBookSubscriptionID: book.ID, ContactID: id, DistantURI: path, PendingCreate: true,
		PushLeaseUntil: new(time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)), PushRequested: true,
	}
	checkDavPublication(t, push.db.Create(&previous).Error)
	var exported models.Contact
	checkDavPublication(t, push.db.First(&exported, "id = ?", id).Error)
	checkLease := func(active bool) {
		t.Helper()
		var state models.ContactSubscriptionState
		checkDavPublication(t, push.db.First(&state, previous.ID).Error)
		if state.PushRequested || (state.PushLeaseUntil != nil) != active || active && !state.PushLeaseUntil.After(time.Now()) {
			t.Fatalf("unexpected publication claim %+v", state)
		}
	}
	writes := 0
	push.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{
		getAddrObjFn: func(context.Context, string) (*carddav.AddressObject, error) {
			t.Error("used a reservation to look up an unconfirmed revision")
			return nil, errors.New("not created")
		},
		putAddrObjFn: func(ctx context.Context, uri string, c vcard.Card) (*carddav.AddressObject, error) {
			queued, retiring, err := finishDavPush(push.db, previous, davPushRejected, &exported, davCardDigest(c), nil)
			checkDavPublication(t, err)
			if queued || retiring != nil {
				t.Fatal("late publisher consumed another claim")
			}
			checkLease(true)
			writes++
			if uri != path || ctx.Value(davConditionKey{}).(*davWriteCondition).etag != "" || c.Value(vcard.FieldUID) != id || strings.ReplaceAll(c.Value(vcard.FieldBirthday), "-", "") != "19920409" {
				t.Fatal("invalid retried create")
			}
			return &carddav.AddressObject{Path: uri, Card: c, ETag: "confirmed"}, nil
		},
	}})
	push.PushContactChange(id, vault)
	if writes != 1 {
		t.Fatalf("retried %d writes", writes)
	}
	checkLease(false)
	assertPublishedBirthday(t, push.db, id, book.ID, path, "confirmed")
}

// A stopped publisher cannot drain the next edit when its lease expires.
// Both scheduled and manual sync must pick it up without a second user edit.
func TestDavResumeQueuedBirthday(t *testing.T) {
	for _, tc := range []struct {
		direction    uint8
		interruption bool
	}{{SyncWayPush, false}, {SyncWayBoth, false}, {SyncWayPush, true}, {SyncWayBoth, true}} {
		direction := tc.direction
		t.Run(fmt.Sprintf("direction=%d/interruption=%t", direction, tc.interruption), func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			book := createPushSubscription(t, books, vault, user, direction)
			_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/contacts/"})
			checkDavPublication(t, err)
			var rem models.ContactReminder
			checkDavPublication(t, db.First(&rem).Error)
			original, err := cards.ExportContactToVCard(id, vault)
			checkDavPublication(t, err)
			remote := carddav.AddressObject{Path: "/contacts/" + id + ".vcf", Card: original, ETag: "first"}
			state := models.ContactSubscriptionState{AddressBookSubscriptionID: book.ID, ContactID: id, DistantURI: remote.Path, CardDigest: davCardDigest(original), PendingCreate: true, PushLeaseUntil: new(time.Now().UTC().Add(time.Minute))}
			checkDavPublication(t, db.Create(&state).Error)
			var date models.ContactImportantDate
			checkDavPublication(t, db.First(&date).Error)
			_, err = NewImportantDateService(db).Update(date.ID, id, vault, dto.UpdateImportantDateRequest{Label: date.Label, ContactImportantDateTypeID: date.ContactImportantDateTypeID, DatePrecision: "full", Year: date.Year, Month: date.Month, Day: new(10), RemindMe: new(true)})
			checkDavPublication(t, err)
			writes, attempts := 0, 0
			client := &mockCardDAVClient{
				getAddrObjFn: func(context.Context, string) (*carddav.AddressObject, error) { return &remote, nil },
				putAddrObjFn: func(ctx context.Context, path string, c vcard.Card) (*carddav.AddressObject, error) {
					attempts++
					if tc.interruption && attempts == 1 {
						cnd := ctx.Value(davConditionKey{}).(*davWriteCondition)
						cnd.sent, cnd.status = true, http.StatusServiceUnavailable
						return nil, errors.New("book unavailable during recovery")
					}
					writes++
					if path != remote.Path || ctx.Value(davConditionKey{}).(*davWriteCondition).etag != "first" || strings.ReplaceAll(c.Value("BDAY"), "-", "") != "19920410" {
						t.Fatal("unexpected birthday revision")
					}
					remote.Card, remote.ETag = c, "second"
					return &remote, nil
				},
				queryFn: func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
					if direction == SyncWayPush {
						t.Fatal("push-only book attempted a pull")
					}
					return []carddav.AddressObject{remote}, nil
				},
			}
			factory := &mockCardDAVClientFactory{client: client}
			push := NewDavPushService(db, books, cards)
			push.SetClientFactory(factory)
			push.PushContactChange(id, vault)
			pull.SetClientFactory(factory)
			syncBook := func(wantErrors int) {
				res, err := pull.SyncSubscription(context.Background(), book.ID, vault)
				checkDavPublication(t, err)
				if res.Errors != wantErrors || res.Updated+res.Deleted+res.Created != 0 {
					t.Fatalf("unexpected pull %+v", res)
				}
			}
			syncBook(0)
			var queued models.ContactSubscriptionState
			checkDavPublication(t, db.First(&queued, state.ID).Error)
			if writes != 0 || !queued.PushRequested || queued.PushLeaseUntil == nil {
				t.Fatal("active lease was lost")
			}
			createPushSubscription(t, books, vault, user, SyncWayPush)
			checkDavPublication(t, db.Model(&state).UpdateColumn("push_lease_until", time.Now().UTC().Add(-time.Minute)).Error)
			if tc.interruption {
				syncBook(1)
				if attempts != 1 || writes != 0 {
					t.Fatalf("expected an interrupted recovery, attempts=%d writes=%d", attempts, writes)
				}
				checkDavPublication(t, db.Model(&models.AddressBookSubscription{}).Where("id = ?", book.ID).UpdateColumn("last_synchronized_at", nil).Error)
				checkDavPublication(t, pull.SyncAllDue(context.Background()))
				if attempts != 2 || writes != 1 {
					t.Fatalf("scheduled retry attempts=%d writes=%d", attempts, writes)
				}
			} else {
				syncBook(0)
			}
			syncBook(0)
			if writes != 1 || remote.ETag != "second" {
				t.Fatalf("expected one conditional update, got %d", writes)
			}
			var confirmed models.ContactSubscriptionState
			checkDavPublication(t, db.First(&confirmed, state.ID).Error)
			if confirmed.PushRequested || confirmed.PushLeaseUntil != nil || confirmed.DistantEtag != remote.ETag {
				t.Fatalf("unfinished recovery %+v", confirmed)
			}
			assertMappedBirthday(t, pull, id, book.ID, remote.Path, rem.ID, 10, 1)
		})
	}
}

// A publisher can stop after claiming a first creation but before staging
// its digest. Its expired lease is then the only evidence of the request.
func TestDavUnsentPublicationAfterTakeover(t *testing.T) {
	pull, books, cards, vault, user, _ := setupDavSyncTest(t)
	db := pull.db
	id := createPublishedBirthday(t, db, vault, user)
	book := createPushSubscription(t, books, vault, user, SyncWayPush)
	var owner models.Contact
	var subscription models.AddressBookSubscription
	var reminder models.ContactReminder
	checkDavPublication(t, db.First(&owner, "id=?", id).Error)
	checkDavPublication(t, db.First(&subscription, "id=?", book.ID).Error)
	checkDavPublication(t, db.First(&reminder).Error)
	state, create, err := reserveDavPush(db, &subscription, &owner, "", time.Now().Add(-time.Minute))
	checkDavPublication(t, err)
	if !create || state.ID == 0 {
		t.Fatal("missing first reservation")
	}
	attempts := 0
	client := &mockCardDAVClient{putAddrObjFn: func(ctx context.Context, path string, card vcard.Card) (*carddav.AddressObject, error) {
		attempts++
		if attempts == 1 {
			return nil, errors.New("client stopped before request")
		}
		if path != state.DistantURI || ctx.Value(davConditionKey{}).(*davWriteCondition).etag != "" || card.Value("UID") != id || card.Value("BDAY") != "1992-04-09" {
			t.Fatal("wrong conditional creation")
		}
		return &carddav.AddressObject{Path: path, Card: card, ETag: "created"}, nil
	}}
	for range 4 {
		syncer := NewDavSyncService(db, books, cards)
		syncer.SetClientFactory(&mockCardDAVClientFactory{client: client})
		checkDavPublication(t, syncer.SyncAllDue(context.Background()))
	}
	if attempts != 2 {
		t.Fatalf("got %d attempts, want one unsent and one confirmed", attempts)
	}
	assertMappedBirthday(t, pull, id, book.ID, state.DistantURI, reminder.ID, 9, 1)
}
