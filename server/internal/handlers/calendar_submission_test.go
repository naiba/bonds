package handlers_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/models"
)

// Include identities and starts, so replacing a series with the same
// visible date cannot pass the rollback check.
func calendarState(t *testing.T, ts *testServer) []any {
	t.Helper()
	rows := []any{&[]models.ContactImportantDate{}, &[]models.ContactReminder{}, &[]models.ContactReminderScheduled{}, &[]models.ContactReminderStart{}, &[]models.ContactSubscriptionState{}, &[]models.ContactFeedItem{}, &[]models.ContactProfileSubmission{}}
	for _, table := range rows {
		if err := ts.db.Order("id").Find(table).Error; err != nil {
			t.Fatal(err)
		}
	}
	return rows
}

func TestLunarSourceBounds(t *testing.T) {
	for _, collection := range []string{"dates", "reminders"} {
		for _, verb := range []string{"POST", "PUT"} {
			t.Run(collection+"/"+verb, func(t *testing.T) {
				ts := setupTestServer(t)
				token, _ := ts.registerTestUser(t, "lunar@example.org")
				v := ts.createTestVault(t, token, "Dates")
				c := ts.createTestContact(t, token, v.ID, "Cedar")
				root := "/api/vaults/" + v.ID + "/contacts/" + c.ID
				path := root + "/" + collection
				if verb == "PUT" {
					prev := ts.doRequest("POST", path, `{"label":"Solstice","day":1,"month":1,"year":2025,"type":"recurring_year","remind_me":true,"date_precision":"full"}`, token)
					if prev.Code != 201 {
						t.Fatal(prev.Code, prev.Body.String())
					}
					var row struct{ ID uint }
					if e := json.Unmarshal(parseResponse(t, prev).Data, &row); e != nil {
						t.Fatal(e)
					}
					path += fmt.Sprint("/", row.ID)
				}
				before := calendarState(t, ts)
				for _, year := range []int{0, -1, 10000, 9999} {
					res := ts.doRequest(verb, path, fmt.Sprintf(`{"label":"Solstice","day":1,"month":1,"year":1,"type":"recurring_year","remind_me":true,"date_precision":"full","calendar_type":"lunar","original_year":%d,"original_month":12,"original_day":29}`, year), token)
					var sched []models.ContactReminderScheduled
					if err := ts.db.Where("triggered_at IS NULL").Find(&sched).Error; err != nil {
						t.Fatal(err)
					}
					t.Logf("%s %s result=%d body=%s pending=%d", ts.db.Dialector.Name(), verb, res.Code, res.Body.String(), len(sched))
					want := 400
					if collection == "reminders" {
						want = 422
					}
					if !reflect.DeepEqual(before, calendarState(t, ts)) {
						t.Error("invalid source changed the stored series, receipt, publication or feed")
					}
					if res.Code != want {
						t.Errorf("source year %d or projection outside valid range must return %d", year, want)
					}
					if (verb == "PUT" && len(sched) != 1) || (verb == "POST" && len(sched) != 0) {
						t.Error("invalid input changed pending schedules")
					}
				}
			})
		}
	}
}

