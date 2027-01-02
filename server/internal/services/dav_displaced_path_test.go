package services

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

// If staging rolls back, finishing that lease must still refer to the
// earlier digest. Otherwise an edit committed before takeover can disappear.
func TestDavDisplacedPathTransactions(t *testing.T) {
	for _, point := range []string{"book_fence", "move", "stage", "receipt", "displacement"} {
		t.Run(point, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			var reminder models.ContactReminder
			checkDavPublication(t, db.First(&reminder).Error)
			book := createPushSubscription(t, books, vault, user, SyncWayPush)
			original := book.URI + id + ".vcf"
			var puts int
			var remote *carddav.AddressObject
			client := &mockCardDAVClient{}
			client.putAddrObjFn = func(ctx context.Context, path string, card vcard.Card) (*carddav.AddressObject, error) {
				puts++
				c := ctx.Value(davConditionKey{}).(*davWriteCondition)
				c.sent = true
				if c.etag != "" || card.Value("UID") != id {
					t.Fatal("not a conditional creation")
				}
				if puts == 1 {
					if path != original || card.Value("BDAY") != "1992-04-09" {
						t.Fatal("bad first attempt")
					}
					return nil, errors.New("connection lost")
				}
				if path == original || card.Value("BDAY") != "1992-04-10" || remote != nil {
					t.Fatalf("unexpected PUT %d at %q", puts, path)
				}
				remote = &carddav.AddressObject{Card: card, ETag: "confirmed", Path: path}
				return remote, nil
			}
			client.getAddrObjFn = func(_ context.Context, path string) (*carddav.AddressObject, error) {
				if remote != nil && path == remote.Path {
					return remote, nil
				}
				if path != original {
					t.Fatalf("unexpected GET %s", path)
				}
				return &carddav.AddressObject{Card: makeVCard("Other", "", "other"), Path: path, ETag: "independent"}, nil
			}
			client.queryFn = func(_ context.Context, _ string, q *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
				if len(q.PropFilters) != 1 || q.PropFilters[0].Name != "UID" || remote != nil {
					t.Fatal("unexpected REPORT")
				}
				return nil, nil
			}
			factory := &mockCardDAVClientFactory{client: client}
			push := NewDavPushService(db, books, cards)
			push.SetClientFactory(factory)
			push.PushContactChange(id, vault)
			var first models.ContactSubscriptionState
			checkDavPublication(t, db.First(&first).Error)
			if !first.PushRequested || first.CardDigest == "" {
				t.Fatal("missing interrupted PUT")
			}
			// The user's new intent commits, but the post-commit worker is interrupted.
			dates := NewImportantDateService(db)
			dates.SetDavPushService(push)
			var birthday models.ContactImportantDate
			checkDavPublication(t, db.First(&birthday, *reminder.ImportantDateID).Error)
			stopped := testutil.InterruptDavPublisher(t, db)()
			_, err := dates.Update(birthday.ID, id, vault, dto.UpdateImportantDateRequest{
				Label: birthday.Label, ContactImportantDateTypeID: birthday.ContactImportantDateTypeID, DatePrecision: "full",
				CalendarType: "gregorian", Year: birthday.Year, Month: birthday.Month, Day: new(10), RemindMe: new(true),
			})
			checkDavPublication(t, err)
			stopped()
			injected := false
			interrupt := func(tx *gorm.DB) {
				if injected {
					return
				}
				var boundary string
				switch tx.Statement.Table {
				case "addressbook_subscriptions":
					boundary = "book_fence"
				case "dav_displaced_paths":
					boundary = "displacement"
				case "contact_subscription_states":
					values, _ := tx.Statement.Dest.(map[string]any)
					switch {
					case values["distant_etag"] == "confirmed":
						boundary = "receipt"
					case values["distant_uri"] != nil:
						boundary = "move"
					case values["card_digest"] != nil:
						boundary = "stage"
					}
				}
				if boundary == point {
					injected = true
					tx.AddError(errors.New("interrupted " + point))
				}
			}
			checkDavPublication(t, db.Callback().Create().After("gorm:create").Register("test:interrupt_path", interrupt))
			checkDavPublication(t, db.Callback().Update().After("gorm:update").Register("test:interrupt_path", interrupt))
			scan := func() {
				worker := NewDavSyncService(db, books, cards)
				worker.SetClientFactory(factory)
				_, err := worker.SyncSubscription(context.Background(), book.ID, vault)
				checkDavPublication(t, err)
			}
			scan()
			if !injected {
				t.Fatal("transaction boundary not exercised")
			}
			var row models.ContactSubscriptionState
			checkDavPublication(t, db.First(&row, first.ID).Error)
			if !row.PushRequested || row.PushLeaseUntil != nil || !row.PendingCreate {
				t.Errorf("lost or blocked retry after rollback: %+v", row)
			}
			var names int64
			checkDavPublication(t, db.Model(&models.DavDisplacedPath{}).Count(&names).Error)
			if (point == "receipt" && names != 1) || (point != "receipt" && names != 0) {
				t.Fatalf("unexpected displacement count after rollback: %d", names)
			}
			if point == "receipt" {
				if puts != 2 || row.DistantURI != remote.Path || row.CardDigest == first.CardDigest {
					t.Fatal("missing new staged version")
				}
			} else if puts != 1 || row.DistantURI != original || row.CardDigest != first.CardDigest {
				t.Fatal("partially committed staging")
			}
			scan()
			scan()
			if puts != 2 || remote == nil {
				t.Fatalf("got %d PUTs, want 2", puts)
			}
			assertMappedBirthday(t, pull, id, book.ID, remote.Path, reminder.ID, 10, 1)
		})
	}
}

