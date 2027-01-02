package handlers_test

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

func TestMeetingXMLReservationOrder(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "orchard@example.org")
	vault := ts.createTestVault(t, token, "Orchard").ID
	for _, invalid := range []bool{true, false} {
		t.Run(fmt.Sprintf("invalid_%t", invalid), func(t *testing.T) {
			id := ts.createTestContact(t, token, vault, "Cedar").ID
			path := "/api/vaults/" + vault + "/contacts/" + id
			reserve := func() string {
				var r dto.ProfileSubmissionResponse
				res := ts.doRequest("POST", path+"/profile-submissions", `{"kind":"profile"}`, token)
				if res.Code/100 != 2 || json.Unmarshal(parseResponse(t, res).Data, &r) != nil || r.SubmissionID == "" {
					t.Fatal(res.Code)
				}
				return r.SubmissionID
			}
			a, b := reserve(), reserve()
			save := func(kind, zone string, want int) {
				body := "<Contact><FirstName>Oak</FirstName><FirstMetAt>2025-01-01T01:00:00.123456&#43;" + zone + "</FirstMetAt><SubmissionID>" + b + "</SubmissionID></Contact>"
				req := httptest.NewRequest("PUT", path, strings.NewReader(body))
				req.Header.Set("Content-Type", kind)
				req.Header.Set("Authorization", "Bearer "+token)
				rec := httptest.NewRecorder()
				ts.e.ServeHTTP(rec, req)
				t.Logf("%s B %s offset=%s status=%d want=%d", ts.db.Dialector.Name(), kind, zone, rec.Code, want)
				if rec.Code != want {
					t.Errorf("wrong receipt status %d", rec.Code)
				}
			}
			read := func() dto.ContactResponse {
				var c dto.ContactResponse
				res := ts.doRequest("GET", path, "", token)
				if res.Code != 200 || json.Unmarshal(parseResponse(t, res).Data, &c) != nil {
					t.Fatal(res.Code)
				}
				return c
			}
			snapshot := func() []any {
				var orders []models.ContactEditOrder
				if err := ts.db.Order("resource").Find(&orders, "contact_id=?", id).Error; err != nil {
					t.Fatal(err)
				}
				return append(calendarState(t, ts), orders, read())
			}
			const valid = "01:<![CDATA[00]]>"
			const bad = "00:<![CDATA[60]]>"
			want := 409
			if invalid {
				before := snapshot()
				save("application/xml", bad, 422)
				if !reflect.DeepEqual(snapshot(), before) {
					t.Error("invalid offset changed profile, submission, order or calendar")
				}
				want = 200
			} else {
				save("application/xml", valid, 200)
			}
			late := ts.doRequest("PUT", path, `{"changed_fields":["first_met_at"],"first_met_at":"2023-01-01T02:15:00Z","submission_id":"`+a+`"}`, token)
			t.Logf("A status=%d expected=%d", late.Code, want)
			if late.Code != want {
				t.Error("wrong order")
			}
			if invalid {
				save("application/xml", valid, 200)
			}
			got := read()
			t.Logf("GET name=%s at=%v", got.FirstName, got.FirstMetAt)
			if got.FirstMetAt == nil || !got.FirstMetAt.Equal(time.Date(2025, 1, 1, 0, 0, 0, 123456000, time.UTC)) || got.FirstMetIsInstant == nil || !*got.FirstMetIsInstant || got.FirstName != "Oak" {
				t.Fatal("lost instant or name")
			}
			saved := snapshot()
			save("text/xml", bad, 422)
			save("text/xml", valid, 200)
			save("application/xml", "05:45", 409)
			if !reflect.DeepEqual(snapshot(), saved) {
				t.Fatal("replay changed committed state")
			}
		})
	}
}

func TestFirstMeetingXMLWrites(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "meeting-writes@example.org")
	vault := ts.createTestVault(t, token, "Meetings").ID
	list := "/api/vaults/" + vault + "/contacts"
	for _, kind := range []string{"application/xml", "text/xml", "application/json"} {
		for _, method := range []string{"POST", "PUT"} {
			for _, zone := range []string{"+05:60", "-05:60", "+24:00", "-24:00", "+06:00", "-06:00", "+05:45"} {
				t.Run(kind+"/"+method+"/"+zone, func(t *testing.T) {
					path := list
					name := kind + method + zone
					if method == "PUT" {
						path += "/" + ts.createTestContact(t, token, vault, "Before"+name).ID
					}
					stamp := "2025-03-01T06:15:00.123456" + zone
					body := "<Contact><FirstName>" + name + "</FirstName><FirstMetAt>" + stamp + "</FirstMetAt></Contact>"
					if kind == "application/json" {
						body = fmt.Sprintf(`{"first_name":%q,"first_met_at":%q}`, name, stamp)
					}
					req := httptest.NewRequest(method, path, strings.NewReader(body))
					req.Header.Set("Content-Type", kind)
					req.Header.Set("Authorization", "Bearer "+token)
					rec := httptest.NewRecorder()
					ts.e.ServeHTTP(rec, req)
					var rows []models.Contact
					if err := ts.db.Find(&rows, "vault_id=? AND first_name IN ?", vault, []string{name, "Before" + name}).Error; err != nil {
						t.Fatal(err)
					}
					t.Logf("%s %s %s %s status=%d rows=%d", ts.db.Dialector.Name(), kind, method, stamp, rec.Code, len(rows))
					if strings.HasSuffix(zone, ":60") || zone[1:3] == "24" {
						if rec.Code != 422 || method == "POST" && len(rows) != 0 || method == "PUT" && (len(rows) != 1 || *rows[0].FirstName != "Before"+name || rows[0].FirstMetAt != nil) {
							t.Error("expected 422 without writing")
						}
						return
					}
					want := time.Date(2025, 3, 1, 0, 15, 0, 123456000, time.UTC)
					if zone == "-06:00" {
						want = want.Add(12 * time.Hour)
					} else if zone == "+05:45" {
						want = want.Add(15 * time.Minute)
					}
					if rec.Code/100 != 2 || len(rows) != 1 || *rows[0].FirstName != name || rows[0].FirstMetAt == nil || !rows[0].FirstMetAt.Equal(want) {
						t.Errorf("expected saved instant %v", want)
					}
				})
			}
		}
	}
}
