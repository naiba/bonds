package services

import (
	"context"
	"fmt"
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

func TestDavRecoveredCalendarRevision(t *testing.T) {
	for _, existing := range []bool{false, true} {
		for _, withdraw := range []bool{false, true} {
			for _, mode := range []string{"gregorian", "report_gregorian", "anniversary-default", "report_anniversary-default", "explicit-default", "anniversary", "report_anniversary", "changed-calendar", "changed-note", "changed-kind", "changed-group", "changed-day", "changed-precision", "changed-duplicate", "changed-anniversary-param", "report_changed-calendar"} {
				independent := strings.Contains(mode, "changed-")
				lookup := strings.HasPrefix(mode, "report_")
				t.Run(fmt.Sprintf("existing_%t/withdraw_%t/%s", existing, withdraw, mode), func(t *testing.T) {
					pull, books, cards, vault, user, account := setupDavSyncTest(t)
					db := pull.db
					check := func(err error) {
						t.Helper()
						if err != nil {
							t.Fatal(err)
						}
					}
					c, err := NewContactService(db).CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Cedar"})
					check(err)
					var birth models.ContactImportantDateType
					check(db.First(&birth, "vault_id=? AND internal_type=?", vault, "birthdate").Error)
					dates := NewImportantDateService(db)
					_, err = dates.Create(c.ID, vault, dto.CreateImportantDateRequest{Label: "Anniversary", Year: new(2010), Month: new(5), Day: new(14), CalendarType: "gregorian", DatePrecision: "full", RemindMe: new(false)})
					check(err)
					var mu sync.Mutex
					var remote vcard.Card
					var deletes int
					var methods, writes []string
					seen := make(chan bool, 32)
					clean := func(s string) string { return strings.ReplaceAll(s, "-", "") }
					version := func() string { return fmt.Sprintf("\"date%s\"", clean(remote.Value("BDAY"))) }
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						mu.Lock()
						defer mu.Unlock()
						defer func() { seen <- true }()
						if lookup && r.Method == "REPORT" && r.URL.Path == "/people/" {
							methods = append(methods, "REPORT")
							w.Header().Set("Content-Type", "application/xml")
							w.WriteHeader(207)
							fmt.Fprintf(w, `<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav"><d:response><d:href>/people/%s.vcf</d:href><d:propstat><d:prop><d:getetag>%s</d:getetag><c:address-data>`, c.ID, version())
							checkErr := vcard.NewEncoder(w).Encode(remote)
							if checkErr != nil {
								t.Error(checkErr)
							}
							fmt.Fprint(w, `</c:address-data></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`)
							return
						}
						if r.URL.Path != "/people/"+c.ID+".vcf" {
							t.Error("wrong path")
							w.WriteHeader(404)
							return
						}
						methods = append(methods, r.Method+"("+r.Header.Get("If-None-Match")+":"+r.Header.Get("If-Match")+")")
						switch r.Method {
						case "DELETE":
							if remote == nil || r.Header.Get("If-Match") != version() {
								w.WriteHeader(412)
								return
							}
							deletes++
							remote = nil
							w.WriteHeader(204)
						case "GET":
							if lookup {
								w.WriteHeader(404)
								return
							}
							if remote == nil {
								t.Error("unexpected missing card")
								w.WriteHeader(404)
								return
							}
							w.Header().Set("Content-Type", "text/vcard; charset=utf-8")
							w.Header().Set("ETag", version())
							var payload strings.Builder
							if err := vcard.NewEncoder(&payload).Encode(remote); err != nil {
								t.Error(err)
							}
							for _, line := range strings.Split(payload.String(), "\r\n") {
								if strings.HasPrefix(line, "BDAY") {
									t.Logf("readback %q", line)
								}
							}
							if _, err := w.Write([]byte(payload.String())); err != nil {
								t.Error(err)
							}
						case "PUT":
							card, err := vcard.NewDecoder(r.Body).Decode()
							if err != nil || card.Value("UID") != c.ID || clean(card.Value("ANNIVERSARY")) != "20100514" {
								t.Error("wrong payload")
								w.WriteHeader(400)
								return
							}
							day := clean(card.Value("BDAY"))
							if remote == nil && r.Header.Get("If-None-Match") != "*" || remote != nil && r.Header.Get("If-Match") != version() {
								t.Error("incorrect condition")
								w.WriteHeader(412)
								return
							}
							created := remote == nil
							remote = card
							writes = append(writes, day)
							if day == "19920411" {
								t.Logf("received original days %q, %q", remote.Value("BDAY"), remote.Value("ANNIVERSARY"))
								field := remote.Get("BDAY")
								field.Value = day
								switch mode {
								case "gregorian", "report_gregorian":
									field.Value = "1992-04-11"
									field.Params = vcard.Params{"CALSCALE": {"Gregorian"}, "VALUE": {"date-and-or-time"}}
								case "anniversary-default", "report_anniversary-default":
									remote.Get("ANNIVERSARY").Value = "20100514"
									remote.Get("ANNIVERSARY").Params = vcard.Params{"CALSCALE": {"gregorian"}}
								case "explicit-default":
									field.Params = vcard.Params{"VALUE": {"date-and-or-time"}}
								case "anniversary", "report_anniversary":
									remote.Get("ANNIVERSARY").Value = "20100514"
								case "changed-day":
									remote.Get("ANNIVERSARY").Value = "20100515"
								case "changed-anniversary-param":
									remote.Get("ANNIVERSARY").Params = vcard.Params{"LANGUAGE": {"en"}}
								case "changed-duplicate":
									remote["BDAY"] = append(remote["BDAY"], &vcard.Field{Value: day})
								case "changed-precision":
									field.Value = "--0411"
								case "changed-group":
									field.Group = "family"
								case "changed-calendar", "report_changed-calendar":
									field.Params = vcard.Params{"CALSCALE": {"x-lunar"}}
								case "changed-note":
									field.Params = vcard.Params{"X-BIRTHPLACE": {"North"}}
								case "changed-kind":
									field.Params = vcard.Params{"VALUE": {"text"}, "LANGUAGE": {"en"}}
								}
								t.Logf("independent server revision BDAY %s params %v", field.Value, field.Params)
								// The upstream committed this revision before a gateway lost the reply.
								w.WriteHeader(502)
								return
							}
							w.Header().Set("ETag", version())
							if created {
								w.WriteHeader(201)
							} else {
								w.WriteHeader(204)
							}
						default:
							t.Error("unexpected method")
							w.WriteHeader(400)
						}
					}))
					defer srv.Close()
					book, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: srv.URL + "/", Username: "calendar", Password: "synthetic", SyncWay: SyncWayPush, AddressBookPath: "/people/"})
					check(err)
					push := NewDavPushService(db, books, cards)
					dates.SetDavPushService(push)
					wait := func() {
						t.Helper()
						select {
						case <-seen:
						case <-time.After(5 * time.Second):
							t.Fatal("missing GET or PUT")
						}
						push.operationLocks.lock(c.ID)()
						for len(seen) > 0 {
							<-seen
						}
					}
					day := 11
					if existing {
						day = 10
					}
					d, err := dates.Create(c.ID, vault, dto.CreateImportantDateRequest{ContactImportantDateTypeID: &birth.ID, Label: "Birthday", CalendarType: "gregorian", DatePrecision: "full", Year: new(1992), Month: new(4), Day: &day, RemindMe: new(true)})
					check(err)
					wait()
					update := func(next int) {
						_, err := dates.Update(d.ID, c.ID, vault, dto.UpdateImportantDateRequest{ContactImportantDateTypeID: &birth.ID, Label: "Birthday", CalendarType: "gregorian", DatePrecision: "full", Year: new(1992), Month: new(4), Day: &next, RemindMe: new(true)})
						check(err)
						wait()
					}
					if existing {
						update(11)
					}
					wantDay := 12
					if withdraw {
						wantDay = 11
						target, err := NewVaultService(db).CreateVault(account, user, dto.CreateVaultRequest{Name: "Destination"}, "en")
						check(err)
						move := NewContactMoveService(db)
						move.SetDavPushService(push)
						_, err = move.Move(c.ID, vault, target.ID, user)
						check(err)
						var owner models.Contact
						check(db.First(&owner, "id=?", c.ID).Error)
						if owner.VaultID != target.ID {
							t.Fatal("move not durable")
						}
					} else {
						update(12)
					}
					for range 4 {
						check(NewDavSyncService(db, books, cards).SyncAllDue(context.Background()))
					}
					_, err = pull.SyncSubscription(context.Background(), book.ID, vault)
					check(err)
					var local models.ContactImportantDate
					check(db.First(&local, d.ID).Error)
					var rem models.ContactReminder
					check(db.First(&rem, "important_date_id=?", d.ID).Error)
					var pending []models.ContactReminderScheduled
					check(db.Where("triggered_at IS NULL AND contact_reminder_id=?", rem.ID).Find(&pending).Error)
					var state []models.ContactSubscriptionState
					check(db.Where("address_book_subscription_id=?", book.ID).Find(&state).Error)
					var revision string
					if len(state) > 0 {
						revision = state[0].DistantEtag
					}
					mu.Lock()
					defer mu.Unlock()
					t.Logf("%s requests=%v accepted writes=%v remote=%s/%s mapping=%q local=%d reminder=%d pending=%d", db.Dialector.Name(), methods, writes, remote.Value("BDAY"), remote.Value("ANNIVERSARY"), revision, *local.Day, *rem.Day, len(pending))
					if *local.Day != wantDay || *rem.Day != wantDay || len(pending) != 1 {
						t.Error("local date or reminder lost")
					}
					want := "19920411"
					if existing {
						want = "19920410," + want
					}

					if !withdraw && !independent {
						want += ",19920412"
					}
					if strings.Join(writes, ",") != want {
						t.Errorf("wanted accepted writes %s", want)
					}
					if lookup && !strings.Contains(strings.Join(methods, ","), "REPORT") {
						t.Error("missing UID lookup")
					}
					if withdraw {
						t.Logf("deleted=%d mappings=%d remote retained=%t", deletes, len(state), remote != nil)
						if len(state) != 0 {
							t.Error("old mapping not removed")
						}
						if !independent && (deletes != 1 || remote != nil) {
							t.Error("equivalent revision not withdrawn")
						}
					} else if !independent && (len(state) != 1 || revision != "date19920412" || clean(remote.Value("BDAY")) != "19920412") {
						t.Error("new birthday not confirmed")
					}
					if independent && (remote == nil || deletes != 0 || revision == "date19920411") {
						t.Error("independent revision claimed or removed")
					}
				})
			}
		}
	}
}

