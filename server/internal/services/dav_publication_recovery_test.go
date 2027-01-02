package services

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func editPublishedBirthday(t *testing.T, db *gorm.DB, id, vault string, day int) {
	t.Helper()
	var d models.ContactImportantDate
	checkDavPublication(t, db.First(&d, "contact_id = ?", id).Error)
	_, err := NewImportantDateService(db).Update(d.ID, id, vault, dto.UpdateImportantDateRequest{
		Label: d.Label, ContactImportantDateTypeID: d.ContactImportantDateTypeID, DatePrecision: "full",
		CalendarType: "gregorian", Year: d.Year, Month: d.Month, Day: &day, RemindMe: new(true),
	})
	checkDavPublication(t, err)
}

// Change ownership or edit while an earlier request is unresolved. Start a
// fresh sync worker after each failure so recovery requires durable state.
func TestDavBirthdayPublicationRecovery(t *testing.T) {
	for _, way := range []uint8{SyncWayPush, SyncWayBoth} {
		for _, action := range []string{"rate_limit", "move", "delete", "return", "return_then_leave", "return_during_rejection", "replacement"} {
			t.Run(fmt.Sprintf("%d/%s", way, action), func(t *testing.T) {
				pull, books, cards, src, user, account := setupDavSyncTest(t)
				db := pull.db
				id := createPublishedBirthday(t, db, src, user)
				dest, err := NewVaultService(db).CreateVault(account, user, dto.CreateVaultRequest{Name: "Other book"}, "en")
				checkDavPublication(t, err)
				book := createPushSubscription(t, books, src, user, way)
				_, err = books.Update(book.ID, src, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
				checkDavPublication(t, err)
				var reminder models.ContactReminder
				checkDavPublication(t, db.First(&reminder).Error)
				client := &mockCardDAVClient{}
				factory := &mockCardDAVClientFactory{client: client}
				publisher := func() *DavPushService {
					p := NewDavPushService(db, books, cards)
					p.SetClientFactory(factory)
					return p
				}
				move := func(from, to string) {
					mover := NewContactMoveService(db)
					mover.SetDavPushService(publisher())
					_, err := mover.Move(id, from, to, user)
					checkDavPublication(t, err)
				}
				var remote *carddav.AddressObject
				var puts, deletes int
				client.putAddrObjFn = func(ctx context.Context, path string, c vcard.Card) (*carddav.AddressObject, error) {
					puts++
					condition := ctx.Value(davConditionKey{}).(*davWriteCondition)
					if remote != nil || condition.etag != "" || c.Value("UID") != id || path != "/people/"+id+".vcf" {
						t.Fatalf("unexpected PUT %q, tag %q, remote present %t", path, condition.etag, remote != nil)
					}
					condition.sent = true
					if puts == 1 && action == "rate_limit" {
						editPublishedBirthday(t, db, id, src, 10)
						publisher().PushContactChange(id, src)
					}
					if puts == 1 && action == "return_during_rejection" {
						move(src, dest.ID)
						editPublishedBirthday(t, db, id, dest.ID, 10)
						move(dest.ID, src)
					}
					if action == "rate_limit" && puts <= 2 || action == "return_during_rejection" && puts == 1 {
						condition.status = http.StatusTooManyRequests
						return nil, errors.New("rate limited")
					}
					remote = &carddav.AddressObject{Card: c, Path: path, ETag: fmt.Sprintf("revision-%d", puts)}
					return remote, nil
				}
				client.removeAllFn = func(ctx context.Context, path string) error {
					deletes++
					condition := ctx.Value(davConditionKey{}).(*davWriteCondition)
					if remote == nil || remote.Path != path || condition.etag != "revision-1" {
						t.Fatal("withdrawal did not target the previously confirmed birthday")
					}
					if deletes == 1 {
						condition.status = http.StatusServiceUnavailable
						return errors.New("temporarily unavailable")
					}
					if action == "replacement" {
						condition.status = http.StatusPreconditionFailed
						return errors.New("independently edited")
					}
					remote = nil
					return nil
				}
				client.queryFn = func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
					if way == SyncWayPush {
						t.Fatal("push-only subscription attempted to import")
					}
					if remote == nil {
						return nil, nil
					}
					return []carddav.AddressObject{*remote}, nil
				}
				imported := 0
				scans := 0
				syncBook := func() {
					worker := NewDavSyncService(db, books, cards)
					worker.SetClientFactory(factory)
					res, err := worker.SyncSubscription(context.Background(), book.ID, src)
					checkDavPublication(t, err)
					imported += res.Created
					wantErrors := 0
					if scans == 0 && (action == "rate_limit" || action == "replacement") {
						wantErrors = 1
					}
					scans++
					if res.Errors != wantErrors || res.Updated+res.Deleted != 0 || res.Created != 0 && (way == SyncWayPush || action != "replacement" || imported != 1) {
						t.Fatalf("sync result %+v", res)
					}
				}
				publisher().PushContactChange(id, src)
				switch action {
				case "rate_limit", "return_during_rejection":
					if puts != 1 || deletes != 0 || remote != nil {
						t.Fatal("rejected publication was retried immediately or withdrawn")
					}
				case "delete":
					contacts := NewContactService(db)
					p := publisher()
					contacts.SetDavPushService(p)
					checkDavPublication(t, contacts.DeleteContact(id, src))
					p.operationLocks.lock(id)()
				default:
					move(src, dest.ID)
					if action == "return" || action == "return_then_leave" {
						editPublishedBirthday(t, db, id, dest.ID, 10)
						move(dest.ID, src)
						if action == "return_then_leave" {
							move(src, dest.ID)
						}
					}
					if action == "replacement" {
						remote.ETag = "new"
						remote.Card.SetValue("BDAY", "19920412")
					}
				}
				if action == "rate_limit" {
					syncBook()
					if puts != 2 || remote != nil {
						t.Fatalf("expected one unsuccessful takeover, PUTs=%d", puts)
					}
				}
				syncBook()
				syncBook()
				switch action {
				case "rate_limit", "return", "return_during_rejection":
					wantPuts, wantDeletes := 2, 0
					if action == "rate_limit" {
						wantPuts = 3
					}
					if action == "return" {
						wantDeletes = 2
					}
					if puts != wantPuts || deletes != wantDeletes || remote == nil || strings.ReplaceAll(remote.Card.Value("BDAY"), "-", "") != "19920410" {
						t.Fatalf("latest birthday not published once, PUTs=%d DELETEs=%d remote=%v", puts, deletes, remote)
					}
					assertMappedBirthday(t, pull, id, book.ID, remote.Path, reminder.ID, 10, 1)
				case "replacement":
					if way == SyncWayBoth && imported != 1 || remote == nil || remote.Card.Value("BDAY") != "19920412" || deletes != 2 || puts != 1 {
						t.Fatal("replayed a withdrawal against a replacement")
					}
				default:
					var states int64
					checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Count(&states).Error)
					if remote != nil || deletes != 2 || puts != 1 || states != 0 {
						t.Fatalf("withdrawal incomplete: PUTs=%d DELETEs=%d states=%d", puts, deletes, states)
					}
					var pending []models.ContactReminderScheduled
					checkDavPublication(t, db.Where("triggered_at IS NULL").Find(&pending).Error)
					if action == "delete" {
						if len(pending) != 0 {
							t.Fatal("deleted contact still scheduled")
						}
					} else if len(pending) != 1 || pending[0].ContactReminderID != reminder.ID {
						t.Fatal("move lost the original schedule")
					}
				}
			})
		}
	}
}

