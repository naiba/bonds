package services

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

func TestReminderAudience_UpdateReplacesRecipientsAndPendingSchedulesPreservingTriggeredHistory(t *testing.T) {
	// Given
	ctx := setupReminderAudienceTest(t)
	memberID := ctx.createVaultMember(t, "reminder-audience-update@example.com")
	firstOwnerChannel := ctx.createActiveChannel(t, ctx.ownerID)
	secondOwnerChannel := ctx.createActiveChannel(t, ctx.ownerID)
	memberChannel := ctx.createActiveChannel(t, memberID)
	created, err := ctx.service.Create(ctx.contactID, ctx.vaultID, createReminderAudienceRequest(t, "selected_users", []string{ctx.ownerID}))
	if err != nil {
		t.Fatalf("create reminder: %v", err)
	}
	triggeredAt := time.Now()
	if err := ctx.db.Model(&models.ContactReminderScheduled{}).
		Where("contact_reminder_id = ? AND user_notification_channel_id = ?", created.ID, firstOwnerChannel.ID).
		Update("triggered_at", triggeredAt).Error; err != nil {
		t.Fatalf("mark schedule triggered: %v", err)
	}

	// When
	updated, err := ctx.service.Update(created.ID, ctx.contactID, ctx.vaultID, updateReminderAudienceRequest(t, "selected_users", []string{memberID}))
	if err != nil {
		t.Fatalf("update reminder: %v", err)
	}

	// Then
	response := decodeReminderAudienceResponse(t, updated)
	if len(response.SelectedUserIDs) != 1 || response.SelectedUserIDs[0] != memberID {
		t.Fatalf("selected_user_ids = %#v, want [%q]", response.SelectedUserIDs, memberID)
	}
	var triggeredSchedules []models.ContactReminderScheduled
	if err := ctx.db.Where("contact_reminder_id = ? AND triggered_at IS NOT NULL", created.ID).Find(&triggeredSchedules).Error; err != nil {
		t.Fatalf("load triggered schedules: %v", err)
	}
	if len(triggeredSchedules) != 1 || triggeredSchedules[0].UserNotificationChannelID != firstOwnerChannel.ID {
		t.Fatalf("triggered schedules = %#v, want owner channel %d", scheduleChannelIDs(triggeredSchedules), firstOwnerChannel.ID)
	}
	var pendingSchedules []models.ContactReminderScheduled
	if err := ctx.db.Where("contact_reminder_id = ? AND triggered_at IS NULL", created.ID).Find(&pendingSchedules).Error; err != nil {
		t.Fatalf("load pending schedules: %v", err)
	}
	if len(pendingSchedules) != 1 || pendingSchedules[0].UserNotificationChannelID != memberChannel.ID {
		t.Fatalf("pending schedules = %#v, want member channel %d", scheduleChannelIDs(pendingSchedules), memberChannel.ID)
	}
	if secondOwnerChannel.ID == firstOwnerChannel.ID {
		t.Fatal("owner channels must have distinct IDs")
	}
}

func TestReminderAudience_UpdatePreservesSelectedAudienceWhenAudienceFieldsAreOmitted(t *testing.T) {
	// Given
	ctx := setupReminderAudienceTest(t)
	ownerChannel := ctx.createActiveChannel(t, ctx.ownerID)
	memberID := ctx.createVaultMember(t, "reminder-audience-preserve@example.com")
	memberChannel := ctx.createActiveChannel(t, memberID)
	created, err := ctx.service.Create(ctx.contactID, ctx.vaultID, createReminderAudienceRequest(t, "selected_users", []string{ctx.ownerID}))
	if err != nil {
		t.Fatalf("create reminder: %v", err)
	}
	var request dto.UpdateReminderRequest
	if err := json.Unmarshal([]byte(`{"label":"Updated audience reminder","day":2,"month":2,"type":"one_time"}`), &request); err != nil {
		t.Fatalf("unmarshal update reminder request: %v", err)
	}

	// When
	updated, err := ctx.service.Update(created.ID, ctx.contactID, ctx.vaultID, request)
	if err != nil {
		t.Fatalf("update reminder: %v", err)
	}

	// Then
	response := decodeReminderAudienceResponse(t, updated)
	if response.Audience != models.ReminderAudienceSelectedUsers {
		t.Fatalf("audience = %q, want %q", response.Audience, models.ReminderAudienceSelectedUsers)
	}
	if len(response.SelectedUserIDs) != 1 || response.SelectedUserIDs[0] != ctx.ownerID {
		t.Fatalf("selected_user_ids = %#v, want [%q]", response.SelectedUserIDs, ctx.ownerID)
	}
	var pendingSchedules []models.ContactReminderScheduled
	if err := ctx.db.Where("contact_reminder_id = ? AND triggered_at IS NULL", created.ID).Find(&pendingSchedules).Error; err != nil {
		t.Fatalf("load pending schedules: %v", err)
	}
	if len(pendingSchedules) != 1 || pendingSchedules[0].UserNotificationChannelID != ownerChannel.ID {
		t.Fatalf("pending schedules = %#v, want owner channel %d and exclude member channel %d", scheduleChannelIDs(pendingSchedules), ownerChannel.ID, memberChannel.ID)
	}
}

