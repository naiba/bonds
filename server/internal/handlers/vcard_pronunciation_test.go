package handlers_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/naiba/bonds/internal/dto"
)

func TestBirthdaySoundImport(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "reader@example.org")
	const reading = "item9.SoUnD;TYPE=\"x-IrMc-N\";CHARSET=ISO-8859-1;ENCODING=QUOTED-PRINTABLE:Andr=\r\n=E9;Hana;;;\r\n"
	// Mono PCM WAV with two samples, split without continuation whitespace.
	const wave = "SOUND;WAVE;ENCODING=BASE64:UklGRiYAAABXQVZF\r\nZm10IBAAAAABAAEAgB8AAIAf\r\nAAABAAgAZGF0YQIAAACAgA==\r\n"
	const logo = "item3.LOGO;TYPE=GIF;VALUE=InLiNe;ENCODING=BASE64:R0lGODlhAQABAIAAAAAA\r\nAP///ywAAAAAAQABAAAC\r\nAUwAOw==\r\n"
	for _, tc := range []struct {
		name, property string
		skipped        int
	}{
		{"quoted_part", "item8.PHOTO;VALUE=CONTENT-ID:<desk.\"voice+tag\"@example.org>\r\n", 0},
		{"quoted_uri", "item8.PHOTO;VALUE=CONTENT-ID:cid:%22voice%20part%22%40example.org\r\n", 0},
		{"quoted_unclosed", "item8.PHOTO;VALUE=CONTENT-ID:<\"voice part@example.org>\r\n", 1},
		{"literal_mixed_uri", "item8.PHOTO;VALUE=CONTENT-ID:cid:Voice+tag%40%5BiPv6%3A2001%3A\r\n db8%3A%3Ab%5D\r\n", 0},
		{"literal_mixed_part", "item8.PHOTO;VALUE=CONTENT-ID:<Voice+tag@[iPv6:2001:\r\n db8::b]>\r\n", 0},
		{"literal_canonical_uri", "item8.PHOTO;VALUE=CONTENT-ID:cid:Voice+tag%40%5BIPv6%3A2001%3A\r\n db8%3A%3Ab%5D\r\n", 0},
		{"literal_canonical_part", "item8.PHOTO;VALUE=CONTENT-ID:<Voice+tag@[IPv6:2001:\r\n db8::b]>\r\n", 0},
		{"literal_family", "PHOTO;VALUE=CONTENT-ID:<Voice+tag@[iPv6:127.0.0.1]>\r\n", 1},
		{"logo_inline", logo, 0},
		{"logo_default", strings.Replace(logo, ";VALUE=InLiNe", "", 1), 0},
		{"reference_literal", "PHOTO;VALUE=CONTENT-ID:<portrait@[127.0.0.1]>\r\n", 0},
		{"reference_wave", strings.Replace(wave, ";WAVE", ";VALUE=INLINE;WAVE", 1), 0},
		{"reference_photo", "PHOTO;VALUE=CONTENT-ID:<recording@example.org>\r\n", 0},
		{"reference_sound", "SOUND;VALUE=CONTENT-ID:<recording@example.org>\r\n", 0},
		{"reference_folded", "SOUND;TYPE=PCM;VALUE=CID:<voice.part.\r\n token@example.org>\r\n", 0},
		{"reference_link", "SOUND;VALUE=CONTENT-ID:cid:recording@example.org\r\n", 0},
		{"reference_web", "SOUND;VALUE=URL:https://example.org/recording\r\n", 0},
		{"reference_empty", "PHOTO;VALUE=CONTENT-ID:<>\r\n", 1},
		{"reference_open", "SOUND;VALUE=CID:<recording@example.org\r\n", 1},
		{"reference_repeated", "LOGO;VALUE=URL;VALUE=URL:https://example.org/logo\r\n", 1},
		{"reference_truncated", strings.Replace(logo, "Ow==", "Ow=", 1), 1},
		{"reference_encoded", strings.Replace(wave, ";WAVE", ";VALUE=CID;WAVE", 1), 1},
		{"reading", reading, 0}, {"absent", "", 0}, {"audio", wave, 0}, {"wrong_type", strings.Replace(reading, "x-IrMc-N", "WAVE", 1), 1},
		{"bare", "SOUND;X-IRMC-N:SATO;HANA;;;\r\n", 0},
		{"japanese", "SOUND;X-IRMC-N;CHARSET=UTF-8;ENCODING=QUOTED-PRINTABLE:=E3=82=B5=E3=83=88=E3=82=A6;=E3=83=8F=E3=83=8A;;;\r\n", 0},
		{"truncated", "SOUND;X-IRMC-N;ENCODING=BASE64:QUJ\r\n", 1},
		{"conflicting", "SOUND;TYPE=X-IRMC-N,WAVE:SATO;HANA;;;\r\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cards := "BEGIN:VCARD\r\nVERSION:2.1\r\nN:Sato;Hana;;;\r\nFN:Hana Sato\r\n" + tc.property + "BDAY:19920411\r\nEND:VCARD\r\nBEGIN:VCARD\r\nVERSION:2.1\r\nN:Smith;Lee;;;\r\nFN:Lee Smith\r\nBDAY:20050810\r\nEND:VCARD\r\n"
			if strings.HasPrefix(tc.name, "logo_") || strings.HasPrefix(tc.name, "quoted_") {
				cards = strings.Replace(strings.Replace(cards, "VERSION:2.1\r\n", "", 1), "BDAY:19920411", "BDAY:19920411\r\nVERSION:2.1", 1)
				t.Logf("upload %q", cards)
			}
			path := "/api/vaults/" + ts.createTestVault(t, token, tc.name).ID + "/contacts"
			r := ts.doMultipartUpload(t, path+"/import", token, "file", "family.vcf", "text/vcard", []byte(cards))
			var result dto.VCardImportResponse
			if r.Code != 201 || json.Unmarshal(parseResponse(t, r).Data, &result) != nil {
				t.Fatal(r.Code)
			}
			t.Logf("%s property=%q want skipped=%d HTTP=%d imported=%d skipped=%d errors=%v", ts.db.Dialector.Name(), tc.property, tc.skipped, r.Code, result.ImportedCount, result.SkippedCount, result.Errors)
			want := map[string]string{"Lee Smith": "2005-08-10"}
			if tc.skipped == 0 {
				want["Hana Sato"] = "1992-04-11"
			}
			if result.ImportedCount != len(want) || len(result.Contacts) != len(want) || result.SkippedCount != tc.skipped || len(result.Errors) != tc.skipped {
				t.Error("unexpected import counts")
			}
			for _, p := range result.Contacts {
				out := ts.doRequest("GET", path+"/"+p.ID+"/vcard", "", token)
				name := p.FirstName + " " + p.LastName
				day, ok := want[name]
				t.Logf("GET %s expected %s %s got %d %q", p.ID, name, day, out.Code, out.Body.String())
				if !ok || out.Code != 200 || !strings.Contains(out.Body.String(), "FN:"+name+"\r\n") || !strings.Contains(out.Body.String(), "BDAY:"+day+"\r\n") || strings.Count(out.Body.String(), "BDAY:") != 1 {
					t.Error("incorrect birthday owner")
				}
				delete(want, name)
			}
			if len(want) > 0 {
				t.Error("missing contacts", want)
			}
		})
	}
}