// A retry carries the latest local intent, not a right to replace a
// conflicting version. A later edit is independent of that retry's result.
func TestDavBirthdayClaimCompletion(t *testing.T) {
	for _, mode := range []string{"occupied", "newer_edit", "editing", "stopped_before_send"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			book := createPushSubscription(t, books, vault, user, SyncWayPush)
			var reminder models.ContactReminder
			checkDavPublication(t, db.First(&reminder).Error)
			client := &mockCardDAVClient{}
			factory := &mockCardDAVClientFactory{client: client}
			push := func() *DavPushService {
				p := NewDavPushService(db, books, cards)
				p.SetClientFactory(factory)
				return p
			}
			syncBook := func(wantErrors int) {
				worker := NewDavSyncService(db, books, cards)
				worker.SetClientFactory(factory)
				result, err := worker.SyncSubscription(context.Background(), book.ID, vault)
				checkDavPublication(t, err)
				if result.Errors != wantErrors || result.Created+result.Deleted+result.Updated != 0 {
					t.Fatalf("unexpected pull %+v", result)
				}
			}
			assertUnmapped := func() {
				var count int64
				checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Count(&count).Error)
				if count != 0 {
					t.Fatalf("retained %d obsolete publications", count)
				}
			}
			if mode == "stopped_before_send" {
				var sub models.AddressBookSubscription
				var contact models.Contact
				checkDavPublication(t, db.First(&sub, "id=?", book.ID).Error)
				checkDavPublication(t, db.First(&contact, "id=?", id).Error)
				_, create, err := reserveDavPush(db, &sub, &contact, "", time.Now().Add(-time.Minute))
				checkDavPublication(t, err)
				if !create {
					t.Fatal("expected first publication")
				}
				client.getAddrObjFn = func(context.Context, string) (*carddav.AddressObject, error) {
					t.Error("looked up an unsent publication")
					return nil, nil
				}
				svc := NewContactService(db)
				p := push()
				svc.SetDavPushService(p)
				checkDavPublication(t, svc.DeleteContact(id, vault))
				p.operationLocks.lock(id)()
				syncBook(0)
				assertUnmapped()
				return
			}
			attempts := 0
			var path, tag string
			client.putAddrObjFn = func(ctx context.Context, uri string, c vcard.Card) (*carddav.AddressObject, error) {
				attempts++
				condition := ctx.Value(davConditionKey{}).(*davWriteCondition)
				if attempts > 3 || attempts > 2 && mode == "occupied" || condition.etag != tag || path != "" && path != uri || c.Value("UID") != id || strings.ReplaceAll(c.Value("BDAY"), "-", "") != fmt.Sprintf("199204%02d", 8+attempts) {
					t.Fatalf("unexpected attempt %d tag=%q path=%q date=%q", attempts, condition.etag, uri, c.Value("BDAY"))
				}
				path = uri
				condition.sent = true
				if attempts == 1 || attempts == 2 && mode != "occupied" {
					editPublishedBirthday(t, db, id, vault, 9+attempts)
					push().PushContactChange(id, vault)
				}
				if mode != "editing" && attempts <= 2 {
					condition.status = http.StatusTooManyRequests
					if attempts == 2 {
						condition.status = http.StatusPreconditionFailed
					}
					return nil, errors.New("request rejected")
				}
				tag = fmt.Sprintf("revision-%d", attempts)
				return &carddav.AddressObject{Path: uri, Card: c, ETag: tag}, nil
			}
			push().PushContactChange(id, vault)
			if mode == "editing" && attempts != 2 || mode != "editing" && attempts != 1 {
				t.Fatalf("unexpected immediate writes %d", attempts)
			}
			for scan := range 3 {
				wantErrors := 0
				if scan == 0 && mode != "editing" {
					wantErrors = 1
				} // takeover was rejected with 412
				syncBook(wantErrors)
			}
			if mode == "occupied" {
				if attempts != 2 || tag != "" {
					t.Fatalf("replayed a rejected creation %d", attempts)
				}
				assertUnmapped()
				return
			}
			if attempts != 3 {
				t.Fatalf("writes %d", attempts)
			}
			assertMappedBirthday(t, pull, id, book.ID, path, reminder.ID, 11, 1)
		})
	}
}

