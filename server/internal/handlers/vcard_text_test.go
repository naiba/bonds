package handlers_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/emersion/go-vcard"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

func TestVCardTextImportRoundTrip(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "reader@example.test")
	for _, tc := range []struct{ name, field, want string }{
		{"multiline", "FN;ENCODING=BASE64:\r\nQWxpY2U=", "Alice"},
		{"charset", "FN;ENCODING=b;CHARSET=ISO-8859-1:QW5kcuk=", "André"},
		{"crlf", "FN;ENCODING=QUOTED-PRINTABLE:Alice=0D=0ABob", "Alice\nBob"},
		{"cr", "FN;ENCODING=QUOTED-PRINTABLE:Alice=0DBob", "Alice\nBob"},
		{"lf", "FN;ENCODING=QUOTED-PRINTABLE:Alice=0ABob", "Alice\nBob"},
		{"bare_utf8", "FN;CHARSET=UTF-8;QUOTED-PRINTABLE:=E5=BC=A0=E4=B8=89", "张三"},
		{"bare_continued", "FN;quoted-printable;CHARSET=ISO-8859-1:Andr=\r\n=E9", "André"},
		{"bare_base64", "FN;BASE64:\r\nQ2Vk\r\nYXI=", "Cedar"},
		{"escaped_line", "FN:Willow\\NTree", "Willow\nTree"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vault := ts.createTestVault(t, token, tc.name)
			path := "/api/vaults/" + vault.ID + "/contacts"
			wire := "BEGIN:VCARD\r\nVERSION:2.1\r\n" + tc.field + "\r\nPHOTO;GIF;ENCODING=BASE64:\r\n/wA=\r\nBDAY:19920411\r\nEND:VCARD\r\n"
			for _, stage := range []string{"original", "exported"} {
				rec := ts.doMultipartUpload(t, path+"/import", token, "file", "text.vcf", "text/vcard", []byte(wire))
				var result dto.VCardImportResponse
				if rec.Code != 201 || json.Unmarshal(parseResponse(t, rec).Data, &result) != nil || len(result.Contacts) != 1 || result.SkippedCount != 0 {
					t.Fatalf("%s import: %d %+v", stage, rec.Code, result)
				}
				var person models.Contact
				if err := ts.db.First(&person, "id=?", result.Contacts[0].ID).Error; err != nil {
					t.Fatal(err)
				}
				if person.FirstName == nil {
					t.Fatal("missing stored name")
				}
				get := ts.doRequest("GET", path+"/"+person.ID+"/vcard", "", token)
				wire = get.Body.String()
				card, err := vcard.NewDecoder(strings.NewReader(wire)).Decode()
				t.Logf("%s %s stored=%q export=%q", ts.db.Dialector.Name(), stage, *person.FirstName, wire)
				if get.Code != 200 || err != nil || *person.FirstName != tc.want || card.Value("FN") != tc.want || card.Value("BDAY") != "1992-04-11" || !strings.Contains(wire, "\r\nFN:"+strings.ReplaceAll(tc.want, "\n", "\\n")+"\r\n") || strings.ContainsAny(strings.ReplaceAll(wire, "\r\n", ""), "\r\n") {
					t.Errorf("want stored and exported %q with escaped line breaks and birthday, got error %v", tc.want, err)
				}
			}
		})
	}
}

