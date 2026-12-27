package handlers_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func TestFirstMeetingResponseAtBoundary(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "calendar@example.org")
	v := ts.createTestVault(t, token, "Birches")
	path := "/api/vaults/" + v.ID + "/contacts"
	for _, input := range []string{"9999-12-31T18:00:00-08:00", "9999-12-31T18:00:00.123456-08:00", "9999-12-31T16:00:00-08:00", "9999-12-31T23:00:00-14:00", "9999-12-31T14:00:00-08:00", "9999-12-31T00:00:00Z", "2025-01-01T08:00:00Z"} {
		t.Run(input, func(t *testing.T) {
			expected, e := time.Parse(time.RFC3339Nano, input)
			if e != nil {
				t.Fatal(e)
			}
			body := fmt.Sprintf(`{"first_name":"Spruce","first_met_at":%q}`, input)
			created := ts.doRequest("POST", path, body, token)
			var c models.Contact
			if e := ts.db.First(&c, "vault_id=? AND first_name=?", v.ID, "Spruce").Error; e != nil {
				t.Fatalf("post=%d load=%v", created.Code, e)
			}
			defer ts.db.Model(&c).UpdateColumn("first_name", "Checked")
			detail := path + "/" + c.ID
			fetched := ts.doRequest("GET", detail, "", token)
			listed := ts.doRequest("GET", path, "", token)
			t.Logf("%s %s input=%s created=%d stored=%v detail=%d list=%d", ts.db.Dialector.Name(), time.Local, input, created.Code, c.FirstMetAt, fetched.Code, listed.Code)
			if created.Code != 201 || fetched.Code != 200 || listed.Code != 200 {
				t.Fatal("committed first meeting made contact unavailable")
			}
			verify := func(person dto.ContactResponse) {
				if person.FirstMetAt == nil || !person.FirstMetAt.Equal(expected) {
					t.Errorf("expected %v, got %v", expected, person.FirstMetAt)
				}
			}
			var contacts []dto.ContactResponse
			if err := json.Unmarshal(parseResponse(t, listed).Data, &contacts); err != nil {
				t.Fatal(err)
			}
			matches := 0
			for _, person := range contacts {
				if person.ID == c.ID {
					matches++
					verify(person)
				}
			}
			if matches != 1 {
				t.Fatalf("listed %d times", matches)
			}
			var person dto.ContactResponse
			for _, data := range [][]byte{parseResponse(t, created).Data, parseResponse(t, fetched).Data} {
				if err := json.Unmarshal(data, &person); err != nil {
					t.Fatal(err)
				}
				verify(person)
			}
			for index, payload := range []string{fmt.Sprintf(`{"first_name":"Spruce","first_met_at":%q}`, person.FirstMetAt.Format(time.RFC3339Nano)), `{"first_name":"Spruce","first_met_at":"2020-02-29T00:00:00Z"}`, body} {
				updated := ts.doRequest("PUT", detail, payload, token)
				if updated.Code != 200 {
					t.Fatalf("PUT %d", updated.Code)
				}
				if err := json.Unmarshal(parseResponse(t, updated).Data, &person); err != nil {
					t.Fatal(err)
				}
				if index != 1 {
					verify(person)
				}
			}
			if err := ts.db.First(&c, "id=?", c.ID).Error; err != nil || c.FirstMetAt == nil || !c.FirstMetAt.Equal(expected) {
				t.Errorf("wrong stored meeting %v %v", c.FirstMetAt, err)
			}
		})
	}
	for _, offset := range []string{"-24:00", "+24:00"} {
		res := ts.doRequest("POST", path, fmt.Sprintf(`{"first_name":"Unavailable","first_met_at":"9999-12-31T18:00:00%s"}`, offset), token)
		var n int64
		if err := ts.db.Model(&models.Contact{}).Where("vault_id=? AND first_name=?", v.ID, "Unavailable").Count(&n).Error; err != nil || n != 0 || res.Code != 422 {
			t.Fatalf("unrepresentable offset %s returned %d with %d rows: %v", offset, res.Code, n, err)
		}
	}
}

func TestFirstMeetingMeaningAfterProfileEdit(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "calendar@example.org")
	vault := ts.createTestVault(t, token, "Garden")
	path := "/api/vaults/" + vault.ID + "/contacts"
	for _, input := range []string{"2025-01-01T08:00:00+08:00", "2025-01-01T00:00:00+08:00"} {
		t.Run(input, func(t *testing.T) {
			var person dto.ContactResponse
			create := ts.doRequest("POST", path, `{"first_name":"Birch","first_met_at":"2025-01-01T00:00:00Z"}`, token)
			if create.Code != 201 || json.Unmarshal(parseResponse(t, create).Data, &person) != nil {
				t.Fatal(create.Code)
			}
			detail := path + "/" + person.ID
			for _, payload := range []string{fmt.Sprintf(`{"changed_fields":["first_met_at"],"first_met_at":%q}`, input), `{"changed_fields":["first_name"],"first_name":"Willow"}`} {
				put := ts.doRequest("PUT", detail, payload, token)
				if put.Code != 200 {
					t.Fatal(put.Code, put.Body.String())
				}
				var stored struct {
					At      time.Time `json:"first_met_at"`
					Instant *bool     `json:"first_met_is_instant"`
				}
				if err := json.Unmarshal(parseResponse(t, ts.doRequest("GET", detail, "", token)).Data, &stored); err != nil {
					t.Fatal(err)
				}
				wantInstant := input == "2025-01-01T08:00:00+08:00"
				t.Logf("input=%s GET=%s marked=%t", input, stored.At, stored.Instant != nil && *stored.Instant)
				if !stored.At.Equal(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)) || stored.Instant == nil || *stored.Instant != wantInstant || (stored.At.Hour() != 0) != wantInstant {
					t.Error("lost date or instant semantics")
				}
			}
		})
	}
}

