package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-webdav/carddav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

const cedarResource = "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:cedar\r\nFN:Cedar &\r\n  Willow\r\nBDAY:19920411\r\nEND:VCARD\r\n"
const willowResource = "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:willow\r\nFN:Willow\r\nEND:VCARD\r\n"
const birthdayNote = "NOTE;ENCODING=QUOTED-PRINTABLE:Contact=\r\nBDAY:19920411Tomorrow=\r\n=21\r\n"

func davAddressResult(path, tag, data string) string {
	return fmt.Sprintf(`<d:response><d:href>%s</d:href><d:propstat><d:prop><d:getetag>%s</d:getetag><c:address-data>%s</c:address-data></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`, path, tag, strings.ReplaceAll(data, "&", "&amp;"))
}

func writeDavAddressResults(w http.ResponseWriter, results string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusMultiStatus)
	fmt.Fprint(w, `<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav">`+results+`</d:multistatus>`)
}

func TestDavAddressResourceReadback(t *testing.T) {
	const path = "/people/cedar.vcf"
	for _, scenario := range []string{"single", "birthday-in-note", "bad-quote", "invalid-name", "bad-encoding", "unfinished-photo", "truncated-property", "multiple", "truncated", "trailing", "grouped-end", "alien-response", "weak", "partial", "duplicate-version", "duplicate-data", "duplicate-href", "equivalent-href", "separate"} {
		t.Run(scenario, func(t *testing.T) {
			data, tag := cedarResource, `"current"`
			single := scenario == "single" || scenario == "birthday-in-note"
			switch scenario {
			case "single":
				data = "\r\n" + data + "\r\n"
			case "birthday-in-note":
				data = strings.Replace(data, "VERSION:4.0\r\n", "VERSION:2.1\r\n"+birthdayNote, 1)
			case "invalid-name":
				data = strings.Replace(data, "BDAY:", "item.one.BDAY:", 1)
			case "bad-encoding":
				data = strings.Replace(data, "BDAY:", "NOTE;ENCODING=QUOTED-PRINTABLE:Back=\r\nBDAY:", 1)
			case "unfinished-photo":
				data = strings.Replace(data, "BDAY:", "PHOTO;ENCODING=BASE64:QUJ\r\nBDAY:", 1)
			case "bad-quote":
				data = strings.Replace(data, "BDAY:", `BDAY;X-SOURCE="one","two:`, 1)
			case "truncated-property":
				data = strings.Replace(data, "BDAY:19920411", "BDAY;TYPE=home", 1)
			case "multiple":
				data += willowResource
			case "truncated":
				data += "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:willow\r\n"
			case "trailing":
				data += "partial content"
			case "grouped-end":
				data = strings.Replace(data, "END:VCARD", "item.END:VCARD\r\nEMAIL:second@example.org\r\nEND:VCARD", 1)
			case "weak":
				tag = `W/"current"`
			}
			reply := davAddressResult(path, tag, data)
			switch scenario {
			case "alien-response":
				reply = strings.ReplaceAll(reply, "d:response", "c:response")
			case "duplicate-version":
				reply = strings.Replace(reply, "</d:getetag>", `</d:getetag><d:getetag>"other"</d:getetag>`, 1)
			case "duplicate-data":
				reply = strings.Replace(reply, "</c:address-data>", "</c:address-data><c:address-data>"+willowResource+"</c:address-data>", 1)
			case "duplicate-href":
				reply += davAddressResult(path, `"other"`, willowResource)
			case "equivalent-href":
				reply = davAddressResult("/%e8%8A%b1/cedar.vcf", tag, data) +
					davAddressResult("/%E8%8a%B1/cedar.vcf", `"other"`, willowResource)
			case "separate":
				reply += davAddressResult("/people/willow.vcf", `"other"`, willowResource)
			case "partial":
				reply = strings.Replace(reply, "<c:address-data>", "<c:address-data><c:invalid/>", 1)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					w.Header().Set("Content-Type", "text/vcard")
					w.Header().Set("ETag", tag)
					if scenario == "duplicate-version" {
						w.Header().Add("ETag", `"other"`)
					}
					if scenario == "partial" {
						w.WriteHeader(http.StatusPartialContent)
					}
					fmt.Fprint(w, data)
					return
				}
				writeDavAddressResults(w, reply)
			}))
			defer server.Close()
			client, err := (&DefaultCardDAVClientFactory{}).NewClient(server.URL, "", "", DavTLSConfig{})
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if scenario != "separate" && scenario != "duplicate-data" && scenario != "duplicate-href" && scenario != "equivalent-href" && scenario != "alien-response" {
				if scenario == "birthday-in-note" {
					obj, err := client.GetAddressObject(ctx, path)
					if err != nil || obj == nil || obj.ETag != "current" || obj.Card.Value("NOTE") != "ContactBDAY:19920411Tomorrow!" || obj.Card.Value("BDAY") != "19920411" {
						t.Errorf("GET lost note or birthday: %+v, %v", obj, err)
					}
				}
				state := models.ContactSubscriptionState{DistantURI: path, DistantEtag: "old", RejectedEtag: "current"}
				_, condition, err := conditionalDavWrite(ctx, client, &models.AddressBookSubscription{URI: server.URL, AddressBookPath: "/people/"}, state, "cedar", nil, false)
				if scenario == "single" {
					if err != nil || condition.etag != "current" {
						t.Fatalf("single GET: %+v %v", condition, err)
					}
				} else if scenario == "birthday-in-note" {
					// Reading a 2.1 card does not authorize replacing it.
					if !errors.Is(err, errDavIndependentRevision) || condition.etag != "" {
						t.Errorf("unexpected 2.1 write condition: %+v, %v", condition, err)
					}
				} else if err == nil || condition.etag != "" {
					t.Errorf("GET used %q for ambiguous resource", condition.etag)
				}
			}
			for _, method := range []string{"query", "multiget"} {
				var rows []carddav.AddressObject
				if method == "query" {
					rows, err = client.QueryAddressBook(ctx, "/people/", &carddav.AddressBookQuery{DataRequest: carddav.AddressDataRequest{AllProp: true}})
				} else {
					paths := []string{path}
					if scenario == "separate" {
						paths = append(paths, "/people/willow.vcf")
					}
					rows, err = client.MultiGetAddressBook(ctx, "/people/", &carddav.AddressBookMultiGet{Paths: paths, DataRequest: carddav.AddressDataRequest{AllProp: true}})
				}
				if !single && scenario != "separate" {
					if err == nil {
						t.Errorf("%s accepted ambiguous resource", method)
					}
					continue
				}
				want := 1
				if scenario == "separate" {
					want = 2
				}
				if err != nil || len(rows) != want || rows[0].ETag != "current" || rows[0].Card.Value("FN") != "Cedar & Willow" || want == 2 && (rows[1].ETag != "other" || rows[1].Card.Value("UID") != "willow") {
					t.Errorf("%s single-card resources: %+v, %v", method, rows, err)
					continue
				}
				if scenario == "birthday-in-note" && (rows[0].Card.Value("NOTE") != "ContactBDAY:19920411Tomorrow!" || rows[0].Card.Value("BDAY") != "19920411") {
					t.Errorf("%s lost note or birthday: %v", method, rows[0].Card)
				}
			}
		})
	}
}

