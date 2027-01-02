package services

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

func TestDavBirthdayConflictOrder(t *testing.T) {
	orders := []string{"report_first", "rejection_first", "success_after_report", "unconfirmed_after_report", "unconfirmed_first"}
	// SQLite serializes writers. PostgreSQL can finish the PUT between
	// reading the remote conflict's owner and recording its rejected ETag.
	if os.Getenv(testutil.PostgresDSNEnv) != "" {
		orders = append(orders, "rejection_during_report", "unconfirmed_during_report")
	}
	for _, order := range orders {
		t.Run(order, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			var reminder models.ContactReminder
			checkDavPublication(t, db.First(&reminder).Error)
			book := createPushSubscription(t, books, vault, user, SyncWayBoth)
			_, err := books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{AddressBookPath: "/people/"})
			checkDavPublication(t, err)
			path := "/people/" + id + ".vcf"
			checkDavPublication(t, upsertContactSubscriptionState(db, id, book.ID, path, "initial"))
			remote := carddav.AddressObject{Path: path, ETag: "conflicting", Card: makeVCard("River", "", id)}
			remote.Card.SetValue("BDAY", "19920408")
			other := carddav.AddressObject{Path: "/people/other.vcf", ETag: "second", Card: makeVCard("Valley", "", "other")}
			other.Card.SetValue("BDAY", "19900102")
			unconfirmed := strings.HasPrefix(order, "unconfirmed")
			putFirst := order == "rejection_first" || order == "unconfirmed_first"
			started, reply := make(chan struct{}), make(chan struct{})
			writes := 0
			client := &mockCardDAVClient{getAddrObjFn: func(_ context.Context, uri string) (*carddav.AddressObject, error) {
				if !unconfirmed || uri != path {
					t.Fatalf("unexpected lookup %s", uri)
				}
				return &remote, nil
			}}
			factory := &mockCardDAVClientFactory{client: client}
			pub := NewDavPushService(db, books, cards)
			pub.SetClientFactory(factory)
			pull.SetClientFactory(factory)
			client.putAddrObjFn = func(ctx context.Context, uri string, card vcard.Card) (*carddav.AddressObject, error) {
				writes++
				c := ctx.Value(davConditionKey{}).(*davWriteCondition)
				if writes != 1 || c.etag != "initial" || path != uri || strings.ReplaceAll(card.Value("BDAY"), "-", "") != "19920410" {
					t.Errorf("unexpected write %d to %s with %q", writes, uri, c.etag)
					return nil, errors.New("unexpected PUT")
				}
				c.sent = true
				close(started)
				<-reply
				if order == "success_after_report" {
					return &carddav.AddressObject{Path: uri, ETag: "published", Card: card}, nil
				}
				if unconfirmed {
					c.status = http.StatusServiceUnavailable
					return nil, errors.New("missing confirmation")
				}
				c.status = http.StatusPreconditionFailed
				return nil, errors.New("remote changed")
			}
			first := true
			done := make(chan struct{})
			finish := func() { close(reply); <-done }
			during := strings.HasSuffix(order, "_during_report")
			finishedDuring := false
			if during {
				checkDavPublication(t, db.Callback().Update().Before("gorm:update").Register("calendar:complete_before_conflict", func(tx *gorm.DB) {
					values, ok := tx.Statement.Dest.(map[string]any)
					if ok && values["rejected_etag"] == "conflicting" && !finishedDuring {
						finishedDuring = true
						finish()
					}
				}))
			}
			client.queryFn = func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
				if first {
					first = false
					editPublishedBirthday(t, db, id, vault, 10)
					go func() { defer close(done); pub.PushContactChange(id, vault) }()
					select {
					case <-started:
					case <-done:
						t.Fatal("birthday PUT did not start")
					}
					if putFirst {
						finish()
					}
				}
				return []carddav.AddressObject{remote, other}, nil
			}
			for i := range 4 {
				if i == 3 {
					remote.Card.SetValue("BDAY", "19920411")
					remote.ETag = "later"
				}
				result, err := pull.SyncSubscription(context.Background(), book.ID, vault)
				if i == 0 && !putFirst && !finishedDuring {
					finish()
					if during {
						t.Fatal("the PUT did not complete during conflict acknowledgement")
					}
				}
				checkDavPublication(t, err)
				wantErrors := 0
				// First takeover sees the independent revision after the lost PUT.
				if unconfirmed && i == 1 {
					wantErrors = 1
				}
				if result.Errors != wantErrors || result.Deleted != 0 || writes != 1 {
					t.Fatalf("sync %d %+v writes=%d", i, result, writes)
				}
				var state models.ContactSubscriptionState
				checkDavPublication(t, db.First(&state, "contact_id=?", id).Error)
				day, count, accepted, rejected := 10, 2, "initial", "conflicting"
				if order == "success_after_report" {
					accepted = "published"
				}
				if i == 0 {
					count = 1
				}
				if i == 3 {
					day, accepted, rejected = 11, "later", ""
				}
				if state.DistantEtag != accepted || state.RejectedEtag != rejected || (state.CardDigest != "") != (unconfirmed && i < 3) || state.PushRequested != (unconfirmed && i == 0) {
					t.Errorf("sync %d accepted=%s rejected=%s staged=%t", i, state.DistantEtag, state.RejectedEtag, state.CardDigest != "")
				}
				assertBirthdayPublicationState(t, pull, id, book.ID, path, reminder.ID, day, count, count, unconfirmed && i == 0)
			}
		})
	}
}

