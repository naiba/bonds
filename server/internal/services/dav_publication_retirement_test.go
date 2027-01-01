package services

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

// Place the second instance's transaction inside the first client's PUT.
// Its post-commit worker finishes before the server makes the card visible.
func TestDavRetireBirthdayPublication(t *testing.T) {
	for _, mode := range []string{"move", "delete", "assigned", "lost_response", "independent_edit", "retry_delete", "restart", "pull_during_delete", "early_confirmation", "early_confirmation_delete", "late_report", "legacy_without_uid", "rejected_update"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, cards, src, user, account := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, src, user)
			dest, err := NewVaultService(db).CreateVault(account, user, dto.CreateVaultRequest{Name: "Destination"}, "en")
			checkDavPublication(t, err)
			direction := uint8(SyncWayBoth)
			if mode == "restart" {
				direction = SyncWayPush
			}
			book := createPushSubscription(t, books, src, user, direction)
			_, err = books.Update(book.ID, src, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/contacts/"})
			checkDavPublication(t, err)
			var old models.ContactReminder
			checkDavPublication(t, db.First(&old).Error)
			first, second := NewDavPushService(db, books, cards), NewDavPushService(db, books, cards)
			var remote *carddav.AddressObject
			var puts, deletes int
			publishedBeforeMove := mode == "rejected_update" || mode == "pull_during_delete" || mode == "legacy_without_uid" || mode == "late_report"
			client := &mockCardDAVClient{}
			first.SetClientFactory(&mockCardDAVClientFactory{client: client})
			second.SetClientFactory(&mockCardDAVClientFactory{client: client})
			pull.SetClientFactory(&mockCardDAVClientFactory{client: client})
			client.getAddrObjFn = func(ctx context.Context, path string) (*carddav.AddressObject, error) {
				if remote == nil || path != remote.Path {
					ctx.Value(davConditionKey{}).(*davWriteCondition).status = 404
					return nil, errors.New("missing")
				}
				return remote, nil
			}
			client.queryFn = func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
				if remote == nil {
					return nil, nil
				}
				if mode == "legacy_without_uid" {
					delete(remote.Card, vcard.FieldUID)
				}
				return []carddav.AddressObject{*remote}, nil
			}
			syncBook := func() {
				t.Helper()
				result, err := pull.SyncSubscription(context.Background(), book.ID, src)
				checkDavPublication(t, err)
				if result.Errors+result.Created+result.Updated+result.Deleted != 0 {
					t.Errorf("retired publication was applied: %+v", result)
				}
			}
			client.removeAllFn = func(ctx context.Context, path string) error {
				deletes++
				if (mode == "pull_during_delete" || mode == "legacy_without_uid") && deletes == 1 {
					syncBook()
				}
				condition := ctx.Value(davConditionKey{}).(*davWriteCondition)
				if remote == nil || path != remote.Path || remote.ETag != "publication" || condition.etag != remote.ETag {
					t.Errorf("unsafe delete %s with revision %s", path, condition.etag)
					return errors.New("wrong revision")
				}
				if mode == "retry_delete" && deletes == 1 {
					return errors.New("interrupted withdrawal")
				}
				remote = nil
				return nil
			}
			client.putAddrObjFn = func(ctx context.Context, path string, card vcard.Card) (*carddav.AddressObject, error) {
				puts++
				ctx.Value(davConditionKey{}).(*davWriteCondition).sent = true
				if mode == "early_confirmation" || mode == "early_confirmation_delete" {
					remote = &carddav.AddressObject{Path: path, Card: card, ETag: "publication"}
					syncBook()
				}
				if publishedBeforeMove {
					remote = &carddav.AddressObject{Path: path, Card: card, ETag: "publication"}
					return remote, nil
				}
				if mode == "delete" || mode == "early_confirmation_delete" {
					contacts := NewContactService(db)
					contacts.SetDavPushService(second)
					checkDavPublication(t, contacts.DeleteContact(id, src))
					second.operationLocks.lock(id)()
				} else {
					move := NewContactMoveService(db)
					move.SetDavPushService(second)
					_, err := move.Move(id, src, dest.ID, user)
					checkDavPublication(t, err)
				}
				if mode == "assigned" {
					path = "/contacts/assigned.vcf"
				}
				remote = &carddav.AddressObject{Path: path, Card: card, ETag: "publication"}
				// A third reader can see the echo before the receipt arrives.
				syncBook()
				if mode == "lost_response" {
					return nil, errors.New("lost response")
				}
				if mode == "independent_edit" {
					remote.ETag = "changed"
					remote.Card.SetValue("BDAY", "19920413")
				}
				return &carddav.AddressObject{Path: path, ETag: "publication"}, nil
			}
			if mode == "restart" {
				// Simulate a process exiting between a committed PUT and
				// lease completion. A fresh worker only owns an expired lease.
				var sub models.AddressBookSubscription
				var contact models.Contact
				checkDavPublication(t, db.First(&sub, "id = ?", book.ID).Error)
				checkDavPublication(t, db.First(&contact, "id = ?", id).Error)
				card, err := cards.ExportContactToVCard(id, src)
				checkDavPublication(t, err)
				digest := davCardDigest(card)
				state, create, err := reserveDavPush(db, &sub, &contact, digest, time.Now().Add(time.Minute))
				checkDavPublication(t, err)
				if !create {
					t.Fatal("first publication should create a card")
				}
				condition := &davWriteCondition{path: state.DistantURI}
				checkDavPublication(t, stageDavWrite(db, &sub, &state, condition, digest))
				_, err = client.PutAddressObject(context.WithValue(context.Background(), davConditionKey{}, condition), condition.path, card)
				checkDavPublication(t, err)
				if remote == nil || deletes != 0 {
					t.Fatal("withdrew publication before the lease expired")
				}
				checkDavPublication(t, db.Model(&state).UpdateColumn("push_lease_until", time.Now().UTC().Add(-time.Minute)).Error)
			} else {
				first.PushContactChange(id, src)
			}
			// A later sync can hide a stale PUT attempt ID on the handoff.
			// Check the immediate withdrawal before a worker reads the row again.
			switch mode {
			case "move", "delete", "lost_response", "assigned":
				if deletes != 1 || remote != nil {
					t.Errorf("withdrawal after PUT: deletes=%d, remote retained=%t", deletes, remote != nil)
				}
			}
			if publishedBeforeMove {
				if mode == "rejected_update" {
					// A worker saved the refusal but stopped before it
					// could release the mapping. Moving after lease expiry
					// must withdraw the previously confirmed revision.
					var sub models.AddressBookSubscription
					var contact models.Contact
					checkDavPublication(t, db.First(&sub, "id = ?", book.ID).Error)
					checkDavPublication(t, db.First(&contact, "id = ?", id).Error)
					card, err := cards.ExportContactToVCard(id, src)
					checkDavPublication(t, err)
					card.SetValue("BDAY", "19920411")
					digest := davCardDigest(card)
					state, create, err := reserveDavPush(db, &sub, &contact, digest, time.Now().Add(-time.Second))
					checkDavPublication(t, err)
					if create {
						t.Fatal("expected existing publication")
					}
					condition := &davWriteCondition{path: state.DistantURI, etag: state.DistantEtag}
					checkDavPublication(t, stageDavWrite(db, &sub, &state, condition, digest))
					checkDavPublication(t, recordDavRejection(db, state))
				}
				move := func() {
					mover := NewContactMoveService(db)
					mover.SetDavPushService(second)
					_, err := mover.Move(id, src, dest.ID, user)
					checkDavPublication(t, err)
				}
				if mode == "late_report" {
					// A REPORT can have read the card before its DELETE completed.
					query := client.queryFn
					client.queryFn = func(ctx context.Context, path string, q *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
						cards, err := query(ctx, path, q)
						client.queryFn = query
						move()
						return cards, err
					}
					syncBook()
				} else {
					move()
				}
				if deletes != 1 {
					t.Fatalf("expected one withdrawal, got %d", deletes)
				}
			}
			if puts != 1 {
				t.Fatalf("expected one creation, got %d", puts)
			}
			if mode == "independent_edit" {
				var markers int64
				checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Where("retiring_uid IS NOT NULL").Count(&markers).Error)
				if markers != 0 || deletes != 0 {
					t.Errorf("independent edit triggered a removal or left stale ownership: markers=%d deletes=%d", markers, deletes)
				}
				if remote == nil || remote.Card.Value("BDAY") != "19920413" {
					t.Fatal("deleted a later revision")
				}
			} else {
				syncBook()
				syncBook()
				var count int64
				checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Where("address_book_subscription_id=?", book.ID).Count(&count).Error)
				if remote != nil || count != 0 {
					t.Errorf("source card or mapping survived retirement: card=%t mappings=%d", remote != nil, count)
				}
			}
			var contacts []models.Contact
			var pending []models.ContactReminderScheduled
			checkDavPublication(t, db.Find(&contacts).Error)
			checkDavPublication(t, db.Where("triggered_at IS NULL").Find(&pending).Error)
			if mode == "delete" || mode == "early_confirmation_delete" {
				if len(contacts)+len(pending) != 0 {
					t.Fatal("deleted birthday was reimported or scheduled")
				}
				return
			}
			var dates []models.ContactImportantDate
			checkDavPublication(t, db.Find(&dates).Error)
			if len(contacts) != 1 || contacts[0].ID != id || contacts[0].VaultID != dest.ID || len(dates) != 1 || dates[0].ContactID != id || dates[0].ID != *old.ImportantDateID || *dates[0].Day != 9 || len(pending) != 1 || pending[0].ContactReminderID != old.ID || !strings.HasSuffix(ptrToStr(pending[0].StartDate), "-04-09") {
				t.Fatalf("expected original birthday and schedule at destination: contacts=%d dates=%d pending=%d", len(contacts), len(dates), len(pending))
			}
		})
	}
}

