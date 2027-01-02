package handlers_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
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

type calendarDeliveryMailer struct{ calls int }

func (m *calendarDeliveryMailer) Send(to, subject, htmlBody string) error { m.calls++; return nil }
func (m *calendarDeliveryMailer) Close()                                  {}

func TestAcceptedCalendarDelivery(t *testing.T) {
	for _, c := range []struct {
		year, interval int
		hour           string
	}{{9997, 2, "18:00"}, {9998, 1, "18:00"}, {9998, 1, "14:00"}, {9999, 1, "14:00"}, {9999, 1, "18:00"}} {
		t.Run(fmt.Sprintf("year%d_%s", c.year, c.hour), func(t *testing.T) {
			ts := setupTestServer(t)
			token, _ := ts.registerTestUser(t, "calendar-delivery@example.org")
			v := ts.createTestVault(t, token, "Garden")
			contact := ts.createTestContact(t, token, v.ID, "Aspen")
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			var user models.User
			must(ts.db.First(&user, "email=?", "calendar-delivery@example.org").Error)
			must(ts.db.Model(&user).Update("timezone", "America/Los_Angeles").Error)
			var ch models.UserNotificationChannel
			must(ts.db.First(&ch, "user_id=? AND active=?", user.ID, true).Error)
			must(ts.db.Model(&ch).Updates(map[string]any{"preferred_time": c.hour, "verified_at": time.Now()}).Error)
			path := "/api/vaults/" + v.ID + "/contacts/" + contact.ID + "/reminders"
			kind := "recurring_year"
			if c.year == 9999 {
				kind = "one_time"
			}
			payload := fmt.Sprintf(`{"label":"Winter","year":%d,"month":12,"day":31,"type":"%s","frequency_number":%d}`, c.year, kind, c.interval)
			result := ts.doRequest("POST", path, payload, token)
			t.Logf("%s POST %s -> %d", ts.db.Dialector.Name(), payload, result.Code)
			if c.year == 9999 && ts.db.Dialector.Name() == "sqlite" && c.hour == "18:00" {
				if result.Code != 422 {
					t.Fatal(result.Code)
				}
				return
			}
			if result.Code != 201 {
				t.Fatal(result.Body.String())
			}
			var row models.ContactReminderScheduled
			must(ts.db.First(&row).Error)
			hr := 22
			if c.hour == "18:00" {
				hr = 26
			}
			due := time.Date(c.year, 12, 31, hr, 0, 0, 0, time.UTC)
			if !due.Equal(row.ScheduledAt) {
				t.Fatalf("expected due %v, actual %v", due, row.ScheduledAt)
			}
			mail := &calendarDeliveryMailer{}
			for attempt := 0; attempt < 3; attempt++ {
				db := ts.db.Session(&gorm.Session{NowFunc: func() time.Time { return due.Add(123456 * time.Microsecond).Add(time.Duration(attempt) * time.Hour) }})
				services.NewReminderSchedulerService(db, mail, nil).ProcessDueReminders()
				var sent, receipts, pending int64
				var r models.ContactReminder
				must(db.First(&r, row.ContactReminderID).Error)
				must(db.Model(&models.UserNotificationSent{}).Where("user_notification_channel_id=?", ch.ID).Count(&sent).Error)
				must(db.Model(&models.ContactReminderDeliveryClaim{}).Where("receipt IS NOT NULL").Count(&receipts).Error)
				must(db.Model(&models.ContactReminderScheduled{}).Where("triggered_at IS NULL").Count(&pending).Error)
				var reloaded models.ContactReminderScheduled
				must(db.First(&reloaded, row.ID).Error)
				resp := ts.doRequest("GET", path, "", token)
				t.Logf("tick=%d due=%v sends=%d history=%d triggered=%v count=%d receipts=%d pending=%d GET=%d json=%v", attempt, due, mail.calls, sent, reloaded.TriggeredAt, r.NumberTimesTriggered, receipts, pending, resp.Code, json.Valid(resp.Body.Bytes()))
				if mail.calls != 1 || sent != 1 || reloaded.TriggeredAt == nil || r.NumberTimesTriggered != 1 || receipts != 0 {
					t.Error("accepted send not accounted exactly once")
				}
				logs := ts.doRequest("GET", fmt.Sprintf("/api/settings/notifications/%d/logs", ch.ID), "", token)
				t.Logf("zone=%v reminder=%d history=%d", time.Local, resp.Code, logs.Code)
				if resp.Code != 200 || logs.Code != 200 {
					t.Errorf("cannot read successful delivery %s %s", resp.Body, logs.Body)
					continue
				}
				var reminders []dto.ReminderResponse
				var history []dto.NotificationLogResponse
				must(json.Unmarshal(parseResponse(t, resp).Data, &reminders))
				must(json.Unmarshal(parseResponse(t, logs).Data, &history))
				accepted := due.Add(123456 * time.Microsecond)
				if len(reminders) != 1 || reminders[0].LastTriggeredAt == nil || !reminders[0].LastTriggeredAt.Equal(accepted) || len(history) != 1 || !history[0].SentAt.Equal(accepted) || !history[0].CreatedAt.Equal(accepted) {
					t.Errorf("lost delivery instant: reminders=%+v history=%+v", reminders, history)
				}
			}
			checkNext := func(needed bool, hour int) {
				t.Helper()
				var next []models.ContactReminderScheduled
				must(ts.db.Where("triggered_at IS NULL").Find(&next).Error)
				t.Logf("successors=%d wantNext=%t hourUTC=%d", len(next), needed, hour)
				if !needed && len(next) != 0 || needed && (len(next) != 1 || !next[0].ScheduledAt.Equal(time.Date(9999, 12, 31, hour, 0, 0, 0, time.UTC))) {
					t.Errorf("incorrect successor: %v", next)
				}
			}
			unavailable := ts.db.Dialector.Name() == "sqlite" && c.hour == "18:00"
			checkNext(kind != "one_time" && !unavailable, hr)
			if unavailable {
				_, err := services.NewNotificationService(ts.db).Update(ch.ID, user.ID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "14:00"})
				must(err)
				checkNext(true, 22)
				services.NewReminderSchedulerService(ts.db.Session(&gorm.Session{NowFunc: func() time.Time { return due.Add(time.Hour) }}), mail, nil).ProcessDueReminders()
				if mail.calls != 1 {
					t.Fatal("preference change repeated delivery")
				}
			}
		})
	}
}
