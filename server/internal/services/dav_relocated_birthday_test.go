package services

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

// The original worker is still awaiting a response while another worker
// recovers the publication at a new href. Only the remote's accepted writes
// establish what actually happened.
func TestDavRelocatedBirthdayTakeover(t *testing.T) {
	t.Run("photo", func(t *testing.T) { testRelocatedBirthday(t, "photo") })
	t.Run("pronunciation", func(t *testing.T) { testRelocatedBirthday(t, "pronunciation") })
	t.Run("recording", func(t *testing.T) { testRelocatedBirthday(t, "recording") })
}
func testRelocatedBirthday(t *testing.T, source string) {
	for _, move := range []bool{false, true} {
		for _, independent := range []bool{false, true} {
			t.Run(fmt.Sprintf("move_%t/independent_%t", move, independent), func(t *testing.T) {
				pull, books, cards, vault, user, account := setupDavSyncTest(t)
				db := pull.db
				var id, peer string
				if source != "photo" {
					input := "BEGIN:VCARD\r\nVERSION:2.1\r\nFN:Hana Sato\r\nN:Sato;Hana;;;\r\nSOUND;X-IRMC-N:SATO;HANA;;;\r\nBDAY:19920409\r\nEND:VCARD\r\n"
					count := 1
					if source == "recording" {
						input = strings.Replace(input, "SOUND;X-IRMC-N:SATO;HANA;;;", "SOUND;TYPE=PCM;VALUE=CID:<voice.part.\r\n token@example.org>", 1) + "BEGIN:VCARD\r\nVERSION:2.1\r\nFN:Lee Smith\r\nN:Smith;Lee;;;\r\nBDAY:20050810\r\nEND:VCARD\r\n"
						count++
						t.Logf("input %q", input)
					}
					imported, err := cards.ImportVCard(vault, user, strings.NewReader(input))
					checkDavPublication(t, err)
					if len(imported.Contacts) != count || imported.Contacts[0].FirstName != "Hana" {
						t.Fatal("missing pronunciation card", imported)
					}
					id = imported.Contacts[0].ID
					if count == 2 {
						peer = imported.Contacts[1].ID
					}
					var initial models.ContactImportantDate
					checkDavPublication(t, db.First(&initial, "contact_id=?", id).Error)
					if *initial.Day != 9 || *initial.Month != 4 || *initial.Year != 1992 {
						t.Fatal("incorrect imported birthday", initial)
					}
				} else {
					id = createPublishedBirthday(t, db, vault, user)
				}
				editPublishedBirthday(t, db, id, vault, 10)
				const assigned = "/people/assigned.vcf"
				original := "/people/" + id + ".vcf"
				accepted, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
				finish := sync.OnceFunc(func() { close(release); <-done })
				var mu sync.Mutex
				var attempts, writes []string
				var stored string
				damaged := true
				reports, destinationAttempts := 0, 0
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					data, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
						return
					}
					mu.Lock()
					hold := false
					defer func() {
						mu.Unlock()
						if hold {
							<-release
							if source == "recording" {
								w.Header().Set("ETag", `"stale"`)
								w.WriteHeader(201)
							} else {
								w.WriteHeader(502)
							}
						}
					}()
					match := r.Header.Get("If-Match")
					attempts = append(attempts, r.Method+" "+r.URL.Path+" "+r.Header.Get("If-None-Match")+match)
					switch {
					case r.Method == "PUT" && r.URL.Path == original && len(writes) == 0:
						if r.Header.Get("If-None-Match") != "*" || !strings.Contains(string(data), "BDAY:1992-04-10") || !strings.Contains(string(data), "UID:"+id) {
							t.Error("bad initial creation")
						}
						stored = string(data)
						writes = append(writes, "create")
						hold = true
						close(accepted)
						return
					case r.Method == "PUT" && r.URL.Path == "/orchard/"+id+".vcf":
						destinationAttempts++
						if !move || r.Header.Get("If-None-Match") != "*" || match != "" || !strings.Contains(string(data), "BDAY:1992-04-11") {
							t.Error("unsafe destination overwrite")
						}
						w.WriteHeader(412)
						return
					case r.Method == "GET" && r.URL.Path == original:
						w.Header().Set("ETag", `"occupied"`)
						w.Header().Set("Content-Type", "text/vcard")
						fmt.Fprint(w, "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:another\r\nFN:Other\r\nBDAY:19990102\r\nEND:VCARD\r\n")
						return
					case r.Method == "REPORT" && r.URL.Path == "/people/":
						reports++
						if !strings.Contains(string(data), id) || !strings.Contains(string(data), "UID") {
							t.Error("expected UID lookup", string(data))
						}
						tag, body := "initial", stored
						if damaged && source == "recording" {
							body = strings.Replace(body, "END:VCARD", "KEY;VALUE=uri:cid:%40example.org\r\nEND:VCARD", 1)
							t.Logf("REPORT %s %q", assigned, body)
						} else if damaged && source == "pronunciation" {
							body = strings.Replace(body, "VERSION:4.0", "VERSION:3.0", 1)
							body = strings.Replace(body, "END:VCARD", "SOUND;TYPE=X-IRMC-N;VALUE=binary:cid:voice@example.org\r\nEND:VCARD", 1)
							t.Logf("UID query at %s: %q", assigned, body)
						} else if damaged {
							body = strings.Replace(body, "END:VCARD", "PHOTO:data:image/png;base64,QUJ=REU=\r\nEND:VCARD", 1)
						} else if independent {
							tag = "independent"
						}
						w.Header().Set("Content-Type", "application/xml")
						w.WriteHeader(207)
						fmt.Fprintf(w, `<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav"><d:response><d:href>%s</d:href><d:propstat><d:prop><d:getetag>"%s"</d:getetag><c:address-data>%s</c:address-data></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`, assigned, tag, body)
						return
					case r.URL.Path == assigned && !damaged && !independent && match == `"initial"` && len(writes) == 1:
						if move && r.Method == "DELETE" {
							writes = append(writes, "withdraw")
							stored = ""
							w.WriteHeader(204)
							return
						}
						if !move && r.Method == "PUT" {
							card, e := vcard.NewDecoder(strings.NewReader(string(data))).Decode()
							if e != nil || card.Value("UID") != id || card.Value("BDAY") != "1992-04-11" {
								t.Error("bad replacement", e, card)
							}
							stored = string(data)
							writes = append(writes, "update")
							w.Header().Set("ETag", `"latest"`)
							w.WriteHeader(204)
							return
						}
					}
					t.Error("unsafe request", attempts)
					w.WriteHeader(412)
				}))
				defer srv.Close()
				book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: srv.URL + "/", Username: "garden", Password: "synthetic", SyncWay: SyncWayPush, AddressBookPath: "/people/"})
				checkDavPublication(t, err)
				states := func() []models.ContactSubscriptionState {
					var rows []models.ContactSubscriptionState
					checkDavPublication(t, db.Find(&rows, "contact_id=? AND address_book_subscription_id=?", id, book.ID).Error)
					return rows
				}
				go func() { defer close(done); NewDavPushService(db, books, cards).PushContactChange(id, vault) }()
				defer finish()
				select {
				case <-accepted:
				case <-done:
					t.Fatal("create did not reach server")
				case <-time.After(5 * time.Second):
					t.Fatal("missing create")
				}
				rows := states()
				if len(rows) != 1 || rows[0].PushAttemptID == "" || !rows[0].PendingCreate || rows[0].PushLeaseUntil == nil {
					t.Fatal("missing pending attempt", rows)
				}
				first := rows[0]
				editPublishedBirthday(t, db, id, vault, 11)
				worker := NewDavPushService(db, books, cards)
				worker.PushContactChange(id, vault)
				owner := vault
				if move {
					target, err := NewVaultService(db).CreateVault(account, user, dto.CreateVaultRequest{Name: "Second book"}, "en")
					checkDavPublication(t, err)
					owner = target.ID
					_, err = books.Create(owner, user, dto.CreateDavSubscriptionRequest{URI: srv.URL + "/", Username: "garden", Password: "synthetic", SyncWay: SyncWayPush, AddressBookPath: "/orchard/"})
					checkDavPublication(t, err)
					mover := NewContactMoveService(db)
					mover.SetDavPushService(worker)
					_, err = mover.Move(id, vault, target.ID, user)
					checkDavPublication(t, err)
				}
				checkDavPublication(t, db.Model(&first).UpdateColumn("push_lease_until", time.Now().UTC().Add(-time.Minute)).Error)
				scan := func() { checkDavPublication(t, NewDavSyncService(db, books, cards).SyncAllDue(t.Context())) }
				scan()
				rows = states()
				mu.Lock()
				t.Logf("damaged reports=%d attempts=%v writes=%v old=%s pending=%+v", reports, attempts, writes, first.PushAttemptID, rows)
				// Taking over fences the old worker by retiring its attempt ID.
				// The pending digest still identifies what the server may have accepted.
				if reports != 1 || len(writes) != 1 || len(rows) != 1 || rows[0].DistantEtag != "" || rows[0].CardDigest != first.CardDigest || rows[0].PushAttemptID != "" || rows[0].PushLeaseUntil != nil || rows[0].ScheduledAttempts != 1 || !rows[0].PendingCreate || rows[0].DistantURI != original || rows[0].ID != first.ID || (rows[0].RetiringUID != nil) != move || !move && !rows[0].PushRequested {
					t.Error("damaged revision authorized settlement or lost intent")
				}
				damaged = false
				if independent {
					stored = strings.Replace(stored, "1992-04-10", "1994-06-03", 1)
				}
				mu.Unlock()
				if independent {
					finish()
				}
				scan()
				finish()
				for range 3 {
					scan()
				}
				rows = states()
				var contact models.Contact
				var reminder models.ContactReminder
				var date models.ContactImportantDate
				if peer != "" {
					var second models.Contact
					checkDavPublication(t, db.First(&second, "id=?", peer).Error)
					var other []models.ContactImportantDate
					checkDavPublication(t, db.Find(&other, "contact_id=?", peer).Error)
					if second.VaultID != vault || *second.FirstName != "Lee" || len(other) != 1 || *other[0].Day != 10 || *other[0].Month != 8 || *other[0].Year != 2005 {
						t.Fatal("peer changed", other)
					}
					var count int64
					checkDavPublication(t, db.Model(&models.Contact{}).Count(&count).Error)
					if count != 2 {
						t.Fatal("imported occupant", count)
					}
				}
				var pending []models.ContactReminderScheduled
				checkDavPublication(t, db.First(&contact, "id=?", id).Error)
				checkDavPublication(t, db.First(&date, "contact_id=?", id).Error)
				checkDavPublication(t, db.First(&reminder, "important_date_id=?", date.ID).Error)
				checkDavPublication(t, db.Find(&pending, "contact_reminder_id=? AND triggered_at IS NULL", reminder.ID).Error)
				mu.Lock()
				defer mu.Unlock()
				t.Logf("%s requests=%v accepted=%v state=%+v date=%d reminder=%d pending=%v", db.Dialector.Name(), attempts, writes, rows, *date.Day, *reminder.Day, pending)
				if contact.VaultID != owner || *date.Day != 11 || *reminder.Day != 11 || len(pending) != 1 || pending[0].ScheduledAt.Day() != 11 || pending[0].ScheduledAt.Month() != 4 {
					t.Error("local schedule changed")
				}
				if move && destinationAttempts != 1 {
					t.Error("expected a single conditional creation at destination")
				}
				if move && len(rows) != 0 {
					t.Error("withdrawal not settled")
				}
				if independent {
					if len(writes) != 1 || !strings.Contains(stored, "1994-06-03") || len(rows) > 0 && (rows[0].PushRequested || rows[0].DistantEtag == "independent") {
						t.Error("independent revision claimed or retrying")
					}
				} else if move {
					if strings.Join(writes, ",") != "create,withdraw" || stored != "" {
						t.Error("lost or duplicated withdrawal")
					}
				} else if strings.Join(writes, ",") != "create,update" || len(rows) != 1 || rows[0].DistantEtag != "latest" || !strings.HasSuffix(rows[0].DistantURI, assigned) || rows[0].PushRequested || rows[0].PendingCreate {
					t.Error("lost or duplicated edit")
				}
			})
		}
	}
}
