package services

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func TestDavMappingUpgradeDeletion(t *testing.T) {
	for _, tc := range []struct {
		name, stored, collection string
		way                      uint8
		legacy, distinct         bool
	}{
		{"mapped", "/books/Team A/", "/books/Team%20A/", SyncWayBoth, false, false},
		{"legacy", "/books/Team A/", "/books/Team%20A/", SyncWayBoth, true, false},
		{"pull", "/books/Team A/", "/books/Team%20A/", SyncWayPull, false, false},
		{"unicode", "/books/花/", "/books/%E8%8A%B1/", SyncWayBoth, false, false},
		{"barePercent", "/books/100%/", "/books/100%25/", SyncWayBoth, false, false},
		{"cachedPercent", "/books/100%/", "/books/100%25/", SyncWayBoth, true, false},
		{"legacyPercent", "/books/100%/", "/books/100%25/", SyncWayBoth, true, false},
		{"lowercase", "/books/花/", "/books/%e8%8a%b1/", SyncWayBoth, false, false},
		{"encodedBoth", "/books/%E8%8A%B1/", "/books/%e8%8a%b1/", SyncWayBoth, false, false},
		{"encodedPull", "/books/%E8%8A%B1/", "/books/%e8%8a%b1/", SyncWayPull, false, false},
		{"mixedLegacy", "/books/%e8%8A%b1/", "/books/%E8%8a%B1/", SyncWayBoth, true, false},
		{"mixedAbsolute", "/books/%e8%8A%b1/", "/books/%E8%8a%B1/", SyncWayBoth, false, false},
		{"mixedUnlink", "/books/%e8%8A%b1/", "/books/%E8%8a%B1/", SyncWayPull, false, false},
		{"unreserved", "/%62ooks/%74e%61m/", "/books/team/", SyncWayBoth, false, false},
		{"encodedSlash", "/books/a%2fb/", "/books/a%2Fb/", SyncWayBoth, false, false},
		{"literalCase", "/books/A%2fb/", "/books/a%2Fb/", SyncWayBoth, false, true},
		{"escapeCase", "/books/a%252fb/", "/books/a%252Fb/", SyncWayBoth, false, true},
		{"separator", "/books/a/b/", "/books/a%2Fb/", SyncWayBoth, false, true},
		{"literalEscape", "/books/a%2Fb/", "/books/a%252Fb/", SyncWayBoth, false, true},
		{"ambiguousSlash", "/books/Team A%2Fb/", "/books/Team%20A/b/", SyncWayBoth, false, true},
		{"ambiguousEscape", "/books/Team A%2Fb/", "/books/Team%20A%252Fb/", SyncWayBoth, false, true},
		{"ambiguousSpace", "/books/Team%20A/", "/books/Team%2520A/", SyncWayBoth, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pull, books, cards, vault, user, _ := setupDavSyncTest(t)
			db := pull.db
			id := createPublishedBirthday(t, db, vault, user)
			const file = "person.vcf"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "REPORT" || r.RequestURI != tc.collection {
					t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
					w.WriteHeader(400)
					return
				}
				body, _ := io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(207)
				fmt.Fprint(w, `<multistatus xmlns="DAV:">`)
				if strings.Contains(string(body), ">prior<") {
					fmt.Fprintf(w, `<response><href>%s%s</href><status>HTTP/1.1 404 Not Found</status></response>`, tc.collection, file)
				} else if !strings.Contains(string(body), ">next<") {
					t.Error("lost sync token")
				}
				fmt.Fprint(w, `<sync-token>next</sync-token></multistatus>`)
			}))
			defer server.Close()
			configured := tc.collection
			if tc.name == "cachedPercent" {
				configured = tc.stored
			}
			book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: server.URL + "/entry/", Username: "calendar", Password: "synthetic", AddressBookPath: configured, SyncWay: tc.way})
			checkDavPublication(t, err)
			checkDavPublication(t, db.Model(&models.AddressBookSubscription{}).Where("id=?", book.ID).Update("distant_sync_token", "prior").Error)
			href := tc.stored + file
			checkDavPublication(t, db.Model(&models.Contact{}).Where("id=?", id).Updates(map[string]any{"distant_uri": href, "distant_etag": "spring"}).Error)
			if tc.name == "mixedAbsolute" {
				href = server.URL + href
			}
			if tc.name == "mixedUnlink" {
				href = tc.collection + file
			}
			if !tc.legacy {
				checkDavPublication(t, db.Create(&models.ContactSubscriptionState{ContactID: id, AddressBookSubscriptionID: book.ID, DistantURI: href, DistantEtag: "spring"}).Error)
			}
			deleting := tc.way == SyncWayBoth && !tc.distinct
			interrupt := deleting || tc.name == "mixedUnlink"
			interrupted := false
			checkDavPublication(t, db.Callback().Delete().After("gorm:delete").Register("mapping:interrupt", func(tx *gorm.DB) {
				if tx.Statement.Table == "contacts" && !interrupted && deleting {
					interrupted = true
					tx.AddError(errors.New("interrupt upgraded contact deletion"))
				}
			}))
			checkDavPublication(t, db.Callback().Create().After("gorm:create").Register("mapping:interrupt-unlink", func(tx *gorm.DB) {
				if log, ok := tx.Statement.Dest.(*models.DavSyncLog); ok && log.Action == "unlinked" && !interrupted && tc.name == "mixedUnlink" {
					interrupted = true
					tx.AddError(errors.New("interrupt unlink receipt"))
				}
			}))
			for attempt := range 3 {
				result, err := NewDavSyncService(db, books, cards).SyncSubscription(t.Context(), book.ID, vault)
				checkDavPublication(t, err)
				var saved models.AddressBookSubscription
				checkDavPublication(t, db.First(&saved, "id=?", book.ID).Error)
				token := ptrToStr(saved.DistantSyncToken)
				t.Logf("attempt=%d token=%s deleted=%d skipped=%d errors=%d", attempt, token, result.Deleted, result.Skipped, result.Errors)
				failed := interrupt && attempt == 0
				if failed != (token == "prior") || !failed && token != "next" || failed != (result.Errors == 1) || (deleting && attempt == 1) != (result.Deleted == 1) || result.Errors > 1 || result.Deleted > 1 || interrupted != interrupt {
					t.Fatalf("unexpected upgrade outcome %+v", result)
				}
				var contacts []models.Contact
				checkDavPublication(t, db.Where("id=?", id).Find(&contacts).Error)
				if deleting && !failed {
					if len(contacts) != 0 {
						t.Fatal("deleted contact remains")
					}
				} else if len(contacts) != 1 || (contacts[0].DistantURI != nil) != (tc.distinct || failed) {
					t.Fatal("incorrect local owner")
				}
				if tc.way == SyncWayPull {
					var receipts int64
					checkDavPublication(t, db.Model(&models.DavSyncLog{}).Where("address_book_subscription_id = ? AND action = ?", book.ID, "unlinked").Count(&receipts).Error)
					if failed && receipts != 0 || !failed && (receipts != 1 || contacts[0].DistantEtag != nil) {
						t.Fatalf("incorrect unlink count %d or retained etag", receipts)
					}
				}
				var mappings int64
				checkDavPublication(t, db.Model(&models.ContactSubscriptionState{}).Where("contact_id=?", id).Count(&mappings).Error)
				if (mappings == 1) != (!tc.legacy && (tc.distinct || failed)) || mappings > 1 {
					t.Fatalf("wrong remaining mappings %d", mappings)
				}
			}
		})
	}
}

