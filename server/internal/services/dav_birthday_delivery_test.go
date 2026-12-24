package services

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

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
				if result.Errors+result.Deleted != 0 || writes != 1 {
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
		for _, mode := range []string{"recover", "outage", "independent", "rejected"} {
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
					if mode == "outage" {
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
				for range 3 {
					worker := NewDavSyncService(db, books, cards)
					worker.SetClientFactory(factory)
					result, err := worker.SyncSubscription(context.Background(), book.ID, vault)
					checkDavPublication(t, err)
					if result.Created+result.Deleted+result.Errors != 0 {
						t.Fatal(result)
					}
				}
				var state models.ContactSubscriptionState
				checkDavPublication(t, db.First(&state, pending.ID).Error)
				wantReads, wantWrites, day := 2, 1, 9
				switch mode {
				case "recover":
					wantWrites, day = 2, 10
				case "outage":
					wantReads = 4
				case "independent":
					day = 12
				case "rejected":
					wantWrites = 2
				}
				if reads != wantReads || writes != wantWrites || state.PushLeaseUntil != nil || state.PushRequested != (mode == "outage") || strings.ReplaceAll(remote.Card.Value("BDAY"), "-", "") != fmt.Sprintf("199204%02d", day) {
					t.Fatalf("reads=%d writes=%d pending=%t birthday=%s", reads, writes, state.PushRequested, remote.Card.Value("BDAY"))
				}
				if mode == "recover" {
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