// A successful tagless PUT leaves a digest of yesterday's export. When
// the next edit requires a GET, the two versions have different lifetimes.
func TestDavBirthdayVerificationRecovery(t *testing.T) {
	for _, way := range []uint8{SyncWayPush, SyncWayBoth} {
		for _, mode := range []string{"recover", "outage", "interrupted", "tag_late", "weak", "independent", "rejected", "invalid_card"} {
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
				var remote carddav.AddressObject
				reads, writes := 0, 0
				client := &mockCardDAVClient{}
				client.putAddrObjFn = func(ctx context.Context, uri string, card vcard.Card) (*carddav.AddressObject, error) {
					writes++
					c := ctx.Value(davConditionKey{}).(*davWriteCondition)
					c.sent = true
					if uri != path || c.etag != remote.ETag || card.Value("UID") != id || strings.ReplaceAll(card.Value("BDAY"), "-", "") != fmt.Sprintf("199204%02d", writes+8) {
						t.Fatalf("unsafe PUT %d at %s with %s", writes, uri, c.etag)
					}
					if writes == 1 {
						remote = carddav.AddressObject{Path: path, ETag: "original", Card: card}
						return &carddav.AddressObject{Path: path}, nil
					}
					if mode == "invalid_card" {
						c.status = http.StatusBadRequest
						return nil, errors.New("invalid card")
					}
					if mode == "rejected" {
						c.status = http.StatusPreconditionFailed
						return nil, errors.New("independent change")
					}
					remote = carddav.AddressObject{Path: path, ETag: "latest", Card: card}
					return &remote, nil
				}
				client.getAddrObjFn = func(ctx context.Context, uri string) (*carddav.AddressObject, error) {
					reads++
					if uri != path {
						t.Fatal(uri)
					}
					if mode == "weak" || reads == 1 && (mode == "interrupted" || mode == "tag_late") {
						ctx.Value(davConditionKey{}).(*davWriteCondition).status = http.StatusOK
						if mode == "interrupted" {
							return nil, errors.New("response body interrupted")
						}
						copy := remote
						copy.ETag = ""
						if mode == "weak" {
							copy.ETag = `W/"original"`
						}
						return &copy, nil
					}
					if reads == 1 || mode == "outage" {
						ctx.Value(davConditionKey{}).(*davWriteCondition).status = http.StatusServiceUnavailable
						return nil, errors.New("verification temporarily unavailable")
					}
					return &remote, nil
				}
				client.queryFn = func(context.Context, string, *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
					if way == SyncWayPush {
						t.Fatal("push-only book imported cards")
					}
					if mode == "outage" || mode == "weak" {
						return nil, nil
					}
					return []carddav.AddressObject{remote}, nil
				}
				factory := &mockCardDAVClientFactory{client: client}
				push := NewDavPushService(db, books, cards)
				push.SetClientFactory(factory)
				push.PushContactChange(id, vault)
				editPublishedBirthday(t, db, id, vault, 10)
				push.PushContactChange(id, vault)
				var pending models.ContactSubscriptionState
				checkDavPublication(t, db.First(&pending, "contact_id=?", id).Error)
				if reads != 1 || writes != 1 || !pending.PushRequested || pending.PushLeaseUntil != nil || pending.CardDigest != davCardDigest(remote.Card) {
					t.Fatalf("lost intent before recovery reads=%d writes=%d queued=%t", reads, writes, pending.PushRequested)
				}
				if mode == "independent" {
					remote.Card.SetValue("BDAY", "19920412")
					remote.ETag = "other"
				}
				for scan := range 3 {
					worker := NewDavSyncService(db, books, cards)
					worker.SetClientFactory(factory)
					result, err := worker.SyncSubscription(context.Background(), book.ID, vault)
					checkDavPublication(t, err)
					wantErrors := 0
					if mode == "weak" || mode == "outage" || scan == 0 && (mode == "independent" || mode == "rejected" || mode == "invalid_card") {
						wantErrors = 1
					}
					if result.Created+result.Deleted != 0 || result.Errors != wantErrors {
						t.Fatal(result)
					}
				}
				var state models.ContactSubscriptionState
				checkDavPublication(t, db.First(&state, pending.ID).Error)
				wantReads, wantWrites, day := 2, 1, 9
				switch mode {
				case "recover", "interrupted", "tag_late":
					wantWrites, day = 2, 10
				case "outage", "weak":
					wantReads = 4
				case "independent":
					day = 12
				case "rejected", "invalid_card":
					wantWrites = 2
				}
				if reads != wantReads || writes != wantWrites || state.PushLeaseUntil != nil || state.PushRequested != (mode == "outage" || mode == "weak") || strings.ReplaceAll(remote.Card.Value("BDAY"), "-", "") != fmt.Sprintf("199204%02d", day) {
					t.Fatalf("reads=%d writes=%d pending=%t birthday=%s", reads, writes, state.PushRequested, remote.Card.Value("BDAY"))
				}
				if day == 10 {
					assertMappedBirthday(t, pull, id, book.ID, path, reminder.ID, 10, 1)
				}
			})
		}
	}
}

