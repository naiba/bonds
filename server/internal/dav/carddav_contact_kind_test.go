package dav

import (
	"bytes"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/labstack/echo/v5"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/internal/testutil"
)

func TestContactKindBirthdayRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name, kind, wire, want string
		preferred              bool
	}{
		{"quoted", `北区;desk:"a\b"`, "", `北区;desk:"a\b"`, false},
		{"separator", `北区;desk:a\b`, "", `北区;desk:a\b`, false},
		{"comma", "zeta,pref", `"zeta\,pref"`, "zeta,pref", false},
		{"list", "zeta,pref", `"zeta,pref"`, "zeta", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testutil.SetupTestDB(t)
			app := echo.New()
			SetupDAVRoutes(app, db, t.TempDir())
			user, email, password := createDAVHTTPTestUser(t, db)
			vault, id := createDAVHTTPTestContact(t, db, user, "River", "Hill")
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			var birth models.ContactImportantDateType
			check(db.First(&birth, "vault_id=? AND internal_type=?", vault, "birthdate").Error)
			_, err := services.NewImportantDateService(db).Create(id, vault, dto.CreateImportantDateRequest{ContactImportantDateTypeID: &birth.ID, Label: "Birthday", Year: new(1992), Month: new(4), Day: new(11), DatePrecision: "full", RemindMe: new(true)})
			check(err)
			family, key, value := "email", "EMAIL", "river@example.org"
			if tc.wire != "" {
				family, key, value = "phone", "TEL", "+15550100"
			}
			var typ models.ContactInformationType
			check(db.First(&typ, "type=?", family).Error)
			info := services.NewContactInformationService(db)
			row, err := info.Create(id, vault, dto.CreateContactInformationRequest{TypeID: typ.ID, Data: value, Kind: "work"})
			check(err)
			_, err = info.Update(row.ID, id, vault, dto.UpdateContactInformationRequest{TypeID: typ.ID, Data: value, Kind: tc.kind, Pref: new(false)})
			check(err)
			assertRow := func(contact, kind string, pref bool) {
				t.Helper()
				var rows []models.ContactInformation
				check(db.Where("contact_id=?", contact).Find(&rows).Error)
				if len(rows) != 1 || rows[0].Kind == nil || *rows[0].Kind != kind || rows[0].Pref != pref || rows[0].Data != value || contact == id && rows[0].ID != row.ID {
					t.Fatalf("expected kind=%q preferred=%t stable original ID %d, got %+v", kind, pref, row.ID, rows)
				}
				t.Logf("kind=%q preferred=%t row=%d", *rows[0].Kind, rows[0].Pref, rows[0].ID)
			}
			assertRow(id, tc.kind, false)
			_, err = services.NewCardDAVMemberSyncService(db).Update(vault, user, dto.UpdateCardDAVMemberSyncRequest{Match: "all", SyncFields: []string{"birthday", family}})
			check(err)
			send := func(method, card, tag string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, "/dav/addressbooks/"+user+"/"+vault+"/"+id+".vcf", strings.NewReader(card))
				req.SetBasicAuth(email, password)
				req.Header.Set("Content-Type", "text/vcard")
				if tag != "" {
					req.Header.Set("If-Match", tag)
				}
				w := httptest.NewRecorder()
				app.ServeHTTP(w, req)
				return w
			}
			cards := services.NewVCardService(db)
			file, err := cards.ExportContact(id, vault)
			check(err)
			got := send("GET", "", "")
			device, tag := got.Body.String(), got.Header().Get("ETag")
			if got.Code != 200 || tag == "" {
				t.Fatal(got.Code, device)
			}
			decode := func(raw, version string, want ...string) {
				t.Helper()
				t.Logf("version=%s want TYPE=%q wire=%q", version, want, raw)
				c, err := vcard.NewDecoder(strings.NewReader(raw)).Decode()
				check(err)
				if c.Value("VERSION") != version || c.Value("BDAY") != "1992-04-11" || c.Get(key) == nil || !slices.Equal(c.Get(key).Params["TYPE"], want) {
					t.Fatalf("wrong date or parameters: %+v", c.Get(key))
				}
			}
			decode(string(file), "4.0", tc.kind)
			if tc.wire != "" {
				decode(device, "3.0", tc.kind)
				device = strings.Replace(device, `TYPE=zeta\,pref`, "TYPE="+tc.wire, 1)
				want := []string{tc.want}
				if tc.preferred {
					want = append(want, "pref")
				}
				decode(device, "3.0", want...)
				file = []byte(device)
			} else {
				decode(device, "3.0", tc.kind, "internet")
			}
			saved, err := cards.ImportVCard(vault, user, bytes.NewReader(file))
			check(err)
			if saved.ImportedCount != 1 || saved.SkippedCount != 0 {
				t.Fatal(saved)
			}
			assertRow(saved.Contacts[0].ID, tc.want, tc.preferred)
			var imported models.ContactImportantDate
			check(db.First(&imported, "contact_id=?", saved.Contacts[0].ID).Error)
			if *imported.Day != 11 || *imported.Month != 4 || *imported.Year != 1992 {
				t.Fatal(imported)
			}
			var before models.ContactReminder
			check(db.First(&before, "contact_id=?", id).Error)
			device = strings.Replace(device, "BDAY:1992-04-11", "BDAY:1992-04-12", 1)
			for _, status := range []int{201, 412} {
				r := send("PUT", device, tag)
				t.Logf("If-Match response %d", r.Code)
				if r.Code != status {
					t.Fatal(r.Code, r.Body.String())
				}
			}
			assertRow(id, tc.want, tc.preferred)
			var date models.ContactImportantDate
			var reminder models.ContactReminder
			var pending []models.ContactReminderScheduled
			check(db.First(&date, "contact_id=?", id).Error)
			check(db.First(&reminder, "important_date_id=?", date.ID).Error)
			check(db.Find(&pending, "contact_reminder_id=? AND triggered_at IS NULL", reminder.ID).Error)
			if *date.Day != 12 || *reminder.Day != 12 || before.ID != reminder.ID || len(pending) != 1 || pending[0].ScheduledAt.Day() != 12 || pending[0].ScheduledAt.Month() != 4 {
				t.Fatal(date, reminder, pending)
			}
			t.Logf("file imported=1 skipped=0 day=11 device day=12 reminder=%d scheduled=%v", reminder.ID, pending[0].ScheduledAt)
		})
	}
}