// Retry a failed conditional withdrawal using a fresh worker. Changing
// the collection cancels the old operation, while returning to the same
// collection must publish the current public identity exactly once.
func TestDavWithdrawalDestination(t *testing.T) {
	for _, tc := range []struct {
		name, uri, path            string
		changed, returns, occupied bool
	}{
		{"switch to root", "/books/a/", "/", true, false, false},
		{"explicit same directory", "/books/a/", "/books/%61", false, false, false},
		{"same root", "/", "/", false, false, false},
		{"different query", "/books/a/?set=one", "/books/a/?set=two", true, false, false},
		{"return", "/books/a/", "", false, true, false},
		{"return after reassignment", "/books/a/", "", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, books, cards, src, user, account := setupDavSyncTest(t)
			db := books.db
			id := createPublishedBirthday(t, db, src, user)
			dest, err := NewVaultService(db).CreateVault(account, user, dto.CreateVaultRequest{Name: "Destination"}, "en")
			checkDavPublication(t, err)
			book, err := books.Create(src, user, dto.CreateDavSubscriptionRequest{URI: "https://dav.example.com" + tc.uri, Username: "user", Password: "pwd", SyncWay: SyncWayPush})
			checkDavPublication(t, err)
			var puts, deletes int
			var remote *carddav.AddressObject
			client := &mockCardDAVClient{}
			client.putAddrObjFn = func(ctx context.Context, path string, card vcard.Card) (*carddav.AddressObject, error) {
				puts++
				cond := ctx.Value(davConditionKey{}).(*davWriteCondition)
				if remote != nil || cond.etag != "" || card.Value("BDAY") == "" {
					t.Fatal("unexpected replacement or missing birthday")
				}
				cond.sent = true
				remote = &carddav.AddressObject{Path: path, Card: card, ETag: "published"}
				return remote, nil
			}
			client.removeAllFn = func(ctx context.Context, path string) error {
				deletes++
				cond := ctx.Value(davConditionKey{}).(*davWriteCondition)
				if remote == nil || remote.Path != path || cond.etag != remote.ETag {
					t.Fatal("unexpected withdrawal target")
				}
				if deletes == 1 {
					cond.status = 503
					return errors.New("withdrawal unavailable")
				}
				remote = nil
				return nil
			}
			factory := &mockCardDAVClientFactory{client: client}
			push := NewDavPushService(db, books, cards)
			push.SetClientFactory(factory)
			push.PushContactChange(id, src)
			if puts != 1 || remote == nil || remote.Card.Value("UID") != id {
				t.Fatal("missing original publication")
			}
			old := remote.Path
			move := NewContactMoveService(db)
			move.SetDavPushService(push)
			_, err = move.Move(id, src, dest.ID, user)
			checkDavPublication(t, err)
			if deletes != 1 || remote == nil {
				t.Fatal("missing failed withdrawal")
			}
			calendarRowCount(t, db.Where("contact_id=? AND retiring_uid=?", id, id), &models.ContactSubscriptionState{}, 1)
			if tc.occupied {
				checkDavPublication(t, db.Create(&models.Contact{FirstName: new("Other"), VaultID: src, DavUID: &id}).Error)
			}
			var current models.Contact
			if tc.returns {
				_, err = move.Move(id, dest.ID, src, user)
				checkDavPublication(t, err)
				checkDavPublication(t, db.First(&current, "id=?", id).Error)
				if (current.AddressBookUID() != id) != tc.occupied {
					t.Fatal("incorrect local reassignment")
				}
			} else {
				_, err = books.Update(book.ID, src, dto.UpdateDavSubscriptionRequest{AddressBookPath: tc.path})
				checkDavPublication(t, err)
			}
			syncer := NewDavSyncService(db, books, cards)
			syncer.SetClientFactory(factory)
			for range 2 {
				result, err := syncer.SyncSubscription(t.Context(), book.ID, src)
				if err != nil || result.Errors != 0 {
					t.Fatalf("resume %+v err=%v", result, err)
				}
			}
			t.Logf("PUT=%d DELETE=%d old card retained=%t current UID=%t", puts, deletes, remote != nil && remote.Path == old, remote != nil && remote.Card.Value("UID") == current.AddressBookUID())
			calendarRowCount(t, db.Where("retiring_uid IS NOT NULL OR push_requested = ?", true), &models.ContactSubscriptionState{}, 0)
			switch {
			case tc.changed:
				if puts != 1 || deletes != 1 || remote == nil || remote.Path != old {
					t.Error("changed book deleted the former resource")
				}
			case tc.returns:
				if puts != 2 || deletes != 2 || remote == nil || remote.Card.Value("UID") != current.AddressBookUID() || !strings.HasSuffix(remote.Path, "/"+current.AddressBookUID()+".vcf") {
					t.Error("returned owner published with stale UID")
				}
			default:
				if puts != 1 || deletes != 2 || remote != nil {
					t.Error("equivalent target lost the pending withdrawal")
				}
			}
		})
	}
}