func TestDavCalendarDigestPreservesSource(t *testing.T) {
	for _, key := range []string{vcard.FieldBirthday, vcard.FieldAnniversary} {
		field := &vcard.Field{Value: "1604-02-29", Params: vcard.Params{vcardParamAppleOmitYear: {"1604"}, "VALUE": {"DATE-AND-OR-TIME"}, "CALSCALE": {"GREGORIAN"}}}
		card := vcard.Card{key: {field}}
		digest := davCardDigest(card)
		if digest == "" || digest != davCardDigest(vcard.Card{key: {{Value: "--0229"}}}) ||
			field.Value != "1604-02-29" || field.Params.Get(vcardParamAppleOmitYear) != "1604" || field.Params.Get("VALUE") != "DATE-AND-OR-TIME" || field.Params.Get("CALSCALE") != "GREGORIAN" {
			t.Errorf("%s altered or lost marked leap day", key)
		}
		for _, other := range []*vcard.Field{
			{Value: "16040229"}, {Value: "--02-2-9"}, {Value: "16040229", Params: vcard.Params{vcardParamAppleOmitYear: {"1604", "1604"}}},
			{Value: "--0229", Params: vcard.Params{"CALSCALE": {"gregorian", "gregorian"}}}, {Value: "--0229", Group: "person"}, {Value: "--0229", Params: vcard.Params{"LANGUAGE": {"fr"}}},
		} {
			if digest == davCardDigest(vcard.Card{key: {other}}) {
				t.Errorf("%s independent date was collapsed: %+v", key, other)
			}
		}
	}
}
