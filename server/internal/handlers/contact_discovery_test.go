package handlers_test

import (
	"encoding/json"
	"net/url"
	"strconv"
	"testing"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/search"
)

func TestVCardVisibleNameSearch(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, session := ts.registerTestUser(t, "reader@example.test")
	const invalid = "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Broken\r\nTEL;VALUE=uri:sip:broken@example.test\r\nEND:VCARD\r\n"
	for _, tc := range []struct{ name, n, middle string }{
		{"Rose", ";;Rose;;", "Rose"},
		{"Sage", ";;Sage;;", "Sage"},
		{"Églantine", ";;Églantine;;", "Églantine"},
		{"木兰", ";;木兰;;", "木兰"},
		{"Lily,Rose", ";;Lily\\,Rose;;", "Lily,Rose"},
		{"Dr Cedar (Leaf) II", ";Cedar;;Dr;II", ""},
		{"Grove, Maple", "Grove;Maple;;;", ""},
		{"Dr Cedar II", ";;Cedar;Dr;II", "Cedar"},
		{"Professor", ";;;Professor;", ""},
		{"Maple Grove", "Grove;Maple;;;", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vault := ts.createTestVault(t, token, tc.name)
			base := "/api/vaults/" + vault.ID
			card := "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:" + tc.name + "\r\nN:" + tc.n + "\r\nEND:VCARD\r\n"
			order := "%first_name% %last_name%"
			switch tc.name {
			case "Sage":
				order = "%last_name%, %first_name%"
			case "Dr Cedar (Leaf) II":
				order = "%first_name% %last_name% (%nickname%)"
				card = "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Dr Cedar II\r\nN:" + tc.n + "\r\nNICKNAME:Leaf\r\nEND:VCARD\r\n"
			case "Lily,Rose":
				card = "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Lily\\,Rose\r\nN:" + tc.n + "\r\nEND:VCARD\r\n"
			case "Grove, Maple":
				card = "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Maple Grove\r\nN:" + tc.n + "\r\nEND:VCARD\r\n"
				order = "%last_name%, %first_name%"
			}
			if err := ts.db.Model(&models.User{}).Where("id=?", session.User.ID).Update("name_order", order).Error; err != nil {
				t.Fatal(err)
			}
			check := func(stage, scope, id string) {
				t.Helper()
				q := url.QueryEscape(tc.name)
				rec := ts.doRequest("GET", scope+"/contacts?search="+q, "", token)
				var list []dto.ContactResponse
				if rec.Code != 200 || json.Unmarshal(parseResponse(t, rec).Data, &list) != nil {
					t.Fatalf("list %d", rec.Code)
				}
				body, _ := json.Marshal(dto.ContactSearchRequest{SearchTerm: tc.name})
				rec = ts.doRequest("POST", scope+"/search/contacts", string(body), token)
				var quick []dto.ContactSearchItem
				if rec.Code != 200 || json.Unmarshal(parseResponse(t, rec).Data, &quick) != nil {
					t.Fatalf("quick %d", rec.Code)
				}
				rec = ts.doRequest("GET", scope+"/search?q="+q, "", token)
				var found search.SearchResponse
				if rec.Code != 200 || json.Unmarshal(parseResponse(t, rec).Data, &found) != nil {
					t.Fatalf("search %d", rec.Code)
				}
				t.Logf("%s %s list=%d quick=%d full=%d total=%d", ts.db.Dialector.Name(), stage, len(list), len(quick), len(found.Contacts), found.Total)
				if id == "" {
					if len(list)+len(quick)+len(found.Contacts)+found.Total != 0 {
						t.Error("unexpected contact")
					}
					return
				}
				if len(list) != 1 || list[0].ID != id {
					t.Errorf("%s: missing from contact list", stage)
				}
				if len(quick) != 1 || quick[0].ID != id || quick[0].Name != tc.name {
					t.Errorf("%s: quick search mismatch: %+v", stage, quick)
				}
				if len(found.Contacts) != 1 || found.Total != 1 || found.Contacts[0].ID != id || found.Contacts[0].Name != tc.name {
					t.Errorf("%s: full search mismatch: %+v", stage, found.Contacts)
				}
			}
			path := base + "/contacts/import"
			rec := ts.doMultipartUpload(t, path, token, "file", "names.vcf", "text/vcard", []byte(card+invalid))
			if rec.Code != 400 {
				t.Fatalf("expected rollback, got %d", rec.Code)
			}
			check("rollback", base, "")
			rec = ts.doMultipartUpload(t, path, token, "file", "names.vcf", "text/vcard", []byte(card))
			var result dto.VCardImportResponse
			if rec.Code != 201 || json.Unmarshal(parseResponse(t, rec).Data, &result) != nil || len(result.Contacts) != 1 {
				t.Fatalf("import %d", rec.Code)
			}
			c := result.Contacts[0]
			if c.MiddleName != tc.middle || tc.middle != "" && c.FirstName != "" {
				t.Fatalf("wrong components %q %q", c.FirstName, c.MiddleName)
			}
			check("committed", base, c.ID)
			other := ts.createTestVault(t, token, "Isolated")
			check("isolated", "/api/vaults/"+other.ID, "")
			rec = ts.doRequest("POST", "/api/admin/search/rebuild", "", token)
			if rec.Code != 200 {
				t.Fatalf("rebuild %d", rec.Code)
			}
			check("rebuilt", base, c.ID)
		})
	}
}