func TestReminderAudience_DeleteRemovesSelectedRecipients(t *testing.T) {
	// Given
	ctx := setupReminderAudienceTest(t)
	created, err := ctx.service.Create(ctx.contactID, ctx.vaultID, createReminderAudienceRequest(t, "selected_users", []string{ctx.ownerID}))
	if err != nil {
		t.Fatalf("create reminder: %v", err)
	}

	// When
	if err := ctx.service.Delete(created.ID, ctx.contactID, ctx.vaultID); err != nil {
		t.Fatalf("delete reminder: %v", err)
	}

	// Then
	var recipientCount int64
	if err := ctx.db.Table("contact_reminder_selected_users").Where("contact_reminder_id = ?", created.ID).Count(&recipientCount).Error; err != nil {
		t.Fatalf("count selected recipients: %v", err)
	}
	if recipientCount != 0 {
		t.Fatalf("selected recipients = %d, want 0", recipientCount)
	}
}

// Changing the audience between the scheduled hour and the scan must
// neither revoke an eligible member's pending attempt nor grant a late one.
func TestReminderAudienceChangeAfterDue(t *testing.T) {
	for _, scenario := range []struct {
		kind  string
		retry bool
	}{
		{"recurring_week", false}, {"one_time", false}, {"recurring_week", true}, {"one_time", true},
	} {
		kind := scenario.kind
		name := kind
		if scenario.retry {
			name += "/retry"
		}
		t.Run(name, func(t *testing.T) {
			ctx := setupReminderAudienceTest(t)
			added := ctx.createVaultMember(t, "added@example.com")
			removed := ctx.createVaultMember(t, "removed@example.com")
			for id, email := range map[string]string{ctx.ownerID: "owner@example.com", added: "added@example.com", removed: "removed@example.com"} {
				ch := models.UserNotificationChannel{UserID: &id, Type: "email", Content: email, Active: true, PreferredTime: new("09:00")}
				if err := ctx.db.Create(&ch).Error; err != nil {
					t.Fatal(err)
				}
			}
			atReminderTime(t, "2028-06-02 08:00", func(t *testing.T) {
				r, err := ctx.service.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
					Label: "Visit", Type: kind, Month: new(6), Day: new(2), Audience: models.ReminderAudienceSelectedUsers, SelectedUserIDs: []string{ctx.ownerID, removed},
				})
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(61 * time.Minute)
				if scenario.retry {
					failed := &mockMailer{sendErr: errors.New("mail unavailable")}
					NewReminderSchedulerService(ctx.db, failed, nil).ProcessDueReminders()
					if len(failed.calls) != 2 {
						t.Fatalf("attempts before audience change: %v", failed.calls)
					}
				}
				_, err = ctx.service.Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{
					Label: r.Label, Type: kind, Month: r.Month, Day: r.Day, Audience: new(models.ReminderAudienceSelectedUsers), SelectedUserIDs: &[]string{ctx.ownerID, added},
				})
				if err != nil {
					t.Fatal(err)
				}
				mail := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
				scheduler.ProcessDueReminders()
				scheduler.ProcessDueReminders()
				if len(mail.calls) != 1 || mail.calls[0].To != "owner@example.com" {
					t.Fatalf("due recipients %v, want only original owner", mail.calls)
				}
				time.Sleep(7 * 24 * time.Hour)
				scheduler.ProcessDueReminders()
				if kind == "one_time" {
					if len(mail.calls) != 1 {
						t.Fatalf("one-off sent again: %v", mail.calls)
					}
					return
				}
				got := map[string]int{}
				for _, call := range mail.calls[1:] {
					got[call.To]++
				}
				if len(got) != 2 || got["owner@example.com"] != 1 || got["added@example.com"] != 1 {
					t.Fatalf("following week: %v", got)
				}
			})
		})
	}
}
