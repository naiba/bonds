package services

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

func TestDavBirthdayResourceReplacement(t *testing.T) {
	const goodPhoto = "PHOTO;ENCODING=b:QUJD\r\n REU="
	for _, tc := range []struct{ name, bad, good string }{
		{"rename", "item7.uId:willow", ""},
		{"photo", "PHOTO;ENCODING=b:QUJ=\r\n REU=", goodPhoto},
	} {
		t.Run(tc.name, func(t *testing.T) {
			syncer, books, _, vault, user, _ := setupDavSyncTest(t)
			db := books.db
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			contact, err := NewContactService(db).CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Cedar"})
			check(err)
			var birth models.ContactImportantDateType
			check(db.First(&birth, "vault_id=? AND internal_type=?", vault, "birthdate").Error)
			date, err := NewImportantDateService(db).Create(contact.ID, vault, dto.CreateImportantDateRequest{ContactImportantDateTypeID: &birth.ID, Label: "Birthday", DatePrecision: "full", CalendarType: "gregorian", Year: new(1992), Month: new(4), Day: new(11), RemindMe: new(true)})
			check(err)
			var original models.ContactReminder
			check(db.First(&original, "important_date_id=?", date.ID).Error)
			const path = "/people/cedar.vcf"
			destination, deleted := path, ""
			if tc.name == "rename" {
				destination = "/people/leaf.vcf"
				deleted = `<d:response><d:href>/people/cedar.vcf</d:href><d:status>HTTP/1.1 404 Not Found</d:status></d:response>`
			}
			properties := make(chan string, 3)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || r.Method != "REPORT" {
					t.Errorf("unexpected %s: %v", r.Method, err)
					w.WriteHeader(405)
					return
				}
				if strings.Contains(string(body), "sync-collection") {
					writeDavAddressResults(w, deleted+strings.Replace(davAddressResult(destination, `"new"`, ""), "<c:address-data></c:address-data>", "", 1)+"<d:sync-token>after</d:sync-token>")
					return
				}
				select {
				case property := <-properties:
					data := strings.Replace(cedarResource, "VERSION:4.0", "VERSION:3.0", 1)
					data = strings.Replace(data, "BDAY:19920411", property, 1)
					writeDavAddressResults(w, davAddressResult(destination, `"new"`, data))
				default:
					t.Error("unexpected extra read")
					w.WriteHeader(500)
				}
			}))
			defer srv.Close()
			sub, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: srv.URL + "/", Username: "garden", Password: "synthetic", SyncWay: SyncWayPull, AddressBookPath: "/people/"})
			check(err)
			check(db.Model(&models.Contact{}).Where("id=?", contact.ID).Updates(map[string]any{"distant_uuid": "cedar", "distant_uri": path, "distant_etag": "old"}).Error)
			check(upsertContactSubscriptionState(db, contact.ID, sub.ID, path, "old"))
			check(db.Model(&models.AddressBookSubscription{}).Where("id=?", sub.ID).Updates(map[string]any{"distant_sync_token": "before", "last_synchronized_at": time.Now().Add(time.Minute)}).Error)
			for i, property := range []string{tc.bad, tc.good, tc.good} {
				properties <- property
				result, err := syncer.SyncSubscription(t.Context(), sub.ID, vault)
				check(err)
				var dates []models.ContactImportantDate
				var reminders []models.ContactReminder
				var rows []models.ContactReminderScheduled
				var book models.AddressBookSubscription
				var state models.ContactSubscriptionState
				check(db.Find(&dates, "contact_id=?", contact.ID).Error)
				check(db.Find(&reminders, "contact_id=?", contact.ID).Error)
				check(db.Find(&rows, "triggered_at IS NULL").Error)
				check(db.First(&book, "id=?", sub.ID).Error)
				check(db.First(&state, "contact_id=?", contact.ID).Error)

				var n int64
				check(db.Model(&models.Contact{}).Count(&n).Error)
				t.Logf("%s step=%d property=%q token=%s path=%s accepted=%s rejected=%s contacts=%d dates=%d reminders=%d pending=%d result=%+v", db.Dialector.Name(), i, property, *book.DistantSyncToken, state.DistantURI, state.DistantEtag, state.RejectedEtag, n, len(dates), len(reminders), len(rows), result)
				if n != 1 || state.RejectedEtag != "" || state.PushRequested || result.Created+result.Deleted != 0 {
					t.Error("changed ownership or queued publication")
				}
				if i == 0 {
					if result.Errors == 0 || *book.DistantSyncToken != "before" || state.DistantURI != path || state.DistantEtag != "old" || len(dates) != 1 || dates[0].ID != date.ID || *dates[0].Day != 11 || len(reminders) != 1 || reminders[0].ID != original.ID || len(rows) != 1 || rows[0].ContactReminderID != original.ID || rows[0].ScheduledAt.Day() != 11 {
						t.Error("invalid revision changed birthday or delivery")
					}
				} else if result.Errors != 0 || *book.DistantSyncToken != "after" || state.DistantURI != destination || state.DistantEtag != "new" || len(dates)+len(reminders)+len(rows) != 0 || i == 2 && result.Updated != 0 {
					t.Fatal("legitimate omission or replay failed")
				}
			}
		})
	}
}
