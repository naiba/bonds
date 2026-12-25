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