func TestLateCalendarAfterContactAction(t *testing.T) {
	for _, op := range []string{"catchUp", "archive", "unrelated"} {
		t.Run(op, func(t *testing.T) {
			ts := setupTestServer(t)
			token, _ := ts.registerTestUser(t, "calendar@example.org")
			v := ts.createTestVault(t, token, "Dates")
			c := ts.createTestContact(t, token, v.ID, "Cedar")
			path := "/api/vaults/" + v.ID + "/contacts/" + c.ID
			initial := ts.doRequest("POST", path+"/dates", `{"label":"Birthday","month":1,"day":1,"remind_me":true}`, token)
			if initial.Code != 201 {
				t.Fatal(initial.Code, initial.Body.String())
			}
			var date struct{ ID uint }
			if e := json.Unmarshal(parseResponse(t, initial).Data, &date); e != nil {
				t.Fatal(e)
			}
			var key map[string]any
			r := ts.doRequest("POST", path+"/profile-submissions", `{"kind":"profile"}`, token)
			if r.Code != 200 && r.Code != 201 {
				t.Fatal(r.Code, r.Body.String())
			}
			if e := json.Unmarshal(parseResponse(t, r).Data, &key); e != nil {
				t.Fatal(e)
			}
			body := map[string]any{"first_name": "Cedar", "important_date_changes": map[string]any{"update": []any{map[string]any{"id": date.ID, "important_date": map[string]any{"label": "Birthday", "day": 2, "month": 1, "remind_me": true}}}}}
			body["submission_id"] = key["submission_id"]
			route, method := "/catchUp", "POST"
			switch op {
			case "catchUp":
				body["changed_fields"] = []string{"last_talked_to"}
				body["last_talked_to"] = "2020-01-01T00:00:00Z"
			case "archive":
				route = "/archive"
				method = "PUT"
				body["changed_fields"] = []string{"listed"}
				body["listed"] = true
			case "unrelated":
				body["changed_fields"] = []string{}
			}
			p, e := json.Marshal(body)
			if e != nil {
				t.Fatal(e)
			}
			action := ts.doRequest(method, path+route, "{}", token)
			if action.Code != 200 {
				t.Fatal(action.Code, action.Body.String())
			}
			var confirmed, final models.Contact
			read := func(cn *models.Contact) {
				if e := ts.db.First(cn, "id=?", c.ID).Error; e != nil {
					t.Fatal(e)
				}
			}
			read(&confirmed)
			before := calendarState(t, ts)
			late := ts.doRequest("PUT", path, string(p), token)
			read(&final)
			var d models.ContactImportantDate
			var sched []models.ContactReminderScheduled
			if err := ts.db.First(&d, date.ID).Error; err != nil {
				t.Fatal(err)
			}
			if err := ts.db.Where("triggered_at IS NULL").Find(&sched).Error; err != nil {
				t.Fatal(err)
			}
			if len(sched) != 1 {
				t.Fatalf("pending=%d", len(sched))
			}
			t.Logf("%s reserved=%t %s status=%d committed last=%v listed=%v delayed mixed PUT=%d final last=%v listed=%v day=%d pending=%v", ts.db.Dialector.Name(), key != nil, op, action.Code, confirmed.LastTalkedTo, confirmed.Listed, late.Code, final.LastTalkedTo, final.Listed, *d.Day, sched[0].ScheduledAt)
			wantStatus, wantDay := 409, 1
			if op == "unrelated" {
				wantStatus, wantDay = 200, 2
			}
			if wantStatus == 409 && !reflect.DeepEqual(before, calendarState(t, ts)) {
				t.Error("rejected edit changed the stored series, receipt, publication or feed")
			}
			if late.Code != wantStatus || *d.Day != wantDay || sched[0].ScheduledAt.UTC().Day() != wantDay || confirmed.Listed != final.Listed || fmt.Sprint(confirmed.LastTalkedTo) != fmt.Sprint(final.LastTalkedTo) {
				t.Error("late save displaced confirmed edit or blocked independent date")
			}
		})
	}
}

