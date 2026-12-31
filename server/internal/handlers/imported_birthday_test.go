package handlers_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf8"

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
				testImportedBirthday(t, source, mode, "")
			})
		}
	}
}

func TestBirthdayImportStreamRecovery(t *testing.T) {
	testImportedBirthday(t, "vcard", "read_failure", "")
}

func TestBirthdayCharsetImportCommit(t *testing.T) {
	for _, mode := range []string{"immediate", "rollback"} {
		t.Run(mode, func(t *testing.T) { testImportedBirthday(t, "vcard", mode, "charset") })
	}
}

func TestPublishedBirthdayAfterNoteContinuation(t *testing.T) {
	t.Run("missing_version_and_end", func(t *testing.T) { testImportedBirthday(t, "vcard", "before", "unfinished") })
	for _, scheme := range []string{"ftp:", "ftp=3A", "BEGIN:VCARD", "END:VCARD"} {
		for _, order := range []string{"before", "after"} {
			t.Run(scheme+"/"+order, func(t *testing.T) { testImportedBirthday(t, "vcard", order, scheme) })
		}
	}
}

func testImportedBirthday(t *testing.T, source, mode, continuation string) {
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
			if mode == "read_failure" {
				// Multipart parsing normally supplies a file. Fail that file
				// after the first birthday has queued both destinations.
				svc := services.NewVCardService(db)
				svc.SetDavPushService(services.NewDavPushService(db, books, svc))
				input := io.MultiReader(strings.NewReader(card+"BEGIN:VCARD\r\nFN:Ash"), iotest.ErrReader(io.ErrUnexpectedEOF))
				result, err := svc.ImportVCard(vault, account.User.ID, input)
				var mappings int64
				check(db.Model(&models.ContactSubscriptionState{}).Count(&mappings).Error)
				if !errors.Is(err, io.ErrUnexpectedEOF) || result != nil || mappings != 0 {
					t.Fatalf("interrupted import: mappings=%d error=%v", mappings, err)
				}
			}
			if continuation == "charset" {
				bad := "BEGIN:VCARD\r\nVERSION:2.1\r\nFN:Bad\r\nADR;CHARSET=UTF-8;ENCODING=QUOTED-PRINTABLE:;;Broken=C3;Town;;;\r\nBDAY:19920411\r\nEND:VCARD\r\n"
				card += bad + strings.Replace(card, "Pine Reader", "Ash Reader", 1)
			} else if continuation == "unfinished" {
				bad := "BEGIN:VCARD\r\nFN:Damaged\r\nNOTE;ENCODING=QUOTED-PRINTABLE:Read=\r\n"
				card = strings.Replace(card, "Pine Reader", "Pine Reader\r\nTEL:5550101", 1)
				card += bad + "BEGIN:VCARD\r\nVERSION:2.1\r\nFN:Ash Reader\r\nTEL:5550102\r\nBDAY:19920409\r\nADR:;;Grove;Town;;;\r\nEND:VCARD\r\n"
			} else if continuation != "" {
				text, want := continuation, "Visit our "+continuation
				if strings.HasPrefix(text, "ftp") {
					text += "//files.example.org/map"
					want = "Visit our ftp://files.example.org/map"
				}
				note := "NOTE;ENCODING=QUOTED-PRINTABLE:Visit=20=\r\nour=20=\r\n" + text
				a, b := note, "BDAY:1992-04-09"
				if mode == "after" {
					a, b = b, a
				}
				first := "BEGIN:VCARD\r\nVERSION:2.1\r\nFN:Pine Reader\r\n" + a + "\r\nTEL;HOME:5550101\r\n" + b + "\r\nADR:;;Grove;Town;;;\r\nEND:VCARD\r\n"
				decoded, err := vcard.NewDecoder(strings.NewReader(first)).Decode()
				if err != nil || decoded.Value("NOTE") != want {
					t.Errorf("note=%q err=%v", decoded.Value("NOTE"), err)
				}
				card = first + strings.Replace(card, "FN:Pine Reader", "FN:Ash Reader\r\nTEL:5550102", 1)
			} else if datedCards > 1 {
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
		t.Logf("rollback status=%d attempts=%d contacts=%d dates=%d mappings=%d writes=%v", result.Code, attempts, contacts, len(dates), n, writes)
		if attempts != expectedWrites || contacts != 0 || len(dates) != 0 || n != 0 || len(writes) != 0 || source == "vcard" && result.Code != 500 || source == "monica" && (result.Code != 200 || !strings.Contains(result.Body.String(), "could not import contact")) {
			t.Fatalf("partial import: attempts=%d status=%d contacts=%d dates=%d mappings=%d writes=%v", attempts, result.Code, contacts, len(dates), n, writes)
		}
		return
	}
	if result.Code/100 != 2 || !parseResponse(t, result).Success || len(dates) != datedCards || int(n) != expectedWrites {
		t.Fatalf("status=%d dates=%d mappings=%d", result.Code, len(dates), n)
	}
	if continuation == "charset" {
		var imported dto.VCardImportResponse
		check(json.Unmarshal(parseResponse(t, result).Data, &imported))
		var addresses, persons, links int64
		check(db.Model(&models.Address{}).Count(&addresses).Error)
		check(db.Model(&models.Contact{}).Count(&persons).Error)
		check(db.Model(&models.ContactVaultUser{}).Count(&links).Error)
		t.Logf("imported=%d skipped=%d errors=%v contacts=%d addresses=%d links=%d", imported.ImportedCount, imported.SkippedCount, imported.Errors, persons, addresses, links)
		if imported.ImportedCount != 2 || imported.SkippedCount != 1 || len(imported.Errors) != 1 || len(imported.Contacts) != 2 || persons != 2 || addresses != 2 || links != 2 || imported.Contacts[0].FirstName != "Pine Reader" || imported.Contacts[1].FirstName != "Ash Reader" {
			t.Fatal("incorrect isolation", imported)
		}
	} else if continuation != "" {
		var imported dto.VCardImportResponse
		check(json.Unmarshal(parseResponse(t, result).Data, &imported))
		wantSkipped := 0
		if continuation == "unfinished" {
			wantSkipped = 1
		}
		t.Logf("imported=%d skipped=%d errors=%d", imported.ImportedCount, imported.SkippedCount, len(imported.Errors))
		if imported.ImportedCount != 2 || imported.SkippedCount != wantSkipped || len(imported.Errors) != wantSkipped || len(imported.Contacts) != 2 {
			t.Fatalf("imported=%d skipped=%d expected 2 and %d", imported.ImportedCount, imported.SkippedCount, wantSkipped)
		}
		phones := map[string]string{"Pine Reader": "5550101", "Ash Reader": "5550102"}
		for _, person := range imported.Contacts {
			rec := ts.doRequest("GET", "/api/vaults/"+vault+"/contacts/"+person.ID+"/vcard", "", token)
			card, err := vcard.NewDecoder(rec.Body).Decode()
			check(err)
			name := card.Value("FN")
			t.Logf("export %s %s %s", name, card.Value("TEL"), card.Value("BDAY"))
			if phones[name] == "" || len(card["TEL"]) != 1 || !strings.Contains(card.Value("TEL"), phones[name]) || card.Value("BDAY") != "1992-04-09" {
				t.Error("invalid exported contact")
			}
			delete(phones, name)
		}
		if len(phones) != 0 {
			t.Fatal("missing contacts", phones)
		}
	} else if datedCards > 1 && (!strings.Contains(result.Body.String(), `"imported_count":3`) || strings.Contains(result.Body.String(), `"skipped_count":0`)) {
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
	t.Logf("per destination writes=%v", writes)
	for _, state := range states {
		path := paths[state.AddressBookSubscriptionID] + state.ContactID + ".vcf"
		if !expected[path] || state.DistantEtag != "published" || state.PushRequested || state.PendingCreate || state.PushLeaseUntil != nil || writes[path] != 1 {
			t.Fatalf("missing or repeated confirmed card %s: %v", path, writes)
		}
	}
}

func TestEncodedVCardBirthdayImport(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "garden@example.org")
	vault := ts.createTestVault(t, token, "Garden").ID
	prefix := "/api/vaults/" + vault + "/contacts"
	const birthday = "BDAY:1992-04-11"
	const next = "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Willow\r\nBDAY:20050810\r\nEND:VCARD\r\n"
	for _, tc := range []struct {
		name, property string
		broken         bool
	}{
		{"plain", "NOTE:Back garden", false},
		{"property_text", "NOTE;ENCODING=QUOTED-PRINTABLE:Contact=\r\nTEL:123", false},
		{"birthday_prefix", "NOTE;ENCODING=QUOTED-PRINTABLE:Contact=\r\nBDAY:19920411Tomorrow=\r\n=21", false},
		{"birthday_suffix", "NOTE;ENCODING=QUOTED-PRINTABLE:Contact=\r\nitem1.BDAY:--0229T123456Zlater", false},
		{"broken_before_timestamp", "NOTE;ENCODING=QUOTED-PRINTABLE:Back=\r\nBDAY:19920411T123456Z", true},
		{"punctuated_time", "NOTE;ENCODING=QUOTED-PRINTABLE:Visit=20=\r\nDr. Rivera at 11:30", false},
		{"time", "NOTE;ENCODING=QUOTED-PRINTABLE:Visit=20=\r\nat 11:30", false},
		{"uri", "NOTE;ENCODING=QUOTED-PRINTABLE:Visit=20=\r\nour=20=\r\nftp://files.example.org/map", false},
		{"encoded_uri", "NOTE;ENCODING=QUOTED-PRINTABLE:Visit=20=\r\nour=20=\r\nftp=3A//files.example.org/map", false},
		{"soft_spaces", "NOTE;ENCODING=QUOTED-PRINTABLE:Visit=\r\n our=\r\n site", false},
		{"broken_before_group", "NOTE;ENCODING=QUOTED-PRINTABLE:Back=\r\nitem1.BDAY:19920411", true},
		{"broken_escape", "NOTE;ENCODING=QUOTED-PRINTABLE:Back=ZZ", true},
		{"quoted_printable_soft_break", "NOTE;ENCODING=QUOTED-PRINTABLE:Back=20=\r\ngarden", false},
		{"base64_photo", "PHOTO;GIF;ENCODING=BASE64:\r\nR0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw==\r\n", false},
		{"truncated_note", "NOTE;ENCODING=QUOTED-PRINTABLE:Back=", true},
		{"truncated_photo", "PHOTO;ENCODING=BASE64:\r\nQUJ", true},
		{"invalid_name", "item.one.BDAY:19920411", true},
		{"invalid_quote", "NOTE;X-NAME=\"garden:Back", true},
	} {
		for _, first := range []bool{true, false} {
			t.Run(tc.name, func(t *testing.T) {
				a, b := birthday, tc.property
				if first {
					a, b = b, a
				}
				card := "BEGIN:VCARD\r\nVERSION:2.1\r\nN:;Cedar;;;\r\nFN:Cedar\r\nTEL;HOME:5550101\r\n" + a + "\r\n" + b + "\r\nEND:VCARD\r\n"
				rec := ts.doMultipartUpload(t, prefix+"/import", token, "file", "garden.vcf", "text/vcard", []byte(card+next))
				var result dto.VCardImportResponse
				if rec.Code != 201 || json.Unmarshal(parseResponse(t, rec).Data, &result) != nil {
					t.Fatal(rec.Code, rec.Body.String())
				}
				expected := map[string]string{"Willow": "20050810"}
				if !tc.broken {
					expected["Cedar"] = "19920411"
				}
				t.Logf("%s beforeBirthday=%t imported=%d skipped=%d errors=%v", ts.db.Dialector.Name(), first, result.ImportedCount, result.SkippedCount, result.Errors)
				if result.ImportedCount != len(expected) || result.SkippedCount != 2-len(expected) || len(result.Errors) != result.SkippedCount {
					t.Error("incorrect card counts")
				}
				for _, person := range result.Contacts {
					get := ts.doRequest("GET", prefix+"/"+person.ID+"/vcard", "", token)
					card, err := vcard.NewDecoder(get.Body).Decode()
					name := card.Value("FN")
					if get.Code != 200 || err != nil || expected[name] == "" || strings.ReplaceAll(card.Value("BDAY"), "-", "") != expected[name] || name == "Cedar" && !strings.Contains(card.Value("TEL"), "5550101") {
						t.Fatalf("wrong export: %d %v %v", get.Code, card, err)
					}
					t.Log(name, card.Value("BDAY"), card.Value("TEL"))
					delete(expected, name)
				}
				if len(expected) > 0 {
					t.Errorf("missing %v", expected)
				}
			})
		}
	}
}

