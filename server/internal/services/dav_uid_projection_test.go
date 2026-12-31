package services

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/database"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

// The same bytes can be text or a URI. Exercise both sides of a real sync,
// including the export comparison after the remote accepts the edit.
func TestDavBirthdayUIDProjection(t *testing.T) {
	const directory = "https://directory.example.org/people/A%2FB"
	for _, tc := range []struct {
		name, version, params, wire, uid string
		text                             bool
	}{
		{"local", "4.0", ";VALUE=text", "", "", true},
		{"omitted", "4.0", ";VALUE=text", directory, directory, true},
		{"text", "4.0", ";VALUE=text", directory, directory, true},
		{"uri", "4.0", ";VALUE=uri", directory, directory, false},
		{"legacy", "3.0", "", "Desk: Spring 17", "Desk: Spring 17", true},
		{"desk", "4.0", ";VALUE=text", "Desk: Spring 17", "Desk: Spring 17", true},
		{"escaped", "3.0", "", "Desk: Grove\\, Hall\\\\17", "Desk: Grove, Hall\\17", true},
		{"bareEscaped", "4.0", "", "Desk\\, Hall\\\\17", "Desk, Hall\\17", true},
		{"opaque", "4.0", "", "5dad2b4c-3910-4a19-bf23-b42d0507996e", "5dad2b4c-3910-4a19-bf23-b42d0507996e", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			syncer, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := books.db
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			const path = "/people/spring.vcf"
			local := tc.name == "local"
			if local {
				tc.uid = createPublishedBirthday(t, db, vault, user)
				tc.wire = tc.uid
			}
			body := fmt.Sprintf("BEGIN:VCARD\r\nVERSION:%s\r\nUID%s:%s\r\nFN:Spring\r\nN:;Spring;;;\r\nBDAY:19920411\r\nEND:VCARD\r\n", tc.version, tc.params, tc.wire)
			tag := "old"
			if tc.name == "omitted" {
				tag = "original"
			}
			var mu sync.Mutex
			writes, accepted := 0, 0
			t.Logf("%s input=%q", db.Dialector.Name(), body)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					w.WriteHeader(500)
					return
				}
				switch r.Method {
				case "REPORT":
					extra := ""
					if strings.Contains(string(data), "sync-collection") {
						extra = "<d:sync-token>after</d:sync-token>"
					}
					writeDavAddressResults(w, davAddressResult(path, "\""+tag+"\"", body)+extra)
				case "GET":
					w.Header().Set("Content-Type", "text/vcard")
					w.Header().Set("ETag", "\""+tag+"\"")
					fmt.Fprint(w, body)
				case "PUT":
					writes++
					card, err := vcard.NewDecoder(strings.NewReader(string(data))).Decode()
					t.Logf("PUT %s If-Match=%q body=%q decode=%v", r.URL.Path, r.Header.Get("If-Match"), data, err)
					if err != nil || r.URL.Path != path || r.Header.Get("If-Match") != "\"old\"" || card.Value("UID") != tc.uid || card.Value("BDAY") != "1992-04-12" || strings.EqualFold(card.Get("UID").Params.Get("VALUE"), "text") != tc.text {
						w.WriteHeader(400)
						return
					}
					accepted++
					tag, body = "new", string(data)
					w.Header().Set("ETag", "\"new\"")
					w.WriteHeader(204)
				default:
					t.Error("unexpected", r.Method)
					w.WriteHeader(405)
				}
			}))
			defer srv.Close()
			sub, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: srv.URL + "/", Username: "garden", Password: "synthetic", SyncWay: SyncWayBoth, AddressBookPath: "/people/"})
			check(err)
			if local {
				// The remote can declare an existing local UID as text without
				// changing the UUID itself or creating a distant contact.
				check(upsertContactSubscriptionState(db, tc.uid, sub.ID, path, "prior"))
			}
			result, err := syncer.SyncSubscription(t.Context(), sub.ID, vault)
			check(err)
			if result.Errors != 0 || local && result.Updated != 1 || !local && result.Created != 1 {
				t.Fatal(result)
			}
			if tc.name == "omitted" {
				mu.Lock()
				body = strings.Replace(body, "UID;VALUE=text:"+directory+"\r\n", "", 1)
				tag = "old"
				t.Logf("same owner, no UID: %q", body)
				mu.Unlock()
				result, err = syncer.SyncSubscription(t.Context(), sub.ID, vault)
				check(err)
				if result.Errors != 0 || result.Updated != 1 {
					t.Fatal(result)
				}
			}
			var contact models.Contact
			check(db.First(&contact, "vault_id=?", vault).Error)
			var date models.ContactImportantDate
			check(db.First(&date, "contact_id=?", contact.ID).Error)
			if local && contact.ID != tc.uid || !local && ptrToStr(contact.DistantUUID) != tc.uid || *date.Day != 11 {
				t.Fatal("wrong initial identity or date")
			}
			// Hold the original worker until a new service drains the durable request.
			push := NewDavPushService(db, books, cards)
			dates := NewImportantDateService(db)
			dates.SetDavPushService(push)
			unlock := sync.OnceFunc(push.operationLocks.lock(contact.ID))
			defer unlock()
			_, err = dates.Update(date.ID, contact.ID, vault, dto.UpdateImportantDateRequest{Label: date.Label, DatePrecision: "full", CalendarType: "gregorian", ContactImportantDateTypeID: date.ContactImportantDateTypeID, Year: new(1992), Month: new(4), Day: new(12), RemindMe: new(true)})
			check(err)
			var state models.ContactSubscriptionState
			check(db.First(&state, "contact_id=?", contact.ID).Error)
			if tc.name == "omitted" && (state.UIDIsText == nil || !*state.UIDIsText) {
				t.Error("an omitted UID erased the accepted text type")
			}
			if !state.PushRequested || state.DistantEtag != "old" {
				t.Fatal("missing request", state)
			}
			for range 2 {
				result, err = NewDavSyncService(db, books, cards).SyncSubscription(t.Context(), sub.ID, vault)
				check(err)
				if result.Errors != 0 || result.Created != 0 {
					t.Fatal(result)
				}
			}
			// The async publisher must actually queue before releasing the lock.
			// Reacquiring it here could run ahead of the worker and tear down its DB.
			waitForContactDAVLockReferences(t, &push.operationLocks, contact.ID, 2)
			unlock()
			waitForContactDAVLockRemoval(t, &push.operationLocks, contact.ID)
			check(db.First(&state, state.ID).Error)
			check(db.First(&date, date.ID).Error)
			var reminders []models.ContactReminder
			var rows []models.ContactReminderScheduled
			check(db.Find(&reminders, "important_date_id=?", date.ID).Error)
			check(db.Find(&rows, "triggered_at IS NULL").Error)
			mu.Lock()
			defer mu.Unlock()
			t.Logf("PUT=%d accepted=%d href=%s tag=%s day=%d reminders=%d pending=%d", writes, accepted, state.DistantURI, state.DistantEtag, *date.Day, len(reminders), len(rows))
			if writes != 1 || accepted != 1 || state.DistantURI != path || state.DistantEtag != "new" || state.PushRequested || state.CardDigest != "" || *date.Day != 12 || len(reminders) != 1 || *reminders[0].Day != 12 || len(rows) != 1 || rows[0].ContactReminderID != reminders[0].ID || rows[0].ScheduledAt.Day() != 12 {
				t.Fatal("identity, version or reminder did not round trip")
			}
		})
	}
}