func TestDavMappingUpgradeOwnership(t *testing.T) {
	const origin = "https://dav.example"
	const book = "/books/Team%20A/"
	sub := &models.AddressBookSubscription{URI: origin + "/entry/?view=team/blue", AddressBookPath: book}
	const legacy = "/books/Team A/person%2F.vcf"
	for _, href := range []string{book + "person%2F.vcf", origin + book + "person%252F.vcf"} {
		if !sameDavObjectURI(sub, legacy, href) || !sameDavObjectURI(sub, href, legacy) {
			t.Errorf("lost ownership of %s", href)
		}
	}
	for _, href := range []string{origin + book + "person%2F.vcf", "https://elsewhere.invalid" + book + "person%252F.vcf", origin + book + "person%252F.vcf?view=team"} {
		if sameDavObjectURI(sub, legacy, href) || sameDavObjectURI(sub, href, legacy) {
			t.Errorf("claimed distinct %s", href)
		}
	}
	state := models.ContactSubscriptionState{PendingCreate: true, DistantURI: origin + "/entry/new.vcf?view=team/blue"}
	if !provisionalDavReservation(sub, state) {
		t.Error("provisional target not released after discovery")
	}
	state.CardDigest = "staged"
	if provisionalDavReservation(sub, state) {
		t.Error("lost an uncertain creation")
	}
}

func TestDavEncodedResourceIdentity(t *testing.T) {
	const origin = "https://dav.example"
	sub := &models.AddressBookSubscription{URI: origin + "/entry/"}
	for _, pair := range [][2]string{
		{"/books/%E8%8a%b1/person.vcf", "/books/%e8%8A%B1/person.vcf"},
		{"/books/a%2Fb/%2F.vcf", origin + "/%62ooks/a%2fb/%252F.vcf"},
		{origin + "/books/a%2Fb/x%2Fy.vcf?view=blue", origin + "/books/a%2fb/x%2fy.vcf?view=blue"},
	} {
		if !sameDavObjectURI(sub, pair[0], pair[1]) || !sameDavObjectURI(sub, pair[1], pair[0]) {
			t.Errorf("lost equivalent spelling %q", pair)
		}
	}
	for _, different := range []string{
		"/books/a/b/%2F.vcf", "/books/a%252Fb/%2F.vcf", "/books/a%2Fb/%2f.vcf",
		origin + "/books/a%2Fb/%2F.vcf", origin + "/books/a%2Fb/%252F.vcf?view=blue",
		"https://other.invalid/books/a%2Fb/%252F.vcf",
	} {
		if sameDavObjectURI(sub, "/books/a%2fb/%2F.vcf", different) {
			t.Errorf("claimed distinct resource %q", different)
		}
	}
}