// A crash between claim and stage leaves a filename but no sent content.
// Even an identical card at that path cannot be a receipt for this worker.
func TestDavUnsentBirthdayReservation(t *testing.T) {
	syncer, books, cards, vault, user, _ := setupDavSyncTest(t)
	db := syncer.db
	id := createPublishedBirthday(t, db, vault, user)
	book := createPushSubscription(t, books, vault, user, SyncWayPush)
	var sub models.AddressBookSubscription
	var contact models.Contact
	checkDavPublication(t, db.First(&sub, "id=?", book.ID).Error)
	checkDavPublication(t, db.First(&contact, "id=?", id).Error)
	independent, err := cards.ExportContactToVCard(id, vault)
	checkDavPublication(t, err)
	state, create, err := reserveDavPush(db, &sub, &contact, davCardDigest(independent), time.Now().Add(-time.Minute))
	checkDavPublication(t, err)
	if !create || state.CardDigest != "" || state.DistantURI == "" {
		t.Fatal("expected a path reserved before staging")
	}
	writes := 0
	syncer.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{
		getAddrObjFn: func(ctx context.Context, uri string) (*carddav.AddressObject, error) {
			return &carddav.AddressObject{Path: uri, Card: independent, ETag: "independent"}, nil
		},
		putAddrObjFn: func(ctx context.Context, uri string, card vcard.Card) (*carddav.AddressObject, error) {
			writes++
			c := ctx.Value(davConditionKey{}).(*davWriteCondition)
			c.sent = true
			if uri != state.DistantURI || card.Value("UID") != id || c.etag != "" {
				t.Errorf("reserved path used as an update, ETag=%q", c.etag)
			}
			c.status = http.StatusPreconditionFailed
			return nil, errors.New("path occupied")
		},
	}})
	for range 2 {
		_, err = syncer.SyncSubscription(context.Background(), book.ID, vault)
		checkDavPublication(t, err)
	}
	var mappings int64
	checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Where("contact_id=?", id).Count(&mappings).Error)
	if writes != 1 || mappings != 0 {
		t.Fatalf("adopted an independently published card: writes=%d mappings=%d", writes, mappings)
	}
}