func TestVCardTextIsolation(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "text@example.test")
	const valid = "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Willow\r\nEND:VCARD\r\n"
	for _, tc := range []struct{ name, version, field string }{
		{"bad_utf8", "2.1", "FN;ENCODING=BASE64:/w=="},
		{"bare_corrupt", "2.1", "FN;QUOTED-PRINTABLE:Ced=ZZ"},
		{"conflicting", "2.1", "FN;BASE64;ENCODING=QUOTED-PRINTABLE:Q2VkYXI="},
		{"nul", "2.1", "TITLE;ENCODING=b:QQBC"},
		{"binary", "2.1", "N;VALUE=binary;ENCODING=BASE64:QUJD"},
		{"newer_base64", "3.0", "NICKNAME;ENCODING=b:QUJD"},
		{"newer_qp", "4.0", "EMAIL;ENCODING=quoted-printable:abc=40example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vault := ts.createTestVault(t, token, tc.name)
			path := "/api/vaults/" + vault.ID + "/contacts/import"
			bad := "BEGIN:VCARD\r\nVERSION:" + tc.version + "\r\n" + tc.field + "\r\nBDAY:19920411\r\nEND:VCARD\r\n"
			for _, batch := range []string{bad + valid, valid + bad} {
				res := ts.doMultipartUpload(t, path, token, "file", "batch.vcf", "text/vcard", []byte(batch))
				var result dto.VCardImportResponse
				if res.Code != 201 || json.Unmarshal(parseResponse(t, res).Data, &result) != nil || result.ImportedCount != 1 || result.SkippedCount != 1 || len(result.Errors) != 1 || len(result.Contacts) != 1 || result.Contacts[0].FirstName != "Willow" {
					t.Errorf("expected isolated invalid text, got %d imported=%d skipped=%d", res.Code, result.ImportedCount, result.SkippedCount)
				}
			}
			var people []models.Contact
			if err := ts.db.Where("vault_id=?", vault.ID).Find(&people).Error; err != nil || len(people) != 2 {
				t.Fatalf("stored %d contacts: %v", len(people), err)
			}
		})
	}
}

func TestVCardFormattedNameRoundTrip(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "reader@example.test")
	vault := ts.createTestVault(t, token, "Names")
	path := "/api/vaults/" + vault.ID + "/contacts"
	for _, tc := range []struct{ label, name, formatted, first, expected, export string }{
		{"represented", ";;Rose;Dr;II", "Dr Rose II", "", ";;Rose;Dr;II", "Dr Rose II"},
		{"spacing", ";;Rose;Dr;II", "Dr  Rose\tII", "", ";;Rose;Dr;II", "Dr Rose II"},
		{"independent", ";;Mary;Rev;IV", "June", "June", ";June;Mary;Rev;IV", "Rev June Mary IV"},
		{"repeated", ";;Rose;Dr;II", "Dr Rose Rose II", "Rose", ";Rose;Rose;Dr;II", "Dr Rose Rose II"},
		{"partial", ";;Rose;Dr;II", "Dr Juniper II", "Juniper", ";Juniper;Rose;Dr;II", "Dr Juniper Rose II"},
		{"substring", ";;Rose;Dr;II", "Drake PrimRose", "Drake PrimRose", ";Drake PrimRose;Rose;Dr;II", "Dr Drake PrimRose Rose II"},
		{"explicit", ";Rose;Rose;Dr;II", "Dr Rose II", "Rose", ";Rose;Rose;Dr;II", "Dr Rose Rose II"},
		{"list", `;;Rose,May\,Jo;Dr;II`, `Dr Rose\,May\,Jo II`, "", `;;Rose,May\,Jo;Dr;II`, "Dr Rose,May,Jo II"},
		{"only_middle", ";;Rose;;", "Rose", "", ";;Rose;;", "Rose"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			wire := "BEGIN:VCARD\r\nVERSION:4.0\r\nN:" + tc.name + "\r\nFN:" + tc.formatted + "\r\nBDAY:19920411\r\nEND:VCARD\r\n"
			for _, stage := range []string{"upload", "reimport"} {
				rec := ts.doMultipartUpload(t, path+"/import", token, "file", "names.vcf", "text/vcard", []byte(wire))
				var result dto.VCardImportResponse
				if rec.Code != 201 || json.Unmarshal(parseResponse(t, rec).Data, &result) != nil || len(result.Contacts) != 1 || result.SkippedCount != 0 {
					t.Fatal(stage, rec.Code)
				}
				contact := result.Contacts[0]
				get := ts.doRequest("GET", path+"/"+contact.ID+"/vcard", "", token)
				wire = get.Body.String()
				card, err := vcard.NewDecoder(strings.NewReader(wire)).Decode()
				t.Logf("%s first=%q FN=%q N=%q", stage, contact.FirstName, card.Value("FN"), card.Value("N"))
				if err != nil || get.Code != 200 || contact.FirstName != tc.first || card.Value("FN") != tc.export || card.Value("BDAY") != "1992-04-11" || !strings.Contains(wire, "\r\nN:"+tc.expected+"\r\n") {
					t.Errorf("want first=%q FN=%q N=%q, got %q %v", tc.first, tc.export, tc.expected, wire, err)
				}
			}
		})
	}
}
