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
)

// A delta can describe a previous occupant of a newly published href.
// Replaying its checkpoint must also recover the other card in that delta.
func TestDavPullOverlapsBirthdayPublication(t *testing.T) {
	for _, phase := range []string{"deleted", "multiget", "full_query", "during_put", "tagless"} {
		t.Run(phase, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			var reminder models.ContactReminder
			checkDavPublication(t, db.First(&reminder).Error)
			book := createPushSubscription(t, books, vault, user, SyncWayBoth)
			_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
			checkDavPublication(t, err)
			path := "/people/" + id + ".vcf"
			remote := carddav.AddressObject{Path: path, ETag: "old", Card: makeVCard("River", "", id)}
			remote.Card.SetValue("BDAY", "19920409")
			other := carddav.AddressObject{Path: "/people/other.vcf", ETag: "second", Card: makeVCard("Other", "", "other")}
			other.Card.SetValue("BDAY", "19950711")
			deleted := phase == "deleted" || phase == "during_put"
			if deleted {
				remote.ETag = ""
			} else {
				checkDavPublication(t, upsertContactSubscriptionState(db, id, book.ID, path, remote.ETag))
			}
			editPublishedBirthday(t, db, id, vault, 10)
			checkDavPublication(t, books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("start"), time.Now()))
			client := &mockCardDAVClient{}
			factory := &mockCardDAVClientFactory{client: client}
			pull.SetClientFactory(factory)
			push := NewDavPushService(db, books, cards)
			push.SetClientFactory(factory)
			syncBook := func() *dto.TriggerSyncResponse {
				t.Helper()
				result, err := pull.SyncSubscription(context.Background(), book.ID, vault)
				checkDavPublication(t, err)
				if result.Errors != 0 {
					t.Fatalf("sync %+v", result)
				}
				return result
			}
			first := true
			client.putAddrObjFn = func(ctx context.Context, uri string, c vcard.Card) (*carddav.AddressObject, error) {
				cond := ctx.Value(davConditionKey{}).(*davWriteCondition)
				cond.sent = true
				if uri != path || cond.etag != remote.ETag || strings.ReplaceAll(c.Value("BDAY"), "-", "") != "19920410" {
					t.Fatalf("wrong PUT %s %s", uri, cond.etag)
				}
				if phase == "during_put" {
					syncBook()
				}
				remote = carddav.AddressObject{Path: path, Card: c, ETag: "new"}
				reply := remote
				if phase == "tagless" {
					reply.ETag = ""
				}
				return &reply, nil
			}
			var objects []carddav.AddressObject
			snapshot := func() []carddav.AddressObject {
				old := objects
				if first {
					first = false
					if phase != "during_put" {
						push.PushContactChange(id, vault)
					}
				}
				return old
			}
			client.syncCollFn = func(_ context.Context, _ string, q *carddav.SyncQuery) (*carddav.SyncResponse, error) {
				if q.SyncToken == "confirmed" {
					return &carddav.SyncResponse{SyncToken: "removed", Deleted: []string{path}}, nil
				}
				objects = []carddav.AddressObject{remote, other}
				if phase == "full_query" && first {
					if q.SyncToken != "" {
						return nil, errDavSyncTokenExpired
					}
					return nil, errors.New("query only")
				}
				if q.SyncToken != "start" {
					t.Fatalf("lost the original checkpoint: %q", q.SyncToken)
				}
				if deleted && first {
					objects = []carddav.AddressObject{other}
					return &carddav.SyncResponse{SyncToken: "stale", Updated: objects, Deleted: []string{path}}, nil
				}
				return &carddav.SyncResponse{SyncToken: "confirmed", Updated: objects}, nil
			}
			client.multiGetFn = func(context.Context, string, *carddav.AddressBookMultiGet) ([]carddav.AddressObject, error) {
				return snapshot(), nil
			}
			client.queryFn = func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
				return snapshot(), nil
			}
			if phase == "during_put" {
				push.PushContactChange(id, vault)
			} else {
				syncBook()
			}
			var checkpoint models.AddressBookSubscription
			checkDavPublication(t, db.First(&checkpoint, "id=?", book.ID).Error)
			if first || ptrToStr(checkpoint.DistantSyncToken) != "start" {
				t.Fatalf("stale batch advanced to %q", ptrToStr(checkpoint.DistantSyncToken))
			}
			var d models.ContactImportantDate
			checkDavPublication(t, db.First(&d, "contact_id=?", id).Error)
			if *d.Day != 10 || d.ID != *reminder.ImportantDateID {
				t.Fatalf("birthday changed: %+v", d)
			}
			syncBook()
			assertMappedBirthday(t, pull, id, book.ID, path, reminder.ID, 10, 2)
			if result := syncBook(); result.Deleted != 1 {
				t.Fatalf("real deletion ignored: %+v", result)
			}
			var owners []models.Contact
			checkDavPublication(t, db.Find(&owners).Error)
			if len(owners) != 1 || ptrToStr(owners[0].DistantUUID) != "other" {
				t.Fatalf("remaining contacts %+v", owners)
			}
		})
	}
}