func TestLunarProfileBatchRollback(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "calendar@example.org")
	v := ts.createTestVault(t, token, "Dates")
	c := ts.createTestContact(t, token, v.ID, "Cedar")
	root := "/api/vaults/" + v.ID + "/contacts"
	path := root + "/" + c.ID
	key := ts.doRequest("POST", path+"/profile-submissions", `{"kind":"profile"}`, token)
	var reservation struct {
		ID string `json:"submission_id"`
	}
	if err := json.Unmarshal(parseResponse(t, key).Data, &reservation); err != nil || reservation.ID == "" {
		t.Fatal(err)
	}
	before := calendarState(t, ts)
	for _, year := range []int{0, -1, 10000, 9999} {
		dates := fmt.Sprintf(`[{"label":"New date","day":1,"month":1,"remind_me":true},{"label":"Moon","year":1,"month":1,"day":1,"calendar_type":"lunar","original_year":%d,"original_month":12,"original_day":29}]`, year)
		for _, req := range []struct{ verb, url, body string }{
			{"POST", root, `{"first_name":"Maple","important_dates":` + dates + `}`},
			{"PUT", path, `{"first_name":"Maple","submission_id":"` + reservation.ID + `","important_date_changes":{"create":` + dates + `}}`},
		} {
			res := ts.doRequest(req.verb, req.url, req.body, token)
			t.Logf("%s %d status=%d", req.verb, year, res.Code)
			if res.Code != 400 || !reflect.DeepEqual(before, calendarState(t, ts)) {
				t.Fatalf("invalid profile date escaped transaction: %s", res.Body.String())
			}
			var people []models.Contact
			if err := ts.db.Where("vault_id=?", v.ID).Find(&people).Error; err != nil || len(people) != 1 || *people[0].FirstName != "Cedar" {
				t.Fatalf("profile changed: %v", err)
			}
		}
	}
}

func TestLunarSourceEndpoints(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "calendar@example.org")
	v := ts.createTestVault(t, token, "Dates")
	c := ts.createTestContact(t, token, v.ID, "Cedar")
	for _, collection := range []string{"dates", "reminders"} {
		path := "/api/vaults/" + v.ID + "/contacts/" + c.ID + "/" + collection
		for _, year := range []int{1, 9999} {
			res := ts.doRequest("POST", path, fmt.Sprintf(`{"label":"Moon","year":1,"month":1,"day":1,"type":"recurring_year","calendar_type":"lunar","original_year":%d,"original_month":1,"original_day":1}`, year), token)
			var got struct {
				Year         int
				OriginalYear int `json:"original_year"`
			}
			if res.Code != 201 {
				t.Fatalf("%s year=%d: %s", collection, year, res.Body.String())
			}
			if err := json.Unmarshal(parseResponse(t, res).Data, &got); err != nil || got.OriginalYear != year || got.Year != year {
				t.Fatalf("%v: %+v", err, got)
			}
			t.Logf("%s lunar year %d accepted", collection, year)
		}
	}
}