// Stop after committing a second local change but before its post-commit
// notification can acquire the same publisher's operation lock. Only the
// durable state left by the first publisher is available on restart.
func TestDavBirthdayEditBeforePublisherExit(t *testing.T) {
	for _, mode := range []string{"new_day", "same_day", "anniversary", "job", "rejected_create", "rejected_update"} {
		t.Run(mode, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			var reminder models.ContactReminder
			checkDavPublication(t, db.First(&reminder).Error)
			book := createPushSubscription(t, books, vault, user, SyncWayPush)
			path := book.URI + id + ".vcf"
			tag := ""
			if mode == "rejected_update" {
				tag = "existing"
				checkDavPublication(t, upsertContactSubscriptionState(db, id, book.ID, path, tag))
			}
			writes, day := 0, 10
			if mode == "same_day" || mode == "anniversary" || mode == "job" {
				day = 9
			}
			var birthday string
			client := &mockCardDAVClient{putAddrObjFn: func(ctx context.Context, uri string, card vcard.Card) (*carddav.AddressObject, error) {
				c := ctx.Value(davConditionKey{}).(*davWriteCondition)
				writes++
				if path != uri || c.etag != tag || card.Value("UID") != id {
					t.Fatalf("wrong conditional write %s %q", uri, c.etag)
				}
				c.sent = true
				value := strings.ReplaceAll(card.Value("BDAY"), "-", "")
				if writes == 1 {
					if value != "19920409" {
						t.Fatal(value)
					}
					switch mode {
					case "anniversary":
						_, err := NewImportantDateService(db).Create(id, vault, dto.CreateImportantDateRequest{
							Label: "Anniversary", Year: new(2015), Month: new(4), Day: new(17), DatePrecision: "full",
						})
						checkDavPublication(t, err)
					case "job":
						company, err := NewCompanyService(db).Create(vault, dto.CreateCompanyRequest{Name: "Garden"})
						checkDavPublication(t, err)
						_, err = NewContactJobService(db).Create(id, vault, dto.CreateContactJobRequest{CompanyID: company.ID, JobPosition: "Botanist"})
						checkDavPublication(t, err)
					default:
						editPublishedBirthday(t, db, id, vault, day)
					}
					if strings.HasPrefix(mode, "rejected") {
						c.status = http.StatusPreconditionFailed
						return nil, errors.New("condition failed")
					}
				}
				if writes == 2 {
					if mode == "anniversary" && card.Value("ANNIVERSARY") != "2015-04-17" || mode == "job" && card.Value("TITLE") != "Botanist" {
						t.Fatal("missing updated vCard field")
					}
				}
				birthday, tag = value, fmt.Sprintf("accepted-%d", writes)
				return &carddav.AddressObject{Card: card, Path: path, ETag: tag}, nil
			}}
			factory := &mockCardDAVClientFactory{client: client}
			push := NewDavPushService(db, books, cards)
			push.SetClientFactory(factory)
			push.PushContactChange(id, vault)
			for range 2 {
				worker := NewDavSyncService(db, books, cards)
				worker.SetClientFactory(factory)
				checkDavPublication(t, worker.SyncAllDue(context.Background()))
			}
			want := 2
			if mode == "same_day" {
				want = 1
			}
			if writes != want || birthday != fmt.Sprintf("199204%02d", day) {
				t.Fatalf("writes=%d birthday=%s", writes, birthday)
			}
			dates := 1
			if mode == "anniversary" {
				dates++
			}
			assertBirthdayPublicationState(t, pull, id, book.ID, path, reminder.ID, day, 1, dates, false)
		})
	}
}

