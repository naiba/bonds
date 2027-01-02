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
	const photoURI = "item5.PHOTO;VALUE=uri:DaTa:image/png;BaSe64,+/8\r\n "
	const august = "item2.BDAY;cAlScAlE=gregorian;VALUE=date:20240815"
	for _, tc := range []struct{ name, bad, good string }{
		{"charset", "NOTE;CHARSET=UTF-16LE:X\r\n" + august, "NOTE;CHARSET=UTF-8:\uFFFD\r\n" + august},
		{"directory", "item7.ORG-DIRECTORY:https://directory.example.org/list?ref=%3Z", "item7.ORG-DIRECTORY:https://directory.example.org/list?ref=%3A"},
		{"quoted_content_id", "SOUND:cid:%22voice%20part%40example.org", "SOUND:cid:%22voice%20part%22%40example.org"},
		{"contact", "item8.CONTACT-URI:https://contact.example.org/form%ZZ", "item8.CONTACT-URI:https://contact.example.org/form%25"},
		{"social", "SOCIALPROFILE;SERVICE-TYPE=Mastodon:https://example.org/@river%ZZ", "SOCIALPROFILE;SERVICE-TYPE=Mastodon:https://example.org/@river%25"},
		{"author", "item4.NOTE;AUTHOR=\"https://directory.example.org/a,b%ZZ\":Reviewed", "item4.NOTE;AUTHOR=\"https://directory.example.org/a,b%25\":Reviewed"},
		{"map", "item1.CLIENTPIDMAP:7;https://cal.example.org/a;b?x=%2\r\n G", "item1.CLIENTPIDMAP:7;https://cal.example.org/a;b?x=%2\r\n F"},
		{"location", "item2.ADR;GEO=\"geo:40.1,5.2;u=1;ref=x%2\r\n G\":;;River;Forest;;;", "item2.ADR;GEO=\"geo:40.1,5.2;u=1;ref=x%2\r\n F\":;;River;Forest;;;"},
		{"legacy_media_caluri", "item3.CaLuRI:https://example.org/a,b%\r\n 4", "item3.CaLuRI:https://example.org/a,b%\r\n 41"},
		{"legacy_media_caladruri", "item3.calAdrURI:https://example.org/a,b%\r\n 4", "item3.calAdrURI:https://example.org/a,b%\r\n 41"},
		{"legacy_media_fburl", "item3.fBuRl:https://example.org/a,b%\r\n 4", "item3.fBuRl:https://example.org/a,b%\r\n 41"},
		{"legacy_media_capuri", "item3.cAPurI:https://example.org/a,b%\r\n 4", "item3.cAPurI:https://example.org/a,b%\r\n 41"},
		{"literal_family", "item4.LOGO:cid:Voice+tag%40%5BiPv6%3A127.0.0.1%5D", "item4.LOGO:cid:Voice+tag%40%5BiPv6%3A2001%3Adb8%3A%3Ab%5D"},
		{"cid_domain", "item8.SOUND;VALUE=uri:CiD:voice+part%40", "item8.SOUND;VALUE=uri:CiD:voice+part%40example.org"},
		{"legacy_media_google", "item1.URL:http\\://example.org/%ZZ", "item1.URL:http\\://example.org/visit"},
		{"reference_move_key", "KEY;VALUE=text;VALUE=uri:data:;base64,QUJD", august},
		{"reference_move_escape", "KEY:https://example.org/%ZZ", august},
		{"reference_move_empty", "item4.LOGO;VALUE=uri:cid:", august},
		{"reference_move_tag", august, august},
		{"header_escape", "item7.PHOTO;VALUE=uri:data:image/png;name=A%ZZB;base64,QUJD", "item7.PHOTO;VALUE=uri:data:image/png;name=A%25B;base64,QUJD"},
		{"bare_parameter", "PHOTO:data:image/png;size;base64,QUJD", "PHOTO:data:image/png;size=3;base64,QUJD"},
		{"flag_space", "LOGO:data:image/png;base64 ,QUJD", "LOGO:data:image/png;base64,QUJD"},
		{"relative_media", "SOUND:relative.wav", "SOUND:https://example.org/relative.wav"},
		{"link_escape", "PHOTO:https://example.org/A%ZZB", "PHOTO:https://example.org/A%25B"},
		{"version_charset", "VERSION;CHARSET=US-ASCII:4.0", august},
		{"version_order", "VERSION;LANGUAGE=en;CHARSET=US-ASCII:4.0", august},
		{"grouped_version", "item.VERSION:4.0", august},
		{"duplicate_version", "VERSION:4.0\r\nVERSION:4.0", august},
		{"legacy_media_move_text", "PHOTO;VALUE=text:https://example.org/portrait", "PHOTO;VALUE=uri:https://example.org/portrait\r\n" + august},
		{"legacy_media_move_binary", "PHOTO;VALUE=binary:data:image/png;base64,QUJD", "PHOTO;VALUE=uri:data:image/png;base64,QUJD\r\n" + august},
		{"legacy_media_text", "PHOTO;VALUE=text:data:image/jpeg;base64,QUJ=REU=", "PHOTO;VALUE=uri:https://example.org/portrait"},
		{"legacy_media_binary", "PHOTO;VALUE=binary:data:image/jpeg;base64,QUJ=REU=", "PHOTO;VALUE=binary;ENCODING=b:QUJDREU="},
		{"text_photo", "PHOTO;VALUE=text:data:image/jpeg;base64,QUJ=REU=", "PHOTO;VALUE=uri:data:image/png;base64,+/8%3D"},
		{"binary_photo", "PHOTO;VALUE=binary:data:image/jpeg;base64,QUJ=REU=", "NOTE:data:image/jpeg;base64,QUJ=REU="},
		{"encoded_twice", "PHOTO;VALUE=uri:data:image/png;base64,+/8%253D", "PHOTO:https://example.org/picture"},
		{"conflicting_value", "PHOTO;VALUE=text;VALUE=uri:data:image/jpeg;base64,QUJ=REU=", "PHOTO;GIF;ENCODING=BASE64:QUJDREU="},
		{"duplicate_marker", "PHOTO:data:image/jpeg;base64;base64,QUJDREU=", "BDAY:"},
		{"photo_uri", photoURI + "%3DAA%3D%3D", photoURI + "AAA%3D%3D"},
		{"bad_padding", "PHOTO:data:image/jpeg;base64,QUJ=REU=", "PHOTO:data:image/jpeg;base64,QUJDREU="},
		{"encoded_name", "N;ENCODING=b:QUJD", august},
		{"encoded_title", "TITLE;ENCODING=QUOTED-PRINTABLE:Office=20East", august},
		{"encoded_phone", "TEL;ENCODING=b:KzEyMw==", "TEL;ENCODING=8bit:+123\r\n" + august},
		{"bare_encoding", "BDAY;ENCODING:20240815", august},
		{"bare_photo_encoding", "PHOTO;ENCODING:QUJ", "TEL;HOME;VOICE:555"},
		{"bare_calendar", "item2.BDAY;cAlScAlE;VALUE=date:20240815", august},
		{"bare_value", "item2.BDAY;VaLuE:20240815", "BDAY;VALUE=text:"},
		{"bare_charset", "FN;CHARSET:Name", "BDAY:"},
		{"text", "BDAY;VALUE=text:20240815", "NOTE:data:image/jpeg;base64,QUJ=REU=\r\nPHOTO:https://example.org/photo"},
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
			var prior models.ContactReminderScheduled
			check(db.First(&prior, "contact_reminder_id=?", original.ID).Error)
			const path = "/people/cedar.vcf"
			destination, deleted := path, ""
			if tc.name == "rename" || strings.HasPrefix(tc.name, "reference_move") || strings.HasPrefix(tc.name, "legacy_media_move") {
				destination = "/people/leaf.vcf"
				deleted = `<d:response><d:href>/people/cedar.vcf</d:href><d:status>HTTP/1.1 404 Not Found</d:status></d:response>`
			}
			properties := make(chan string, 3)
			first := true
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
					data := cedarResource
					if tc.name == "rename" || tc.name == "photo" || strings.HasPrefix(tc.name, "legacy_media") {
						data = strings.Replace(data, "VERSION:4.0", "VERSION:3.0", 1)
					}
					if strings.Contains(property, "VERSION") {
						data = strings.Replace(data, "VERSION:4.0\r\n", "", 1)
					}
					data = strings.Replace(data, "BDAY:19920411", property, 1)
					reply := davAddressResult(destination, `"new"`, data)
					if tc.name == "reference_move_tag" && first {
						// A tag for this href and a body for another one cannot be paired.
						reply = strings.Replace(reply, "<c:address-data>", "</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response><d:response><d:href>/people/other.vcf</d:href><d:propstat><d:prop><c:address-data>", 1)
						first = false
					}
					writeDavAddressResults(w, reply)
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
				var owner models.Contact
				check(db.First(&owner, "id=?", contact.ID).Error)
				if tc.name == "encoded_phone" {
					var phones []models.ContactInformation
					check(db.Find(&phones, "contact_id=?", contact.ID).Error)
					if i == 0 && len(phones) != 0 || i > 0 && (len(phones) != 1 || phones[0].Data != "+123") {
						t.Errorf("step %d: unexpected phones %+v", i, phones)
					}
				}
				if i == 0 && (owner.FirstName == nil || *owner.FirstName != "Cedar") {
					t.Error("bad revision changed name")
				}
				if i == 0 {
					if result.Errors == 0 || *book.DistantSyncToken != "before" || state.DistantURI != path || state.DistantEtag != "old" || len(dates) != 1 || dates[0].ID != date.ID || *dates[0].Day != 11 || len(reminders) != 1 || reminders[0].ID != original.ID || len(rows) != 1 || rows[0].ContactReminderID != original.ID || rows[0].ID != prior.ID || !rows[0].ScheduledAt.Equal(prior.ScheduledAt) || rows[0].ScheduledAt.Day() != 11 {
						t.Error("invalid revision changed birthday or delivery")
					}
				} else if strings.HasSuffix(tc.good, august) {
					if result.Errors != 0 || *book.DistantSyncToken != "after" || state.DistantEtag != "new" || state.DistantURI != destination || len(dates) != 1 || dates[0].ID != date.ID || *dates[0].Year != 2024 || *dates[0].Month != 8 || *dates[0].Day != 15 || len(reminders) != 1 || reminders[0].ID != original.ID || len(rows) != 1 || rows[0].ContactReminderID != original.ID || rows[0].UserNotificationChannelID != prior.UserNotificationChannelID || rows[0].ScheduledAt.Month() != 8 || rows[0].ScheduledAt.Day() != 15 || i == 2 && result.Updated != 0 {
						t.Fatal("corrected version did not reschedule once")
					}
				} else if result.Errors != 0 || *book.DistantSyncToken != "after" || state.DistantURI != destination || state.DistantEtag != "new" || len(dates)+len(reminders)+len(rows) != 0 || i == 2 && result.Updated != 0 {
					t.Fatal("legitimate omission or replay failed")
				}
			}
		})
	}
}