func TestFavoriteExplicitIntent(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "reader@example.test")
	v := ts.createTestVault(t, token, "Garden")
	c := ts.createTestContact(t, token, v.ID, "Willow")
	base := "/api/vaults/" + v.ID + "/contacts/" + c.ID
	for _, tc := range []struct {
		query  string
		status int
		want   bool
	}{
		{"?favorite=false", 200, false}, {"?favorite=true", 200, true}, {"?favorite=true", 200, true},
		{"?favorite=wrong", 400, true}, {"?favorite=", 400, true}, {"?favorite=false&favorite=true", 400, true},
		{"?favorite=false", 200, false}, {"?favorite=false", 200, false}, {"", 200, true}, {"", 200, false},
	} {
		rec := ts.doRequest("PUT", base+"/favorite"+tc.query, "", token)
		var receipt dto.ContactResponse
		if rec.Code != tc.status || rec.Code == 200 && (json.Unmarshal(parseResponse(t, rec).Data, &receipt) != nil || receipt.IsFavorite != tc.want) {
			t.Errorf("PUT %s status=%d favorite=%t want %d %t", tc.query, rec.Code, receipt.IsFavorite, tc.status, tc.want)
		}
		snap := ts.doRequest("GET", base+"/edit-snapshot", "", token)
		var current dto.ContactResponse
		if snap.Code != 200 || json.Unmarshal(parseResponse(t, snap).Data, &current) != nil {
			t.Fatal("snapshot failed")
		}
		t.Logf("PUT %q %d stored=%t", tc.query, rec.Code, current.IsFavorite)
		if current.IsFavorite != tc.want {
			t.Errorf("stored %t want %t", current.IsFavorite, tc.want)
		}
	}
	var rows int64
	if err := ts.db.Model(&models.ContactVaultUser{}).Where("contact_id=?", c.ID).Count(&rows).Error; err != nil || rows != 1 {
		t.Fatalf("history rows=%d err=%v", rows, err)
	}
}