// Hold the process lock across the edit. A new instance must be able to
// publish every book without help from the waiting notification.
func TestDavBirthdayPublicationAcrossBooks(t *testing.T) {
	for _, tc := range []struct {
		name     string
		editAt   int
		existing bool
	}{
		{"first", 1, false}, {"last", 2, false}, {"established_first", 1, true}, {"established_last", 2, true},
		{"same_day", 1, false}, {"normal", 1, false}, {"move", 1, false}, {"delete", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pull, books, cards, vault, user, account := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			var date models.ContactImportantDate
			var reminder models.ContactReminder
			checkDavPublication(t, db.First(&date).Error)
			checkDavPublication(t, db.First(&reminder).Error)
			paths, tags, remote := map[string]string{}, map[string]string{}, map[string]string{}
			for _, prefix := range []string{"/birch/", "/pine/"} {
				book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: "https://dav.example.test/", AddressBookPath: prefix, Username: "reader", Password: "synthetic", SyncWay: SyncWayPush})
				checkDavPublication(t, err)
				path := prefix + id + ".vcf"
				paths[book.ID] = path
				if tc.existing {
					tags[path], remote[path] = "original", "19920408"
					checkDavPublication(t, upsertContactSubscriptionState(db, id, book.ID, path, tags[path]))
				}
			}
			pub := NewDavPushService(db, books, cards)
			editor := NewImportantDateService(db)
			editor.SetDavPushService(pub)
			puts := 0
			day, wantPuts := 10, tc.editAt+2
			if tc.name == "same_day" {
				// The editor saves the birthday already on the wire.
				// Its receipt proves completion for this book alone.
				day, wantPuts = 9, 2
			}
			client := &mockCardDAVClient{}
			factory := &mockCardDAVClientFactory{client: client}
			pub.SetClientFactory(factory)
			client.putAddrObjFn = func(ctx context.Context, path string, card vcard.Card) (*carddav.AddressObject, error) {
				c := ctx.Value(davConditionKey{}).(*davWriteCondition)
				c.sent = true
				puts++
				value := strings.ReplaceAll(card.Value("BDAY"), "-", "")
				if card.Value("UID") != id || c.etag != tags[path] || value == remote[path] {
					t.Errorf("duplicate or incorrect PUT %d %s %q %s", puts, path, c.etag, value)
				}
				remote[path], tags[path] = value, fmt.Sprintf("revision-%d", puts)
				if puts == tc.editAt {
					_, err := editor.Update(date.ID, id, vault, dto.UpdateImportantDateRequest{Label: date.Label, ContactImportantDateTypeID: date.ContactImportantDateTypeID, DatePrecision: "full", CalendarType: "gregorian", Year: date.Year, Month: date.Month, Day: &day, RemindMe: new(true)})
					checkDavPublication(t, err)
					if tc.name == "same_day" {
						// An unchanged birthday must not wake another publisher.
						// Queue an independent notification of the same card while
						// the first PUT is in flight to exercise receipt coalescing.
						var queued int64
						checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).
							Where("contact_id = ? AND push_requested", id).Count(&queued).Error)
						if queued != 0 {
							t.Fatalf("unchanged birthday queued %d publications", queued)
						}
						pub.PushContactChangesAsync([]string{id}, vault)
					}
					waitForContactDAVLockReferences(t, &pub.operationLocks, id, 2)
				}
				return &carddav.AddressObject{Card: card, Path: path, ETag: tags[path]}, nil
			}
			client.removeAllFn = func(ctx context.Context, path string) error {
				if tags[path] == "" || ctx.Value(davConditionKey{}).(*davWriteCondition).etag != tags[path] {
					t.Errorf("unconfirmed deletion %s", path)
				}
				delete(remote, path)
				return nil
			}
			release := pub.operationLocks.lock(id)
			drain := func() {
				if release != nil {
					release()
					release = nil
					waitForContactDAVLockRemoval(t, &pub.operationLocks, id)
				}
			}
			defer drain()
			pub.pushContactChange(id, vault)
			if puts < tc.editAt {
				t.Fatal("edit not reached")
			}
			switch tc.name {
			case "normal":
				drain()
			case "move", "delete":
				other := NewDavPushService(db, books, cards)
				other.SetClientFactory(factory)
				if tc.name == "move" {
					dest, err := NewVaultService(db).CreateVault(account, user, dto.CreateVaultRequest{Name: "Destination"}, "en")
					checkDavPublication(t, err)
					mover := NewContactMoveService(db)
					mover.SetDavPushService(other)
					_, err = mover.Move(id, vault, dest.ID, user)
					checkDavPublication(t, err)
				} else {
					contacts := NewContactService(db)
					contacts.SetDavPushService(other)
					checkDavPublication(t, contacts.DeleteContact(id, vault))
					other.operationLocks.lock(id)()
				}
			}
			for range 2 {
				worker := NewDavSyncService(db, books, cards)
				worker.SetClientFactory(factory)
				for sub := range paths {
					_, err := worker.SyncSubscription(context.Background(), sub, vault)
					checkDavPublication(t, err)
				}
			}
			if tc.name == "move" || tc.name == "delete" {
				drain()
				var count int64
				checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Where("contact_id = ?", id).Count(&count).Error)
				if count != 0 || len(remote) != 0 {
					t.Fatalf("stale publication count=%d remote=%v", count, remote)
				}
				return
			}
			for sub, path := range paths {
				if remote[path] != fmt.Sprintf("199204%02d", day) {
					t.Fatalf("before waiter resumes: %v", remote)
				}
				assertBirthdayPublicationState(t, pull, id, sub, path, reminder.ID, day, 1, 1, false)
			}
			drain()
			if puts != wantPuts {
				t.Fatalf("got %d PUTs, want %d", puts, wantPuts)
			}
		})
	}
}

