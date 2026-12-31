package services

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

type publicationClientFactory struct {
	DefaultCardDAVClientFactory
	attempts  atomic.Int32
	preparing func(int32)
}

func (f *publicationClientFactory) NewClient(uri, username, password string, tls DavTLSConfig) (CardDAVClient, error) {
	if tls.CustomCAPEM != "" {
		f.preparing(f.attempts.Add(1))
	}
	return f.DefaultCardDAVClientFactory.NewClient(uri, username, password, tls)
}

// A saved CA can fail before the first HTTP request. Count factory calls
// separately: suppressing log entries would still leave a runaway worker.
func TestDavBirthdayClientPreparation(t *testing.T) {
	for _, withdraw := range []bool{false, true} {
		t.Run(fmt.Sprintf("withdraw_%t", withdraw), func(t *testing.T) {
			pull, books, cards, vault, user, account := setupDavSyncTest(t)
			db := pull.db
			c, err := NewContactService(db).CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Birch"})
			checkDavPublication(t, err)
			path := "/people/" + c.ID + ".vcf"
			var mu sync.Mutex
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				requests = append(requests, r.Method)
				if r.URL.Path != path {
					t.Errorf("wrong target %s", r.URL.Path)
				}
				switch r.Method {
				case "PUT":
					v, err := vcard.NewDecoder(r.Body).Decode()
					if err != nil || v.Value("UID") != c.ID || strings.ReplaceAll(v.Value("BDAY"), "-", "") != "19920411" || r.Header.Get("If-None-Match") != "*" || r.Header.Get("If-Match") != "" {
						t.Error("wrong conditional birthday creation")
					}
					w.Header().Set("ETag", `"april11"`)
					w.WriteHeader(201)
				case "DELETE":
					if r.Header.Get("If-Match") != `"april11"` {
						t.Error("wrong version withdrawn")
					}
					w.WriteHeader(204)
				default:
					t.Errorf("unexpected %s", r.Method)
					w.WriteHeader(405)
				}
			}))
			defer server.Close()
			network := func() string { mu.Lock(); defer mu.Unlock(); return strings.Join(requests, ",") }
			badCA := "incomplete test certificate"
			ca := badCA
			if withdraw {
				ca = ""
			}
			book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: server.URL + "/", Username: "calendar", Password: "synthetic", SyncWay: SyncWayPush, AddressBookPath: "/people/", CustomCAPEM: ca})
			checkDavPublication(t, err)
			push := NewDavPushService(db, books, cards)
			first, last, resume := make(chan struct{}), make(chan struct{}), make(chan struct{})
			factory := &publicationClientFactory{preparing: func(attempt int32) {
				switch attempt {
				case 1:
					close(first)
				case 4:
					close(last)
					<-resume
				}
			}}
			push.SetClientFactory(factory)
			syncer := func() *DavSyncService {
				worker := NewDavSyncService(db, books, cards)
				worker.SetClientFactory(factory)
				return worker
			}
			dates := NewImportantDateService(db)
			dates.SetDavPushService(push)
			var birth models.ContactImportantDateType
			checkDavPublication(t, db.First(&birth, "vault_id=? AND internal_type=?", vault, "birthdate").Error)
			// Hold the local operation lock until the committed edit has a waiter.
			unlock := push.operationLocks.lock(c.ID)
			d, err := dates.Create(c.ID, vault, dto.CreateImportantDateRequest{ContactImportantDateTypeID: &birth.ID, Label: "Birthday", CalendarType: "gregorian", DatePrecision: "full", Year: new(1992), Month: new(4), Day: new(11), RemindMe: new(true)})
			if err == nil {
				waitForContactDAVLockReferences(t, &push.operationLocks, c.ID, 2)
			}
			unlock()
			checkDavPublication(t, err)
			if withdraw {
				waitForContactDAVLockRemoval(t, &push.operationLocks, c.ID)
				if network() != "PUT" {
					t.Fatal("initial card not published")
				}
				_, err = books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{CustomCAPEM: &badCA})
				checkDavPublication(t, err)
				target, err := NewVaultService(db).CreateVault(account, user, dto.CreateVaultRequest{Name: "Second vault"}, "en")
				checkDavPublication(t, err)
				move := NewContactMoveService(db)
				move.SetDavPushService(push)
				_, err = move.Move(c.ID, vault, target.ID, user)
				checkDavPublication(t, err)
			}
			select {
			case <-first:
			case <-time.After(5 * time.Second):
				t.Fatal("preparation not attempted")
			}
			push.operationLocks.lock(c.ID)()
			failures := func() int64 {
				var n int64
				checkDavPublication(t, db.Model(&models.DavSyncLog{}).Where("address_book_subscription_id=? AND action=? AND error_message LIKE ?", book.ID, "error", "%invalid custom CA certificate%").Count(&n).Error)
				return n
			}
			scans := []int64{failures()}
			scan := func() error { return syncer().SyncAllDue(context.Background()) }
			for i := range 8 {
				if i == 2 {
					// A second instance sees the same last available attempt.
					done := make(chan error, 1)
					go func() { done <- scan() }()
					select {
					case <-last:
					case <-time.After(5 * time.Second):
						close(resume)
						t.Fatal("last attempt never entered")
					}
					other := scan()
					close(resume)
					checkDavPublication(t, <-done)
					checkDavPublication(t, other)
				} else {
					checkDavPublication(t, scan())
				}
				scans = append(scans, failures())
			}
			var states []models.ContactSubscriptionState
			checkDavPublication(t, db.Where("address_book_subscription_id=?", book.ID).Find(&states).Error)
			if len(states) != 1 || states[0].ContactID != c.ID || states[0].PushLeaseUntil != nil || (states[0].RetiringUID != nil) != withdraw || !withdraw && !states[0].PushRequested {
				t.Fatalf("lost work %+v", states)
			}
			t.Logf("failed preparations %d, error counts %v, scheduled attempts %d", factory.attempts.Load(), scans, states[0].ScheduledAttempts)
			if !slices.Equal(scans, []int64{1, 2, 3, 4, 4, 4, 4, 4, 4}) || factory.attempts.Load() != 4 || states[0].ScheduledAttempts != 3 {
				t.Error("automatic preparation did not stop")
			}
			if !withdraw {
				// A new scheduler must still see the exhausted budget after
				// local calendar changes that do not alter the card.
				local := dto.CreateImportantDateRequest{Label: "Concert", Year: new(2025), Month: new(3), Day: new(2), DatePrecision: "full"}
				row, err := dates.Create(c.ID, vault, local)
				checkDavPublication(t, err)
				local.Day = new(3)
				_, err = dates.Update(row.ID, c.ID, vault, dto.UpdateImportantDateRequest(local))
				checkDavPublication(t, err)
				checkDavPublication(t, dates.Delete(row.ID, c.ID, vault))
				checkDavPublication(t, scan())
				t.Logf("after ordinary edits and restart: attempts %d, failures %d, network %q", factory.attempts.Load(), failures(), network())
				if failures() != 4 || factory.attempts.Load() != 4 || network() != "" {
					t.Fatal("ordinary dates restarted failed publication")
				}
			}
			manual := func(want int) {
				result, err := syncer().SyncSubscription(context.Background(), book.ID, vault)
				checkDavPublication(t, err)
				if result.Errors != want {
					t.Errorf("manual preparation errors=%d want %d", result.Errors, want)
				}
			}
			manual(1)
			checkDavPublication(t, scan())
			if failures() != 5 || factory.attempts.Load() != 5 {
				t.Error("manual failure restored scheduled attempts")
			}
			if (!withdraw && network() != "") || (withdraw && network() != "PUT") {
				t.Error("network write before client recovery")
			}
			_, err = books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{CustomCAPEM: new("")})
			checkDavPublication(t, err)
			manual(0)
			checkDavPublication(t, scan())
			var reminder models.ContactReminder
			var date models.ContactImportantDate
			var pending []models.ContactReminderScheduled
			checkDavPublication(t, db.First(&date, d.ID).Error)
			checkDavPublication(t, db.First(&reminder, "important_date_id=?", d.ID).Error)
			checkDavPublication(t, db.Where("triggered_at IS NULL").Find(&pending).Error)
			if date.ContactID != c.ID || *date.Day != 11 || reminder.ContactID != c.ID || *reminder.Day != 11 || len(pending) != 1 || pending[0].ContactReminderID != reminder.ID || !strings.HasSuffix(ptrToStr(pending[0].StartDate), "-04-11") {
				t.Fatal("lost birthday or linked schedule")
			}
			t.Logf("recovery %s, linked birthday %d, active schedules %d", network(), *date.Day, len(pending))
			if withdraw {
				var n int64
				checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Where("address_book_subscription_id=?", book.ID).Count(&n).Error)
				if network() != "PUT,DELETE" || n != 0 {
					t.Fatal("withdrawal lost or repeated")
				}
			} else {
				if network() != "PUT" {
					t.Fatal("creation lost or repeated")
				}
				assertMappedBirthday(t, pull, c.ID, book.ID, path, reminder.ID, 11, 1)
			}
		})
	}
}

