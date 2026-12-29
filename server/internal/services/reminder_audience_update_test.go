package services

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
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
		kind     string
		retry    bool
		interval *int
	}{
		{"recurring_week", false, nil}, {"one_time", false, nil}, {"recurring_week", true, nil}, {"one_time", true, nil},
		{"recurring_week", false, new(2)}, {"one_time", false, new(2)}, {"recurring_week", true, new(2)},
	} {
		kind := scenario.kind
		name := kind
		if scenario.interval != nil {
			name += "/interval"
		}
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
					Label: r.Label, Type: kind, FrequencyNumber: scenario.interval, Month: r.Month, Day: r.Day, Audience: new(models.ReminderAudienceSelectedUsers), SelectedUserIDs: &[]string{ctx.ownerID, added},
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
				if scenario.interval != nil {
					if len(mail.calls) != 1 {
						t.Fatalf("sent on old interval: %v", mail.calls)
					}
					time.Sleep(7 * 24 * time.Hour)
					scheduler.ProcessDueReminders()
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

func TestImportantDateReminderBackfillAfterRecipientChange(t *testing.T) {
	ctx := setupReminderAudienceTest(t)
	added := ctx.createVaultMember(t, "new-member@example.com")
	for id, address := range map[string]string{ctx.ownerID: "owner@example.com", added: "new-member@example.com"} {
		if err := ctx.db.Create(&models.UserNotificationChannel{UserID: &id, Type: "email", Content: address, Active: true}).Error; err != nil {
			t.Fatal(err)
		}
	}
	atReminderTime(t, "2028-06-02 08:00", func(t *testing.T) {
		var reminders []models.ContactReminder
		for _, day := range []int{2, 3} {
			d, err := NewImportantDateService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{Label: "Birthday", DatePrecision: "month_day", Month: new(6), Day: &day, RemindMe: new(true)})
			if err != nil {
				t.Fatal(err)
			}
			var r models.ContactReminder
			if err := ctx.db.First(&r, "important_date_id = ?", d.ID).Error; err != nil {
				t.Fatal(err)
			}
			reminders = append(reminders, r)
		}
		change := func(r models.ContactReminder, user string) {
			t.Helper()
			_, err := ctx.service.Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{Label: r.Label, Type: "one_time", Month: r.Month, Day: r.Day, Audience: new(models.ReminderAudienceSelectedUsers), SelectedUserIDs: &[]string{user}})
			if err != nil {
				t.Fatal(err)
			}
		}
		for _, r := range reminders {
			change(r, ctx.ownerID)
		}
		time.Sleep(61 * time.Minute)
		for _, r := range reminders {
			change(r, added)
		}
		// Simulate a legacy missing schedule for tomorrow beside today's legitimate absence.
		if err := ctx.db.Where("contact_reminder_id = ?", reminders[1].ID).Delete(&models.ContactReminderScheduled{}).Error; err != nil {
			t.Fatal(err)
		}
		mail := &mockMailer{}
		scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
		scheduler.ProcessDueReminders()
		if len(mail.calls) != 0 {
			t.Fatalf("before restart: %v", mail.calls)
		}
		for range 2 {
			BackfillImportantDateReminderSchedules(ctx.db)
			scheduler.ProcessDueReminders()
		}
		if len(mail.calls) != 0 {
			t.Fatalf("retroactive delivery: %v", mail.calls)
		}
		time.Sleep(24 * time.Hour)
		scheduler.ProcessDueReminders()
		if len(mail.calls) != 1 || mail.calls[0].To != "new-member@example.com" {
			t.Fatalf("next day: %v", mail.calls)
		}
	})
}