// A stale delta about a previous occupant can arrive before the new
// publisher has even staged its card. It cannot cancel a later edit.
func TestDavReservationSurvivesDeletedPath(t *testing.T) {
	worker, books, cards, vault, user, _ := setupDavSyncTest(t)
	db := worker.db
	id := createPublishedBirthday(t, db, vault, user)
	book := createPushSubscription(t, books, vault, user, SyncWayBoth)
	_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
	checkDavPublication(t, err)
	checkDavPublication(t, books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("start"), time.Now()))
	var sub models.AddressBookSubscription
	var contact models.Contact
	var reminder models.ContactReminder
	checkDavPublication(t, db.First(&sub, "id=?", book.ID).Error)
	checkDavPublication(t, db.First(&contact, "id=?", id).Error)
	checkDavPublication(t, db.First(&reminder).Error)
	reserved, create, err := reserveDavPush(db, &sub, &contact, "", time.Now().Add(time.Minute))
	checkDavPublication(t, err)
	if !create {
		t.Fatal("expected a new path")
	}
	writes, pulls := 0, 0
	factory := &mockCardDAVClientFactory{client: &mockCardDAVClient{
		syncCollFn: func(_ context.Context, _ string, q *carddav.SyncQuery) (*carddav.SyncResponse, error) {
			pulls++
			delta := &carddav.SyncResponse{SyncToken: "next"}
			if pulls == 1 {
				if q.SyncToken != "start" {
					t.Fatal("missing incremental checkpoint")
				}
				delta.Deleted = []string{reserved.DistantURI}
			}
			return delta, nil
		},
		putAddrObjFn: func(ctx context.Context, path string, card vcard.Card) (*carddav.AddressObject, error) {
			writes++
			if path != reserved.DistantURI || ctx.Value(davConditionKey{}).(*davWriteCondition).etag != "" || strings.ReplaceAll(card.Value("BDAY"), "-", "") != "19920410" {
				t.Fatal("takeover did not conditionally create the latest birthday")
			}
			return &carddav.AddressObject{Path: path, Card: card, ETag: "confirmed"}, nil
		},
	}}
	worker.SetClientFactory(factory)
	publisher := NewDavPushService(db, books, cards)
	publisher.SetClientFactory(factory)
	editPublishedBirthday(t, db, id, vault, 10)
	publisher.PushContactChange(id, vault)
	syncBook := func() {
		res, err := worker.SyncSubscription(context.Background(), book.ID, vault)
		checkDavPublication(t, err)
		if res.Errors+res.Created+res.Updated+res.Deleted != 0 {
			t.Fatalf("unexpected sync result %+v", res)
		}
	}
	syncBook()
	if writes != 0 || pulls != 1 {
		t.Fatal("first publisher still owns the lease")
	}
	checkDavPublication(t, db.Model(&reserved).UpdateColumn("push_lease_until", time.Now().UTC().Add(-time.Minute)).Error)
	syncBook()
	syncBook()
	if writes != 1 || pulls != 3 {
		t.Fatalf("stale DELETE lost or replayed pending birthday: %d writes, %d pulls", writes, pulls)
	}
	assertMappedBirthday(t, worker, id, book.ID, reserved.DistantURI, reminder.ID, 10, 1)
}