func TestInvalidContactTransferAbortsUpload(t *testing.T) {
	const prefix = "BEGIN:VCARD\r\nVERSION:2.1\r\nFN:Cedar\r\n"
	const end = "\r\nEND:VCARD\r\n"
	const good = "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Willow\r\nBDAY:--0229" + end
	for _, tc := range []struct{ name, field string }{
		{"escape", "BDAY;ENCODING=QUOTED-PRINTABLE:1992=ZZ0411"},
		{"bare_birthday", "BDAY;QUOTED-PRINTABLE:1992=ZZ0411"},
		{"bare_phone", "TEL;BASE64:KzEyMw=="},
		{"continued_bare_phone", "NOTE;QUOTED-PRINTABLE:Read=\r\nBEGIN:VCARD\r\nTEL;BASE64:%%%"},
		{"encoded_phone", "item1.TEL;ENCODING=BASE64:KzEyMw=="},
		{"grouped", "item1.tel;ENCODING=b:%%%"},
		{"note_before_birthday", "NOTE;ENCODING=QUOTED-PRINTABLE:Contact=\r\nBDAY:19920411Tomorrow=\r\n=21\r\nBDAY;ENCODING=QUOTED-PRINTABLE:19=ZZ"},
		{"marker_before_phone", "NOTE;ENCODING=QUOTED-PRINTABLE:Read=\r\nBEGIN:VCARD\r\nTEL;ENCODING=b:%%%"},
		{"marker_before_birthday", "NOTE;ENCODING=QUOTED-PRINTABLE:Read=\r\nEND:VCARD\r\nBDAY;ENCODING=QUOTED-PRINTABLE:19=ZZ"},
		{"note_before_phone", "NOTE;ENCODING=QUOTED-PRINTABLE:Contact=\r\nBDAY:19920411Tomorrow=\r\n=21\r\nTEL;ENCODING=b:%%%"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := setupTestServerWithStorage(t)
			token, _ := ts.registerTestUser(t, "garden@example.org")
			vault := ts.createTestVault(t, token, tc.name).ID
			path := "/api/vaults/" + vault + "/contacts/import"
			upload := func(body string) int {
				return ts.doMultipartUpload(t, path, token, "file", "garden.vcf", "text/vcard", []byte(body)).Code
			}
			check := func(status, want int, count int64) {
				t.Helper()
				for _, model := range []any{&models.Contact{}, &models.ContactVaultUser{}, &models.ContactImportantDate{}} {
					var n int64
					if err := ts.db.Model(model).Count(&n).Error; err != nil || n != count || status != want {
						t.Fatalf("HTTP %d, %T count=%d, error=%v, expected %d and %d", status, model, n, err, want, count)
					}
				}
				t.Logf("HTTP %d contacts, links and dates each %d", status, count)
			}
			bad := prefix + tc.field + end
			check(upload(bad+good), 400, 0)
			check(upload(good+bad), 400, 0)
			check(upload(good+prefix+"BDAY:19920411"+end), 201, 2)
		})
	}
}

