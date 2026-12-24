package handlers_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

func TestImportedBirthdayDelivery(t *testing.T) {
	for _, source := range []string{"vcard", "monica"} {
		for _, mode := range []string{"immediate", "restart", "rollback"} {
			t.Run(source+"/"+mode, func(t *testing.T) {
				testImportedBirthday(t, source, mode)
			})
		}
	}
}

func testImportedBirthday(t *testing.T, source, mode string) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ts := setupTestServerWithStorage(t)
	token, account := ts.registerTestUser(t, "reader@example.test")
	vault := ts.createTestVault(t, token, "Garden").ID
	db := ts.db
	var mu sync.Mutex
	writes := map[string]int{}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PUT" || r.Header.Get("If-None-Match") != "*" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
			return
		}
		card, err := vcard.NewDecoder(r.Body).Decode()
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		writes[r.URL.Path]++
		if card.Value(vcard.FieldBirthday) != "1992-04-09" || !strings.Contains(card.Value(vcard.FieldAddress), "Grove") {
			t.Errorf("incomplete card: birthday %q, address %q", card.Value(vcard.FieldBirthday), card.Value(vcard.FieldAddress))
		}
		w.Header().Set("ETag", `"published"`)
		w.WriteHeader(201)
	}))
	defer remote.Close()
	books := services.NewDavClientService(db, ts.cfg.JWT.Secret)
	paths := map[string]string{}
	for _, path := range []string{"/pine/", "/ash/", "/read/"} {
		way := uint8(services.SyncWayPush)
		if path == "/read/" {
			way = services.SyncWayPull
		}
		book, err := books.Create(vault, account.User.ID, dto.CreateDavSubscriptionRequest{URI: remote.URL + "/", AddressBookPath: path, Username: "reader", Password: "synthetic", SyncWay: way})
		check(err)
		if way == services.SyncWayPush {
			paths[book.ID] = path
		}
	}
	datedCards := 1
	if source == "vcard" && mode != "restart" {
		datedCards = 2
	}
	expectedWrites := datedCards * len(paths)
	upload := func() *httptest.ResponseRecorder {
		prefix := "/api/vaults/" + vault
		if source == "vcard" {
			card := "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Pine Reader\r\nBDAY:1992-04-09\r\nADR:;;Grove;Town;;;\r\nEND:VCARD\r\n"
			if datedCards > 1 {
				// Skipped and undated entries must not swallow the first request
				// or become remote publications of their own.
				card = card + "BEGIN:INVALID\r\nFN:Bad\r\nEND:INVALID\r\n" +
					"BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Undated\r\nEND:VCARD\r\n" +
					strings.Replace(card, "Pine Reader", "Ash Reader", 1)
			}
			return ts.doMultipartUpload(t, prefix+"/contacts/import", token, "file", "family.vcf", "text/vcard", []byte(card))
		}
		return ts.doMultipartUpload(t, prefix+"/settings/import/monica", token, "file", "family.json", "application/json", []byte(`{"version":"1.0-preview.1","account":{"data":[{"type":"contacts","values":[{"uuid":"pine","properties":{"first_name":"Pine","birthdate":{"date":"1992-04-09"}},"data":[{"type":"addresses","values":[{"properties":{"street":"Grove"}}]}]}]}]}}`))
	}
	var wait func()
	if mode == "restart" {
		wait = testutil.InterruptDavPublisher(t, db)()
	}
	attempts := 0
	if mode == "rollback" {
		check(db.Callback().Create().Before("gorm:create").Register("test:reject_import_destination", func(tx *gorm.DB) {
			if tx.Statement.Table == "contact_subscription_states" {
				attempts++
				if attempts == expectedWrites {
					tx.AddError(errors.New("second destination failed"))
				}
			}
		}))
	}
	result := upload()
	var dates []models.ContactImportantDate
	check(db.Find(&dates).Error)
	var n int64
	check(db.Model(&models.ContactSubscriptionState{}).Count(&n).Error)
	if mode == "rollback" {
		var contacts int64
		check(db.Model(&models.Contact{}).Count(&contacts).Error)
		mu.Lock()
		defer mu.Unlock()
		if attempts != expectedWrites || contacts != 0 || len(dates) != 0 || n != 0 || len(writes) != 0 || source == "vcard" && result.Code != 500 || source == "monica" && (result.Code != 200 || !strings.Contains(result.Body.String(), "could not import contact")) {
			t.Fatalf("partial import: attempts=%d status=%d contacts=%d dates=%d mappings=%d writes=%v", attempts, result.Code, contacts, len(dates), n, writes)
		}
		return
	}
	if result.Code/100 != 2 || !parseResponse(t, result).Success || len(dates) != datedCards || int(n) != expectedWrites {
		t.Fatalf("status=%d dates=%d mappings=%d", result.Code, len(dates), n)
	}
	if datedCards > 1 && (!strings.Contains(result.Body.String(), `"imported_count":3`) || strings.Contains(result.Body.String(), `"skipped_count":0`)) {
		t.Fatalf("expected two dated cards, one undated and a skipped record: %s", result.Body)
	}
	expected := map[string]bool{}
	for _, date := range dates {
		for _, path := range paths {
			expected[path+date.ContactID+".vcf"] = true
		}
	}
	if wait != nil {
		wait()
		check(db.Model(&models.ContactSubscriptionState{}).Where("push_requested = ? AND pending_create = ?", true, true).Count(&n).Error)
		if n != 2 {
			t.Fatalf("pending books after interruption: %d", n)
		}
	} else {
		deadline := time.Now().Add(5 * time.Second)
		for {
			check(db.Model(&models.DavSyncLog{}).Where("action = ?", "pushed").Count(&n).Error)
			if int(n) == expectedWrites {
				break
			}
			if int(n) > expectedWrites || time.Now().After(deadline) {
				t.Fatalf("immediate writes: %d", n)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if source == "monica" {
		repeated := upload()
		if repeated.Code != 200 || !strings.Contains(repeated.Body.String(), `"skipped_count":1`) {
			t.Fatalf("duplicate import: %s", repeated.Body)
		}
	}
	for range 2 {
		worker := services.NewDavSyncService(db, books, services.NewVCardService(db))
		for book := range paths {
			_, err := worker.SyncSubscription(t.Context(), book, vault)
			check(err)
		}
	}
	var states []models.ContactSubscriptionState
	check(db.Find(&states).Error)
	mu.Lock()
	defer mu.Unlock()
	if len(states) != expectedWrites || len(writes) != expectedWrites {
		t.Fatalf("states=%d writes=%v", len(states), writes)
	}
	for _, state := range states {
		path := paths[state.AddressBookSubscriptionID] + state.ContactID + ".vcf"
		if !expected[path] || state.DistantEtag != "published" || state.PushRequested || state.PendingCreate || state.PushLeaseUntil != nil || writes[path] != 1 {
			t.Fatalf("missing or repeated confirmed card %s: %v", path, writes)
		}
	}
}