func TestReminderLargeVaultRecipients(t *testing.T) {
	ctx := setupReminderAudienceTest(t)
	size := 32768
	if ctx.db.Dialector.Name() == "postgres" {
		size = 65536
	}
	if err := ctx.db.Exec(`WITH RECURSIVE members(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM members WHERE n<?)
        INSERT INTO users(id,account_id,email)
        SELECT 'member-' || n, ?, 'member-' || n || '@example.com' FROM members`, size, ctx.accountID).Error; err != nil {
		t.Fatal(err)
	}
	if err := ctx.db.Exec("INSERT INTO user_vault(vault_id,user_id,permission) SELECT ?,id,300 FROM users WHERE id LIKE 'member-%'", ctx.vaultID).Error; err != nil {
		t.Fatal(err)
	}
	var members []string
	if err := ctx.db.Model(&models.UserVault{}).Where("vault_id = ?", ctx.vaultID).Order("user_id").Pluck("user_id", &members).Error; err != nil || len(members) != size+1 {
		t.Fatalf("members: %d %v", len(members), err)
	}
	first := ctx.createActiveChannel(t, members[0])
	last := ctx.createActiveChannel(t, members[size])
	for _, audience := range []string{models.ReminderAudienceAllVaultUsers, models.ReminderAudienceSelectedUsers} {
		t.Run(audience, func(t *testing.T) {
			req := dto.CreateReminderRequest{Label: "Meeting", Type: "one_time", Year: new(2099), Month: new(6), Day: new(2), Audience: audience}
			if audience == models.ReminderAudienceSelectedUsers {
				req.SelectedUserIDs = append(members, "unknown-member")
				if _, err := ctx.service.Create(ctx.contactID, ctx.vaultID, req); !errors.Is(err, ErrReminderAudienceUserNotInVault) {
					t.Fatalf("invalid recipient in last batch: %v", err)
				}
				req.SelectedUserIDs = members
			}
			r, err := ctx.service.Create(ctx.contactID, ctx.vaultID, req)
			if err != nil {
				t.Fatal(err)
			}
			var rows []models.ContactReminderScheduled
			if err := ctx.db.Where("contact_reminder_id = ?", r.ID).Order("user_notification_channel_id").Find(&rows).Error; err != nil || len(rows) != 2 || rows[0].UserNotificationChannelID != first.ID || rows[1].UserNotificationChannelID != last.ID {
				t.Fatalf("first and last member schedules: %v %v", rows, err)
			}
			if audience == models.ReminderAudienceSelectedUsers {
				_, err := ctx.service.Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{Label: r.Label, Type: r.Type, Day: r.Day, Month: r.Month, Year: r.Year, SelectedUserIDs: new(members[1:])})
				if err != nil {
					t.Fatal(err)
				}
				if err := ctx.db.Where("contact_reminder_id = ?", r.ID).Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].UserNotificationChannelID != last.ID {
					t.Fatalf("after removal: %v %v", rows, err)
				}
			}
		})
	}
}

// Week two is due under the old interval but outside the new fortnightly
// series. Its retry must not shift all later sends out of the calendar.
func TestReminderIntervalEditBetweenOccurrences(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2028-06-02 08:00", func(t *testing.T) {
		svc := NewReminderService(ctx.db)
		r, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Visit", Type: "recurring_week", Month: new(6), Day: new(2), Year: new(2028)})
		if err != nil {
			t.Fatal(err)
		}
		mail := &mockMailer{}
		scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
		time.Sleep(61 * time.Minute)
		scheduler.ProcessDueReminders()
		time.Sleep(7 * 24 * time.Hour)
		if _, err := svc.Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{Label: r.Label, Type: r.Type, Month: r.Month, Day: r.Day, Year: r.Year, FrequencyNumber: new(2)}); err != nil {
			t.Fatal(err)
		}
		scheduler.ProcessDueReminders()
		if len(mail.calls) != 2 {
			t.Fatalf("missing due delivery: %v", mail.calls)
		}
		for i, want := range []int{3, 3, 4} {
			time.Sleep(7 * 24 * time.Hour)
			scheduler.ProcessDueReminders()
			if len(mail.calls) != want {
				t.Errorf("week %d: delivered %d, want %d", i+3, len(mail.calls), want)
			}
		}
	})
}

func TestReminderDateAndAudienceEdit(t *testing.T) {
	const owner, member = "owner@example.com", "member@example.com"
	for _, tc := range []struct {
		name, before, after string
		day                 int
		want                []string
	}{
		{"date only", "owner", "owner", 2, []string{owner}},
		{"add", "owner", "both", 2, []string{owner}},
		{"expand to vault", "owner", "all", 2, []string{owner}},
		{"narrow from vault", "all", "member", 2, []string{member}},
		{"replace", "owner", "member", 2, nil},
		{"previously empty", "none", "all", 2, nil},
		{"future", "owner", "both", 4, []string{member, owner}},
		{"outside grace", "owner", "all", 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupReminderAudienceTest(t)
			added := ctx.createVaultMember(t, member)
			for id, email := range map[string]string{ctx.ownerID: owner, added: member} {
				if err := ctx.db.Create(&models.UserNotificationChannel{
					UserID: &id, Type: "email", Content: email, PreferredTime: new("09:00"), Active: true,
				}).Error; err != nil {
					t.Fatal(err)
				}
			}
			audience := func(selection string) (string, []string) {
				if selection == "all" {
					return models.ReminderAudienceAllVaultUsers, nil
				}
				return models.ReminderAudienceSelectedUsers, map[string][]string{
					"owner": {ctx.ownerID}, "member": {added}, "both": {added, ctx.ownerID}, "none": {},
				}[selection]
			}
			atReminderTime(t, "2028-06-02 10:00", func(t *testing.T) {
				before, ids := audience(tc.before)
				r, err := ctx.service.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
					Label: "Visit", Type: "one_time", Year: new(2028), Month: new(6), Day: new(3), Audience: before, SelectedUserIDs: ids,
				})
				if err != nil {
					t.Fatal(err)
				}
				if tc.name == "outside grace" {
					time.Sleep(24 * time.Hour)
				}
				after, ids := audience(tc.after)
				_, err = ctx.service.Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{
					Label: r.Label, Type: r.Type, Year: r.Year, Month: r.Month, Day: &tc.day, Audience: &after, SelectedUserIDs: &ids,
				})
				if err != nil {
					t.Fatal(err)
				}
				mail := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
				scheduler.ProcessDueReminders()
				if tc.day == 4 {
					if len(mail.calls) != 0 {
						t.Fatalf("early delivery: %v", mail.calls)
					}
					time.Sleep(47 * time.Hour)
					scheduler.ProcessDueReminders()
				}
				check := func() {
					t.Helper()
					var got []string
					for _, call := range mail.calls {
						got = append(got, call.To)
						wantDate := time.Date(2028, 6, tc.day, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
						if !strings.Contains(call.Body, wantDate) {
							t.Fatalf("missing %s in %s", wantDate, call.Body)
						}
					}
					slices.Sort(got)
					if !slices.Equal(got, tc.want) {
						t.Fatalf("deliveries %q, want %q", got, tc.want)
					}
				}
				check()
				time.Sleep(366 * 24 * time.Hour)
				scheduler.ProcessDueReminders()
				check()
			})
		})
	}
}

