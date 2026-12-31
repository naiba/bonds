package handlers_test

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestImportedNameDuringMeetingEdit(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "imported@example.org")
	vault := ts.createTestVault(t, token, "Meetings")
	base := "/api/vaults/" + vault.ID + "/contacts"
	// An imported name can exceed the limit for manually edited fields.
	middle := strings.Repeat("森", 256)
	card := "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Willow\r\nN:;Willow;" + middle + ";;\r\nEND:VCARD\r\n"
	result := ts.doMultipartUpload(t, base+"/import", token, "file", "meeting.vcf", "text/vcard", []byte(card))
	var id string
	if result.Code != 201 || ts.db.Table("contacts").Where("vault_id = ? AND middle_name = ?", vault.ID, middle).Select("id").Scan(&id).Error != nil || id == "" {
		t.Fatal("import did not retain the original name", result.Code)
	}
	read := func() map[string]any {
		t.Helper()
		res := ts.doRequest("GET", base+"/"+id, "", token)
		var data map[string]any
		if res.Code != 200 || json.Unmarshal(parseResponse(t, res).Data, &data) != nil {
			t.Fatal("contact detail", res.Code)
		}
		return data
	}
	snapshot := read()
	if snapshot["middle_name"] != middle {
		t.Fatal("missing imported name")
	}
	snapshot["first_met_at"] = "2025-01-01T00:00:00Z"
	put := func(want int) {
		t.Helper()
		raw, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		res := ts.doRequest("PUT", base+"/"+id, string(raw), token)
		t.Logf("imported middle name length=256 mask=%v status=%d", snapshot["changed_fields"], res.Code)
		if res.Code != want {
			t.Fatalf("expected %d, got %d", want, res.Code)
		}
	}
	put(422)
	snapshot["changed_fields"] = []string{"first_met_at", "middle_name"}
	put(422)
	snapshot["changed_fields"] = []string{"first_met_at", "unknown"}
	put(422)
	snapshot["changed_fields"] = []string{"first_met_at"}
	snapshot["submission_id"] = "invalid"
	put(422)
	delete(snapshot, "submission_id")
	if read()["first_met_at"] != nil {
		t.Fatal("rejected update changed the date")
	}
	put(200)
	after := read()
	if after["first_met_at"] != snapshot["first_met_at"] || after["middle_name"] != middle {
		t.Fatal("meeting update lost the date or changed the imported name")
	}
	snapshot["changed_fields"] = []string{"middle_name"}
	snapshot["middle_name"] = strings.Repeat("森", 255)
	put(200)
	after = read()
	if after["first_met_at"] != snapshot["first_met_at"] || after["middle_name"] != snapshot["middle_name"] {
		t.Fatal("valid name correction changed the meeting date or was lost")
	}
}