// A pre-upgrade mapping has no UID type. A strong unchanged revision can
// establish it, but a second address book must never overwrite that choice.
func TestDavUIDTypePerBookAfterUpgrade(t *testing.T) {
	pull, books, cards, vault, user, _ := setupDavSyncTest(t)
	db := pull.db
	check := func(err error) { t.Helper(); checkDavPublication(t, err) }
	const uid = "https://directory.example.org/people/A%2FB"
	type addressBook struct {
		id, kind, tag string
		puts          int
	}
	entries := map[string]*addressBook{
		"/spring/": {kind: "text", tag: "first"},
		"/summer/": {kind: "uri", tag: "second"},
	}
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		path := strings.TrimSuffix(r.URL.Path, "person.vcf")
		book := entries[path]
		if book == nil {
			t.Error("unexpected path", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		body := "BEGIN:VCARD\r\nVERSION:4.0\r\nUID;VALUE=" + book.kind + ":" + uid + "\r\nFN:River\r\nN:;River;;;\r\nBDAY:19920411\r\nEND:VCARD\r\n"
		switch r.Method {
		case "REPORT":
			writeDavAddressResults(w, davAddressResult(path+"person.vcf", `"`+book.tag+`"`, body))
		case "PUT":
			book.puts++
			card, err := vcard.NewDecoder(r.Body).Decode()
			t.Logf("%s PUT %s condition=%s card=%s uid=%q BDAY=%s", db.Dialector.Name(), r.URL.Path, r.Header.Get("If-Match"), book.kind, card.Value("UID"), card.Value("BDAY"))
			if err != nil || r.URL.Path != path+"person.vcf" || r.Header.Get("If-Match") != `"`+book.tag+`"` || card.Value("UID") != uid ||
				strings.EqualFold(card.Get("UID").Params.Get("VALUE"), "text") != (book.kind == "text") || card.Value("BDAY") != "1992-04-12" {
				t.Error("wrong publication", err)
				w.WriteHeader(400)
				return
			}
			book.tag += "-edited"
			w.Header().Set("ETag", `"`+book.tag+`"`)
			w.WriteHeader(204)
		default:
			t.Error("unexpected request", r.Method)
			w.WriteHeader(405)
		}
	}))
	defer server.Close()
	for path, book := range entries {
		s, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: server.URL + "/", AddressBookPath: path, Username: "garden", Password: "synthetic", SyncWay: SyncWayBoth})
		check(err)
		book.id = s.ID
	}
	spring, summer := entries["/spring/"], entries["/summer/"]
	result, err := pull.SyncSubscription(t.Context(), spring.id, vault)
	check(err)
	if result.Created != 1 || result.Errors != 0 {
		t.Fatal(result)
	}
	var owner models.Contact
	check(db.First(&owner, "vault_id=?", vault).Error)
	check(upsertContactSubscriptionState(db, owner.ID, summer.id, "/summer/person.vcf", summer.tag))
	check(db.Exec("ALTER TABLE contact_subscription_states DROP COLUMN uid_is_text").Error)
	if db.Dialector.Name() == "postgres" {
		// A restart drops prepared statements for the pre-migration layout.
		pool, err := db.DB()
		check(err)
		pool.SetMaxIdleConns(0)
		pool.SetMaxIdleConns(2)
	}
	check(database.AutoMigrate(db))
	states := func() []models.ContactSubscriptionState {
		var rows []models.ContactSubscriptionState
		check(db.Find(&rows, "contact_id=?", owner.ID).Error)
		return rows
	}
	if rows := states(); len(rows) != 2 || rows[0].UIDIsText != nil || rows[1].UIDIsText != nil {
		t.Fatal("upgrade guessed identity types", rows)
	}
	// The same bytes from a rejected revision or an unconfirmed PUT
	// cannot establish the missing type. Only a later accepted read can.
	mapping := db.Model(&models.ContactSubscriptionState{}).Where("contact_id=? AND address_book_subscription_id=?", owner.ID, spring.id)
	for _, phase := range []string{"rejected", "in-flight"} {
		if phase == "rejected" {
			check(mapping.Updates(map[string]any{"distant_etag": "older", "rejected_etag": spring.tag}).Error)
		} else {
			// Model an accepted revision with an in-flight PUT. Clear
			// both rejection markers, as acceptDavRevision does.
			check(mapping.Updates(map[string]any{"distant_etag": spring.tag, "rejected_etag": "", "rejected_digest": "", "push_lease_until": time.Now().UTC().Add(time.Minute)}).Error)
		}
		result, err := NewDavSyncService(db, books, cards).SyncSubscription(t.Context(), spring.id, vault)
		check(err)
		rows := states()
		t.Logf("%s %s skipped=%d types=%v/%v", db.Dialector.Name(), phase, result.Skipped, rows[0].UIDIsText, rows[1].UIDIsText)
		var current models.ContactSubscriptionState
		check(db.First(&current, "address_book_subscription_id = ?", spring.id).Error)
		if (current.RejectedDigest != "") != (phase == "rejected") {
			t.Fatal("unexpected rejection state", phase)
		}
		if result.Skipped != 1 || result.Errors != 0 || rows[0].UIDIsText != nil || rows[1].UIDIsText != nil {
			t.Fatal("learned unconfirmed type", result)
		}
	}
	check(mapping.UpdateColumn("push_lease_until", nil).Error)
	for _, book := range []*addressBook{summer, spring} {
		result, err := NewDavSyncService(db, books, cards).SyncSubscription(t.Context(), book.id, vault)
		check(err)
		if result.Skipped != 1 || result.Errors != 0 || result.Created+result.Updated != 0 {
			t.Fatal(result)
		}
	}
	editPublishedBirthday(t, db, owner.ID, vault, 12)
	NewDavPushService(db, books, cards).PushContactChange(owner.ID, vault)
	mu.Lock()
	defer mu.Unlock()
	rows := states()
	if len(rows) != 2 {
		t.Fatal(rows)
	}
	for _, row := range rows {
		book := entries[strings.TrimSuffix(row.DistantURI, "person.vcf")]
		if book == nil || row.AddressBookSubscriptionID != book.id || row.UIDIsText == nil || *row.UIDIsText != (book.kind == "text") || book.puts != 1 || row.DistantEtag != book.tag || row.PushRequested || row.CardDigest != "" {
			t.Fatal("lost book-specific identity", row)
		}
	}
	check(books.Delete(summer.id, vault))
	if rows := states(); len(rows) != 1 || rows[0].AddressBookSubscriptionID != spring.id || rows[0].UIDIsText == nil || !*rows[0].UIDIsText || rows[0].DistantEtag != "first-edited" {
		t.Fatal("unlink affected sibling", rows)
	}
}