func TestReminderAudience_StaleLabelEdit(t *testing.T) {
	for _, old := range []string{"all_vault_users", "selected_users"} {
		t.Run(old, func(t *testing.T) {
			ctx := setupReminderAudienceTest(t)
			member := ctx.createVaultMember(t, "calendar-editor@example.org")
			ctx.createActiveChannel(t, ctx.ownerID)
			channel := ctx.createActiveChannel(t, member)
			users := []string{}
			if old == "selected_users" {
				users = append(users, ctx.ownerID)
			}
			initial := createReminderAudienceRequest(t, old, users)
			initial.Year = new(time.Now().UTC().Year() + 2)
			created, err := ctx.service.Create(ctx.contactID, ctx.vaultID, initial)
			if err != nil {
				t.Fatal(err)
			}
			// Keep an actual full response open while another editor changes the recipients.
			data, err := json.Marshal(created)
			if err != nil {
				t.Fatal(err)
			}
			var stale dto.UpdateReminderRequest
			if err := json.Unmarshal(data, &stale); err != nil {
				t.Fatal(err)
			}
			stale.Label = "Spring"
			stale.ChangedFields = &[]string{"label"}
			update := func(req dto.UpdateReminderRequest) *dto.ReminderResponse {
				t.Helper()
				saved, err := NewReminderService(ctx.db).Update(created.ID, ctx.contactID, ctx.vaultID, req)
				if err != nil {
					t.Fatal(err)
				}
				return saved
			}
			// The unmasked client still replaces the audience and the date.
			newer := updateReminderAudienceRequest(t, "selected_users", []string{member})
			newer.Year = initial.Year
			update(newer)
			pending := func() models.ContactReminderScheduled {
				t.Helper()
				var rows []models.ContactReminderScheduled
				if err := ctx.db.Where("contact_reminder_id = ? AND triggered_at IS NULL", created.ID).Find(&rows).Error; err != nil {
					t.Fatal(err)
				}
				if len(rows) != 1 || rows[0].UserNotificationChannelID != channel.ID || rows[0].ScheduledAt.Month() != 2 || rows[0].ScheduledAt.Day() != 2 {
					t.Fatalf("expected only the new member on February 2, pending channels=%v", scheduleChannelIDs(rows))
				}
				return rows[0]
			}
			before := pending()
			key, err := NewContactService(ctx.db).PrepareContactEdit(ctx.contactID, ctx.vaultID, ctx.ownerID, dto.PrepareProfileSubmissionRequest{Kind: "reminder", TargetID: created.ID})
			if err != nil {
				t.Fatal(err)
			}
			stale.SubmissionID = key.SubmissionID
			stale.SubmissionUserID = ctx.ownerID
			for attempt := 1; attempt <= 2; attempt++ {
				saved := update(stale)
				if saved.Label != "Spring" || saved.Audience != "selected_users" || !slices.Equal(saved.SelectedUserIDs, []string{member}) || *saved.Month != 2 || *saved.Day != 2 {
					t.Errorf("attempt %d: label=%q audience=%s, retained new member=%v, date=%d/%d", attempt, saved.Label, saved.Audience, slices.Equal(saved.SelectedUserIDs, []string{member}), *saved.Month, *saved.Day)
				}
				if after := pending(); after.ID != before.ID || !after.ScheduledAt.Equal(before.ScheduledAt) {
					t.Fatal("label update replaced pending delivery")
				}
			}
			// Editing only the selection within the current audience is deliberate.
			saved := update(dto.UpdateReminderRequest{ChangedFields: &[]string{"audience"}, SelectedUserIDs: &[]string{ctx.ownerID}})
			if !slices.Equal(saved.SelectedUserIDs, []string{ctx.ownerID}) || saved.Label != "Spring" {
				t.Fatal("masked selection not applied")
			}
		})
	}
}