// A new intent after the previous mapping ended has no staged representation.
// Incomplete evidence must neither consume it nor authorize a duplicate.
func TestDavDisplacedPathVerification(t *testing.T) {
	for _, outcome := range []string{"empty", "same_uid_at_source", "same_uid_elsewhere"} {
		t.Run(outcome, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			var reminder models.ContactReminder
			checkDavPublication(t, db.First(&reminder).Error)
			book := createPushSubscription(t, books, vault, user, SyncWayPush)
			first := book.URI + id + ".vcf"
			checkDavPublication(t, db.Create(&models.DavDisplacedPath{
				AddressBookSubscriptionID: book.ID, Filename: id + ".vcf",
			}).Error)
			var gets, reports, puts int
			var target string
			client := &mockCardDAVClient{}
			client.getAddrObjFn = func(_ context.Context, path string) (*carddav.AddressObject, error) {
				gets++
				if path != first {
					t.Fatalf("unexpected lookup %q", path)
				}
				obj := carddav.AddressObject{Path: first, Card: makeVCard("Other", "", "someone-else"), ETag: "occupied"}
				switch gets {
				case 1:
					return nil, context.DeadlineExceeded
				case 2:
					obj.ETag = "W/\"occupied\""
				case 3:
					obj.Card = makeVCard("Unknown", "", "")
				case 4:
					obj.Path = book.URI + "wrong.vcf"
				case 9:
					if outcome == "same_uid_at_source" {
						obj.Card = makeVCard("Independent", "", id)
					}
				}
				return &obj, nil
			}
			client.queryFn = func(_ context.Context, path string, q *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
				reports++
				if gets <= 4 || path != book.URI || len(q.PropFilters) != 1 || q.PropFilters[0].Name != "UID" || len(q.PropFilters[0].TextMatches) != 1 || q.PropFilters[0].TextMatches[0].Text != id {
					t.Fatal("unexpected UID lookup")
				}
				match := carddav.AddressObject{Card: makeVCard("Independent", "", id), Path: book.URI + "assigned.vcf", ETag: "independent"}
				switch reports {
				case 1:
					return nil, errors.New("unavailable")
				case 2:
					other := match
					other.Path = book.URI + "second.vcf"
					return []carddav.AddressObject{match, other}, nil
				case 3:
					match.Path = "https://elsewhere.example.test/contacts/other.vcf"
				case 4:
					match.ETag = ""
				default:
					if outcome == "empty" {
						return nil, nil
					}
				}
				return []carddav.AddressObject{match}, nil
			}
			client.putAddrObjFn = func(ctx context.Context, path string, card vcard.Card) (*carddav.AddressObject, error) {
				puts++
				if gets != 9 || reports != 5 || ctx.Value(davConditionKey{}).(*davWriteCondition).etag != "" || path == first ||
					card.Value("UID") != id || card.Value("BDAY") != "1992-04-09" || outcome != "empty" {
					t.Fatal("unsafe publication")
				}
				target = path
				return &carddav.AddressObject{Path: path, Card: card, ETag: "created"}, nil
			}
			factory := &mockCardDAVClientFactory{client: client}
			push := NewDavPushService(db, books, cards)
			push.SetClientFactory(factory)
			push.PushContactChange(id, vault)
			scan := func() {
				worker := NewDavSyncService(db, books, cards)
				worker.SetClientFactory(factory)
				_, err := worker.SyncSubscription(context.Background(), book.ID, vault)
				checkDavPublication(t, err)
			}
			for attempt := 1; attempt <= 8; attempt++ {
				var row models.ContactSubscriptionState
				checkDavPublication(t, db.First(&row).Error)
				if gets != attempt || puts != 0 || !row.PushRequested || row.PushLeaseUntil != nil || row.CardDigest != "" || !row.PendingCreate {
					t.Fatalf("incomplete check #%d lost or replayed intent: %+v", attempt, row)
				}
				scan()
			}
			scan()
			scan()
			if gets != 9 {
				t.Fatalf("unexpected GET count %d", gets)
			}
			if outcome == "empty" {
				if puts != 1 {
					t.Fatalf("got %d PUTs, want one", puts)
				}
				assertMappedBirthday(t, pull, id, book.ID, target, reminder.ID, 9, 1)
			} else {
				var mappings int64
				checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Count(&mappings).Error)
				if puts != 0 || mappings != 0 {
					t.Fatal("independent revision must end the attempt without a write")
				}
			}
		})
	}
}