// A legacy worker sent an untyped opaque UID and stopped after the peer
// accepted it. A new encoding alone is not a second local edit.
func TestDavLegacyUIDReceipt(t *testing.T) {
	syncer, books, _, vault, user, _ := setupDavSyncTest(t)
	db := books.db
	id := createPublishedBirthday(t, db, vault, user)
	const path = "/people/river.vcf"
	const uid = "River, Spring"
	const original = "BEGIN:VCARD\r\nVERSION:4.0\r\nBDAY:19920409\r\nFN:River\r\nKIND:individual\r\nN:;River;;;\r\nUID:" + uid + "\r\nEND:VCARD\r\n"
	var gets, puts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			gets++
			if r.URL.Path != path {
				t.Error(r.URL.Path)
			}
			w.Header().Set("Content-Type", "text/vcard")
			w.Header().Set("ETag", `"confirmed"`)
			fmt.Fprint(w, original)
		case "PUT":
			puts++
			w.WriteHeader(412)
		default:
			t.Error(r.Method)
			w.WriteHeader(405)
		}
	}))
	defer srv.Close()
	sub, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: srv.URL + "/", Username: "garden", Password: "synthetic", SyncWay: SyncWayPush, AddressBookPath: "/people/"})
	checkDavPublication(t, err)
	checkDavPublication(t, db.Model(&models.Contact{}).Where("id=?", id).UpdateColumn("distant_uuid", uid).Error)
	state := models.ContactSubscriptionState{ContactID: id, AddressBookSubscriptionID: sub.ID, DistantURI: path, DistantEtag: "old", PushRequested: true, CardDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(original)))}
	checkDavPublication(t, db.Create(&state).Error)
	for range 2 {
		_, err = syncer.SyncSubscription(t.Context(), sub.ID, vault)
		checkDavPublication(t, err)
	}
	checkDavPublication(t, db.First(&state, state.ID).Error)
	t.Logf("%s prior=%q GET=%d PUT=%d tag=%s queued=%t", db.Dialector.Name(), original, gets, puts, state.DistantEtag, state.PushRequested)
	if gets != 1 || puts != 0 || state.DistantEtag != "confirmed" || state.CardDigest != "" || state.PushRequested {
		t.Fatal("wrong settlement for previously accepted UID")
	}
}