// The destination is a publisher too. Let another instance take over
// between the two books, before the move worker can send its second PUT.
func TestDavMovedBirthdayPublicationAcrossBooks(t *testing.T) {
	pull, books, cards, source, user, account := setupDavSyncTest(t)
	db := pull.db
	id := createPublishedBirthday(t, db, source, user)
	target, err := NewVaultService(db).CreateVault(account, user, dto.CreateVaultRequest{Name: "Destination"}, "en")
	checkDavPublication(t, err)
	var reminder models.ContactReminder
	checkDavPublication(t, db.First(&reminder).Error)
	paths := map[string]string{}
	for _, prefix := range []string{"/birch/", "/pine/"} {
		b, err := books.Create(target.ID, user, dto.CreateDavSubscriptionRequest{URI: "https://dav.example.test/", AddressBookPath: prefix, Username: "reader", Password: "synthetic", SyncWay: SyncWayPush})
		checkDavPublication(t, err)
		paths[b.ID] = prefix + id + ".vcf"
	}
	written := map[string]bool{}
	push := NewDavPushService(db, books, cards)
	client := &mockCardDAVClient{}
	factory := &mockCardDAVClientFactory{client: client}
	push.SetClientFactory(factory)
	client.putAddrObjFn = func(ctx context.Context, path string, card vcard.Card) (*carddav.AddressObject, error) {
		if written[path] || ctx.Value(davConditionKey{}).(*davWriteCondition).etag != "" || card.Value("UID") != id || strings.ReplaceAll(card.Value("BDAY"), "-", "") != "19920409" {
			t.Fatalf("incorrect or repeated creation at %s", path)
		}
		written[path] = true
		if len(written) == 1 {
			worker := NewDavSyncService(db, books, cards)
			worker.SetClientFactory(factory)
			for book, uri := range paths {
				if uri != path {
					_, err := worker.SyncSubscription(context.Background(), book, target.ID)
					checkDavPublication(t, err)
					if !written[uri] {
						t.Errorf("missing destination birthday after takeover of %s", uri)
					}
				}
			}
		}
		return &carddav.AddressObject{Path: path, ETag: "created", Card: card}, nil
	}
	mover := NewContactMoveService(db)
	mover.SetDavPushService(push)
	_, err = mover.Move(id, source, target.ID, user)
	checkDavPublication(t, err)
	for book, path := range paths {
		assertBirthdayPublicationState(t, pull, id, book, path, reminder.ID, 9, 1, 1, false)
	}
}