func TestDavDeferredCreateDestination(t *testing.T) {
	for _, path := range []string{"/", "/contacts/"} {
		t.Run(path, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			id := createPublishedBirthday(t, pull.db, vault, user)
			book := createPushSubscription(t, books, vault, user, SyncWayPush)
			push := NewDavPushService(pull.db, books, cards)
			_, err := push.requestDavPushes([]string{id}, vault)
			checkDavPublication(t, err)
			puts := 0
			pull.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{
				putAddrObjFn: func(ctx context.Context, href string, card vcard.Card) (*carddav.AddressObject, error) {
					puts++
					if !strings.HasSuffix(href, "/contacts/"+id+".vcf") || card.Value("UID") != id {
						t.Error("prior write redirected to different book")
					}
					if puts == 1 {
						c := ctx.Value(davConditionKey{}).(*davWriteCondition)
						c.sent, c.status = true, 429
						return nil, errors.New("defer this PUT")
					}
					return &carddav.AddressObject{Path: href, ETag: "accepted"}, nil
				},
			}})
			for pass := range 3 {
				result, err := pull.SyncSubscription(t.Context(), book.ID, vault)
				if err != nil || (pass == 0) != (result.Errors == 1) || result.Errors > 1 {
					t.Fatalf("sync %+v err=%v", result, err)
				}
				if pass == 0 {
					_, err = books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: path})
					checkDavPublication(t, err)
				}
			}
			t.Logf("destination=%s attempts=%d", path, puts)
			if path == "/" && puts != 1 || path != "/" && puts != 2 {
				t.Error("wrong number of attempts after changing destination")
			}
			calendarRowCount(t, pull.db.Where("push_requested=?", true), &models.ContactSubscriptionState{}, 0)
		})
	}
}
