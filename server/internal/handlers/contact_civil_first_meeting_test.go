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

func TestFirstMeetingInstantEcho(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "echo@example.org")
	v := ts.createTestVault(t, token, "Clock")
	path := "/api/vaults/" + v.ID + "/contacts"
	for _, stamp := range []string{"2025-01-01T08:00:00Z", "2025-07-01T07:00:00Z", "2025-01-01T13:30:00Z"} {
		t.Run(stamp, func(t *testing.T) {
			type contact struct {
				ID   string
				Name string `json:"first_name"`
				At   string `json:"first_met_at"`
			}
			do := func(method, url, payload string) contact {
				res := ts.doRequest(method, url, payload, token)
				if res.Code != 200 && res.Code != 201 {
					t.Fatal(res.Code, res.Body.String())
				}
				var c contact
				if err := json.Unmarshal(parseResponse(t, res).Data, &c); err != nil {
					t.Fatal(err)
				}
				return c
			}
			created := do("POST", path, fmt.Sprintf(`{"first_name":"Before","first_met_at":%q}`, stamp))
			uri := path + "/" + created.ID
			read := do("GET", uri, "")
			expected, err := time.Parse(time.RFC3339, stamp)
			if err != nil {
				t.Fatal(err)
			}
			original, err := time.Parse(time.RFC3339, read.At)
			if err != nil || !expected.Equal(original) {
				t.Fatal("POST lost input", read.At)
			}
			do("PUT", uri, fmt.Sprintf(`{"first_name":"After","first_met_at":%q}`, read.At))
			after := do("GET", uri, "")
			actual, err := time.Parse(time.RFC3339, after.At)
			t.Logf("%s POST %s GET %s PUT unchanged timestamp -> GET %s actual difference=%v", ts.db.Dialector.Name(), stamp, read.At, after.At, actual.Sub(expected))
			if err != nil || !expected.Equal(actual) || after.Name != "After" {
				t.Fatal("same first_met_at echoed in a full PUT changed instant")
			}
			do("PUT", uri, `{"changed_fields":["first_met_at"],"first_met_at":"2025-01-01T00:00:00-08:00"}`)
			if selected := do("GET", uri, ""); selected.At != "2025-01-01T00:00:00Z" {
				t.Errorf("explicit selection returned %s", selected.At)
			}

		})
	}
}

func TestFirstMeetingSnapshotFieldMask(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "snapshot@example.org")
	v := ts.createTestVault(t, token, "Meetings")
	base := "/api/vaults/" + v.ID + "/contacts"
	create := ts.doRequest("POST", base, `{"first_name":"Willow","first_met_at":"2025-01-01T00:00:00Z"}`, token)
	var created struct{ ID string }
	if create.Code != 201 || json.Unmarshal(parseResponse(t, create).Data, &created) != nil || created.ID == "" {
		t.Fatal("create contact", create.Code)
	}
	path := base + "/" + created.ID
	read := func() map[string]any {
		t.Helper()
		result := ts.doRequest("GET", path, "", token)
		var snapshot map[string]any
		if result.Code != 200 || json.Unmarshal(parseResponse(t, result).Data, &snapshot) != nil {
			t.Fatal("read contact", result.Code)
		}
		return snapshot
	}
	snapshot := read()
	if snapshot["first_met_date_precision"] != "full" || snapshot["first_met_at"] != "2025-01-01T00:00:00Z" {
		t.Fatal("expected a complete meeting date")
	}
	put := func(want int) {
		t.Helper()
		body, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		res := ts.doRequest("PUT", path, string(body), token)
		t.Logf("mask=%v status=%d", snapshot["changed_fields"], res.Code)
		if res.Code != want {
			t.Fatalf("got %d want %d", res.Code, want)
		}
	}
	snapshot["nickname"] = "Cedar"
	put(422)
	snapshot["changed_fields"] = []string{"first_met_at", "nickname"}
	put(422)
	if read()["nickname"] == "Cedar" {
		t.Fatal("invalid update committed nickname")
	}
	snapshot["changed_fields"] = []string{"nickname"}
	put(200)
	after := read()
	if after["nickname"] != "Cedar" || after["first_met_at"] != snapshot["first_met_at"] || after["first_met_date_precision"] != "full" {
		t.Fatal("partial write changed the meeting date or lost the nickname")
	}
	snapshot = map[string]any{"changed_fields": []string{"first_met_at"}, "first_met_at": "2025-01-02T00:00:00Z"}
	put(200)
	if read()["first_met_at"] != snapshot["first_met_at"] {
		t.Fatal("valid meeting update lost")
	}
}
