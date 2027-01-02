package dav

import (
	"bytes"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/labstack/echo/v5"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/internal/testutil"
	"github.com/naiba/bonds/pkg/avatar"
)

func TestDeviceBirthdayMedia(t *testing.T) {
	const logo = "item8.LOGO;VALUE=\"BiNaRy\":cid:logo@example.org"
	for _, tc := range []struct {
		name, property string
		hidden         bool
		status         int
	}{
		{"literal_charset_valid", "NOTE;CHARSET=UTF-16LE:\xfd\xff\r\nBDAY:19920412", false, 201},
		{"literal_charset_invalid", "NOTE;CHARSET=UTF-16LE:\xfd\xff\x00\xd8\r\nBDAY:19920412", false, 400},
		{"directory_invalid", "item1.ORG-DIRECTORY:https://example.org/ok\r\nitem7.OrG-DiReCtOrY:https://directory.example.org:8\r\n x43/a,b;c", false, 400},
		{"directory_valid", "item1.ORG-DIRECTORY:https://example.org/ok\r\nitem7.OrG-DiReCtOrY:https://directory.example.org:8\r\n 443/a,b;c", false, 201},
		{"literal_quoted", "item4.SOUND;VALUE=uri:cid:desk.%22voice+tag%22%40example.org\r\nBDAY:19920412", false, 201},
		{"literal_atom", "item4.SOUND;VALUE=uri:cid:desk.voice+tag%40example.org\r\nBDAY:19920412", false, 201},
		{"contact_invalid", "item8.CONTACT-URI:https://contact.example.org/form%ZZ", false, 400},
		{"contact_valid", "item8.CONTACT-URI:https://contact.example.org/form%25", false, 201},
		{"social_invalid", "SOCIALPROFILE;SERVICE-TYPE=Mastodon:https://example.org/@river%ZZ", false, 400},
		{"social_valid", "SOCIALPROFILE;SERVICE-TYPE=Mastodon:https://example.org/@river%25", false, 201},
		{"author_invalid", "item4.NOTE;AUTHOR=\"https://directory.example.org/a,b%ZZ\":Reviewed", false, 400},
		{"author_valid", "item4.NOTE;AUTHOR=\"https://directory.example.org/a,b%25\":Reviewed", false, 201},
		{"map_invalid", "item1.CLIENTPIDMAP:7;https://cal.example.org/a;b?x=%2\r\n G", false, 400},
		{"map_valid", "item1.CLIENTPIDMAP:7;https://cal.example.org/a;b?x=%2\r\n F", false, 201},
		{"location_invalid", "item2.ADR;GEO=\"geo:40.1,5.2;u=1;ref=x%2\r\n G\":;;River;Forest;;;", false, 400},
		{"location_valid", "item2.ADR;GEO=\"geo:40.1,5.2;u=1;ref=x%2\r\n F\":;;River;Forest;;;", false, 201},
		{"legacy_media_caluri_invalid", "item3.CaLuRI:https://example.org/a,b%\r\n 4", false, 400},
		{"legacy_media_caluri_valid", "item3.CaLuRI:https://example.org/a,b%\r\n 41", false, 201},
		{"legacy_media_caladruri_invalid", "item3.calAdrURI:https://example.org/a,b%\r\n 4", false, 400},
		{"legacy_media_caladruri_valid", "item3.calAdrURI:https://example.org/a,b%\r\n 41", false, 201},
		{"legacy_media_fburl_invalid", "item3.fBuRl:https://example.org/a,b%\r\n 4", false, 400},
		{"legacy_media_fburl_valid", "item3.fBuRl:https://example.org/a,b%\r\n 41", false, 201},
		{"legacy_media_capuri_invalid", "item3.cAPurI:https://example.org/a,b%\r\n 4", false, 400},
		{"legacy_media_capuri_valid", "item3.cAPurI:https://example.org/a,b%\r\n 41", false, 201},
		{"literal_mixed", "item4.SOUND;VALUE=uri:cid:Voice+tag%40%5BiPv6%3A2001%3A\r\n db8%3A%3Ab%5D\r\nBDAY:19920412", false, 201},
		{"literal_canonical", "item4.SOUND;VALUE=uri:cid:Voice+tag%40%5BIPv6%3A2001%3A\r\n db8%3A%3Ab%5D\r\nBDAY:19920412", false, 201},
		{"related_list", "item7.RELATED;VALUE=TeXt,uRi:https://example.org/person", false, 400},
		{"related_text", "item7.RELATED;VALUE=TeXt:https://example.org/person", false, 201},
		{"cid_missing", "item8.SOUND;VALUE=uri:CiD:voice+part%40", false, 400},
		{"cid_complete", "item8.SOUND;VALUE=uri:CiD:voice+part%40example.org", false, 201},
		{"cid_ip", "KEY:cid:voice+part%40%5B127.0.0.1%5D", false, 201},
		{"key_duplicate", "KEY;VALUE=text;VALUE=uri:data:;base64,QUJD", false, 400},
		{"key_reverse", "KEY;VALUE=uri;VALUE=text:data:;base64,QUJD", false, 400},
		{"key_repeated", "KEY;VALUE=uri;VALUE=uri:data:;base64,QUJD", false, 400},
		{"key_empty", "KEY;VALUE=:data:;base64,QUJD", false, 400},
		{"key_quoted", "KEY;VALUE=\"text,uri\":data:;base64,QUJD", false, 400},
		{"key_relative", "KEY;VALUE=uri:QUJD", false, 400},
		{"key_escape", "KEY:https://example.org/%ZZ", false, 400},
		{"key_text", "KEY;VALUE=text:https://example.org/%ZZ", false, 201},
		{"key_data", "KEY;VALUE=uri:data:;base64,QUJD", false, 201},
		{"key_url", "URL:https://example.org/%ZZ", false, 400},
		{"key_url_text", "URL;VALUE=text:https://example.org/person", false, 400},
		{"key_percent", "URL:https://example.org/%25", false, 201},
		{"key_note", "NOTE:https://example.org/%ZZ", false, 201},
		{"key_encoding", "KEY;ENCODING=b:QUJD", false, 400},
		{"key_hidden", "KEY;VALUE=text;VALUE=uri:data:;base64,QUJD", true, 400},
		{"logo_binary", logo, false, 400},
		{"logo_uri", strings.Replace(logo, "BiNaRy", "uri", 1), false, 201},
		{"embedded", "", false, 201},
		{"embedded_uri", "", false, 400},
		{"hidden_invalid", logo, true, 400},
		{"hidden_valid", strings.Replace(logo, "BiNaRy", "uri", 1), true, 201},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testutil.SetupTestDB(t)
			app := echo.New()
			dir := t.TempDir()
			SetupDAVRoutes(app, db, dir)
			user, email, password := createDAVHTTPTestUser(t, db)
			vault, id := createDAVHTTPTestContact(t, db, user, "Rowan", "House")
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			peer, err := services.NewContactService(db).CreateContact(vault, user, dto.CreateContactRequest{FirstName: "Ash"})
			check(err)
			var birth models.ContactImportantDateType
			check(db.First(&birth, "vault_id=? AND internal_type=?", vault, "birthdate").Error)
			_, err = services.NewImportantDateService(db).Create(id, vault, dto.CreateImportantDateRequest{ContactImportantDateTypeID: &birth.ID, Label: "Birthday", Year: new(1992), Month: new(4), Day: new(11), DatePrecision: "full", RemindMe: new(true)})
			check(err)
			photo := avatar.GenerateInitials("Rowan House", 32)
			if tc.property == "" {
				_, err = services.NewVaultFileService(db, dir).UploadContactAvatar(id, vault, user, "portrait.png", "image/png", int64(len(photo)), bytes.NewReader(photo))
			} else {
				fields := []string{"birthday"}
				if tc.hidden {
					fields = []string{"address"}
				}
				_, err = services.NewCardDAVMemberSyncService(db).Update(vault, user, dto.UpdateCardDAVMemberSyncRequest{Match: "all", SyncFields: fields})
			}
			check(err)
			send := func(target, body, tag string) *httptest.ResponseRecorder {
				method := "GET"
				if body != "" {
					method = "PUT"
				}
				req := httptest.NewRequest(method, "/dav/addressbooks/"+user+"/"+vault+"/"+target+".vcf", strings.NewReader(body))
				req.SetBasicAuth(email, password)
				req.Header.Set("Content-Type", "text/vcard")
				if tag != "" {
					req.Header.Set("If-Match", tag)
				}
				w := httptest.NewRecorder()
				app.ServeHTTP(w, req)
				return w
			}
			read := func(target string) (string, string) {
				r := send(target, "", "")
				if r.Code != 200 || r.Header().Get("ETag") == "" || !strings.Contains(r.Body.String(), "UID:"+target) {
					t.Fatal(r.Code, r.Body.String())
				}
				return r.Body.String(), r.Header().Get("ETag")
			}
			original, tag := read(id)
			other, peerTag := read(peer.ID)
			before := calendarSnapshot(t, db)
			if len(before.Dates) != 1 || len(before.Reminders) != 1 || len(before.Schedules) != 1 || before.Schedules[0].ScheduledAt.Day() != 11 || strings.Contains(original, "BDAY:") == tc.hidden {
				t.Fatal("unexpected starting calendar")
			}
			body := "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:" + id + "\r\nFN:Elm\r\nN:;Elm;;;\r\n" + tc.property + "\r\nEND:VCARD\r\n"
			if tc.property != "" && !strings.Contains(tc.property, "LOGO;") && !strings.HasPrefix(tc.name, "legacy_media_") {
				body = strings.Replace(body, "VERSION:3.0", "VERSION:4.0", 1)
			}
			verifyPhoto := func(raw string) {
				card, err := vcard.NewDecoder(strings.NewReader(raw)).Decode()
				check(err)
				assertCardDAVPhoto(t, card, photo, "PNG")
			}
			if tc.property == "" {
				verifyPhoto(original)
				body = strings.ReplaceAll(strings.ReplaceAll(original, "19920411", "19920412"), "1992-04-11", "1992-04-12")
				if body == original {
					t.Fatal("missing birthday")
				}
				if tc.status == 400 {
					body = strings.Replace(body, "PHOTO;", "PHOTO;VALUE=uri;", 1)
				}
			}
			response := send(id, body, tag)
			after, now := read(id)
			got := calendarSnapshot(t, db)
			t.Logf("%s PUT If-Match=%s input=%q expected=%d HTTP=%d same tag=%t dates/reminders/pending=%d/%d/%d", db.Dialector.Name(), tag, body, tc.status, response.Code, tag == now, len(got.Dates), len(got.Reminders), len(got.Schedules))
			if response.Code != tc.status {
				t.Errorf("unexpected status %d", response.Code)
			}
			if second, later := read(peer.ID); second != other || later != peerTag {
				t.Error("independent contact changed")
			}
			if tc.property == "" {
				verifyPhoto(after)
			}
			if tc.status == 400 {
				var requests int64
				check(db.Model(&models.ContactSubscriptionState{}).Where("push_requested = ?", true).Count(&requests).Error)
				if requests != 0 {
					t.Fatal("unexpected publication", requests)
				}
				if original != after || now != tag || !reflect.DeepEqual(before, got) {
					t.Error("invalid media authorized a replacement")
				}
				return
			}
			if now == tag || send(id, body, tag).Code != 412 {
				t.Error("stale replacement succeeded")
			}
			switch {
			case tc.hidden:
				if !reflect.DeepEqual(before, got) {
					t.Error("deleted hidden birthday")
				}
			case tc.property != "" && !strings.HasPrefix(tc.name, "literal_"):
				if len(got.Dates)+len(got.Reminders)+len(got.Schedules) != 0 {
					t.Error("omission did not clear birthday")
				}
			default:
				if len(got.Dates) != 1 || got.Dates[0].ID != before.Dates[0].ID || *got.Dates[0].Day != 12 || len(got.Reminders) != 1 || got.Reminders[0].ID != before.Reminders[0].ID || *got.Reminders[0].Day != 12 || len(got.Schedules) != 1 || got.Schedules[0].ContactReminderID != before.Reminders[0].ID || got.Schedules[0].ScheduledAt.Day() != 12 || got.Schedules[0].ScheduledAt.Month() != 4 {
					t.Fatal("photo round trip lost birthday or schedule")
				}
			}
		})
	}
}
