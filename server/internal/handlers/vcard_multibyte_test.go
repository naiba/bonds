package handlers_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

// The last byte of 表 in Shift_JIS is also the ASCII backslash. Only a
// separate backslash can quote the semicolon after that character.
func TestImportedMultibyteBirthday(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "garden@example.org")
	for _, tc := range []struct{ name, charset, encoding, wire, want, exported string }{
		{"raw_tail", "Shift_JIS", "QUOTED-PRINTABLE", "=95=\r\n\x5c\\;Lab=3BWest", "表;Lab;West", `表\;Lab\;West`},
		{"encoded_tail", "Shift_JIS", "QUOTED-PRINTABLE", "=95=\r\n=5C\\;Lab=3BWest", "表;Lab;West", `表\;Lab\;West`},
		{"eight_bit", "Shift_JIS", "8BIT", "\x95\x5c", "表", "表"},
		{"mixed", "Shift_JIS", "QUOTED-PRINTABLE", "=95\x5c", "表", "表"},
		{"adjacent", "Shift_JIS", "8BIT", "\x95\x5d", "評", "評"},
		{"encoded", "Shift_JIS", "QUOTED-PRINTABLE", "=95=5C", "表", "表"},
		{"utf8", "UTF-8", "8BIT", "表", "表", "表"},
		{"literal_backslash", "Shift_JIS", "8BIT", "\x95\x5c" + `\\`, `表\`, `表\\`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := ";CHARSET=" + tc.charset + ";ENCODING=" + tc.encoding + ":"
			cards := "BEGIN:VCARD\r\nVERSION:2.1\r\nFN:Reader\r\nN" + params + tc.wire + ";Hana;;Dr;II\r\nADR" + params + ";;" + tc.wire + ";Tokyo;Kanto;123;JP\r\nORG" + params + tc.wire + ";Sales\r\nBDAY:19920411\r\nEND:VCARD\r\n" +
				"BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Reader\r\nN:Tree;Ash\r\nBDAY:20050810\r\nEND:VCARD\r\n"
			vault := ts.createTestVault(t, token, tc.name).ID
			path := "/api/vaults/" + vault + "/contacts"
			upload := ts.doMultipartUpload(t, path+"/import", token, "file", "orchard.vcf", "text/vcard", []byte(cards))
			var result dto.VCardImportResponse
			if upload.Code != 201 || json.Unmarshal(parseResponse(t, upload).Data, &result) != nil || result.ImportedCount != 2 || len(result.Contacts) != 2 {
				t.Fatal(upload.Code, result)
			}
			for i, p := range result.Contacts {
				url := path + "/" + p.ID
				var detail dto.ContactResponse
				read := ts.doRequest("GET", url, "", token)
				export := ts.doRequest("GET", url+"/vcard", "", token)
				raw := export.Body.String()
				t.Logf("%s input=%q person=%d want=%q export=%q", ts.db.Dialector.Name(), tc.wire, i, tc.want, raw)
				if read.Code != 200 || json.Unmarshal(parseResponse(t, read).Data, &detail) != nil || detail.ID != p.ID || len(detail.ImportantDates) != 1 || export.Code != 200 {
					t.Fatal("incomplete read", read.Code, export.Code)
				}
				var saved models.Contact
				var birthday models.ContactImportantDate
				if ts.db.First(&saved, "id=?", p.ID).Error != nil || ts.db.First(&birthday, "contact_id=?", p.ID).Error != nil || saved.FirstName == nil || saved.LastName == nil || *saved.FirstName != detail.FirstName || *saved.LastName != detail.LastName || birthday.Year == nil || birthday.Month == nil || birthday.Day == nil {
					t.Fatal("unexpected stored contact")
				}
				day := *birthday.Year*10000 + *birthday.Month*100 + *birthday.Day
				if i == 1 {
					if detail.FirstName != "Ash" || detail.LastName != "Tree" || day != 20050810 || !strings.Contains(raw, "BDAY:2005-08-10\r\n") {
						t.Error("second birthday changed")
					}
					continue
				}
				if detail.FirstName != "Hana" || detail.LastName != tc.want || detail.MiddleName != "" || detail.Prefix != "Dr" || detail.Suffix != "II" || detail.CompanyID == nil || day != 19920411 {
					t.Errorf("wrong birthday owner %q %q day=%d", detail.FirstName, detail.LastName, day)
				}
				var company models.Company
				var address models.Address
				if detail.CompanyID == nil || ts.db.First(&company, *detail.CompanyID).Error != nil || company.Name != tc.want || ts.db.First(&address, "vault_id=?", vault).Error != nil || address.Line1 == nil || *address.Line1 != tc.want || address.City == nil || *address.City != "Tokyo" {
					t.Error("wrong company or address")
				}
				for _, line := range []string{"N:" + tc.exported + ";Hana;;Dr;II", "ADR:;;" + tc.exported + ";Tokyo;Kanto;123;JP", "ORG:" + tc.exported, "BDAY:1992-04-11"} {
					if !strings.Contains(raw, "\r\n"+line+"\r\n") {
						t.Errorf("missing %q", line)
					}
				}
			}
		})
	}
}