// A stopped worker can leave only a lease, or a lease and a receipt.
// Neither is a reason to build a client after the last automatic attempt.
func TestDavPublicationPreparationFences(t *testing.T) {
	for _, fault := range []string{"export", "path", "decrypt", "expired", "confirmed"} {
		t.Run(fault, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			book := createPushSubscription(t, books, vault, user, SyncWayPush)
			push := NewDavPushService(db, books, cards)
			push.SetClientFactory(&mockCardDAVClientFactory{err: errors.New("one-off preparation failed")})
			push.PushContactChange(id, vault)
			var count int64
			checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Count(&count).Error)
			if count != 0 {
				t.Fatal("one-off preparation failure created work")
			}
			var date models.ContactImportantDate
			var reminder models.ContactReminder
			checkDavPublication(t, db.First(&date).Error)
			checkDavPublication(t, db.First(&reminder).Error)
			dates := NewImportantDateService(db)
			dates.SetDavPushService(push)
			interrupt := testutil.InterruptDavPublisher(t, db)
			edit := func(day int) {
				stop := interrupt()
				_, err := dates.Update(date.ID, id, vault, dto.UpdateImportantDateRequest{Label: date.Label, ContactImportantDateTypeID: date.ContactImportantDateTypeID, CalendarType: "gregorian", DatePrecision: "full", Year: date.Year, Month: date.Month, Day: &day, RemindMe: new(true)})
				checkDavPublication(t, err)
				stop()
			}
			edit(10)
			read := func() models.ContactSubscriptionState {
				var row models.ContactSubscriptionState
				checkDavPublication(t, db.First(&row, "contact_id=?", id).Error)
				return row
			}
			state := read()
			path := "https://dav.example.com/contacts/" + id + ".vcf"
			var sub models.AddressBookSubscription
			var owner models.Contact
			checkDavPublication(t, db.First(&sub, "id=?", book.ID).Error)
			checkDavPublication(t, db.First(&owner, "id=?", id).Error)
			checkDavPublication(t, db.Model(&state).UpdateColumn("scheduled_attempts", 2).Error)
			interrupted := fault == "expired" || fault == "confirmed"
			if interrupted {
				// Crash after the last claim, then optionally acknowledge via REPORT.
				claim, _, err := claimDavPush(db, &sub, &owner, nil, time.Now().Add(-time.Minute), state.ID, true)
				checkDavPublication(t, err)
				if claim.ID != state.ID {
					t.Fatal("last lease missing")
				}
				if fault == "confirmed" {
					checkDavPublication(t, db.Model(&state).UpdateColumns(map[string]any{"pending_create": false, "distant_uri": path, "distant_etag": "receipt", "push_requested": false}).Error)
				}
			}
			var failures int
			if fault == "decrypt" {
				checkDavPublication(t, db.Model(&sub).UpdateColumn("password", "incomplete").Error)
			} else if fault == "export" || fault == "path" {
				checkDavPublication(t, db.Callback().Query().Before("gorm:query").Register("test:publication_preparation", func(tx *gorm.DB) {
					_, export := tx.Statement.Preloads["ImportantDates.ContactImportantDateType"]
					_, owners := tx.Statement.Dest.(*[]string)
					if fault == "export" && export || fault == "path" && tx.Statement.Table == "contact_subscription_states" && owners {
						failures++
						tx.AddError(errors.New("preparation unavailable"))
					}
				}))
			}
			factory := &mockCardDAVClientFactory{err: errors.New("unexpected preparation")}
			if !interrupted {
				factory.client = &mockCardDAVClient{}
				factory.err = nil
			}
			scan := func() {
				worker := NewDavSyncService(db, books, cards)
				worker.SetClientFactory(factory)
				checkDavPublication(t, worker.SyncAllDue(context.Background()))
			}
			for range 5 {
				scan()
			}
			after := read()
			checkDavPublication(t, db.Model(&models.DavSyncLog{}).Where("action=?", "error").Count(&count).Error)
			t.Logf("attempts %d, injected %d, errors including one-off %d", after.ScheduledAttempts, failures, count)
			if after.ID != state.ID || after.ScheduledAttempts != 3 || (after.PushLeaseUntil != nil) != (fault == "expired") || after.PushRequested == interrupted || interrupted && count != 1 || !interrupted && count != 2 {
				t.Errorf("unexpected preparation result %+v", after)
			}
			if fault == "export" || fault == "path" {
				checkDavPublication(t, db.Callback().Query().Remove("test:publication_preparation"))
				if failures != 1 {
					t.Fatalf("failed %d preparations", failures)
				}
			}
			if fault == "decrypt" {
				_, err := pull.SyncSubscription(context.Background(), book.ID, vault)
				if err != nil {
					t.Errorf("push-only subscription attempted pull preparation: %v", err)
				}
				_, err = books.Update(book.ID, vault, dto.UpdateDavSubscriptionRequest{Password: "repaired"})
				checkDavPublication(t, err)
			}
			edit(12)
			if read().ScheduledAttempts != 0 {
				t.Fatal("new edit remains paused")
			}
			writes := 0
			factory.err = nil
			factory.client = &mockCardDAVClient{putAddrObjFn: func(ctx context.Context, uri string, c vcard.Card) (*carddav.AddressObject, error) {
				writes++
				revision := ctx.Value(davConditionKey{}).(*davWriteCondition).etag
				if uri != path || c.Value("UID") != id || c.Value("BDAY") != "1992-04-12" || (revision == "receipt") != (fault == "confirmed") {
					t.Fatal("wrong conditional version")
				}
				return &carddav.AddressObject{Path: uri, ETag: "published"}, nil
			}}
			scan()
			scan()
			if writes != 1 || read().DistantEtag != "published" {
				t.Fatal("new birthday publication lost or repeated")
			}
			assertMappedBirthday(t, pull, id, book.ID, path, reminder.ID, 12, 1)
		})
	}
}