func TestDavIncompleteRenameKeepsCheckpoint(t *testing.T) {
	syncer, books, _, vault, user, _ := setupDavSyncTest(t)
	db := syncer.db
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		writeDavAddressResults(w, davAddressResult("/people/new.vcf", `"new"`, cedarResource+willowResource))
	}))
	defer server.Close()
	client, err := (&DefaultCardDAVClientFactory{}).NewClient(server.URL, "", "", DavTLSConfig{})
	check(err)
	sub, err := books.Create(vault, user, dto.CreateDavSubscriptionRequest{URI: server.URL + "/people/", Username: "synthetic", Password: "synthetic"})
	check(err)
	check(db.Model(&models.AddressBookSubscription{}).Where("id=?", sub.ID).Updates(map[string]any{"distant_sync_token": "before", "address_book_path": "/people/"}).Error)
	old := models.Contact{VaultID: vault, FirstName: new("Cedar"), DistantUUID: new("cedar"), DistantURI: new("/people/old.vcf"), DistantEtag: new("old")}
	check(db.Create(&old).Error)
	check(upsertContactSubscriptionState(db, old.ID, sub.ID, *old.DistantURI, "old"))
	syncer.SetClientFactory(&mockCardDAVClientFactory{client: &mockCardDAVClient{
		syncCollFn: func(context.Context, string, *carddav.SyncQuery) (*carddav.SyncResponse, error) {
			return &carddav.SyncResponse{SyncToken: "after", Updated: []carddav.AddressObject{{Path: "/people/new.vcf", ETag: "new"}}, Deleted: []string{*old.DistantURI}}, nil
		},
		multiGetFn: client.MultiGetAddressBook,
	}})
	result, err := syncer.SyncSubscription(context.Background(), sub.ID, vault)
	check(err)
	if reads.Load() != 1 {
		t.Fatalf("expected one multiget of the malformed card, got %d", reads.Load())
	}
	var stored models.AddressBookSubscription
	check(db.First(&stored, "id=?", sub.ID).Error)
	var state models.ContactSubscriptionState
	check(db.First(&state, "contact_id=?", old.ID).Error)
	if result.Errors == 0 || ptrToStr(stored.DistantSyncToken) != "before" || state.DistantURI != *old.DistantURI || state.DistantEtag != "old" {
		t.Fatalf("partial rename applied: %+v token=%s path=%s", result, ptrToStr(stored.DistantSyncToken), state.DistantURI)
	}
}

