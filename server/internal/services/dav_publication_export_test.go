package services

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
)

// Commit another local edit between the lease and the export snapshot.
type editBeforeDavExport struct {
	*sql.DB
	edit func()
}

func (p *editBeforeDavExport) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if p.edit != nil {
		edit := p.edit
		p.edit = nil
		edit()
	}
	return p.DB.BeginTx(ctx, opts)
}

func TestDavRejectedCombinedDateExport(t *testing.T) {
	pull, books, cards, vault, user, _ := setupDavSyncTest(t)
	db := pull.db
	id := createPublishedBirthday(t, db, vault, user)
	var date models.ContactImportantDate
	var reminder models.ContactReminder
	checkDavPublication(t, db.First(&date).Error)
	checkDavPublication(t, db.First(&reminder).Error)
	path := "/people/" + id + ".vcf"
	var mu sync.Mutex
	var birthdays []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		card, err := vcard.NewDecoder(r.Body).Decode()
		if err != nil || r.Method != "PUT" || r.URL.Path != path || r.Header.Get("If-None-Match") != "*" || card.Value("UID") != id || strings.ReplaceAll(card.Value("ANNIVERSARY"), "-", "") != "20100514" {
			t.Error("expected a conditional creation including the anniversary")
		}
		birthdays = append(birthdays, strings.ReplaceAll(card.Value("BDAY"), "-", ""))
		if len(birthdays) == 1 {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<error xmlns="DAV:"><no-uid-conflict xmlns="urn:ietf:params:xml:ns:carddav"/></error>`))
			return
		}
		w.Header().Set("ETag", `"accepted"`)
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: server.URL + "/", Username: "calendar", Password: "synthetic", SyncWay: SyncWayPush, AddressBookPath: "/people/"})
	checkDavPublication(t, err)
	dates := NewImportantDateService(db)
	dates.SetDavPushService(NewDavPushService(db, books, cards))
	interrupt := testutil.InterruptDavPublisher(t, db)
	save := func(day int) {
		stop := interrupt()
		_, err := dates.Update(date.ID, id, vault, dto.UpdateImportantDateRequest{Label: date.Label, ContactImportantDateTypeID: date.ContactImportantDateTypeID, CalendarType: "gregorian", DatePrecision: "full", Year: date.Year, Month: date.Month, Day: &day, RemindMe: new(true)})
		checkDavPublication(t, err)
		stop()
	}
	save(11)
	pool, err := db.DB()
	checkDavPublication(t, err)
	export := db.WithContext(t.Context())
	export.Statement.ConnPool = &editBeforeDavExport{pool, func() {
		var claimed models.ContactSubscriptionState
		checkDavPublication(t, db.First(&claimed).Error)
		if claimed.PushLeaseUntil == nil || claimed.CardDigest != "" {
			t.Fatal("outside the preparation window")
		}
		stop := interrupt()
		_, err := dates.Create(id, vault, dto.CreateImportantDateRequest{Label: "Anniversary", CalendarType: "gregorian", DatePrecision: "full", Year: new(2010), Month: new(5), Day: new(14)})
		checkDavPublication(t, err)
		stop()
	}}
	checkDavPublication(t, NewDavSyncService(db, books, NewVCardService(export)).SyncAllDue(t.Context()))
	for range 3 {
		checkDavPublication(t, NewDavSyncService(db, books, cards).SyncAllDue(t.Context()))
	}
	mu.Lock()
	got := strings.Join(birthdays, ",")
	mu.Unlock()
	t.Log("birthday PUTs before next edit", got)
	if got != "19920411" {
		t.Fatal("replayed a rejected card that already included both dates")
	}
	save(12)
	checkDavPublication(t, pull.SyncAllDue(t.Context()))
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(birthdays, ",") != "19920411,19920412" {
		t.Fatal("new edit lost or repeated")
	}
	assertBirthdayPublicationState(t, pull, id, book.ID, path, reminder.ID, 12, 1, 2, false)
}