// Two pre-migration contacts can refer to the same remote object. Decline
// that book without blocking the local edit or an unrelated publication.
func TestDavBirthdayWithAmbiguousLegacyOwner(t *testing.T) {
	pull, books, cards, vault, user, _ := setupDavSyncTest(t)
	db := pull.db
	id := createPublishedBirthday(t, db, vault, user)
	path := "/contacts/legacy.vcf"
	checkDavPublication(t, db.Model(&models.Contact{}).Where("id = ?", id).Update("distant_uri", path).Error)
	checkDavPublication(t, db.Create(&models.Contact{VaultID: vault, FirstName: new("Oak"), DistantURI: &path}).Error)
	legacy := createPushSubscription(t, books, vault, user, SyncWayPush)
	other, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: "https://dav.example.test/", AddressBookPath: "/pine/", Username: "reader", Password: "synthetic", SyncWay: SyncWayPush})
	checkDavPublication(t, err)
	var date models.ContactImportantDate
	checkDavPublication(t, db.First(&date).Error)
	pub := NewDavPushService(db, books, cards)
	editor := NewImportantDateService(db)
	editor.SetDavPushService(pub)
	var written []string
	pub.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{putAddrObjFn: func(ctx context.Context, uri string, card vcard.Card) (*carddav.AddressObject, error) {
		written = append(written, uri)
		if ctx.Value(davConditionKey{}).(*davWriteCondition).etag != "" || strings.ReplaceAll(card.Value("BDAY"), "-", "") != "19920410" {
			t.Error("invalid creation")
		}
		return &carddav.AddressObject{Path: uri, ETag: "confirmed", Card: card}, nil
	}}})
	release := pub.operationLocks.lock(id)
	_, err = editor.Update(date.ID, id, vault, dto.UpdateImportantDateRequest{Label: date.Label, ContactImportantDateTypeID: date.ContactImportantDateTypeID, DatePrecision: "full", CalendarType: "gregorian", Year: date.Year, Month: date.Month, Day: new(10), RemindMe: new(true)})
	if err != nil {
		release()
		t.Fatalf("local edit: %v", err)
	}
	waitForContactDAVLockReferences(t, &pub.operationLocks, id, 2)
	release()
	waitForContactDAVLockRemoval(t, &pub.operationLocks, id)
	var state []models.ContactSubscriptionState
	var pending []models.ContactReminderScheduled
	checkDavPublication(t, db.Find(&state).Error)
	checkDavPublication(t, db.Where("triggered_at IS NULL").Find(&pending).Error)
	var refusal models.DavSyncLog
	checkDavPublication(t, db.Where("address_book_subscription_id = ? AND contact_id = ? AND action = ?", legacy.ID, id, "error").First(&refusal).Error)
	if ptrToStr(refusal.ErrorMessage) != errDavObjectChanged.Error() || len(written) != 1 || written[0] != "/pine/"+id+".vcf" ||
		len(state) != 1 || state[0].AddressBookSubscriptionID != other.ID || state[0].DistantEtag != "confirmed" || state[0].PushRequested ||
		len(pending) != 1 || !strings.HasSuffix(ptrToStr(pending[0].StartDate), "-04-10") {
		t.Fatalf("ambiguous book %s, writes %v mappings %+v pending %+v", legacy.ID, written, state, pending)
	}
}