func TestDavRecoverUncertainBirthdayWrite(t *testing.T) {
	for _, way := range []uint8{SyncWayPush, SyncWayBoth} {
		modes := []string{"create", "update", "created", "updated", "new_edit", "lost_response", "pull_echo", "pull_echo_newer", "early_echo", "conflict", "throttled", "independent", "pull_independent", "outage"}
		if way == SyncWayBoth {
			modes = append(modes, "early_echo_forbidden", "early_echo_throttled", "early_echo_rejected")
		}
		for _, mode := range modes {
			t.Run(fmt.Sprintf("%d/%s", way, mode), func(t *testing.T) {
				pull, books, cards, vault, user, _ := setupDavSyncTest(t)
				db := pull.db
				id := createPublishedBirthday(t, db, vault, user)
				var reminder models.ContactReminder
				checkDavPublication(t, db.First(&reminder).Error)
				book := createPushSubscription(t, books, vault, user, way)
				_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
				checkDavPublication(t, err)
				path := "/people/" + id + ".vcf"
				client := &mockCardDAVClient{}
				factory := &mockCardDAVClientFactory{client: client}
				push := NewDavPushService(db, books, cards)
				push.SetClientFactory(factory)
				var remote *carddav.AddressObject
				if mode != "create" && mode != "created" {
					c, err := cards.ExportContactToVCard(id, vault)
					checkDavPublication(t, err)
					remote = &carddav.AddressObject{Path: path, ETag: "old", Card: c}
					checkDavPublication(t, upsertContactSubscriptionState(db, id, book.ID, path, "old"))
				}
				editPublishedBirthday(t, db, id, vault, 10)
				writes := 0
				client.putAddrObjFn = func(ctx context.Context, uri string, c vcard.Card) (*carddav.AddressObject, error) {
					cond := ctx.Value(davConditionKey{}).(*davWriteCondition)
					if uri != path || c.Value("UID") != id || remote == nil && cond.etag != "" || remote != nil && cond.etag != remote.ETag {
						t.Fatalf("wrong version %q at %s", cond.etag, uri)
					}
					cond.sent = true
					writes++
					if writes == 1 || mode == "outage" {
						cond.status = http.StatusServiceUnavailable
						switch mode {
						case "throttled":
							cond.status = http.StatusTooManyRequests
						case "conflict":
							cond.status = http.StatusPreconditionFailed
						case "created", "updated", "pull_echo", "pull_echo_newer", "early_echo", "early_echo_forbidden", "early_echo_throttled", "early_echo_rejected", "new_edit", "independent", "pull_independent":
							remote = &carddav.AddressObject{Path: path, ETag: "accepted", Card: c}
							if strings.HasPrefix(mode, "early_echo") && way == SyncWayBoth {
								switch mode {
								case "early_echo_throttled":
									cond.status = http.StatusTooManyRequests
								case "early_echo_forbidden":
									cond.status, cond.cardRejected = http.StatusForbidden, true
								case "early_echo_rejected":
									cond.status = http.StatusPreconditionFailed
								}
								pull.SetClientFactory(factory)
								r, err := pull.SyncSubscription(context.Background(), book.ID, vault)
								checkDavPublication(t, err)
								if r.Skipped != 1 || r.Errors != 0 {
									t.Fatalf("unconfirmed echo %+v", r)
								}
							}
							if strings.HasSuffix(mode, "independent") {
								remote.Card.SetValue("BDAY", "19920412")
								remote.ETag = "independent"
							}
						case "lost_response":
							cond.status = 0
						}
						return nil, errors.New("missing write confirmation")
					}
					remote = &carddav.AddressObject{Path: path, ETag: "retried", Card: c}
					return remote, nil
				}
				reads := 0
				client.getAddrObjFn = func(ctx context.Context, uri string) (*carddav.AddressObject, error) {
					reads++
					if reads == 1 && strings.HasPrefix(mode, "pull_") {
						return nil, errors.New("unavailable until pull")
					}
					if uri != path {
						t.Fatal(uri)
					}
					if remote == nil {
						ctx.Value(davConditionKey{}).(*davWriteCondition).status = http.StatusNotFound
						return nil, errors.New("no card")
					}
					return remote, nil
				}
				client.queryFn = func(_ context.Context, _ string, q *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
					if way == SyncWayPush && len(q.PropFilters) == 0 {
						t.Fatal("pull on a push-only book")
					}
					if remote == nil {
						return nil, nil
					}
					return []carddav.AddressObject{*remote}, nil
				}
				push.PushContactChange(id, vault)
				if writes != 1 {
					t.Fatalf("unexpected immediate writes %d", writes)
				}
				day, want := 10, 2
				switch mode {
				case "new_edit", "pull_echo_newer":
					day = 11
					editPublishedBirthday(t, db, id, vault, day)
				case "created", "updated", "pull_echo", "early_echo", "early_echo_forbidden", "early_echo_throttled", "early_echo_rejected", "independent", "pull_independent", "conflict":
					want = 1
				case "outage":
					want = 4
				}
				for scan := range 3 {
					worker := NewDavSyncService(db, books, cards)
					worker.SetClientFactory(factory)
					res, err := worker.SyncSubscription(context.Background(), book.ID, vault)
					checkDavPublication(t, err)
					wantErrors := 0
					if mode == "outage" || scan == 0 && (strings.HasPrefix(mode, "pull_") || mode == "independent") || scan == 1 && mode == "pull_independent" && way == SyncWayPush {
						wantErrors = 1
					}
					if res.Errors != wantErrors || res.Created+res.Deleted != 0 {
						t.Fatalf("sync %+v", res)
					}
				}
				var state models.ContactSubscriptionState
				checkDavPublication(t, db.First(&state, "contact_id=?", id).Error)
				if writes != want || remote == nil || state.PushLeaseUntil != nil {
					t.Fatalf("writes=%d want %d, mapping %+v", writes, want, state)
				}
				value := strings.ReplaceAll(remote.Card.Value("BDAY"), "-", "")
				switch mode {
				case "independent", "pull_independent":
					if value != "19920412" || state.PushRequested {
						t.Fatal("overwrote an independent revision")
					}
				case "outage", "conflict":
					if value != "19920409" || state.PushRequested != (mode == "outage") {
						t.Fatalf("unexpected pending state %+v", state)
					}
				default:
					if value != fmt.Sprintf("199204%02d", day) || state.DistantEtag != remote.ETag || state.CardDigest != "" || state.PushRequested {
						t.Fatalf("unconfirmed %s %+v", value, state)
					}
					assertMappedBirthday(t, pull, id, book.ID, path, reminder.ID, day, 1)
				}
			})
		}
	}
}

