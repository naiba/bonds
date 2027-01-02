package dav

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/labstack/echo/v5"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

// Exercise the calendar HTTP writer followed by a different sync worker.
// A second anniversary is visible on the calendar but only the first is
// projected onto the card. A summary alone can change that projection.
func TestCalDAVAnniversaryDelivery(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db := testutil.SetupTestDB(t)
	user, email, pass := createDAVHTTPTestUser(t, db)
	vault, id := createDAVHTTPTestContact(t, db, user, "Cedar", "Reader")
	var mu sync.Mutex
	var writes []string
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != "PUT" || r.URL.Path != "/book/"+id+".vcf" || len(writes) == 0 && r.Header.Get("If-None-Match") != "*" || len(writes) > 0 && r.Header.Get("If-Match") != fmt.Sprintf("\"revision-%d\"", len(writes)) {
			t.Errorf("unexpected write %s %s at revision %d", r.Method, r.URL.Path, len(writes))
			w.WriteHeader(400)
			return
		}
		card, err := vcard.NewDecoder(r.Body).Decode()
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		writes = append(writes, card.Value(vcard.FieldAnniversary))
		if len(writes) == 7 {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		w.Header().Set("ETag", fmt.Sprintf("\"revision-%d\"", len(writes)))
		w.WriteHeader(http.StatusCreated)
	}))
	defer remote.Close()
	books := services.NewDavClientService(db, "synthetic")
	book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: remote.URL + "/", AddressBookPath: "/book/", SyncWay: services.SyncWayPush, Username: "reader", Password: "synthetic"})
	check(err)
	cards := services.NewVCardService(db)
	app := echo.New()
	SetupDAVRoutesWithPush(app, db, t.TempDir(), services.NewDavPushService(db, books, cards))
	interrupt := testutil.InterruptDavPublisher(t, db)
	base := "/dav/calendars/" + user + "/" + vault + "/"
	request := func(method, uid, body string) int {
		t.Helper()
		req := httptest.NewRequest(method, base+uid+".ics", strings.NewReader(body))
		req.SetBasicAuth(email, pass)
		req.Header.Set("Content-Type", "text/calendar")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		return rec.Code
	}
	event := func(uid, label string, day int) string {
		return fmt.Sprintf("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:Calendar\r\nBEGIN:VEVENT\r\nUID:%s\r\nSUMMARY:%s\r\nDTSTART;VALUE=DATE:201004%02d\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", uid, label, day)
	}
	fail := true
	check(db.Callback().Create().Before("gorm:create").Register("test:rollback_anniversary", func(tx *gorm.DB) {
		if fail && tx.Statement.Table == "contact_subscription_states" {
			tx.AddError(errors.New("book unavailable"))
		}
	}))
	if status := request("PUT", "reunion", event("reunion", "Anniversary", 9)); status != 500 {
		t.Errorf("expected registration failure, got %d", status)
	}
	if len(calendarSnapshot(t, db).Dates) != 0 {
		t.Fatal("calendar insert survived failed registration")
	}
	fail = false
	count := 0
	edit := func(uid, label string, day int, want string, changed bool) {
		t.Helper()
		method, body, status := "PUT", event(uid, label, day), 201
		if label == "" {
			method, body, status = "DELETE", "", 204
		}
		var wait func()
		if changed {
			wait = interrupt()
			count++
		}
		if got := request(method, uid, body); got != status {
			t.Fatalf("%s %s returned %d", method, uid, got)
		}
		if changed {
			wait()
		}
		card, err := cards.ExportContactToVCard(id, vault)
		check(err)
		if got := card.Value(vcard.FieldAnniversary); got != want {
			t.Fatalf("local anniversary=%q want %q", got, want)
		}
		for range 2 {
			worker := services.NewDavSyncService(db, books, cards)
			check(worker.SyncAllDue(t.Context()))
			_, err := worker.SyncSubscription(t.Context(), book.ID, vault)
			check(err)
		}
		var state models.ContactSubscriptionState
		check(db.Take(&state, "contact_id = ? AND address_book_subscription_id = ?", id, book.ID).Error)
		mu.Lock()
		defer mu.Unlock()
		if state.PushRequested || state.PushLeaseUntil != nil || len(writes) != count || writes[count-1] != want {
			t.Fatalf("%s %s: history %q, want %d attempts ending in %q", uid, label, writes, count, want)
		}
		if count == 7 && state.DistantEtag != "revision-6" {
			t.Fatal("adopted independent revision on 412")
		}
	}
	edit("reunion", "Anniversary", 9, "2010-04-09", true)
	edit("visit", "Meeting", 11, "2010-04-09", false)
	edit("visit", "anniversary", 12, "2010-04-09", false)
	edit("reunion", "Anniversary", 10, "2010-04-10", true)
	edit("reunion", "Lunch", 10, "2010-04-12", true)
	edit("reunion", "ANNIVERSARY", 10, "2010-04-10", true)
	edit("reunion", "", 0, "2010-04-12", true)
	edit("visit", "", 0, "", true)
	edit("renewal", "Anniversary", 15, "2010-04-15", true)
}
