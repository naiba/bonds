package handlers_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/models"
)

func TestOneTimeWesternInstant(t *testing.T) {
	for _, verb := range []string{"POST", "PUT"} {
		for _, hour := range []string{"14:00", "18:00"} {
			t.Run(verb+"/"+hour, func(t *testing.T) {
				ts := setupTestServer(t)
				token, _ := ts.registerTestUser(t, "boundary@example.org")
				vault := ts.createTestVault(t, token, "Garden")
				c := ts.createTestContact(t, token, vault.ID, "Pine")
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				var user models.User
				must(ts.db.First(&user, "email=?", "boundary@example.org").Error)
				must(ts.db.Model(&user).Update("timezone", "America/Los_Angeles").Error)
				var ch models.UserNotificationChannel
				must(ts.db.First(&ch, "user_id=? AND active=?", user.ID, true).Error)
				must(ts.db.Model(&ch).Updates(map[string]any{"verified_at": time.Now(), "preferred_time": hour}).Error)
				collection := "/api/vaults/" + vault.ID + "/contacts/" + c.ID + "/reminders"
				path := collection
				var original models.ContactReminderScheduled
				if verb == "PUT" {
					old := ts.doRequest("POST", path, `{"label":"control","year":2030,"month":6,"day":2,"type":"one_time"}`, token)
					if old.Code != 201 {
						t.Fatal(old.Code, old.Body.String())
					}
					var prev struct{ ID uint }
					must(json.Unmarshal(parseResponse(t, old).Data, &prev))
					path += fmt.Sprintf("/%d", prev.ID)
					var p []models.ContactReminderScheduled
					must(ts.db.Where("triggered_at IS NULL").Find(&p).Error)
					if len(p) != 1 {
						t.Fatal(len(p))
					}
					original = p[0]
					t.Logf("before update %s", p[0].ScheduledAt)
				}
				response := ts.doRequest(verb, path, `{"label":"boundary","year":9999,"month":12,"day":31,"type":"one_time"}`, token)
				var rows []models.ContactReminderScheduled
				must(ts.db.Where("triggered_at IS NULL").Find(&rows).Error)
				reopened := ts.doRequest("GET", collection, "", token)
				if reopened.Code != 200 {
					t.Fatal(reopened.Code, reopened.Body.String())
				}
				var saved []struct {
					Year, Month, Day int
					Label            string
				}
				must(json.Unmarshal(parseResponse(t, reopened).Data, &saved))
				t.Logf("%s %s %s response=%d reopened=%+v pending=%d", ts.db.Dialector.Name(), verb, hour, response.Code, saved, len(rows))
				if hour == "18:00" && ts.db.Dialector.Name() == "sqlite" {
					if response.Code != 422 {
						t.Fatal("unreadable instant accepted")
					}
					if verb == "POST" {
						if len(rows) != 0 || len(saved) != 0 {
							t.Fatal("failed creation left a reminder or delivery")
						}
						return
					}
					if len(saved) != 1 || saved[0].Year != 2030 || saved[0].Month != 6 || saved[0].Day != 2 || saved[0].Label != "control" {
						t.Fatal("failed update changed the reminder")
					}
					if len(rows) != 1 || rows[0].ID != original.ID || !rows[0].ScheduledAt.Equal(original.ScheduledAt) {
						t.Fatal("failed update replaced the original delivery")
					}
					return
				}
				if verb == "POST" && response.Code != 201 || verb == "PUT" && response.Code != 200 {
					t.Fatal("valid schedule rejected")
				}
				if len(saved) != 1 || saved[0].Year != 9999 || saved[0].Month != 12 || saved[0].Day != 31 || saved[0].Label != "boundary" {
					t.Fatal("wrong calendar date after reopening")
				}
				expected := time.Date(9999, 12, 31, 22, 0, 0, 0, time.UTC)
				if hour == "18:00" {
					expected = time.Date(10000, 1, 1, 2, 0, 0, 0, time.UTC)
				}
				if len(rows) != 1 || !rows[0].ScheduledAt.Equal(expected) {
					t.Fatalf("successful future one-off lacks its pending delivery at %s", expected)
				}
				t.Logf("pending at %s", rows[0].ScheduledAt.UTC())
			})
		}
	}
}
