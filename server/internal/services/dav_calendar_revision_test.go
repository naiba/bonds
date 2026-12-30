package services

import (
	"context"
	"crypto/sha256"
	"fmt"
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

func TestDavRecoveredCalendarRevision(t *testing.T) {
	for _, existing := range []bool{false, true} {
		for _, withdraw := range []bool{false, true} {
			for _, mode := range []string{
				"changed-version-charset", "report_changed-version-v3", "report_v3-relocated", "changed-birthday-charset", "report_changed-birthday-charset",
				"changed-uid", "report_changed-uid", "text-uid", "report_v3-text-uid",
				"damaged-author", "report_damaged-author",
				"damaged-directory", "report_damaged-directory", "changed-directory", "report_changed-directory",
				"damaged-map", "report_damaged-map", "damaged-calendar", "report_damaged-calendar", "damaged-references", "report_damaged-references", "confirm_damaged-references", "changed-public-key", "changed-body-note", "social", "damaged-declaration", "report_damaged-declaration", "damaged-header", "report_damaged-header", "confirm_damaged-header", "damaged-photo", "report_damaged-photo", "v3-email", "v3-preferred-email", "v3-internet-email", "v3-mixed-combined", "v3-legacy-mixed-combined", "confirm_v3-mixed-combined", "report_v3-mixed-combined", "v3-preferred-phone", "v3-combined",
				"report_v3-combined", "report_v3-relocated-combined", "confirm_v3-combined",
				"changed-v3-email", "changed-v3-phone",
				"changed-version-missing", "changed-version-duplicate", "report_changed-version-missing", "report_changed-version-duplicate",
				"changed-multiple-cards", "report_changed-multiple-cards",
				"changed-quoted", "report_changed-quoted",
				"changed-scale", "report_changed-scale", "changed-type", "report_changed-type",
				"damaged-uri", "report_damaged-uri", "damaged-property", "report_damaged-property", "damaged-encoding", "report_damaged-encoding",
				"changed-version-unsupported", "changed-version-group", "changed-version-parameter",
				"v3", "report_v3", "confirm_v3", "changed-v3-scale",
				"changed-v3-group", "changed-v3-invalid", "changed-v3-extension", "changed-v3-repeat",
				"changed-v3-language", "changed-v3-duplicate", "changed-v3-anniversary", "gregorian",
				"report_gregorian", "anniversary-default", "report_anniversary-default", "explicit-default",
				"anniversary", "report_anniversary", "changed-calendar", "changed-note",
				"changed-kind", "changed-group", "changed-day", "changed-precision",
				"changed-duplicate", "changed-anniversary-param", "report_changed-calendar",
			} {
				confirm := strings.HasPrefix(mode, "confirm_")
				textUID := strings.HasSuffix(mode, "text-uid")
				if confirm && withdraw || textUID && !existing {
					continue
				}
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
					addDetail := func(kind, value string, preferred bool) {
						t.Helper()
						var typ models.ContactInformationType
						check(db.First(&typ, "account_id = ? AND type = ?", account, kind).Error)
						info := dto.CreateContactInformationRequest{TypeID: typ.ID, Data: value, Pref: &preferred}
						if mode == "v3-internet-email" || strings.HasSuffix(mode, "mixed-combined") && value == "cedar@example.com" {
							info.Kind = "internet"
						}
						svc := NewContactInformationService(db)
						entry, err := svc.Create(c.ID, vault, info)
						check(err)
						// Pref defaults to true on insert. Exercise the actual
						// stored non-preferred value, not just the request.
						if !preferred {
							_, err = svc.Update(entry.ID, c.ID, vault, dto.UpdateContactInformationRequest{
								TypeID: typ.ID, Data: value, Kind: info.Kind, Pref: &preferred,
							})
							check(err)
						}
					}
					if mode == "social" {
						addDetail("social", "https://example.org/%ZZ", true)
						addDetail("social", "https://example.org/%25", false)
					}
					if strings.HasSuffix(mode, "email") || strings.HasSuffix(mode, "combined") {
						addDetail("email", "cedar@example.com", mode != "v3-email")
					}
					if strings.HasSuffix(mode, "combined") {
						addDetail("email", "alternate@example.com", false)
					}
					if strings.HasSuffix(mode, "phone") || strings.HasSuffix(mode, "combined") {
						addDetail("phone", "+12025550112", true)
					}
					var birth models.ContactImportantDateType
					check(db.First(&birth, "vault_id=? AND internal_type=?", vault, "birthdate").Error)
					dates := NewImportantDateService(db)
					_, err = dates.Create(c.ID, vault, dto.CreateImportantDateRequest{Label: "Anniversary", Year: new(2010), Month: new(5), Day: new(14), CalendarType: "gregorian", DatePrecision: "full", RemindMe: new(false)})
					check(err)
					var mu sync.Mutex
					var remote vcard.Card
					filename := c.ID
					var deletes int
					var methods, writes []string
					seen := make(chan bool, 32)
					clean := func(s string) string { return strings.ReplaceAll(s, "-", "") }
					version := func() string { return fmt.Sprintf("\"date%s\"", clean(remote.Value("BDAY"))) }
					// Modify the encoded response. The encoder itself supplies VERSION.
					damaged := strings.Contains(mode, "damaged-")
					missingDomain := false
					wireCard := func() string {
						var payload strings.Builder
						if err := vcard.NewEncoder(&payload).Encode(remote); err != nil {
							t.Error(err)
						}
						const versionLine = "VERSION:4.0\r\n"
						line := versionLine
						switch strings.TrimPrefix(strings.TrimPrefix(mode, "report_"), "confirm_") {
						case "changed-type":
							return strings.Replace(payload.String(), "BDAY:", "BDAY;VALUE=text:", 1)
						case "changed-scale":
							return strings.Replace(payload.String(), "BDAY:", "BDAY;CALSCALE=chinese:", 1)
						case "changed-version-charset":
							line = "VERSION;CHARSET=US-ASCII:4.0\r\n"
						case "changed-version-v3":
							return strings.Replace(payload.String(), "VERSION:3.0\r\n", "VERSION;CHARSET=\"ISO-\r\n 8859-1\":3.0\r\n", 1)
						case "changed-birthday-charset":
							return strings.Replace(payload.String(), "BDAY:", "BDAY;CHARSET=US-ASCII:", 1)
						case "changed-directory":
							return strings.Replace(payload.String(), "END:VCARD", "item7.ORG-DIRECTORY:https://directory.example.org/list?ref=%3A\r\nEND:VCARD", 1)
						case "damaged-directory", "damaged-map", "damaged-calendar", "damaged-author":
							if damaged {
								extra := "item1.CLIENTPIDMAP:7;https://cal.example.org/a;b?x=%2G"
								body := payload.String()
								if strings.HasSuffix(mode, "directory") {
									extra = "item7.ORG-DIRECTORY:https://directory.example.org/list?ref=%3Z"
								} else if strings.HasSuffix(mode, "author") {
									extra = `item4.NOTE;AUTHOR="https://directory.example.org/a,b%ZZ":Reviewed`
								} else if strings.HasSuffix(mode, "calendar") {
									body = strings.Replace(body, versionLine, "VERSION:3.0\r\n", 1)
									extra = "item3.CaLuRI:https://example.org/a,b%\r\n 4"
								}
								return strings.Replace(body, "END:VCARD", extra+"\r\nEND:VCARD", 1)
							}
						case "damaged-references":
							if damaged {
								extra := "KEY;VALUE=text;VALUE=uri:data:;base64,QUJD"
								if missingDomain {
									extra = "LOGO;VALUE=uri:cid:voice%40"
								}
								t.Logf("incomplete readback %s", extra)
								return strings.Replace(payload.String(), "END:VCARD", extra+"\r\nEND:VCARD", 1)
							}
						case "damaged-declaration":
							if damaged {
								v3 := strings.Replace(payload.String(), versionLine, "VERSION:3.0\r\n", 1)
								return strings.Replace(v3, "END:VCARD", "item7.PHOTO;VALUE=binary:https://example.org/portrait\r\nEND:VCARD", 1)
							}
						case "damaged-header":
							if damaged {
								return strings.Replace(payload.String(), "END:VCARD", "item7.PHOTO;VALUE=uri:data:image/png;name=A%ZZB;base64,QUJD\r\nEND:VCARD", 1)
							}
						case "damaged-photo":
							if damaged {
								return strings.Replace(payload.String(), "END:VCARD", "PHOTO;VALUE=text:data:image/jpeg;base64,QUJ=REU=\r\nEND:VCARD", 1)
							}
						case "damaged-uri":
							if damaged {
								return strings.Replace(payload.String(), "END:VCARD", "PHOTO:data:image/jpeg;base64,QUJ=REU=\r\nEND:VCARD", 1)
							}
						case "damaged-encoding":
							if damaged {
								return strings.Replace(payload.String(), "END:VCARD", "PHOTO;ENCODING=b:QUJ\r\nEND:VCARD", 1)
							}
						case "damaged-property":
							if damaged {
								return strings.Replace(payload.String(), "END:VCARD", "item.one.EMAIL:extra@example.org\r\nEND:VCARD", 1)
							}
						case "changed-quoted":
							if clean(remote.Value("BDAY")) == "19920411" {
								return strings.Replace(payload.String(), "END:VCARD", `EMAIL;X-SOURCE="one","two":extra@example.org`+"\r\nEND:VCARD", 1)
							}
						case "changed-multiple-cards":
							if clean(remote.Value("BDAY")) == "19920411" {
								// The first card matches the lost PUT, but If-Match covers both.
								return payload.String() + "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:second-identity\r\nFN:Willow\r\nBDAY:1983-04-15\r\nEMAIL:willow@example.org\r\nEND:VCARD\r\n"
							}
						case "changed-version-missing":
							line = ""
						case "changed-version-duplicate":
							line += versionLine
						case "changed-version-unsupported":
							line = "VERSION:2.1\r\n"
						case "changed-version-group":
							line = "item.VERSION:4.0\r\n"
						case "changed-version-parameter":
							line = "VERSION;LANGUAGE=en:4.0\r\n"
						}
						if line != versionLine && !strings.Contains(payload.String(), versionLine) {
							t.Error("expected v4 response")
						}
						return strings.Replace(payload.String(), versionLine, line, 1)
					}
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						mu.Lock()
						defer mu.Unlock()
						defer func() { seen <- true }()
						if lookup && r.Method == "REPORT" && r.URL.Path == "/people/" {
							if strings.Contains(mode, "changed-directory") || strings.Contains(mode, "relocated") || strings.Contains(mode, "changed-version") || strings.Contains(mode, "multiple-cards") || strings.Contains(mode, "changed-quoted") || strings.HasSuffix(mode, "-type") || strings.HasSuffix(mode, "-scale") || strings.Contains(mode, "damaged-") {
								filename = "server-assigned"
							}
							methods = append(methods, "REPORT("+filename+".vcf)")
							w.Header().Set("Content-Type", "application/xml")
							w.WriteHeader(207)
							fmt.Fprintf(w, `<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav"><d:response><d:href>/people/%s.vcf</d:href><d:propstat><d:prop><d:getetag>%s</d:getetag><c:address-data>`, filename, version())
							fmt.Fprint(w, wireCard())
							fmt.Fprint(w, `</c:address-data></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`)
							return
						}
						// A malformed REPORT cannot confirm a move. Until the next
						// complete reply, reads still start at the old (now missing) href.
						if strings.HasPrefix(mode, "report_damaged-") && filename == "server-assigned" && r.Method == "GET" && r.URL.Path == "/people/"+c.ID+".vcf" {
							methods = append(methods, "GET(old)")
							w.WriteHeader(http.StatusNotFound)
							return
						}
						if r.URL.Path != "/people/"+filename+".vcf" {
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
							payload := wireCard()
							for _, line := range strings.Split(payload, "\r\n") {
								if strings.HasPrefix(line, "BDAY") {
									t.Logf("readback %q", line)
								}
							}
							if _, err := w.Write([]byte(payload)); err != nil {
								t.Error(err)
							}
						case "PUT":
							card, err := vcard.NewDecoder(r.Body).Decode()
							if err != nil || card.Value("UID") != c.ID || clean(card.Value("ANNIVERSARY")) != "20100514" {
								t.Error("wrong payload")
								w.WriteHeader(400)
								return
							}
							if mode == "social" {
								if len(card["URL"]) != 1 || len(card["IMPP"]) != 1 || card.Value("URL") != "https://example.org/%25" || card.Value("IMPP") != "https://example.org/%25" || len(card["X-SOCIALPROFILE"]) != 2 {
									t.Error("invalid social projection", card)
								}
							}
							if mode == "v3-email" && card.Get("EMAIL").Params.Get("PREF") != "" {
								t.Error("expected non-preferred email")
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
								if textUID && remote.Get("UID").Params.Get("VALUE") != "text" {
									t.Error("lost the remote text declaration before staging")
								}
								field := remote.Get("BDAY")
								field.Value = day
								if strings.Contains(mode, "v3") {
									var snapshot models.Contact
									if err := preloadContactVCardRelations(db).First(&snapshot, "id = ?", c.ID).Error; err != nil {
										t.Error(err)
										w.WriteHeader(500)
										return
									}
									remote = BuildContactCardDAVV3(&snapshot)
									if remote.Value("X-ANNIVERSARY") != "2010-05-14" || remote.Value("UID") != c.ID || clean(remote.Value("BDAY")) != day {
										t.Error("incorrect v3 projection")
									}
									switch mode {
									case "changed-v3-email":
										remote.Get("EMAIL").Value = "another@example.com"
									case "changed-v3-phone":
										remote.Get("TEL").Value = "+12025550113"
									case "changed-v3-group":
										remote.Get("X-ANNIVERSARY").Group = "home"
									case "changed-v3-scale":
										remote.Get("X-ANNIVERSARY").Params.Set("CALSCALE", "chinese")
									case "changed-v3-invalid":
										remote.SetValue("X-ANNIVERSARY", "2010-02-30")
									case "changed-v3-extension":
										remote.SetValue("VERSION", "4.0")
									case "changed-v3-repeat":
										remote.AddValue("X-ANNIVERSARY", "2010-05-14")
									case "changed-v3-language":
										remote.Get("X-ANNIVERSARY").Params.Set("LANGUAGE", "fr")
									case "changed-v3-duplicate":
										remote.SetValue("ANNIVERSARY", "2010-05-14")
									case "changed-v3-anniversary":
										remote.SetValue("X-ANNIVERSARY", "2010-05-15")
									}
								} else {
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
									case "text-uid":
										remote.Get("UID").Params.Set("VALUE", "TeXt")
									case "changed-uid", "report_changed-uid":
										// The bytes match, but an independent UID parameter
										// change must not count as a receipt for our PUT.
										remote.Get("UID").Params = vcard.Params{"VALUE": {"text"}}
									case "changed-public-key":
										remote.SetValue("KEY", "https://example.org/public")
									case "changed-body-note":
										remote.SetValue("NOTE", "Revised elsewhere")
									case "changed-note":
										field.Params = vcard.Params{"X-BIRTHPLACE": {"North"}}
									case "changed-kind":
										field.Params = vcard.Params{"VALUE": {"text"}, "LANGUAGE": {"en"}}
									}
								}
								t.Logf("server revision BDAY %s params %v", field.Value, field.Params)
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
					if textUID {
						// A subscription may explicitly type our local UUID as text.
						// v3 peers omit that default, v4 peers may change its case.
						check(db.Model(&models.ContactSubscriptionState{}).Where("contact_id=? AND address_book_subscription_id=?", c.ID, book.ID).Update("uid_is_text", true).Error)
					}
					if existing {
						update(11)
					}
					if mode == "v3-legacy-mixed-combined" {
						var mapping models.ContactSubscriptionState
						check(db.First(&mapping, "contact_id = ?", c.ID).Error)
						old, _, paired := strings.Cut(mapping.CardDigest, ":")
						if !paired {
							t.Fatal("missing projection for mixed emails")
						}
						check(db.Model(&mapping).UpdateColumn("card_digest", old).Error)
					}
					wantDay := 12
					if confirm {
						wantDay = 11
					} else if withdraw {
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
					if strings.Contains(mode, "damaged-") {
						check(NewDavSyncService(db, books, cards).SyncAllDue(context.Background()))
						mu.Lock()
						if deletes != 0 || remote == nil || clean(remote.Value("BDAY")) != "19920411" {
							t.Error("damaged readback authorized a write")
						}
						if strings.HasSuffix(mode, "damaged-references") {
							missingDomain = true
							mu.Unlock()
							check(NewDavSyncService(db, books, cards).SyncAllDue(context.Background()))
							mu.Lock()
							if deletes != 0 || remote == nil || clean(remote.Value("BDAY")) != "19920411" {
								t.Error("bad CID authorized a write")
							}
						}
						damaged = false
						mu.Unlock()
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
					if *local.Day != wantDay || *rem.Day != wantDay || len(pending) != 1 || pending[0].ScheduledAt.Day() != wantDay {
						t.Error("local date or reminder lost")
					}
					want := "19920411"
					if existing {
						want = "19920410," + want
					}

					if !withdraw && !independent && !confirm {
						want += ",19920412"
					}
					if strings.Join(writes, ",") != want {
						t.Errorf("wanted accepted writes %s", want)
					}
					if !withdraw && strings.Contains(mode, "relocated") && (len(state) != 1 || !strings.HasSuffix(state[0].DistantURI, "/people/server-assigned.vcf")) {
						t.Error("server-assigned path not retained")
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
					} else if !independent && (len(state) != 1 || revision != fmt.Sprintf("date199204%d", wantDay) || clean(remote.Value("BDAY")) != fmt.Sprintf("199204%d", wantDay)) {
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

// The extension has the meaning of ANNIVERSARY only in our unambiguous
// 3.0 projection. Compare against the pre-upgrade standard card.
func TestDavCalendarDigestAnniversaryProjection(t *testing.T) {
	standard := func(value string) string {
		return davCardDigest(vcard.Card{"VERSION": {{Value: "4.0"}}, "ANNIVERSARY": {{Value: value}}})
	}
	makeCard := func() vcard.Card {
		return vcard.Card{"VERSION": {{Value: "3.0"}}, "X-ANNIVERSARY": {{Value: "2010-05-14"}}}
	}
	for _, value := range []string{"20100514", "2010-05-14", "1604-05-14"} {
		card := makeCard()
		field := card.Get("X-ANNIVERSARY")
		field.Value = value
		field.Params = vcard.Params{"CALSCALE": {"Gregorian"}}
		expected := standard("2010-05-14")
		if value == "1604-05-14" {
			field.Params[vcardParamAppleOmitYear] = []string{"1604"}
			expected = standard("--0514")
		}
		if expected == "" || davCardDigest(card) != expected || card.Value("VERSION") != "3.0" || card.Value("X-ANNIVERSARY") != value || card.Get("ANNIVERSARY") != nil || field.Params.Get("CALSCALE") != "Gregorian" {
			t.Errorf("lost projection or mutated %s", value)
		}
	}
	for name, change := range map[string]func(vcard.Card){
		"different":   func(c vcard.Card) { c.SetValue("X-ANNIVERSARY", "2010-05-15") },
		"invalid":     func(c vcard.Card) { c.SetValue("X-ANNIVERSARY", "2010-02-30") },
		"language":    func(c vcard.Card) { c.Get("X-ANNIVERSARY").Params = vcard.Params{"LANGUAGE": {"fr"}} },
		"group":       func(c vcard.Card) { c.Get("X-ANNIVERSARY").Group = "home" },
		"calendar":    func(c vcard.Card) { c.Get("X-ANNIVERSARY").Params = vcard.Params{"CALSCALE": {"chinese"}} },
		"duplicate":   func(c vcard.Card) { c.AddValue("X-ANNIVERSARY", "2010-05-14") },
		"aliases":     func(c vcard.Card) { c.SetValue("ANNIVERSARY", "2010-05-14") },
		"extension":   func(c vcard.Card) { c.SetValue("VERSION", "4.0") },
		"ambiguous":   func(c vcard.Card) { c.AddValue("VERSION", "3.0") },
		"unversioned": func(c vcard.Card) { delete(c, "VERSION") },
	} {
		card := makeCard()
		change(card)
		if davCardDigest(card) == standard("2010-05-14") {
			t.Errorf("%s accepted as original", name)
		}
	}
}

func TestDavCalendarDigestContactProjection(t *testing.T) {
	staged := vcard.Card{
		"VERSION": {{Value: "4.0"}},
		"EMAIL":   {{Value: "fern@example.org", Params: vcard.Params{"PREF": {"1"}}}},
		"TEL":     {{Value: "+12025550100", Params: vcard.Params{"PREF": {"1"}, "TYPE": {"work"}}}},
	}
	digest := davCardDigest(staged)
	project := func() vcard.Card {
		return vcard.Card{
			"VERSION": {{Value: "3.0"}},
			"EMAIL":   {{Value: "fern@example.org", Params: vcard.Params{"TYPE": {"PREF", "internet"}}}},
			"TEL":     {{Value: "+12025550100", Params: vcard.Params{"TYPE": {"pref", "work"}}}},
		}
	}
	card := project()
	if !matchesDavCard(digest, card) || !matchesDavCard(digest, staged) ||
		card.Get("EMAIL").Params.Get("PREF") != "" || card.Get("TEL").Params.Get("TYPE") != "pref" || card.Value("VERSION") != "3.0" {
		t.Fatal("did not preserve the source or staged revision")
	}
	for name, change := range map[string]func(vcard.Card){
		"group":       func(c vcard.Card) { c.Get("EMAIL").Group = "home" },
		"custom":      func(c vcard.Card) { c.Get("TEL").Params.Set("X-SOURCE", "other") },
		"independent": func(c vcard.Card) { c.Get("EMAIL").Params.Add("TYPE", "home") },
		"mixed":       func(c vcard.Card) { c.Get("TEL").Params.Set("PREF", "1") },
		"second":      func(c vcard.Card) { c.Get("TEL").Params.Set("PREF", "2") },
		"duplicate":   func(c vcard.Card) { c.Get("EMAIL").Params.Add("TYPE", "INTERNET") },
		"twice":       func(c vcard.Card) { c.Get("TEL").Params.Add("TYPE", "PREF") },
		"missing":     func(c vcard.Card) { delete(c, "VERSION") },
		"ambiguous":   func(c vcard.Card) { c.AddValue("VERSION", "3.0") },
		"version":     func(c vcard.Card) { c.SetValue("VERSION", "4.0") },
		"extra":       func(c vcard.Card) { c.AddValue("TEL", "+12025550100") },
	} {
		c := project()
		change(c)
		if matchesDavCard(digest, c) {
			t.Errorf("independent %s accepted", name)
		}
	}
	for _, key := range []string{"PHOTO", "IMPP", "X-SOCIALPROFILE"} {
		staged[key] = []*vcard.Field{{Value: "https://example.org/item", Params: vcard.Params{"PREF": {"1"}}}}
		c := project()
		c.AddValue(key, "https://example.org/item")
		if matchesDavCard(davCardDigest(staged), c) {
			t.Errorf("lossy %s accepted", key)
		}
		delete(staged, key)
	}
}

func TestDavEmailProjectionUpgrade(t *testing.T) {
	syncer, clients, _, vault, user, _ := setupDavSyncTest(t)
	sub := createPushSubscription(t, clients, vault, user, SyncWayPush)
	db := syncer.db
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	contact, err := NewContactService(db).CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Maple"})
	check(err)
	// Upgrade a live single-digest reservation without reissuing it.
	if db.Dialector.Name() == "postgres" {
		check(db.Exec("ALTER TABLE contact_subscription_states ALTER COLUMN card_digest TYPE varchar(64)").Error)
	}
	card := vcard.Card{
		"VERSION": {{Value: "4.0"}},
		"EMAIL":   {{Value: "fern@example.org", Params: vcard.Params{"TYPE": {"internet"}}}, {Value: "maple@example.org"}},
	}
	old := davCardDigest(card)
	state := models.ContactSubscriptionState{ContactID: contact.ID, AddressBookSubscriptionID: sub.ID, DistantURI: "/people/maple.vcf", CardDigest: old, PendingCreate: true, PushRequested: true}
	check(db.Create(&state).Error)
	check(database.AutoMigrate(db))
	var after models.ContactSubscriptionState
	check(db.First(&after, state.ID).Error)
	if !after.PendingCreate || !after.PushRequested || after.CardDigest != old || !matchesDavCard(old, card) {
		t.Fatal("upgrade lost staged content")
	}
	staged := davExportDigest(card)
	if !sameDavExport(staged, old) || staged == old || len(card["EMAIL"][1].Params) != 0 {
		t.Fatal("lost exact export or changed original")
	}
	check(db.Model(&state).UpdateColumn("card_digest", staged).Error)
	check(database.AutoMigrate(db))
	check(db.First(&after, state.ID).Error)
	card["EMAIL"][1].Params = vcard.Params{"TYPE": {"internet"}}
	if after.CardDigest != staged || matchesDavCard(staged, card) || sameDavExport(staged, davExportDigest(card)) {
		t.Fatal("accepted an independent v4 TYPE edit")
	}
	card.SetValue("VERSION", "3.0")
	if !matchesDavCard(staged, card) {
		t.Fatal("lost v3 representation of mixed non-preferred addresses")
	}
	card.Get("EMAIL").Params.Add("TYPE", "work")
	if matchesDavCard(staged, card) {
		t.Fatal("lost an independent v3 type")
	}
}

// A digest staged by the previous encoder can acknowledge an unchanged
// card. It must not authorize a change of component ownership on readback.
func TestDavStructuredRevision(t *testing.T) {
	decode := func(wire string) vcard.Card {
		t.Helper()
		card, err := vcard.NewDecoder(strings.NewReader(wire)).Decode()
		if err != nil {
			t.Fatal(err)
		}
		return card
	}
	const previous = "BEGIN:VCARD\r\nVERSION:4.0\r\nBDAY:19920411\r\nFN:Ana\r\nKIND:individual\r\nN:Grove;Ana;;;\r\nUID:ana\r\nEND:VCARD\r\n"
	staged := fmt.Sprintf("%x", sha256.Sum256([]byte(previous)))
	for _, readback := range []string{previous, strings.Replace(previous, "BDAY:19920411", "BDAY;CALSCALE=gregorian:1992-04-11", 1)} {
		if !matchesDavCard(staged, decode(readback)) {
			t.Fatalf("cannot acknowledge earlier publication: %q", readback)
		}
	}
	for _, tc := range []struct{ left, right string }{
		{`N:Grove;Ana;Ann,Marie;;`, `N:Grove;Ana;Ann\,Marie;;`},
		{`ADR:;;Oak\,West,North;Town;;;`, `ADR:;;Oak,West\,North;Town;;;`},
		{`N:Grove\;West;Ana;;;`, `N:Grove;West\;Ana;;;`},
		{`ADR:;;Oak\;West;Town;;;`, `ADR:;;Oak;West\;Town;;;`},
		{`ORG:Garden\;West;Sales`, `ORG:Garden;West\;Sales`},
	} {
		wire := func(line string) string {
			base := previous
			if strings.HasPrefix(line, "N:") {
				base = strings.Replace(base, "N:Grove;Ana;;;\r\n", "", 1)
			}
			return strings.Replace(base, "UID:ana", line+"\r\nUID:ana", 1)
		}
		a, b := decode(wire(tc.left)), decode(wire(tc.right))
		key, _, _ := strings.Cut(tc.left, ":")
		digest := davExportDigest(a)
		t.Logf("staged=%q readback=%q same flat value=%t match=%t", tc.left, tc.right, a.Value(key) == b.Value(key), matchesDavCard(digest, b))
		if a.Value(key) != b.Value(key) || !matchesDavCard(digest, a) || matchesDavCard(digest, b) {
			t.Error("component boundary missing from revision", key)
		}
	}
}

// A PUT may already have succeeded when an upgrade changes the wire format.
// Build the pending revision from historical bytes, independently of Encoder.
func TestDavParameterRevision(t *testing.T) {
	const previous = "BEGIN:VCARD\r\nVERSION:4.0\r\nBDAY:19920411\r\nFN:Ana\r\nKIND:individual\r\nN:Grove;Ana;;;\r\nTEL;TYPE=home;TYPE=voice;X-ROOM=North\\, East;X-ROOM=\\\"A\\\"^:123\r\nUID:ana\r\nEND:VCARD\r\n"
	staged := fmt.Sprintf("%x", sha256.Sum256([]byte(previous)))
	const equivalent = `TYPE=home,voice;X-ROOM="North, East",^'A^'^^`
	for _, params := range []string{equivalent, `TYPE=home,voice;X-ROOM=North, East,^'A^'^^`, `TYPE=home,voice;X-ROOM="North, East",^'B^'^^`} {
		raw := strings.Replace(previous, `TYPE=home;TYPE=voice;X-ROOM=North\, East;X-ROOM=\"A\"^`, params, 1)
		card, err := vcard.NewDecoder(strings.NewReader(raw)).Decode()
		if err != nil {
			t.Fatal(err)
		}
		want := params == equivalent
		if matchesDavCard(staged, card) != want || sameDavExport(staged, davExportDigest(card)) != want {
			t.Errorf("historical revision match for %q should be %t", params, want)
		}
	}
}
