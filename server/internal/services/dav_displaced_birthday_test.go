package services

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

// A lost PUT can leave our preferred filename in another person's hands.
// The lifetime of that conflict can exceed both a rejected attempt and the
// mapping of a contact who has left the vault. Exercise real HTTP statuses.
func TestDavDisplacedBirthdayPublication(t *testing.T) {
	for _, action := range []string{"restart", "forbidden", "return_after_outage", "immediate_edit", "edit_after_rejection", "return", "return_while_withdrawing", "rate_limit", "rejected", "release"} {
		for _, occupied := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/occupied_%t", action, occupied), func(t *testing.T) {
				testDisplacedBirthday(t, action, occupied)
			})
		}
	}
}

func testDisplacedBirthday(t *testing.T, action string, occupied bool) {
	pull, books, cards, vault, user, account := setupDavSyncTest(t)
	db := pull.db
	id := createPublishedBirthday(t, db, vault, user)
	var reminder models.ContactReminder
	checkDavPublication(t, db.First(&reminder).Error)
	original := "/people/" + id + ".vcf"
	inFlight, reply := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var calls []string
	deletes := 0
	var href, birthday string
	moving := strings.HasPrefix(action, "return")
	var released bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case "PUT":
			card, err := vcard.NewDecoder(r.Body).Decode()
			if err != nil || card.Value("UID") != id || r.Header.Get("If-None-Match") != "*" || r.Header.Get("If-Match") != "" || !strings.HasPrefix(r.URL.Path, "/people/") {
				t.Error("wrong conditional create")
				w.WriteHeader(400)
				return
			}
			day := card.Value("BDAY")
			calls = append(calls, day+"@"+r.URL.Path)
			if len(calls) == 1 {
				if r.URL.Path != original || day != "1992-04-10" {
					t.Error("bad first create")
				}
				panic(http.ErrAbortHandler)
			}
			if occupied && !released && r.URL.Path == original {
				w.WriteHeader(412)
				return
			}
			if len(calls) == 2 {
				if day != "1992-04-11" {
					t.Error("wrong first retry")
				}
				if moving {
					href, birthday = r.URL.Path, day
					w.Header().Set("ETag", `"prior"`)
					w.WriteHeader(201)
					return
				}
				close(inFlight)
				select {
				case <-reply:
				case <-r.Context().Done():
					return
				}
				if action == "forbidden" {
					w.Header().Set("Content-Type", "application/xml")
					w.WriteHeader(403)
					fmt.Fprint(w, `<d:error xmlns:d="DAV:"><no-uid-conflict xmlns="urn:ietf:params:xml:ns:carddav"/></d:error>`)
				} else if action == "rate_limit" {
					w.WriteHeader(http.StatusTooManyRequests)
				} else {
					w.WriteHeader(http.StatusUnprocessableEntity)
				}
				return
			}
			if href != "" || day != "1992-04-12" {
				t.Error("duplicate or wrong date")
				w.WriteHeader(412)
				return
			}
			href, birthday = r.URL.Path, day
			w.Header().Set("ETag", `"published"`)
			w.WriteHeader(201)
		case "DELETE":
			if href == "" || r.URL.Path != href || r.Header.Get("If-Match") != `"prior"` {
				t.Error("wrong withdrawal")
				w.WriteHeader(412)
				return
			}
			deletes++
			if action == "return_while_withdrawing" && deletes == 1 || action == "return_after_outage" && deletes <= 4 {
				w.WriteHeader(503)
				return
			}
			href, birthday = "", ""
			w.WriteHeader(204)
		case "GET":
			if r.URL.Path != original {
				t.Errorf("unexpected lookup %s", r.URL.Path)
			}
			if !occupied || released {
				w.WriteHeader(404)
				return
			}
			w.Header().Set("Content-Type", "text/vcard")
			w.Header().Set("ETag", `"independent"`)
			fmt.Fprint(w, "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:different\r\nFN:Other\r\nBDAY:20000303\r\nEND:VCARD\r\n")
		case "REPORT":
			body, err := io.ReadAll(r.Body)
			if err != nil || r.URL.Path != "/people/" || !strings.Contains(string(body), id) || !strings.Contains(string(body), "equals") || !strings.Contains(string(body), "UID") {
				t.Error("unexpected query")
			}
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(207)
			fmt.Fprint(w, `<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav"></d:multistatus>`)
		default:
			t.Errorf("unexpected %s", r.Method)
			w.WriteHeader(405)
		}
	}))
	defer server.Close()
	book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: server.URL + "/", AddressBookPath: "/people/", Username: "calendar", Password: "synthetic", SyncWay: SyncWayPush})
	checkDavPublication(t, err)
	svc := NewImportantDateService(db)
	push := NewDavPushService(db, books, cards)
	svc.SetDavPushService(push)
	interrupt := testutil.InterruptDavPublisher(t, db)
	wake := make(chan struct{}, 1)
	var ready atomic.Bool
	checkDavPublication(t, db.Callback().Query().After("gorm:query").Register("test:detect_birthday_publisher", func(tx *gorm.DB) {
		if _, inTx := tx.Statement.ConnPool.(gorm.TxCommitter); !inTx && tx.Statement.Table == "addressbook_subscriptions" && ready.Swap(false) {
			wake <- struct{}{}
		}
	}))
	edit := func(day int) {
		var d models.ContactImportantDate
		checkDavPublication(t, db.First(&d, "contact_id=?", id).Error)
		var wait func()
		if day != 12 || action != "immediate_edit" {
			wait = interrupt()
		} else {
			ready.Store(true)
			wait = func() {
				select {
				case <-wake:
					push.operationLocks.lock(id)()
				case <-time.After(5 * time.Second):
					t.Fatal("missing immediate worker")
				}
			}
		}
		_, err := svc.Update(d.ID, id, vault, dto.UpdateImportantDateRequest{
			Label: d.Label, ContactImportantDateTypeID: d.ContactImportantDateTypeID, DatePrecision: "full",
			CalendarType: "gregorian", Year: d.Year, Month: d.Month, Day: &day, RemindMe: new(true),
		})
		checkDavPublication(t, err)
		wait()
	}
	scan := func() error {
		_, err := NewDavSyncService(db, books, cards).SyncSubscription(context.Background(), book.ID, vault)
		return err
	}
	assertRetired := func() {
		t.Helper()
		var n int64
		checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Where("contact_id = ?", id).Count(&n).Error)
		if n != 0 {
			t.Fatalf("ended attempt left %d mappings", n)
		}
	}
	edit(10)
	checkDavPublication(t, scan())
	edit(11)
	wantDeletes := 0
	if moving {
		checkDavPublication(t, scan())
		mu.Lock()
		published := birthday == "1992-04-11"
		mu.Unlock()
		if !published {
			t.Fatal("first recovery failed")
		}
		dest, err := NewVaultService(db).CreateVault(account, user, dto.CreateVaultRequest{Name: "Other book"}, "en")
		checkDavPublication(t, err)
		mover := NewContactMoveService(db)
		mover.SetDavPushService(NewDavPushService(db, books, cards))
		_, err = mover.Move(id, vault, dest.ID, user)
		checkDavPublication(t, err)
		wantDeletes = 1
		if action == "return" {
			assertRetired()
		} else if action == "return_after_outage" {
			for range 6 {
				checkDavPublication(t, NewDavSyncService(db, books, cards).SyncAllDue(context.Background()))
			}
			mu.Lock()
			attempts := deletes
			mu.Unlock()
			if attempts != 4 {
				t.Errorf("unbounded automatic withdrawal: %d", attempts)
			}
			wantDeletes = 5
		} else {
			wantDeletes = 2
		}
		editPublishedBirthday(t, db, id, dest.ID, 12)
		_, err = mover.Move(id, dest.ID, vault, user)
		checkDavPublication(t, err)
	} else {
		done := make(chan error, 1)
		go func() { done <- scan() }()
		select {
		case <-inFlight:
			func() {
				defer close(reply)
				if action == "immediate_edit" || action == "restart" || action == "forbidden" || action == "rate_limit" {
					edit(12)
				}
			}()
		case err := <-done:
			t.Fatalf("no retry %v", err)
		case <-time.After(10 * time.Second):
			t.Fatal("no second PUT")
		}
		checkDavPublication(t, <-done)
		switch action {
		case "release", "edit_after_rejection", "rejected":
			assertRetired()
			if action != "rejected" {
				mu.Lock()
				released = action == "release"
				mu.Unlock()
				edit(12)
			}
		}
	}
	for range 4 {
		checkDavPublication(t, scan())
	}
	mu.Lock()
	defer mu.Unlock()
	t.Logf("PUTs=%v DELETEs=%d published=%q", calls, deletes, birthday)
	wantDay := 12
	if action == "rejected" {
		wantDay = 11
	}
	var date models.ContactImportantDate
	var linked models.ContactReminder
	var pending []models.ContactReminderScheduled
	checkDavPublication(t, db.First(&date, *reminder.ImportantDateID).Error)
	checkDavPublication(t, db.First(&linked, reminder.ID).Error)
	checkDavPublication(t, db.Where("triggered_at IS NULL").Find(&pending).Error)
	if len(pending) != 1 || pending[0].ContactReminderID != reminder.ID || !strings.HasSuffix(ptrToStr(pending[0].StartDate), fmt.Sprintf("-04-%02d", wantDay)) || *date.Day != wantDay || *linked.Day != wantDay || *linked.ImportantDateID != date.ID {
		t.Fatal("date, reminder or pending occurrence changed")
	}
	if deletes != wantDeletes {
		t.Fatalf("got %d DELETEs, want %d", deletes, wantDeletes)
	}
	if action == "rejected" {
		assertRetired()
		if len(calls) != 2 || href != "" {
			t.Fatal("replayed a rejected version")
		}
		return
	}
	if birthday != "1992-04-12" || len(calls) != 3 || (href == original) != (!occupied || released) {
		t.Fatal("latest edit missing, repeated or at the wrong path")
	}
	assertMappedBirthday(t, pull, id, book.ID, href, reminder.ID, 12, 1)
	var logs []models.DavSyncLog
	checkDavPublication(t, db.Where("address_book_subscription_id = ? AND action = ?", book.ID, "pushed").Find(&logs).Error)
	if len(logs) != 1 || logs[0].DistantURI != href || logs[0].DistantEtag != "published" {
		t.Fatalf("unexpected receipts: %+v", logs)
	}
}