func TestViewerFavoriteRecovery(t *testing.T) {
	ts := setupTestServer(t)
	owner, _ := ts.registerTestUser(t, "owner@example.test")
	reader, session := ts.registerTestUser(t, "member@example.test")
	v := ts.createTestVault(t, owner, "Shared")
	other := ts.createTestVault(t, reader, "Isolated")
	id := ts.createTestContact(t, owner, v.ID, "Sage").ID
	path := "/api/vaults/" + v.ID + "/contacts/" + id
	check := func(method, path, token string, status int) []byte {
		t.Helper()
		rec := ts.doRequest(method, path, "", token)
		if rec.Code != status {
			t.Fatalf("%s expected %d, got %d", method, status, rec.Code)
		}
		return parseResponse(t, rec).Data
	}
	check("GET", path+"/favorite", reader, 403)
	member := models.UserVault{VaultID: v.ID, UserID: session.User.ID, Permission: models.PermissionViewer}
	if err := ts.db.Create(&member).Error; err != nil {
		t.Fatal(err)
	}
	check("GET", path+"/edit-snapshot", reader, 403)
	check("GET", "/api/vaults/"+other.ID+"/contacts/"+id+"/favorite", reader, 404)
	read := func(token string, want bool) {
		t.Helper()
		raw := check("GET", path+"/favorite", token, 200)
		if string(raw) != strconv.FormatBool(want) {
			t.Fatalf("expected favorite %t, got %s", want, raw)
		}
	}
	read(reader, false)
	var count int64
	history := ts.db.Where("contact_id = ? AND user_id = ?", id, session.User.ID)
	if err := history.Model(&models.ContactVaultUser{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatal("reading created a visit")
	}
	check("PUT", path+"/favorite?favorite=true", reader, 200)
	check("PUT", path+"/favorite?favorite=false", reader, 200)
	check("GET", path, reader, 200)
	for _, want := range []bool{true, false} {
		check("PUT", path+"/favorite", reader, 200)
		read(reader, want)
		read(reader, want)
		read(owner, false)
		check("GET", path+"/edit-snapshot", reader, 403)
		var rows []models.ContactVaultUser
		if err := ts.db.Where("contact_id=? AND user_id=?", id, session.User.ID).Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].NumberOfViews != 1 || rows[0].IsFavorite != want {
			t.Fatal("reading changed visits or favorite")
		}
		t.Logf("reader favorite=%t visits=%d snapshots=403 owner=false", want, rows[0].NumberOfViews)
	}
}

func TestVCardIdentityStructuredName(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "identity@example.test")
	vault := ts.createTestVault(t, token, "Identity")
	other := ts.createTestVault(t, token, "Separate")
	card := "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Dr Rose II\r\nN:;;Rose;Dr;II\r\nEMAIL:rose@example.test\r\nTEL;VALUE=text:5550101\r\nEND:VCARD\r\n"
	rec := ts.doMultipartUpload(t, "/api/vaults/"+vault.ID+"/contacts/import", token, "file", "names.vcf", "text/vcard", []byte(card))
	var batch dto.VCardImportResponse
	if rec.Code != 201 || json.Unmarshal(parseResponse(t, rec).Data, &batch) != nil || len(batch.Contacts) != 1 {
		t.Fatalf("import %d", rec.Code)
	}
	c := batch.Contacts[0]
	if c.FirstName != "" || c.LastName != "" || c.MiddleName != "Rose" {
		t.Fatal("import changed components")
	}
	for _, value := range []string{"ROSE@example.test", "5550101"} {
		for _, id := range []string{vault.ID, other.ID} {
			rec := ts.doRequest("GET", "/api/vaults/"+id+"/contactInformation/by-identity?data="+url.QueryEscape(value), "", token)
			var rows []struct {
				ID     string `json:"contact_id"`
				First  string `json:"contact_first_name"`
				Last   string `json:"contact_last_name"`
				Middle string `json:"contact_middle_name"`
				Prefix string `json:"contact_prefix"`
				Suffix string `json:"contact_suffix"`
			}
			if rec.Code != 200 || json.Unmarshal(parseResponse(t, rec).Data, &rows) != nil {
				t.Fatalf("lookup %d", rec.Code)
			}
			if id == other.ID {
				if len(rows) != 0 {
					t.Fatal("cross-vault identity")
				}
				continue
			}
			if len(rows) != 1 || rows[0].ID != c.ID {
				t.Fatal("wrong identity")
			}
			r := rows[0]
			if r.First != "" || r.Last != "" || r.Middle != "Rose" || r.Prefix != "Dr" || r.Suffix != "II" {
				t.Errorf("identity lost components: %q %q %q %q %q", r.Prefix, r.First, r.Middle, r.Last, r.Suffix)
			}
		}
	}
	rec = ts.doRequest("DELETE", "/api/vaults/"+vault.ID+"/contacts/"+c.ID, "", token)
	if rec.Code != 204 {
		t.Fatalf("delete %d", rec.Code)
	}
	rec = ts.doRequest("GET", "/api/vaults/"+vault.ID+"/contactInformation/by-identity?data=5550101", "", token)
	var remaining []dto.ContactInformationByIdentityMatch
	if rec.Code != 200 || json.Unmarshal(parseResponse(t, rec).Data, &remaining) != nil || len(remaining) != 0 {
		t.Errorf("deleted contact returned by identity: %d results", len(remaining))
	}
}