func TestMCPRenamePreservesFirstMeeting(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "mcp-calendar@example.org")
	vault := ts.createTestVault(t, token, "Garden")
	path := "/api/vaults/" + vault.ID + "/contacts"
	for _, fields := range []string{`"first_met_at":"2025-01-01T08:00:00+08:00"`, `"first_met_at":"2025-01-01T00:00:00Z"`, `"first_met_date_precision":"month","first_met_year":1992,"first_met_month":4`} {
		t.Run(fields, func(t *testing.T) {
			var c dto.ContactResponse
			rec := ts.doRequest("POST", path, `{"first_name":"Cedar",`+fields+`}`, token)
			if rec.Code != 201 || json.Unmarshal(parseResponse(t, rec).Data, &c) != nil {
				t.Fatal(rec.Code)
			}
			mustMCPTool(t, ts, token, "update_contact", map[string]any{"vault_id": vault.ID, "contact_id": c.ID, "first_name": "Birch"}, nil)
			var updated dto.ContactResponse
			if err := json.Unmarshal(parseResponse(t, ts.doRequest("GET", path+"/"+c.ID, "", token)).Data, &updated); err != nil {
				t.Fatal(err)
			}
			if updated.FirstName != "Birch" || fmt.Sprint(updated.FirstMetAt) != fmt.Sprint(c.FirstMetAt) || c.FirstMetMonth != nil && (updated.FirstMetMonth == nil || *updated.FirstMetMonth != 4) {
				t.Error("unrelated meeting changed")
			}
			// A second editor commits between the initial contact read and
			// the locked rename. The tool must not echo the earlier meeting.
			changed := false
			callback := ts.db.Callback().Query()
			if err := callback.After("gorm:query").Register("meeting:other_editor", func(tx *gorm.DB) {
				person, ok := tx.Statement.Dest.(*models.Contact)
				if !ok || changed || person.ID != c.ID {
					return
				}
				changed = true
				put := ts.doRequest("PUT", path+"/"+c.ID, `{"changed_fields":["first_met_at"],"first_met_at":"2026-01-01T08:00:00+08:00"}`, token)
				if put.Code != 200 {
					t.Error("second editor", put.Code)
				}
			}); err != nil {
				t.Fatal(err)
			}
			mustMCPTool(t, ts, token, "update_contact", map[string]any{"vault_id": vault.ID, "contact_id": c.ID, "first_name": "Willow"}, nil)
			if err := callback.Remove("meeting:other_editor"); err != nil {
				t.Fatal(err)
			}
			put := ts.doRequest("PUT", path+"/"+c.ID, `{"changed_fields":["first_name"],"first_name":"Grove"}`, token)
			var current dto.ContactResponse
			if !changed || put.Code != 200 || json.Unmarshal(parseResponse(t, put).Data, &current) != nil || current.FirstName != "Grove" || current.FirstMetIsInstant == nil || !*current.FirstMetIsInstant || !current.FirstMetAt.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
				t.Fatalf("lost concurrent meeting %+v", current)
			}

		})
	}
}

func TestMonicaMeetingZone(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "maple@example.org")
	vault := ts.createTestVault(t, token, "Meetings").ID
	for _, shape := range []string{"string", "object"} {
		for i, offset := range []string{"+00:60", "-05:60", "+24:00", "+05:45", "-06:00"} {
			id := fmt.Sprintf("%s-%d", shape, i)
			stamp := fmt.Sprintf(`"2025-03-01T06:15:00.123456%s"`, offset)
			if shape == "object" {
				stamp = `{"date":` + stamp + `}`
			}
			data := fmt.Sprintf(`{"version":"1.0-preview.1","account":{"data":[{"type":"contacts","values":[{"uuid":%q,"properties":{"first_name":%q,"first_met_date":%s}}]}]}}`, id, id, stamp)
			res := ts.doMultipartUpload(t, "/api/vaults/"+vault+"/settings/import/monica", token, "file", "maple.json", "application/json", []byte(data))
			var result dto.MonicaImportResponse
			if res.Code != 200 || json.Unmarshal(parseResponse(t, res).Data, &result) != nil || result.ImportedContacts != 1 {
				t.Fatal(res.Body.String())
			}
			var c models.Contact
			if err := ts.db.First(&c, "first_name=? AND vault_id=?", id, vault).Error; err != nil {
				t.Fatal(err)
			}
			t.Logf("%s %s date=%v errors=%v", shape, offset, c.FirstMetAt, result.Errors)
			if offset == "+05:45" || offset == "-06:00" {
				want := time.Date(2025, 3, 1, 0, 30, 0, 123456000, time.UTC)
				if offset == "-06:00" {
					want = time.Date(2025, 3, 1, 12, 15, 0, 123456000, time.UTC)
				}
				if len(result.Errors) > 0 || c.FirstMetAt == nil || !c.FirstMetAt.Equal(want) || c.FirstMetIsInstant == nil || !*c.FirstMetIsInstant {
					t.Error("invalid imported instant")
				}
			} else if c.FirstMetAt != nil || c.FirstMetIsInstant != nil || len(result.Errors) != 1 || !strings.Contains(result.Errors[0], "invalid first_met_date") {
				t.Error("invalid offset not isolated")
			}
		}
	}
}
