package services

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

func TestDavBirthdayContactKindReceipt(t *testing.T) {
	for _, v := range []struct{ label, kind string }{
		{"literal_pref", "zeta,pref"},
		{"words", "office direct"},
		{"embedded_quotes", `office "direct"`},
		{"semicolon", "office;direct"},
		{"comma", "office,direct"},
		{"delimited", `"office direct"`},
		{"colon", "office:direct"},
	} {
		t.Run(v.label, func(t *testing.T) {
			pull, books, cards, vault, user, account := setupDavSyncTest(t)
			db := pull.db
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			const seed = "BEGIN:VCARD\r\nVERSION:4.0\r\nUID;VALUE=text:River\r\nFN:River\r\nN:;River;;;\r\nBDAY:19920409\r\nEND:VCARD\r\n"
			var mu sync.Mutex
			var methods []string
			var body string
			writes := 0
			snapshot := func() (int, string, []string) {
				mu.Lock()
				defer mu.Unlock()
				return writes, body, slices.Clone(methods)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.Method == "REPORT" && body == "" {
					writeDavAddressResults(w, davAddressResult("/people/first.vcf", `"base"`, seed))
					return
				}
				tag := r.Header.Get("If-Match")
				methods = append(methods, r.Method+" "+r.URL.Path+" "+tag)
				if r.URL.Path != "/people/first.vcf" {
					w.WriteHeader(404)
					return
				}
				if r.Method == "PUT" {
					if (writes == 0 && tag == `"base"`) || (writes == 1 && tag == `"accepted"`) {
						b, e := io.ReadAll(r.Body)
						if e != nil {
							t.Error(e)
							w.WriteHeader(400)
							return
						}
						body = string(b)
						writes++
						if writes == 1 {
							w.WriteHeader(502)
							return
						}
						w.Header().Set("ETag", "\"latest\"")
						w.WriteHeader(204)
						return
					}
					w.WriteHeader(412)
					return
				}
				if r.Method == "GET" {
					w.Header().Set("Content-Type", "text/vcard")
					w.Header().Set("ETag", "\"accepted\"")
					if writes == 2 {
						w.Header().Set("ETag", "\"latest\"")
					}
					fmt.Fprint(w, body)
					return
				}
				t.Error("unexpected method")
				w.WriteHeader(400)
			}))
			defer srv.Close()
			book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: srv.URL + "/", Username: "garden", Password: "synthetic", SyncWay: SyncWayPull, AddressBookPath: "/people/"})
			must(err)
			_, err = pull.SyncSubscription(t.Context(), book.ID, vault)
			must(err)
			var person models.Contact
			must(db.First(&person, "vault_id=?", vault).Error)
			var typ models.ContactInformationType
			must(db.First(&typ, "account_id=? AND type=?", account, "phone").Error)
			info := NewContactInformationService(db)
			row, err := info.Create(person.ID, vault, dto.CreateContactInformationRequest{TypeID: typ.ID, Data: "+15550100", Kind: "work"})
			must(err)
			_, err = info.Update(row.ID, person.ID, vault, dto.UpdateContactInformationRequest{TypeID: typ.ID, Data: "+15550100", Kind: v.kind, Pref: new(false)})
			must(err)
			must(db.Model(&models.AddressBookSubscription{}).Where("id=?", book.ID).Update("sync_way", SyncWayPush).Error)
			edit := func(day int) {
				var d models.ContactImportantDate
				must(db.First(&d, "contact_id=?", person.ID).Error)
				pub := NewDavPushService(db, books, cards)
				editor := NewImportantDateService(db)
				editor.SetDavPushService(pub)
				// Inspect the committed intent before the asynchronous publisher can run.
				release := pub.operationLocks.lock(person.ID)
				_, err := editor.Update(d.ID, person.ID, vault, dto.UpdateImportantDateRequest{Label: d.Label, ContactImportantDateTypeID: d.ContactImportantDateTypeID, DatePrecision: "full", CalendarType: "gregorian", Year: d.Year, Month: d.Month, Day: &day, RemindMe: new(true)})
				if err != nil {
					release()
					t.Fatal(err)
				}
				waitForContactDAVLockReferences(t, &pub.operationLocks, person.ID, 2)
				var queued models.ContactSubscriptionState
				err = db.First(&queued, "contact_id=?", person.ID).Error
				release()
				waitForContactDAVLockRemoval(t, &pub.operationLocks, person.ID)
				must(err)
				if !queued.PushRequested {
					t.Fatal("missing durable request", day)
				}
			}
			edit(11)
			accepted, remote, requests := snapshot()
			if accepted != 1 || !strings.Contains(remote, "BDAY:1992-04-11") || !strings.Contains(remote, "TEL;") {
				t.Fatalf("setup failed %v %s", requests, remote)
			}
			var lost models.ContactSubscriptionState
			must(db.First(&lost, "contact_id=?", person.ID).Error)
			t.Logf("kind=%q accepted 11 returned 502 body=%q pending=%t", v.kind, remote, lost.PushRequested)
			if !lost.PushRequested || lost.CardDigest == "" || lost.PushAttemptID != "" || lost.PushLeaseUntil != nil || lost.DistantEtag != "base" {
				t.Fatal(lost)
			}
			parsed, e := vcard.NewDecoder(strings.NewReader(remote)).Decode()
			if e != nil || parsed.Get("TEL") == nil || !slices.Equal(parsed.Get("TEL").Params["TYPE"], []string{v.kind}) {
				t.Errorf("cannot recover single phone type %q: %v", v.kind, e)
			}
			edit(12)
			must(db.Model(&models.AddressBookSubscription{}).Where("id=?", book.ID).Update("last_synchronized_at", nil).Error)
			for range 4 {
				must(NewDavSyncService(db, books, cards).SyncAllDue(t.Context()))
			}
			var d models.ContactImportantDate
			var rem models.ContactReminder
			var pending []models.ContactReminderScheduled
			must(db.First(&d, "contact_id=?", person.ID).Error)
			must(db.First(&rem, "important_date_id=?", d.ID).Error)
			must(db.Find(&pending, "contact_reminder_id=? AND triggered_at IS NULL", rem.ID).Error)
			var state models.ContactSubscriptionState
			must(db.First(&state, "contact_id=?", person.ID).Error)
			accepted, remote, requests = snapshot()
			t.Logf("requests=%q accepted=%d local=%d reminder=%d pending=%+v tag=%s requested=%t remote12=%t", requests, accepted, *d.Day, *rem.Day, pending, state.DistantEtag, state.PushRequested, strings.Contains(remote, "BDAY:1992-04-12"))
			want := []string{`PUT /people/first.vcf "base"`, "GET /people/first.vcf ", `PUT /people/first.vcf "accepted"`}
			if *d.Day != 12 || *rem.Day != 12 || len(pending) != 1 || accepted != 2 || !strings.Contains(remote, "BDAY:1992-04-12") || !slices.Equal(requests, want) || state.PushRequested || state.PushAttemptID != "" || state.DistantEtag != "latest" {
				t.Fatal("birthday edit did not converge to day 12")
			}
			scheduled := pending[0].ScheduledAt.UTC()
			if scheduled.Format("01-02 15:04:05") != "04-12 09:00:00" || ptrToStr(pending[0].StartDate) != scheduled.Format("2006-01-02") {
				t.Fatal("unexpected notification", scheduled, ptrToStr(pending[0].StartDate))
			}
		})
	}
}