// A server can assign a different Location in its first successful response.
// A filename belongs to that book even across pauses, not to another endpoint.
func TestDavDisplacedPathLifetime(t *testing.T) {
	pull, books, cards, vault, user, _ := setupDavSyncTest(t)
	db := pull.db
	id := createPublishedBirthday(t, db, vault, user)
	var reminder models.ContactReminder
	checkDavPublication(t, db.First(&reminder).Error)
	var ids []string
	for _, name := range []string{"endpoint", "account", "path", "delete", "vault"} {
		book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: "https://" + name + ".example.test/people/", Username: "calendar", Password: "synthetic", SyncWay: SyncWayPush})
		checkDavPublication(t, err)
		ids = append(ids, book.ID)
	}
	client := &mockCardDAVClient{putAddrObjFn: func(ctx context.Context, path string, card vcard.Card) (*carddav.AddressObject, error) {
		if ctx.Value(davConditionKey{}).(*davWriteCondition).etag != "" || card.Value("UID") != id || card.Value("BDAY") != "1992-04-09" {
			t.Fatal("not a conditional birthday create")
		}
		return &carddav.AddressObject{Path: path + ".assigned", Card: card, ETag: "published"}, nil
	}}
	push := NewDavPushService(db, books, cards)
	push.SetClientFactory(&mockCardDAVClientFactory{client: client})
	push.PushContactChange(id, vault)
	assertNames := func(remaining []string) {
		t.Helper()
		var names []models.DavDisplacedPath
		checkDavPublication(t, db.Find(&names).Error)
		if len(names) != len(remaining) {
			t.Fatalf("unexpected displaced names: %+v", names)
		}
		for _, book := range remaining {
			if !slices.Contains(names, models.DavDisplacedPath{AddressBookSubscriptionID: book, Filename: id + ".vcf"}) {
				t.Errorf("missing filename in %s", book)
			}
			var sub models.AddressBookSubscription
			checkDavPublication(t, db.First(&sub, "id=?", book).Error)
			assertMappedBirthday(t, pull, id, book, strings.TrimRight(sub.URI, "/")+"/"+id+".vcf.assigned", reminder.ID, 9, 1)
		}
	}
	assertNames(ids)
	for _, active := range []bool{false, true} {
		_, err := books.Update(ids[0], vault, dto.UpdateDavSubscriptionRequest{URI: "https://endpoint.example.test/people", Active: &active})
		checkDavPublication(t, err)
		assertNames(ids)
	}
	for index, change := range []dto.UpdateDavSubscriptionRequest{
		{URI: "https://new.example.test/people/", Password: "synthetic"},
		{Username: "another"},
		{AddressBookPath: "/other/"},
	} {
		_, err := books.Update(ids[index], vault, change)
		checkDavPublication(t, err)
		assertNames(ids[index+1:])
	}
	checkDavPublication(t, books.Delete(ids[3], vault))
	assertNames(ids[4:])
	checkDavPublication(t, NewVaultService(db).DeleteVault(vault))
	assertNames(nil)
}