// Turning off publication also stops takeover. A failed PUT must not keep
// invalidating every subsequent pull of the previous occupant's deletion.
func TestDavPullAfterDisablingPublication(t *testing.T) {
	pull, books, cards, vault, user, _ := setupDavSyncTest(t)
	db := pull.db
	id := createPublishedBirthday(t, db, vault, user)
	book := createPushSubscription(t, books, vault, user, SyncWayBoth)
	_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
	checkDavPublication(t, err)
	path := "/people/" + id + ".vcf"
	writes := 0
	client := &mockCardDAVClient{
		putAddrObjFn: func(ctx context.Context, uri string, card vcard.Card) (*carddav.AddressObject, error) {
			writes++
			condition := ctx.Value(davConditionKey{}).(*davWriteCondition)
			condition.sent, condition.status = true, http.StatusServiceUnavailable
			return nil, errors.New("temporarily unavailable")
		},
		syncCollFn: func(_ context.Context, _ string, q *carddav.SyncQuery) (*carddav.SyncResponse, error) {
			if q.SyncToken != "start" {
				t.Fatalf("unexpected checkpoint %q", q.SyncToken)
			}
			return &carddav.SyncResponse{SyncToken: "removed", Deleted: []string{path}}, nil
		},
	}
	factory := &mockCardDAVClientFactory{client: client}
	push := NewDavPushService(db, books, cards)
	push.SetClientFactory(factory)
	push.PushContactChange(id, vault)
	var state models.ContactSubscriptionState
	checkDavPublication(t, db.First(&state, "contact_id=?", id).Error)
	if !state.PushRequested || !state.PendingCreate || state.CardDigest == "" || state.DistantURI != path {
		t.Fatalf("no pending creation %+v", state)
	}
	_, err = books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{SyncWay: SyncWayPull})
	checkDavPublication(t, err)
	checkDavPublication(t, books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("start"), time.Now()))
	pull.SetClientFactory(factory)
	res, err := pull.SyncSubscription(context.Background(), book.ID, vault)
	checkDavPublication(t, err)
	var current models.AddressBookSubscription
	var mappings int64
	checkDavPublication(t, db.First(&current, "id=?", book.ID).Error)
	checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Where("contact_id=?", id).Count(&mappings).Error)
	if writes != 1 || res.Errors+res.Deleted != 0 || ptrToStr(current.DistantSyncToken) != "removed" || mappings != 0 {
		t.Fatalf("writes=%d delta=%+v token=%q mappings=%d", writes, res, ptrToStr(current.DistantSyncToken), mappings)
	}
	var date models.ContactImportantDate
	checkDavPublication(t, db.First(&date, "contact_id=?", id).Error)
	if *date.Day != 9 || !date.RemindMe {
		t.Fatalf("lost local birthday %+v", date)
	}
}