func TestFirstMeetingOffsetBeforeReceipt(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "meeting@example.org")
	vault := ts.createTestVault(t, token, "Meetings").ID
	list := "/api/vaults/" + vault + "/contacts"
	id := ts.createTestContact(t, token, vault, "Cedar").ID
	path := list + "/" + id
	var reservation struct {
		ID string `json:"submission_id"`
	}
	reserve := ts.doRequest("POST", path+"/profile-submissions", `{"kind":"profile"}`, token)
	if reserve.Code/100 != 2 || json.Unmarshal(parseResponse(t, reserve).Data, &reservation) != nil || reservation.ID == "" {
		t.Fatal(reserve.Body.String())
	}
	payload := func(offset string) string {
		return fmt.Sprintf(`{"first_name":"Oak","first_met_at":"2025-03-01T06:15:00.123456%s","submission_id":%q,"important_date_changes":{"create":[{"label":"Spring","month":3,"day":1,"year":2025,"date_precision":"full","remind_me":true}]}}`, offset, reservation.ID)
	}
	original := ts.doRequest("PUT", path, payload("+06:00"), token)
	if original.Code != 200 {
		t.Fatal(original.Body.String())
	}
	state := calendarState(t, ts)
	var saved models.Contact
	if err := ts.db.First(&saved, "id=?", id).Error; err != nil || saved.FirstMetIsInstant == nil || !*saved.FirstMetIsInstant || saved.FirstMetAt == nil || !saved.FirstMetAt.Equal(time.Date(2025, 3, 1, 0, 15, 0, 123456000, time.UTC)) {
		t.Fatal(err, saved.FirstMetAt)
	}
	if len(*state[0].(*[]models.ContactImportantDate)) != 1 || len(*state[2].(*[]models.ContactReminderScheduled)) != 1 {
		t.Fatal("expected one date and one pending reminder")
	}
	for _, offset := range []string{"+05:60", "+06:00"} {
		res := ts.doRequest("PUT", path, payload(offset), token)
		var current models.Contact
		t.Logf("%s replay=%s status=%d saved=%s", ts.db.Dialector.Name(), offset, res.Code, saved.FirstMetAt)
		if offset == "+05:60" && res.Code/100 != 4 || offset == "+06:00" && res.Code != 200 {
			t.Errorf("wrong receipt result %d", res.Code)
		}
		if err := ts.db.First(&current, "id=?", id).Error; err != nil || !reflect.DeepEqual(saved, current) || !reflect.DeepEqual(state, calendarState(t, ts)) {
			t.Fatal("replay changed contact, order, publication, feed or calendar", err)
		}
	}
	for _, offset := range []string{"+00:60", "-05:60", "+24:00"} {
		body := fmt.Sprintf(`{"first_name":"Invalid","first_met_at":"2025-01-01T01:00:00%s"}`, offset)
		for _, target := range []struct{ method, url string }{{"POST", list}, {"PUT", path}} {
			res := ts.doRequest(target.method, target.url, body, token)
			var count int64
			if err := ts.db.Model(&models.Contact{}).Where("vault_id=? AND first_name=?", vault, "Invalid").Count(&count).Error; err != nil {
				t.Fatal(err)
			}
			t.Logf("%s offset=%s status=%d invalid contacts=%d", target.method, offset, res.Code, count)
			if res.Code/100 != 4 || offset == "+24:00" && res.Code != 422 || count != 0 || !reflect.DeepEqual(state, calendarState(t, ts)) {
				t.Errorf("invalid offset changed profile")
			}
		}
	}
}

