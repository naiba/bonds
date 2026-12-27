package handlers_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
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