// The old checkpoint predates both PUTs. A delta can legitimately contain
// only C when A was created at B, then an update moved B to C. A pull must
// not import C as another person before the publisher verifies its location.
func TestDavReassignedBirthdayDelta(t *testing.T) {
	pull, books, cards, vault, user, _ := setupDavSyncTest(t)
	db := pull.db
	id := createPublishedBirthday(t, db, vault, user)
	var reminder models.ContactReminder
	checkDavPublication(t, db.First(&reminder).Error)
	original := "/people/" + id + ".vcf"
	const assigned, latest = "/people/assigned.vcf", "/people/latest.vcf"
	var remote vcard.Card
	var location, version string
	var mu sync.Mutex
	var puts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case "PUT":
			puts++
			card, err := vcard.NewDecoder(r.Body).Decode()
			if err != nil || card.Value("UID") != id {
				t.Error("wrong UID")
				w.WriteHeader(400)
				return
			}
			if puts == 1 && r.URL.Path == original && card.Value("BDAY") == "1992-04-10" && r.Header.Get("If-None-Match") == "*" {
				location, version, remote = assigned, "initial", card
			} else if puts == 2 && r.URL.Path == assigned && card.Value("BDAY") == "1992-04-11" && r.Header.Get("If-Match") == `"initial"` {
				location, version, remote = latest, "updated", card
			} else {
				t.Errorf("unexpected PUT %d to %s", puts, r.URL.Path)
				w.WriteHeader(412)
				return
			}
			panic(http.ErrAbortHandler)
		case "GET":
			if r.URL.Path != original && r.URL.Path != assigned {
				t.Errorf("unexpected GET %s", r.URL.Path)
			}
			w.WriteHeader(404)
		case "REPORT":
			body, err := io.ReadAll(r.Body)
			if err != nil || r.URL.Path != "/people/" {
				t.Error("wrong collection")
			}
			query := string(body)
			search := strings.Contains(query, "addressbook-query")
			delta := strings.Contains(query, "sync-collection")
			if search && (!strings.Contains(query, id) || !strings.Contains(query, "equals")) || !search && !delta && !strings.Contains(query, "addressbook-multiget") {
				t.Error("unexpected query")
			}
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(207)
			fmt.Fprint(w, `<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav">`)
			if !delta || !strings.Contains(query, "urn:current") {
				fmt.Fprintf(w, `<d:response><d:href>%s</d:href><d:propstat><d:prop><d:getetag>"%s"</d:getetag><d:getlastmodified>Mon, 02 Jan 2006 15:04:05 GMT</d:getlastmodified><c:address-data>`, location, version)
				if err := vcard.NewEncoder(w).Encode(remote); err != nil {
					t.Error(err)
				}
				fmt.Fprint(w, `</c:address-data></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
			}
			fmt.Fprint(w, `<d:sync-token>urn:current</d:sync-token></d:multistatus>`)
		default:
			t.Errorf("unexpected %s", r.Method)
			w.WriteHeader(405)
		}
	}))
	defer server.Close()
	book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: server.URL + "/", AddressBookPath: "/people/", Username: "calendar", Password: "synthetic", SyncWay: SyncWayBoth})
	checkDavPublication(t, err)
	checkDavPublication(t, books.UpdateSyncStatus(&models.AddressBookSubscription{ID: book.ID}, new("urn:empty"), time.Now()))
	editPublishedBirthday(t, db, id, vault, 10)
	NewDavPushService(db, books, cards).PushContactChange(id, vault)
	editPublishedBirthday(t, db, id, vault, 11)
	for scan := range 4 {
		result, err := NewDavSyncService(db, books, cards).SyncSubscription(context.Background(), book.ID, vault)
		checkDavPublication(t, err)
		var snapshot models.AddressBookSubscription
		checkDavPublication(t, db.First(&snapshot, "id=?", book.ID).Error)
		var mappings []models.ContactSubscriptionState
		checkDavPublication(t, db.Find(&mappings).Error)
		t.Logf("token=%s created=%d mappings=%d", ptrToStr(snapshot.DistantSyncToken), result.Created, len(mappings))
		wantErrors := 0
		if scan == 0 {
			wantErrors = 1
		} // The second PUT also lost its response.
		if result.Errors != wantErrors || result.Created != 0 || len(mappings) != 1 {
			t.Errorf("unconfirmed update imported as a new contact: %+v", result)
			continue
		}
		mapping := mappings[0]
		if scan == 0 {
			if ptrToStr(snapshot.DistantSyncToken) != "urn:empty" || mapping.DistantURI != assigned || !mapping.PushRequested || mapping.CardDigest == "" {
				t.Fatalf("unverified change advanced the checkpoint or consumed the request: %+v", mapping)
			}
		} else if ptrToStr(snapshot.DistantSyncToken) != "urn:current" || mapping.DistantURI != latest || mapping.DistantEtag != "updated" || mapping.PushRequested || mapping.CardDigest != "" || mapping.PushLeaseUntil != nil {
			t.Fatalf("takeover did not confirm the final revision: %+v", mapping)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if puts != 2 || location != latest || remote.Value("BDAY") != "1992-04-11" {
		t.Fatal("wrong final remote birthday")
	}
	assertMappedBirthday(t, pull, id, book.ID, latest, reminder.ID, 11, 1)
}