func TestContactUpdateFieldMasks(t *testing.T) {
	for _, tc := range []struct{ name, fields, nested string }{
		{"unknown", `["first_met_year"]`, `["label"]`},
		{"mixed", `["first_name","typo"]`, `["date"]`},
		{"empty_key", `[""]`, `[]`},
		{"nested", `["first_name"]`, `["label","day"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := setupTestServer(t)
			token, _ := ts.registerTestUser(t, "profile-mask@example.org")
			v := ts.createTestVault(t, token, "Dates")
			c := ts.createTestContact(t, token, v.ID, "Cedar")
			path := "/api/vaults/" + v.ID + "/contacts/" + c.ID
			date := ts.doRequest("POST", path+"/dates", `{"label":"Bloom","month":4,"day":9,"remind_me":true}`, token)
			var row struct{ ID uint }
			if err := json.Unmarshal(parseResponse(t, date).Data, &row); err != nil || row.ID == 0 {
				t.Fatal("create date", err)
			}
			res := ts.doRequest("POST", path+"/profile-submissions", `{"kind":"profile"}`, token)
			var key struct {
				ID string `json:"submission_id"`
			}
			if err := json.Unmarshal(parseResponse(t, res).Data, &key); err != nil || key.ID == "" {
				t.Fatal("reserve", err)
			}
			read := func() models.Contact {
				t.Helper()
				var stored models.Contact
				if err := ts.db.First(&stored, "id = ?", c.ID).Error; err != nil {
					t.Fatal(err)
				}
				return stored
			}
			// The same reservation must still accept the corrected draft after a
			// rejected mask, even when the payload contains a valid nested change.
			save := func(fields, nested string) int {
				body := fmt.Sprintf(`{"submission_id":%q,"changed_fields":%s,"first_name":"Fir","first_met_year":2024,"first_met_date_precision":"year","important_date_changes":{"update":[{"id":%d,"important_date":{"changed_fields":%s,"label":"Blossom","day":10,"month":4}}]}}`, key.ID, fields, row.ID, nested)
				return ts.doRequest("PUT", path, body, token).Code
			}
			before, state := read(), calendarState(t, ts)
			code := save(tc.fields, tc.nested)
			sameContact, sameCalendar := reflect.DeepEqual(before, read()), reflect.DeepEqual(state, calendarState(t, ts))
			if code != 422 || !sameContact || !sameCalendar {
				t.Errorf("status=%d want 422, unchanged contact including timestamps=%t calendar/feed/receipt=%t", code, sameContact, sameCalendar)
			}

			if code := save(`["first_met_at"]`, `["label"]`); code != 200 {
				t.Fatalf("corrected draft status=%d", code)
			}
			contact := read()
			var stored models.ContactImportantDate
			if err := ts.db.First(&stored, row.ID).Error; err != nil {
				t.Fatal(err)
			}
			if *contact.FirstName != "Cedar" || contact.FirstMetYear == nil || *contact.FirstMetYear != 2024 || stored.Label != "Blossom" || *stored.Day != 9 {
				t.Fatal("incorrect fields committed")
			}
			state = calendarState(t, ts)
			if save(`["first_met_at"]`, `["label"]`) != 200 || !reflect.DeepEqual(contact, read()) || !reflect.DeepEqual(state, calendarState(t, ts)) {
				t.Fatal("replay repeated side effects")
			}
			if saveCode := ts.doRequest("PUT", path, `{"changed_fields":[],"first_name":"Fir","important_date_changes":{"create":[{"label":"Fall","day":1,"month":9}]}}`, token).Code; saveCode != 200 || *read().FirstName != "Cedar" {
				t.Fatal("empty profile mask", saveCode)
			}
			var count int64
			if err := ts.db.Model(&models.ContactImportantDate{}).Where("contact_id = ?", c.ID).Count(&count).Error; err != nil || count != 2 {
				t.Fatal("date-only save", count, err)
			}
			if code := ts.doRequest("PUT", path, `{"first_name":"Fir"}`, token).Code; code != 200 || *read().FirstName != "Fir" {
				t.Fatal("legacy update", code)
			}
		})
	}
}

func TestReminderAudienceFieldMask(t *testing.T) {
	ts := setupTestServer(t)
	token, owner := ts.registerTestUser(t, "audience-mask@example.org")
	v := ts.createTestVault(t, token, "Dates")
	c := ts.createTestContact(t, token, v.ID, "Cedar")
	path := "/api/vaults/" + v.ID + "/contacts/" + c.ID + "/reminders"
	res := ts.doRequest("POST", path, `{"label":"Bloom","month":4,"day":9,"type":"recurring_year"}`, token)
	var row struct {
		ID       uint
		Audience string
		Label    string
		Users    []string `json:"selected_user_ids"`
	}
	if err := json.Unmarshal(parseResponse(t, res).Data, &row); err != nil || row.ID == 0 {
		t.Fatal(err)
	}
	path += fmt.Sprint("/", row.ID)
	body := func(field string) string {
		return fmt.Sprintf(`{"changed_fields":[%q],"audience":"selected_users","selected_user_ids":[%q],"label":"Stale","type":"one_time"}`, field, owner.User.ID)
	}
	before := calendarState(t, ts)
	if code := ts.doRequest("PUT", path, body("selected_user_ids"), token).Code; code != 422 || !reflect.DeepEqual(before, calendarState(t, ts)) {
		t.Fatal("ungrouped selection", code)
	}
	updated := ts.doRequest("PUT", path, body("audience"), token)
	if updated.Code != 200 {
		t.Fatalf("audience mask status=%d", updated.Code)
	}
	if err := json.Unmarshal(parseResponse(t, updated).Data, &row); err != nil || row.Label != "Bloom" || row.Audience != "selected_users" || !reflect.DeepEqual(row.Users, []string{owner.User.ID}) {
		t.Fatal("incorrect audience or stale label", err)
	}
}
