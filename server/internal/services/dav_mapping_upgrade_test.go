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
		{"separator", "/books/a/b/", "/books/a%2Fb/", SyncWayBoth, false, true},
		{"literalEscape", "/books/a%2Fb/", "/books/a%252Fb/", SyncWayBoth, false, true},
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
			if !tc.legacy {
				checkDavPublication(t, db.Create(&models.ContactSubscriptionState{ContactID: id, AddressBookSubscriptionID: book.ID, DistantURI: href, DistantEtag: "spring"}).Error)
			}
			interrupt := tc.way == SyncWayBoth && !tc.distinct
			interrupted := false
			checkDavPublication(t, db.Callback().Delete().After("gorm:delete").Register("mapping:interrupt", func(tx *gorm.DB) {
				if tx.Statement.Table == "contacts" && !interrupted && interrupt {
					interrupted = true
					tx.AddError(errors.New("interrupt upgraded contact deletion"))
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
				if failed != (token == "prior") || !failed && token != "next" || failed != (result.Errors == 1) || (interrupt && attempt == 1) != (result.Deleted == 1) || result.Errors > 1 || result.Deleted > 1 || interrupted != interrupt {
					t.Fatalf("unexpected upgrade outcome %+v", result)
				}
				var contacts []models.Contact
				checkDavPublication(t, db.Where("id=?", id).Find(&contacts).Error)
				if interrupt && !failed {
					if len(contacts) != 0 {
						t.Fatal("deleted contact remains")
					}
				} else if len(contacts) != 1 || (contacts[0].DistantURI != nil) != (tc.distinct || failed) {
					t.Fatal("incorrect local owner")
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
