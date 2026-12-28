package handlers_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/naiba/bonds/internal/dto"
)

func TestImportedBirthdayComponents(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "names@example.org")
	for _, tc := range []struct{ name, wire, surname, export string }{
		{"semicolon", "=3B", "Dé;Nord", `Dé\;Nord`},
		{"hyphen", "=2D", "Dé-Nord", "Dé-Nord"},
		{"escaped", `\;`, "Dé;Nord", `Dé\;Nord`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cards := "BEGIN:VCARD\r\nFN:Reader\r\nN;CHARSET=ISO-8859-1;ENCODING=QUOTED-PRINTABLE:D=E9=\r\n" + tc.wire + "Nord;Ana;;Dr;II\r\nADR;ENCODING=QUOTED-PRINTABLE:;;Building A=3B Floor 2;London;England;SW1;UK\r\nitem1.ORG;ENCODING=QUOTED-PRINTABLE:Garden=3BWest;Sales\r\nitem1.TITLE:Manager\r\nBDAY:19920411\r\nVERSION:2.1\r\nEND:VCARD\r\n" +
				"BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Reader\r\nN:Tree;Ash;;;\r\nBDAY:20050810\r\nEND:VCARD\r\n"
			for _, stage := range []string{"file", "reimport"} {
				path := "/api/vaults/" + ts.createTestVault(t, token, stage).ID + "/contacts"
				upload := ts.doMultipartUpload(t, path+"/import", token, "file", "orchard.vcf", "text/vcard", []byte(cards))
				var result dto.VCardImportResponse
				if upload.Code != 201 || json.Unmarshal(parseResponse(t, upload).Data, &result) != nil || result.ImportedCount != 2 || len(result.Contacts) != 2 || result.Contacts[0].ID == result.Contacts[1].ID {
					t.Fatal(upload.Code, result)
				}
				batch := ts.doRequest("GET", path+"/export", "", token)
				if batch.Code != 200 || strings.Count(batch.Body.String(), "BEGIN:VCARD") != 2 {
					t.Fatal("wrong batch", batch.Code)
				}
				cards = batch.Body.String()
				var ana, ash bool
				for i, p := range result.Contacts {
					url := path + "/" + p.ID
					var detail dto.ContactResponse
					read := ts.doRequest("GET", url, "", token)
					if read.Code != 200 || json.Unmarshal(parseResponse(t, read).Data, &detail) != nil || detail.ID != p.ID || detail.FirstName != p.FirstName || detail.LastName != p.LastName || len(detail.ImportantDates) != 1 {
						t.Fatal("wrong contact", p, detail)
					}
					single := ts.doRequest("GET", url+"/vcard", "", token)
					raw := single.Body.String()
					t.Logf("%s %s source=%q position=%d name=%s %s single=%q", ts.db.Dialector.Name(), stage, tc.wire, i, p.FirstName, p.LastName, raw)
					if single.Code != 200 || !strings.Contains(cards, raw) {
						t.Error("single and batch export disagree")
					}
					if p.FirstName == "Ana" {
						ana = true
						if stage == "file" && i != 0 || p.LastName != tc.surname || detail.MiddleName != "" || detail.Prefix != "Dr" || detail.Suffix != "II" || detail.CompanyID == nil || detail.JobPosition != "Manager" {
							t.Error("incorrect contact components", detail)
						}
						for _, line := range []string{"N:" + tc.export + ";Ana;;Dr;II", `ADR:;;Building A\; Floor 2;London;England;SW1;UK`, `ORG:Garden\;West`, "TITLE:Manager", "BDAY:1992-04-11"} {
							if !strings.Contains(raw, "\r\n"+line+"\r\n") {
								t.Errorf("missing %q", line)
							}
						}
					} else if p.FirstName == "Ash" && p.LastName == "Tree" && strings.Contains(raw, "BDAY:2005-08-10\r\n") && detail.CompanyID == nil {
						ash = true
					}
				}
				if !ana || !ash {
					t.Errorf("lost a birthday for %s", tc.surname)
				}
			}
		})
	}
}