func TestBirthdayImportWithReplacementCharacter(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "reader@example.org")
	path := "/api/vaults/" + ts.createTestVault(t, token, "Charset").ID + "/contacts"
	card := func(name, date string) string {
		return "BEGIN:VCARD\r\nVERSION:2.1\r\nFN;CHARSET=UTF-16LE;ENCODING=QUOTED-PRINTABLE:" + name + "\r\nBDAY:" + date + "\r\nEND:VCARD\r\n"
	}
	raw := card("=41=00=FD=FF", "19920411") + card("=FD=FF=00=D8", "20050810") + card("=42=00", "20060215")
	r := ts.doMultipartUpload(t, path+"/import", token, "file", "dates.vcf", "text/vcard", []byte(raw))
	var result dto.VCardImportResponse
	if r.Code != 201 || json.Unmarshal(parseResponse(t, r).Data, &result) != nil {
		t.Fatal(r.Code)
	}
	t.Logf("HTTP %d imported=%d skipped=%d", r.Code, result.ImportedCount, result.SkippedCount)
	if result.ImportedCount != 2 || len(result.Contacts) != 2 || result.SkippedCount != 1 || len(result.Errors) != 1 {
		t.Fatal("expected exactly the damaged card to be skipped")
	}
	out := ts.doRequest("GET", path+"/export", "", token)
	if out.Code != 200 || strings.Count(out.Body.String(), "BDAY:") != 2 {
		t.Fatalf("unexpected exported birthdays: %d %q", out.Code, out.Body.String())
	}
	for i, want := range []struct{ name, date string }{{"A\uFFFD", "1992-04-11"}, {"B", "2006-02-15"}} {
		person := result.Contacts[i]
		response := ts.doRequest("GET", path+"/"+person.ID+"/vcard", "", token)
		body := response.Body.String()
		if response.Code != 200 || person.FirstName != want.name || !strings.Contains(body, "FN:"+want.name+"\r\n") || !strings.Contains(body, "BDAY:"+want.date+"\r\n") {
			t.Fatalf("unexpected exported contact %q", body)
		}
	}
}
