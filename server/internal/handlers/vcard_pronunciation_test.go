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
	for _, tc := range []struct {
		name, property string
		skipped        int
	}{
		{"reading", reading, 0}, {"absent", "", 0}, {"audio", wave, 0}, {"wrong_type", strings.Replace(reading, "x-IrMc-N", "WAVE", 1), 1},
		{"bare", "SOUND;X-IRMC-N:SATO;HANA;;;\r\n", 0},
		{"japanese", "SOUND;X-IRMC-N;CHARSET=UTF-8;ENCODING=QUOTED-PRINTABLE:=E3=82=B5=E3=83=88=E3=82=A6;=E3=83=8F=E3=83=8A;;;\r\n", 0},
		{"truncated", "SOUND;X-IRMC-N;ENCODING=BASE64:QUJ\r\n", 1},
		{"conflicting", "SOUND;TYPE=X-IRMC-N,WAVE:SATO;HANA;;;\r\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cards := "BEGIN:VCARD\r\nVERSION:2.1\r\nN:Sato;Hana;;;\r\nFN:Hana Sato\r\n" + tc.property + "BDAY:19920411\r\nEND:VCARD\r\nBEGIN:VCARD\r\nVERSION:2.1\r\nN:Smith;Lee;;;\r\nFN:Lee Smith\r\nBDAY:20050810\r\nEND:VCARD\r\n"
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