// A delayed card can still be useful as a local-wins rejection. It may
// never acknowledge another UID or replace a newer conflict or checkpoint.
func TestDavPublishedBirthdayRejectsOnlyMatchingConflict(t *testing.T) {
	for _, event := range []string{"ambiguous_uid", "encoded_date", "local_edit", "other_uid", "new_pull", "settings", "newer_conflict", "no_local_edit"} {
		t.Run(event, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			book := createPushSubscription(t, books, vault, user, SyncWayBoth)
			_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
			checkDavPublication(t, err)
			path := "/people/" + id + ".vcf"
			checkDavPublication(t, upsertContactSubscriptionState(db, id, book.ID, path, "original"))
			previous, err := cards.ExportContactToVCard(id, vault)
			checkDavPublication(t, err)
			if event == "ambiguous_uid" {
				previous.Add("UID", &vcard.Field{Group: "item7", Value: "willow"})
			}
			if event == "encoded_date" {
				previous.Set("BDAY", &vcard.Field{Value: "20240815", Params: vcard.Params{"ENCODING": {"b"}}})
			}
			if event == "other_uid" {
				previous.SetValue("UID", "replacement")
			}
			client := &mockCardDAVClient{}
			factory := &mockCardDAVClientFactory{client: client}
			pull.SetClientFactory(factory)
			push := NewDavPushService(db, books, cards)
			push.SetClientFactory(factory)
			client.putAddrObjFn = func(ctx context.Context, uri string, c vcard.Card) (*carddav.AddressObject, error) {
				if uri != path || ctx.Value(davConditionKey{}).(*davWriteCondition).etag != "original" || strings.ReplaceAll(c.Value("BDAY"), "-", "") != "19920410" {
					t.Fatal("wrong birthday publication")
				}
				return &carddav.AddressObject{Path: uri, Card: c, ETag: "published"}, nil
			}
			client.queryFn = func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
				editPublishedBirthday(t, db, id, vault, 10)
				if event == "no_local_edit" {
					checkDavPublication(t, db.Model(&models.Contact{}).Where("id = ?", id).UpdateColumn("last_updated_at", nil).Error)
				}
				push.PushContactChange(id, vault)
				switch event {
				case "new_pull":
					_, _, err := books.beginPull(book.ID, vault, false)
					checkDavPublication(t, err)
				case "settings":
					_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{SyncWay: SyncWayPull})
					checkDavPublication(t, err)
				case "newer_conflict":
					checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Where("contact_id = ?", id).UpdateColumn("rejected_etag", "newer").Error)
				}
				return []carddav.AddressObject{{Path: path, ETag: "stale", Card: previous}}, nil
			}
			result, err := pull.SyncSubscription(context.Background(), book.ID, vault)
			checkDavPublication(t, err)
			var state models.ContactSubscriptionState
			checkDavPublication(t, db.First(&state, "contact_id = ?", id).Error)
			want := ""
			switch event {
			case "local_edit":
				want = "stale"
			case "newer_conflict":
				want = "newer"
			}
			wantDigest := ""
			if event == "local_edit" {
				wantDigest = davCardDigest(previous)
			}
			if state.RejectedDigest != wantDigest || result.Skipped != 1 || result.Created+result.Updated+result.Deleted+result.Errors != 0 || state.DistantEtag != "published" || state.RejectedEtag != want {
				t.Fatalf("stale revision result=%+v state=%+v want rejected %q", result, state, want)
			}
			var status models.AddressBookSubscription
			checkDavPublication(t, db.First(&status, "id = ?", book.ID).Error)
			if status.LastSynchronizedAt != nil || (status.LastBatch != nil) != (event == "new_pull") {
				t.Fatalf("wrong checkpoint or new batch lost: %v, %v", status.LastSynchronizedAt, status.LastBatch)
			}
			var reminder models.ContactReminder
			checkDavPublication(t, db.First(&reminder).Error)
			assertMappedBirthday(t, pull, id, book.ID, path, reminder.ID, 10, 1)
		})
	}
}