// A lost create response leaves only a candidate href. A replacement at
// that address is neither a receipt for our UID nor a reason to drop it.
func TestDavInterruptedCreateAtReusedPath(t *testing.T) {
	for _, way := range []uint8{SyncWayPush, SyncWayBoth} {
		for _, scenario := range []string{"immediate", "restart", "released", "assigned", "unavailable", "ambiguous", "weak", "redirect"} {
			t.Run(fmt.Sprintf("%d/%s", way, scenario), func(t *testing.T) {
				pull, books, cards, vault, user, _ := setupDavSyncTest(t)
				db := pull.db
				id := createPublishedBirthday(t, db, vault, user)
				book := createPushSubscription(t, books, vault, user, way)
				_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
				checkDavPublication(t, err)
				var reminder models.ContactReminder
				checkDavPublication(t, db.First(&reminder).Error)
				original := "/people/" + id + ".vcf"
				other := carddav.AddressObject{Path: original, ETag: "separate", Card: makeVCard("Fern", "", "another-person")}
				other.Card.SetValue("BDAY", "2000-03-03")
				client := &mockCardDAVClient{}
				factory := &mockCardDAVClientFactory{client: client}
				publisher := NewDavPushService(db, books, cards)
				publisher.SetClientFactory(factory)
				occupied := true
				var remote *carddav.AddressObject
				var puts, searches int
				client.putAddrObjFn = func(ctx context.Context, path string, card vcard.Card) (*carddav.AddressObject, error) {
					cond := ctx.Value(davConditionKey{}).(*davWriteCondition)
					cond.sent = true
					puts++
					if card.Value("UID") != id || !strings.HasPrefix(path, "/people/") {
						t.Fatalf("wrong identity or book: %s %s", card.Value("UID"), path)
					}
					if puts == 1 {
						if path != original || cond.etag != "" || card.Value("BDAY") != "1992-04-10" {
							t.Fatal("wrong initial creation")
						}
						if scenario == "assigned" {
							remote = &carddav.AddressObject{Path: "/people/assigned.vcf", ETag: "first", Card: card}
						}
						if scenario == "immediate" {
							editPublishedBirthday(t, db, id, vault, 11)
							otherWorker := NewDavPushService(db, books, cards)
							otherWorker.SetClientFactory(factory)
							otherWorker.PushContactChange(id, vault)
						}
						return nil, errors.New("connection lost during first PUT")
					}
					if puts != 2 || occupied && path == original || card.Value("BDAY") != "1992-04-11" ||
						remote == nil && cond.etag != "" || remote != nil && (remote.Path != path || cond.etag != remote.ETag) {
						t.Fatalf("unsafe or duplicate PUT %d to %s with %q, birthday %q", puts, path, cond.etag, card.Value("BDAY"))
					}
					remote = &carddav.AddressObject{Path: path, ETag: "latest", Card: card}
					return remote, nil
				}
				uncertain := scenario == "unavailable" || scenario == "ambiguous" || scenario == "weak" || scenario == "redirect" || scenario == "released"
				client.getAddrObjFn = func(ctx context.Context, path string) (*carddav.AddressObject, error) {
					if path != original {
						t.Fatalf("unexpected revision lookup %s", path)
					}
					if !occupied {
						ctx.Value(davConditionKey{}).(*davWriteCondition).status = http.StatusNotFound
						return nil, errors.New("vacant")
					}
					obj := other
					if uncertain && scenario == "weak" {
						obj.ETag = ""
					}
					if uncertain && scenario == "redirect" {
						obj.Path = "/people/redirect.vcf"
					}
					return &obj, nil
				}
				client.queryFn = func(_ context.Context, path string, query *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
					var objects []carddav.AddressObject
					if len(query.PropFilters) > 0 {
						searches++
						filter := query.PropFilters[0]
						if path != "/people/" || filter.Name != "UID" || filter.TextMatches[0].Text != id || filter.TextMatches[0].MatchType != carddav.MatchEquals {
							t.Fatal("expected same-book exact UID lookup")
						}
						if uncertain && scenario == "ambiguous" {
							return []carddav.AddressObject{other, other}, nil
						}
						if uncertain && (scenario == "unavailable" || scenario == "released") {
							return nil, errors.New("incomplete UID search")
						}
					} else {
						if way == SyncWayPush {
							t.Fatal("push-only subscription attempted a pull")
						}
						if occupied {
							objects = append(objects, other)
						}
					}
					if remote != nil {
						objects = append(objects, *remote)
					}
					return objects, nil
				}
				client.removeAllFn = func(context.Context, string) error {
					t.Fatal("independent card must survive")
					return nil
				}
				mapping := func() models.ContactSubscriptionState {
					t.Helper()
					var state models.ContactSubscriptionState
					checkDavPublication(t, db.First(&state, "contact_id = ? AND address_book_subscription_id = ?", id, book.ID).Error)
					return state
				}
				scan := func() {
					t.Helper()
					next := NewDavSyncService(db, books, cards)
					next.SetClientFactory(factory)
					result, err := next.SyncSubscription(context.Background(), book.ID, vault)
					checkDavPublication(t, err)
					wantErrors := 0
					if uncertain {
						wantErrors = 1
					}
					if result.Errors != wantErrors {
						t.Fatalf("recovery failed: %+v", result)
					}
				}
				editPublishedBirthday(t, db, id, vault, 10)
				publisher.PushContactChange(id, vault)
				start := mapping()
				if scenario == "immediate" {
					if puts != 2 {
						t.Fatal("concurrent edit did not drain on lease release")
					}
				} else {
					editPublishedBirthday(t, db, id, vault, 11)
					if !start.PendingCreate || !start.PushRequested || start.CardDigest == "" || start.PushLeaseUntil != nil {
						t.Fatalf("lost first attempt: %+v", start)
					}
				}
				if uncertain {
					for i := 1; i <= 2; i++ {
						scan()
						row := mapping()
						if searches != i || puts != 1 || row.ID != start.ID || !row.PendingCreate || !row.PushRequested ||
							row.DistantURI != original || row.CardDigest != start.CardDigest || row.PushLeaseUntil != nil {
							t.Fatalf("inconclusive scan %d consumed or repeated the request: searches=%d puts=%d %+v", i, searches, puts, row)
						}
					}
					uncertain = false
					occupied = scenario != "released"
				}
				scan()
				if puts != 2 || remote == nil || remote.ETag != "latest" || mapping().ID != start.ID {
					t.Fatalf("missing latest birthday after recovery, PUTs=%d", puts)
				}
				settled := searches
				for range 3 {
					scan()
				}
				if searches != settled || puts != 2 || mapping().CardDigest != "" {
					t.Fatal("continued replay after receipt")
				}
				count := 1
				if way == SyncWayBoth && occupied {
					count++
				}
				assertMappedBirthday(t, pull, id, book.ID, remote.Path, reminder.ID, 11, count)
			})
		}
	}
}