// A worker may disappear as soon as the receipt commits. Expire any
// remaining lease before the publisher can finish its post-commit logging.
func TestDavBirthdayRestartAfterReceipt(t *testing.T) {
	pull, books, cards, vault, user, _ := setupDavSyncTest(t)
	db := pull.db
	id := createPublishedBirthday(t, db, vault, user)
	book := createPushSubscription(t, books, vault, user, SyncWayPush)
	path := book.URI + id + ".vcf"
	writes := 0
	client := &mockCardDAVClient{putAddrObjFn: func(ctx context.Context, uri string, card vcard.Card) (*carddav.AddressObject, error) {
		writes++
		condition := ctx.Value(davConditionKey{}).(*davWriteCondition)
		condition.sent = true
		if uri != path || card.Value("UID") != id || strings.ReplaceAll(card.Value("BDAY"), "-", "") != "19920409" || condition.etag != "" {
			t.Errorf("unexpected PUT %d at %s with %q", writes, uri, condition.etag)
		}
		return &carddav.AddressObject{Path: uri, Card: card, ETag: "confirmed"}, nil
	}}
	factory := &mockCardDAVClientFactory{client: client}
	push := NewDavPushService(db, books, cards)
	push.SetClientFactory(factory)
	restart := func() {
		worker := NewDavSyncService(db, books, cards)
		worker.SetClientFactory(factory)
		_, err := worker.SyncSubscription(context.Background(), book.ID, vault)
		checkDavPublication(t, err)
	}
	observed := false
	checkDavPublication(t, db.Callback().Create().Before("gorm:begin_transaction").Register("birthday:restart_after_receipt", func(tx *gorm.DB) {
		entry, ok := tx.Statement.Dest.(*models.DavSyncLog)
		if observed || !ok || entry.Action != "pushed" {
			return
		}
		observed = true
		var state models.ContactSubscriptionState
		checkDavPublication(t, db.Take(&state, "contact_id=? AND address_book_subscription_id=?", id, book.ID).Error)
		if state.DistantEtag != "confirmed" {
			t.Fatal("receipt not recorded")
		}
		if state.PushLeaseUntil != nil {
			checkDavPublication(t, db.Model(&state).UpdateColumn("push_lease_until", state.PushLeaseUntil.Add(-time.Minute)).Error)
		}
		restart()
	}))
	push.PushContactChange(id, vault)
	restart()
	if !observed || writes != 1 {
		t.Fatalf("observed receipt=%t PUTs=%d", observed, writes)
	}
	assertPublishedBirthday(t, db, id, book.ID, path, "confirmed")
}