func TestTransferBirthdayFileIsolation(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "grove@example.org")
	vault := ts.createTestVault(t, token, "Grove")
	path := "/api/vaults/" + vault.ID + "/contacts"
	const prefix = "BEGIN:VCARD\r\nVERSION:2.1\r\nFN:Cedar\r\n"
	const end = "\r\nEND:VCARD\r\n"
	const next = "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Willow\r\nBDAY:--0229" + end
	for _, tc := range []struct{ name, card, expected, bday string }{
		{"binary", prefix + "BDAY;ENCODING=b:20240815" + end, "Cedar", ""},
		{"base64", prefix + "BDAY;ENCODING=BASE64:20240815" + end, "Cedar", ""},
		{"unsupported_phone_charset", prefix + "TEL;CHARSET=UNKNOWN:123" + end, "", ""},
		{"duplicate_phone_charset", prefix + "TEL;CHARSET=UTF-8;CHARSET=UTF-8:123" + end, "", ""},
		{"unsupported_birthday_encoding", prefix + "BDAY;ENCODING=UNKNOWN:19920411" + end, "", ""},
		{"empty", prefix + "BDAY;ENCODING=:20240815" + end, "", ""},
		{"duplicate", prefix + "BDAY;ENCODING=b;ENCODING=b:20240815" + end, "", ""},
		{"begin_text", prefix + "NICKNAME;ENCODING=QUOTED-PRINTABLE:Read=\r\nBEGIN:VCARD\r\nBDAY:19920411" + end, "Cedar", "19920411"},
		{"end_text", prefix + "NICKNAME;ENCODING=QUOTED-PRINTABLE:Read=\r\nEND:VCARD\r\nBDAY:19920411" + end, "Cedar", "19920411"},
		{"unclosed", prefix + "NOTE;ENCODING=QUOTED-PRINTABLE:Back=\r\n", "", ""},
		{"truncated", prefix + "NOTE;ENCODING=QUOTED-PRINTABLE:Back=" + end, "", ""},
		{"before_group", prefix + "NOTE;ENCODING=QUOTED-PRINTABLE:Back=\r\nitem1.BDAY:19920411" + end, "", ""},
		{"before_version", "BEGIN:VCARD\r\nFN:Bad\r\nNOTE;ENCODING=QUOTED-PRINTABLE:Back=\r\nVERSION:2.1" + end, "", ""},
		{"invalid_utf8", prefix + "ADR;CHARSET=UTF-8;ENCODING=QUOTED-PRINTABLE:;;Broken=C3;Town;;;\r\nBDAY:19920411" + end, "", ""},
		{"utf8", "BEGIN:VCARD\r\nVERSION:2.1\r\nFN;CHARSET=UTF-8;ENCODING=QUOTED-PRINTABLE:Caf=\r\n=C3=A9\r\nBDAY;ENCODING=QUOTED-PRINTABLE:1992=2D04=2D11" + end, "Café", "19920411"},
		{"fold", prefix + "BDAY:1992\r\n 0411" + end, "Cedar", "19920411"},
		{"apple", prefix + "BDAY;X-APPLE-OMIT-YEAR=1604:16040229" + end, "Cedar", "--0229"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := ts.doMultipartUpload(t, path+"/import", token, "file", "garden.vcf", "text/vcard", []byte(tc.card+next))
			var result dto.VCardImportResponse
			if rec.Code != 201 || json.Unmarshal(parseResponse(t, rec).Data, &result) != nil {
				t.Fatal(rec.Code)
			}
			want := map[string]string{"Willow": "--0229"}
			if tc.expected != "" {
				want[tc.expected] = tc.bday
			}
			if result.ImportedCount != len(want) || result.SkippedCount != 2-len(want) || len(result.Errors) != result.SkippedCount {
				t.Fatalf("incorrect count %+v", result)
			}
			for _, person := range result.Contacts {
				res := ts.doRequest("GET", path+"/"+person.ID+"/vcard", "", token)
				card, e := vcard.NewDecoder(res.Body).Decode()
				name := card.Value("FN")
				date, ok := want[name]
				if name == "Cedar" && strings.HasSuffix(tc.name, "_text") {
					marker := strings.ToUpper(strings.TrimSuffix(tc.name, "_text")) + ":VCARD"
					if card.Value("NICKNAME") != "Read"+marker {
						t.Errorf("lost nickname %q", card.Value("NICKNAME"))
					}
				}
				t.Log(name, card.Value("BDAY"))
				if e != nil || res.Code != 200 || !ok || (date == "--0229" && card.Value("BDAY") != "--0229" && card.Value("BDAY") != "--02-29") || strings.ReplaceAll(card.Value("BDAY"), "-", "") != strings.ReplaceAll(date, "-", "") {
					t.Fatalf("incorrect re-export %v %v", card, e)
				}
				delete(want, name)
			}
			if len(want) != 0 {
				t.Fatal("missing", want)
			}
		})
	}
}

