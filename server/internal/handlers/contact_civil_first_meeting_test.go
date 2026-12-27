package handlers_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestCivilFirstMeetingRoundTrip(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "first@example.org")
	v := ts.createTestVault(t, token, "First")
	path := "/api/vaults/" + v.ID + "/contacts"
	for _, verb := range []string{"POST", "PUT"} {
		for _, offset := range []string{"Z", "+08:00", "-05:00", "parts"} {
			t.Run(verb+"/"+offset, func(t *testing.T) {
				target := path
				if verb == "PUT" {
					target += "/" + ts.createTestContact(t, token, v.ID, "Elm").ID
				}
				value := "2025-01-01T00:00:00" + offset
				body := fmt.Sprintf(`{"first_name":"Elm","first_met_at":%q,"last_talked_to":%q}`, value, value)
				if offset == "parts" {
					value = "2025-01-01T00:00:00Z"
					body = `{"first_name":"Elm","first_met_date_precision":"full","first_met_year":2025,"first_met_month":1,"first_met_day":1,"last_talked_to":"2025-01-01T00:00:00Z"}`
				}
				reply := ts.doRequest(verb, target, body, token)
				if reply.Code != 201 && reply.Code != 200 {
					t.Fatal(reply.Code, reply.Body.String())
				}
				type wire struct {
					ID    string
					First string    `json:"first_met_at"`
					Stamp time.Time `json:"last_talked_to"`
				}
				var written, read wire
				if e := json.Unmarshal(parseResponse(t, reply).Data, &written); e != nil || written.ID == "" {
					t.Fatal(e)
				}
				refetch := ts.doRequest("GET", path+"/"+written.ID, "", token)
				if e := json.Unmarshal(parseResponse(t, refetch).Data, &read); e != nil || refetch.Code != 200 {
					t.Fatal(e)
				}
				t.Logf("%s %s request=%s response=%s reloaded=%s interaction=%s", ts.db.Dialector.Name(), verb, value, written.First, read.First, read.Stamp)
				when, e := time.Parse(time.RFC3339, value)
				if e != nil || !read.Stamp.Equal(when) {
					t.Error("interaction changed instant")
				}
				if !strings.HasPrefix(written.First, "2025-01-01") || !strings.HasPrefix(read.First, "2025-01-01") {
					t.Error("calendar day shifted after save")
				}
			})
		}
	}
}