// A peer can spell out a default type. Only the corresponding export is
// evidence of acceptance, even when the UID bytes are identical.
func TestDavUIDReceiptTypes(t *testing.T) {
	const uid = "https://directory.example.org/people/A%2FB"
	card := func(version, key string) vcard.Card {
		t.Helper()
		wire := "BEGIN:VCARD\r\nVERSION:" + version + "\r\n" + key + ":" + uid + "\r\nFN:River\r\nBDAY:19920411\r\nEND:VCARD\r\n"
		c, err := vcard.NewDecoder(strings.NewReader(wire)).Decode()
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	text := davExportDigest(card("4.0", "UID;VALUE=text"))
	uri := davExportDigest(card("4.0", "UID"))
	for _, tc := range []struct {
		version, key            string
		matchesText, matchesURI bool
	}{
		{"4.0", "UID;VALUE=TeXt", true, false},
		{"4.0", "UID;VALUE=URI", false, true},
		{"4.0", "item7.UID;VALUE=TEXT", false, false},
		{"4.0", "UID;X-SOURCE=peer;VALUE=URI", false, false},
		{"3.0", "UID;VALUE=TEXT", true, false},
		{"3.0", "item7.UID", false, false},
	} {
		c := card(tc.version, tc.key)
		original := davCardDigest(c)
		if matchesDavCard(text, c) != tc.matchesText || matchesDavCard(uri, c) != tc.matchesURI || davCardDigest(c) != original {
			t.Errorf("incorrect receipt or modified input for %s %s", tc.version, tc.key)
		}
	}
}