func TestLegacyBirthdayTextAndVersion(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "orchard@example.org")
	const version = "VERSION:2.1\r\n"
	for _, tc := range []struct {
		name, charset, encoded, want string
		late                         bool
	}{
		{"latin1", "ISO-8859-1", "Andr=E9", "André", false},
		{"latin1_utf8_bytes", "ISO-8859-1", "Andr=C3=A9", "Andr\u00c3\u00a9", false},
		{"utf8", "UTF-8", "Andr=C3=A9", "André", false},
		{"version_last", "UTF-8", "Andr=C3=A9", "André", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := "/api/vaults/" + ts.createTestVault(t, token, tc.name).ID + "/contacts"
			param := ";CHARSET=" + tc.charset + ";ENCODING=QUOTED-PRINTABLE:"
			body := "N" + param + ";" + tc.encoded + ";;;\r\nFN" + param + tc.encoded + "\r\n"
			body += "NOTE;ENCODING=QUOTED-PRINTABLE:Visit=20=\r\nour=20=\r\nftp://files.example.org/map\r\nPHOTO;GIF;ENCODING=BASE64:\r\nQUJD\r\nREVG\r\n\r\nitem1.BDAY:1992-04-11\r\nTEL;HOME;VOICE:123\r\n"
			if tc.late {
				body += version
			} else {
				body = version + body
			}
			raw := "BEGIN:VCARD\r\n" + body + "END:VCARD\r\nBEGIN:VCARD\r\nVERSION:4.0\r\nFN:Willow\r\nBDAY:20050810\r\nEND:VCARD\r\n"
			upload := ts.doMultipartUpload(t, path+"/import", token, "file", "orchard.vcf", "text/vcard", []byte(raw))
			t.Logf("%s status=%d input=%q", ts.db.Dialector.Name(), upload.Code, raw)
			var result dto.VCardImportResponse
			if upload.Code != 201 || json.Unmarshal(parseResponse(t, upload).Data, &result) != nil || result.ImportedCount != 2 || result.SkippedCount != 0 || len(result.Errors) != 0 {
				t.Fatal(upload.Body.String())
			}
			want := map[string]string{tc.want: "19920411", "Willow": "20050810"}
			for _, person := range result.Contacts {
				detail := path + "/" + person.ID
				rec := ts.doRequest("GET", detail+"/vcard", "", token)
				if rec.Code != 200 || !utf8.Valid(rec.Body.Bytes()) {
					t.Fatalf("invalid export status=%d bytes=%x", rec.Code, rec.Body.Bytes())
				}
				card, err := vcard.NewDecoder(rec.Body).Decode()
				name := card.Value("FN")
				day, ok := want[name]
				get := ts.doRequest("GET", detail, "", token)
				var contact dto.ContactResponse
				t.Logf("name=%q bytes=%x birthday=%s", name, name, card.Value("BDAY"))
				if err != nil || !ok || strings.ReplaceAll(card.Value("BDAY"), "-", "") != day || person.FirstName != name || get.Code != 200 || json.Unmarshal(parseResponse(t, get).Data, &contact) != nil || contact.FirstName != name {
					t.Fatalf("invalid contact or birthday %v %v", card, err)
				}
				delete(want, name)
			}
			if len(want) > 0 {
				t.Fatal("missing contacts", want)
			}
		})
	}
}