func TestDavPropertyValues(t *testing.T) {
	const path = "/people/cedar.vcf"
	data := strings.Replace(cedarResource, "BDAY:", "item.EMAIL;TYPE=home,work;X-SOURCE=\"one,two\",\"three:four;five\",six\\,seven:cedar@\r\n example.org\r\nBDAY:", 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			w.Header().Set("ETag", `"current"`)
			w.Header().Set("Content-Type", "text/vcard")
			fmt.Fprint(w, data)
			return
		}
		writeDavAddressResults(w, davAddressResult(path, `"current"`, data))
	}))
	defer server.Close()
	client, err := (&DefaultCardDAVClientFactory{}).NewClient(server.URL, "", "", DavTLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	request := carddav.AddressDataRequest{AllProp: true}
	get, err := client.GetAddressObject(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	multi, err := client.MultiGetAddressBook(t.Context(), "/people/", &carddav.AddressBookMultiGet{Paths: []string{path}, DataRequest: request})
	if err != nil || len(multi) != 1 {
		t.Fatal(err, len(multi))
	}
	for _, obj := range []*carddav.AddressObject{get, &multi[0]} {
		fields := obj.Card["EMAIL"]
		if len(fields) != 1 || fields[0].Group != "item" || fields[0].Value != "cedar@example.org" || !slices.Equal(fields[0].Params["TYPE"], []string{"home", "work"}) || !slices.Equal(fields[0].Params["X-SOURCE"], []string{"one,two", "three:four;five", "six,seven"}) {
			t.Errorf("incomplete property: %+v", obj.Card.Get("EMAIL"))
		}
	}
}

func TestBirthdayWithQuotedSources(t *testing.T) {
	const valid = `item1.BDAY;X-SOURCE="one","two":19920412`
	for _, test := range []struct {
		name    string
		changes []string
	}{
		{"valid", []string{valid}},
		{"legacy-note", []string{birthdayNote + "BDAY;ENCODING=QUOTED-PRINTABLE:19=ZZ", birthdayNote + valid, valid}},
		{"property", []string{"BDAY :19920412", "item.one.BDAY:19920412", ".BDAY:19920412", "BDAY;X BAD=a:19920412", valid}},
		{"scale", []string{"BDAY;CALSCALE=chinese:20240815", "BDAY;CALSCALE=x-lunar:19920412", "BDAY;CALSCALE=gregorian;CALSCALE=gregorian:19920412", valid}},
		{"type", []string{"BDAY;VALUE=text:20240815", "BDAY;VALUE=date,date:19920412", "BDAY;VALUE=date;VALUE=text:19920412", "BDAY:--02-2-9", valid}},
		{"recover", []string{`BDAY;X-SOURCE="one","two:19920412`, "BDAY;X-SOURCE=one", valid}},
	} {
		t.Run(test.name, func(t *testing.T) {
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
			properties := make(chan string, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || r.Method != "REPORT" {
					t.Errorf("unexpected %s: %v", r.Method, err)
					w.WriteHeader(405)
					return
				}
				if strings.Contains(string(body), "sync-collection") {
					writeDavAddressResults(w, strings.Replace(davAddressResult(path, `"new"`, ""), "<c:address-data></c:address-data>", "", 1)+"<d:sync-token>after</d:sync-token>")
					return
				}
				select {
				case property := <-properties:
					data := strings.Replace(cedarResource, "BDAY:19920411", property, 1)
					if strings.HasPrefix(property, birthdayNote) {
						data = strings.Replace(data, "VERSION:4.0", "VERSION:2.1", 1)
					}
					writeDavAddressResults(w, davAddressResult(path, `"new"`, data))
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
			var first models.ContactReminderScheduled
			check(db.First(&first, "contact_reminder_id=?", original.ID).Error)
			for _, property := range test.changes {
				properties <- property
				result, err := syncer.SyncSubscription(t.Context(), sub.ID, vault)
				check(err)
				day, tag, token := 11, "old", "before"
				if property == valid {
					day, tag, token = 12, "new", "after"
				}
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
				t.Logf("%s %s errors=%d token=%s etag=%s dates=%d reminders=%d pending=%d", db.Dialector.Name(), property, result.Errors, *book.DistantSyncToken, state.DistantEtag, len(dates), len(reminders), len(rows))
				var person models.Contact
				check(db.First(&person, "id=?", contact.ID).Error)
				if day == 11 && (ptrToStr(person.FirstName) != "Cedar" || state.RejectedEtag != "" || len(rows) != 1 || rows[0].ID != first.ID || !rows[0].ScheduledAt.Equal(first.ScheduledAt)) {
					t.Error("invalid revision changed the profile, conflict record or original delivery")
				}
				if (result.Errors == 0) != (day == 12) || *book.DistantSyncToken != token || state.DistantURI != path || state.DistantEtag != tag || len(dates) != 1 || dates[0].ID != date.ID || *dates[0].Day != day || len(reminders) != 1 || reminders[0].ID != original.ID || *reminders[0].Day != day || len(rows) != 1 || rows[0].ContactReminderID != original.ID || rows[0].ScheduledAt.Day() != day {
					t.Fatal("failed to preserve or advance the birthday and its schedule together")
				}
			}
		})
	}
}

func TestDavCharsetReadback(t *testing.T) {
	const path = "/people/cedar.vcf"
	bodies := make(chan string, 2)
	for _, suffix := range []string{"\x00\xd8", ""} {
		bodies <- strings.Replace(cedarResource, "FN:Cedar &\r\n  Willow", "FN;CHARSET=UTF-16LE:C\x00\xfd\xff"+suffix, 1)
	}
	close(bodies)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := <-bodies
		if !ok || r.Method != "GET" || r.URL.Path != path {
			t.Error("unexpected readback")
			w.WriteHeader(500)
			return
		}
		w.Header().Set("Content-Type", "text/vcard")
		w.Header().Set("ETag", `"current"`)
		fmt.Fprint(w, data)
	}))
	defer srv.Close()
	client, err := (&DefaultCardDAVClientFactory{}).NewClient(srv.URL, "", "", DavTLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.GetAddressObject(t.Context(), path); err == nil {
		t.Fatal("accepted a truncated name")
	}
	obj, err := client.GetAddressObject(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if obj.ETag != "current" || obj.Card.Value("FN") != "C\uFFFD" || obj.Card.Value("BDAY") != "19920411" {
		t.Fatal("wrong version, name or birthday")
	}
}