// A write-only account can allow conditional creation but deny GET.
// An unlink from another book must not make that GET a prerequisite.
func TestDavUnlinkedPathBookChange(t *testing.T) {
	for _, change := range []string{"account", "endpoint"} {
		t.Run(change, func(t *testing.T) {
			pull, books, cards, vault, user, account := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			var reminder models.ContactReminder
			checkDavPublication(t, db.First(&reminder).Error)
			book := createPushSubscription(t, books, vault, user, SyncWayPush)
			_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
			checkDavPublication(t, err)
			path := "/people/" + id + ".vcf"
			checkDavPublication(t, db.Create(&models.ContactSubscriptionState{
				ContactID: id, AddressBookSubscriptionID: book.ID, DistantURI: path,
				DistantEtag: "published", RejectedEtag: "prior-conflict",
			}).Error)
			dest, err := NewVaultService(db).CreateVault(account, user, dto.CreateVaultRequest{Name: "Other vault"}, "en")
			checkDavPublication(t, err)
			var gets, puts int
			client := &mockCardDAVClient{}
			client.getAddrObjFn = func(ctx context.Context, target string) (*carddav.AddressObject, error) {
				gets++
				if gets == 1 && target == path {
					return &carddav.AddressObject{Path: path, ETag: "replacement", Card: makeVCard("Independent", "", "another-uid")}, nil
				}
				ctx.Value(davConditionKey{}).(*davWriteCondition).status = 403
				return nil, errors.New("write-only account")
			}
			client.putAddrObjFn = func(ctx context.Context, target string, card vcard.Card) (*carddav.AddressObject, error) {
				puts++
				if target != path || card.Value("UID") != id || card.Value("BDAY") != "1992-04-12" || ctx.Value(davConditionKey{}).(*davWriteCondition).etag != "" {
					t.Fatal("unexpected conditional creation")
				}
				return &carddav.AddressObject{Path: path, ETag: "new", Card: card}, nil
			}
			factory := &mockCardDAVClientFactory{client: client}
			push := NewDavPushService(db, books, cards)
			push.SetClientFactory(factory)
			mover := NewContactMoveService(db)
			mover.SetDavPushService(push)
			_, err = mover.Move(id, vault, dest.ID, user)
			checkDavPublication(t, err)
			if gets != 1 || puts != 0 {
				t.Fatal("did not verify replacement before changing book")
			}
			update := dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/", Password: "synthetic"}
			if change == "account" {
				update.Username = "publisher"
			} else {
				update.URI = "https://another.example.test/contacts/"
			}
			_, err = books.Update(book.ID, vault, update)
			checkDavPublication(t, err)
			editPublishedBirthday(t, db, id, dest.ID, 12)
			_, err = mover.Move(id, dest.ID, vault, user)
			checkDavPublication(t, err)
			for range 3 {
				worker := NewDavSyncService(db, books, cards)
				worker.SetClientFactory(factory)
				_, err := worker.SyncSubscription(context.Background(), book.ID, vault)
				checkDavPublication(t, err)
			}
			var audit int64
			checkDavPublication(t, db.Model(&models.DavSyncLog{}).Where("address_book_subscription_id = ? AND action = ? AND distant_uri = ?", book.ID, "unlinked", path).Count(&audit).Error)
			if audit != 1 || gets != 1 || puts != 1 {
				t.Fatalf("old audit entries=%d, GETs=%d, new book PUTs=%d", audit, gets, puts)
			}
			assertMappedBirthday(t, pull, id, book.ID, path, reminder.ID, 12, 1)
		})
	}
}
