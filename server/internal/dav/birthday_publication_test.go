package dav

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/labstack/echo/v5"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/internal/testutil"
)

// Exercise the registered HTTP handlers, local transaction, and asynchronous
// subscription client together. Only committed birthday changes can escape.
func TestDavDeviceBirthdayPublication(t *testing.T) {
	t.Run("immediate", func(t *testing.T) { testDeviceBirthdayPublication(t, false) })
	t.Run("restarted", func(t *testing.T) { testDeviceBirthdayPublication(t, true) })
}

func testDeviceBirthdayPublication(t *testing.T, restart bool) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db := testutil.SetupTestDB(t)
	user, email, password := createDAVHTTPTestUser(t, db)
	vault, id := createDAVHTTPTestContact(t, db, user, "Birch", "Reader")
	var birth models.ContactImportantDateType
	check(db.First(&birth, "vault_id=? AND internal_type=?", vault, "birthdate").Error)
	_, err := services.NewImportantDateService(db).Create(id, vault, dto.CreateImportantDateRequest{
		Label: "Birthday", ContactImportantDateTypeID: &birth.ID, DatePrecision: "full", Year: new(1992), Month: new(4), Day: new(9), RemindMe: new(true),
	})
	check(err)
	sent := make(chan string, 10)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expectedID := id
		if r.URL.Path != "/published/"+id+".vcf" {
			// The device supplied an href, but the committed contact owns the exported UID.
			var created models.Contact
			if err := db.Take(&created, "vault_id=? AND first_name=?", vault, "Cedar").Error; err != nil || created.ID == id || created.ID == "new" || r.Header.Get("If-None-Match") != "*" {
				t.Errorf("unexpected device creation: %v", err)
				w.WriteHeader(400)
				return
			}
			expectedID = created.ID
		}
		if r.URL.Path != "/published/"+expectedID+".vcf" {
			t.Errorf("unexpected destination: %s", r.URL.Path)
		}
		if r.Method == http.MethodDelete {
			if r.Header.Get("If-Match") != `"removed-birthday"` {
				t.Error("deleted wrong revision")
			}
			sent <- "deleted"
			w.WriteHeader(http.StatusNoContent)
			return
		}
		card, err := vcard.NewDecoder(r.Body).Decode()
		if r.Method != http.MethodPut || err != nil || card.Value(vcard.FieldUID) != expectedID {
			t.Errorf("invalid %s: %v", r.Method, err)
			w.WriteHeader(400)
			return
		}
		day := strings.ReplaceAll(card.Value(vcard.FieldBirthday), "-", "")
		sent <- day
		if day == "" {
			day = "removed-birthday"
		}
		w.Header().Set("ETag", fmt.Sprintf("%q", day))
		w.WriteHeader(http.StatusCreated)
	}))
	defer remote.Close()
	books := services.NewDavClientService(db, "synthetic")
	for path, way := range map[string]uint8{"/published/": services.SyncWayPush, "/read-only/": services.SyncWayPull} {
		_, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: remote.URL + "/", AddressBookPath: path, Username: "reader", Password: "synthetic", SyncWay: way})
		check(err)
	}
	push := services.NewDavPushService(db, books, services.NewVCardService(db))
	app := echo.New()
	SetupDAVRoutesWithPush(app, db, t.TempDir(), push)
	request := func(method, path, body, etag string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.SetBasicAuth(email, password)
		if strings.HasPrefix(path, "/dav/calendars/") {
			req.Header.Set("Content-Type", "text/calendar")
		} else {
			req.Header.Set("Content-Type", "text/vcard")
		}
		if etag != "" {
			req.Header.Set("If-Match", etag)
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: got %d want %d: %s", method, path, rec.Code, want, rec.Body.String())
		}
		return rec
	}
	expect := func(want string, count int64) {
		t.Helper()
		select {
		case day := <-sent:
			if day != want {
				t.Fatalf("published %q, want %q", day, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("missing publication %q", want)
		}
		// Wait for the worker to persist the response before the next edit.
		deadline := time.Now().Add(5 * time.Second)
		for {
			var n int64
			check(db.Model(&models.DavSyncLog{}).Where("action IN ?", []string{"pushed", "push_deleted"}).Count(&n).Error)
			if n == count {
				break
			}
			if n > count || time.Now().After(deadline) {
				t.Fatalf("got %d publications, want %d", n, count)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	var subscription models.AddressBookSubscription
	check(db.First(&subscription, "sync_way = ?", services.SyncWayPush).Error)
	interrupt := testutil.InterruptDavPublisher(t, db)
	publish := func(method, path, body, tag string, status int) {
		t.Helper()
		if !restart {
			request(method, path, body, tag, status)
			return
		}
		wait := interrupt()
		request(method, path, body, tag, status)
		wait()
		for range 2 {
			worker := services.NewDavSyncService(db, books, services.NewVCardService(db))
			_, err := worker.SyncSubscription(t.Context(), subscription.ID, vault)
			check(err)
		}
		var state models.ContactSubscriptionState
		check(db.First(&state, "address_book_subscription_id = ?", subscription.ID).Error)
		if state.PushRequested || state.PushLeaseUntil != nil || len(sent) != 1 {
			t.Fatalf("unexpected pending=%t or writes=%d", state.PushRequested, len(sent))
		}
	}
	push.PushContactChange(id, vault)
	expect("19920409", 1)
	calendar := NewCalDAVBackend(db)
	ctx := WithUserID(t.Context(), user)
	events, err := calendar.ListCalendarObjects(ctx, "/dav/calendars/"+user+"/"+vault+"/", nil)
	check(err)
	if len(events) != 1 {
		t.Fatalf("got %d events", len(events))
	}
	event := events[0].Path
	original := request(http.MethodGet, event, "", "", 200)
	body := strings.ReplaceAll(original.Body.String(), "19920409", "19920410")
	request(http.MethodPut, event, body, `"stale"`, 412)
	if got := calendarSnapshot(t, db); len(got.Dates) != 1 || *got.Dates[0].Day != 9 || len(got.Schedules) != 1 {
		t.Fatal("stale write changed the birthday")
	}
	publish(http.MethodPut, event, body, original.Header().Get("ETag"), 201)
	expect("19920410", 2)
	path := "/dav/addressbooks/" + user + "/" + vault + "/" + id + ".vcf"
	card := request(http.MethodGet, path, "", "", 200)
	body = strings.ReplaceAll(strings.ReplaceAll(card.Body.String(), "19920410", "19920411"), "1992-04-10", "1992-04-11")
	publish(http.MethodPut, path, body, card.Header().Get("ETag"), 201)
	expect("19920411", 3)
	if got := calendarSnapshot(t, db); len(got.Dates) != 1 || *got.Dates[0].Day != 11 || len(got.Schedules) != 1 || len(got.Reminders) != 1 || *got.Reminders[0].Day != 11 {
		t.Fatalf("wrong birthday or schedule %+v", got)
	}
	current := request(http.MethodGet, event, "", "", 200)
	publish(http.MethodDelete, event, "", current.Header().Get("ETag"), 204)
	expect("", 4)
	if got := calendarSnapshot(t, db); len(got.Dates)+len(got.Schedules)+len(got.Reminders) != 0 {
		t.Fatal("birthday deletion left pending delivery")
	}
	request(http.MethodDelete, path, "", "", 204)
	expect("deleted", 5)
	var states int64
	check(db.Model(&models.ContactSubscriptionState{}).Count(&states).Error)
	if states != 0 || len(sent) != 0 {
		t.Fatalf("remaining mappings %d, extra publications %d", states, len(sent))
	}
	body = "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:cedar\r\nFN:Cedar\r\nBDAY:19920412\r\nEND:VCARD\r\n"
	publish(http.MethodPut, "/dav/addressbooks/"+user+"/"+vault+"/new.vcf", body, "", 201)
	expect("19920412", 6)
	var created models.Contact
	check(db.Take(&created, "vault_id=? AND first_name=?", vault, "Cedar").Error)
	var mappings []models.ContactSubscriptionState
	check(db.Find(&mappings).Error)
	if len(mappings) != 1 || mappings[0].ContactID != created.ID || mappings[0].AddressBookSubscriptionID != subscription.ID || mappings[0].DistantEtag != "19920412" || len(sent) != 0 {
		t.Fatalf("wrong destination for new card: %+v", mappings)
	}
}
