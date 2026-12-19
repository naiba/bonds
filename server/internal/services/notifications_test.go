package services

import (
	"errors"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
)

func setupNotificationTest(t *testing.T) (*NotificationService, string) {
	t.Helper()
	db := testutil.SetupTestDB(t)
	cfg := testutil.TestJWTConfig()
	authSvc := NewAuthService(db, cfg)

	resp, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "Test",
		LastName:  "User",
		Email:     "notifications-test@example.com",
		Password:  "password123",
	}, "en")
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	return NewNotificationService(db), resp.User.ID
}

func setupNotificationReminderScenario(t *testing.T, email string) (*NotificationService, string, uint) {
	t.Helper()
	db := testutil.SetupTestDB(t)
	cfg := testutil.TestJWTConfig()
	authSvc := NewAuthService(db, cfg)
	vaultSvc := NewVaultService(db)

	resp, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "Reminder",
		LastName:  "Owner",
		Email:     email,
		Password:  "password123",
	}, "en")
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	vault, err := vaultSvc.CreateVault(resp.User.AccountID, resp.User.ID, dto.CreateVaultRequest{Name: "Reminder Vault"}, "en")
	if err != nil {
		t.Fatalf("CreateVault failed: %v", err)
	}

	contactSvc := NewContactService(db)
	contact, err := contactSvc.CreateContact(vault.ID, resp.User.ID, dto.CreateContactRequest{FirstName: "Reminder"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	reminderSvc := NewReminderService(db)
	day, month := 1, 1
	reminder, err := reminderSvc.Create(contact.ID, vault.ID, dto.CreateReminderRequest{
		Label: "Annual reminder",
		Day:   &day,
		Month: &month,
		Type:  "recurring_year",
	})
	if err != nil {
		t.Fatalf("Create reminder failed: %v", err)
	}

	return NewNotificationService(db), resp.User.ID, reminder.ID
}

func assertScheduledPreferredTime(t *testing.T, scheduledAt time.Time, expectedHour, expectedMinute int) {
	t.Helper()
	scheduledUTC := scheduledAt.UTC()
	if scheduledUTC.Hour() != expectedHour || scheduledUTC.Minute() != expectedMinute {
		t.Fatalf("Expected scheduled_at time %02d:%02d UTC, got %s", expectedHour, expectedMinute, scheduledUTC.Format(time.RFC3339))
	}
}

func TestNotificationCreate(t *testing.T) {
	svc, userID := setupNotificationTest(t)

	ch, err := svc.Create(userID, dto.CreateNotificationChannelRequest{
		Type:          "email",
		Label:         "Work Email",
		Content:       "work@example.com",
		PreferredTime: "09:00",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if ch.Type != "email" {
		t.Errorf("Expected type 'email', got '%s'", ch.Type)
	}
	if ch.Label != "Work Email" {
		t.Errorf("Expected label 'Work Email', got '%s'", ch.Label)
	}
	if ch.Content != "work@example.com" {
		t.Errorf("Expected content 'work@example.com', got '%s'", ch.Content)
	}
	if ch.PreferredTime != "09:00" {
		t.Errorf("Expected preferred_time '09:00', got '%s'", ch.PreferredTime)
	}
	if ch.ID == 0 {
		t.Error("Expected ID to be non-zero")
	}
}

func TestNotificationList(t *testing.T) {
	svc, userID := setupNotificationTest(t)

	_, err := svc.Create(userID, dto.CreateNotificationChannelRequest{
		Type:    "email",
		Content: "one@example.com",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	_, err = svc.Create(userID, dto.CreateNotificationChannelRequest{
		Type:    "telegram",
		Content: "@testbot",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	channels, err := svc.List(userID)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(channels) != 3 {
		t.Errorf("Expected 3 channels (1 seeded + 2 created), got %d", len(channels))
	}
}

func TestNotificationToggle(t *testing.T) {
	svc, userID := setupNotificationTest(t)

	// The account's own verified address may be switched on without the
	// verification mail; a foreign address may not (see
	// TestNotificationToggle_DoesNotActivateUnverifiedForeignAddress).
	created, err := svc.Create(userID, dto.CreateNotificationChannelRequest{
		Type:    "email",
		Content: "notifications-test@example.com",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if created.Active {
		t.Error("Expected new channel to be inactive")
	}

	toggled, err := svc.Toggle(created.ID, userID)
	if err != nil {
		t.Fatalf("Toggle failed: %v", err)
	}
	if !toggled.Active {
		t.Error("Expected channel to be active after toggle")
	}

	toggledBack, err := svc.Toggle(created.ID, userID)
	if err != nil {
		t.Fatalf("Toggle back failed: %v", err)
	}
	if toggledBack.Active {
		t.Error("Expected channel to be inactive after second toggle")
	}
}

func TestNotificationDelete(t *testing.T) {
	svc, userID := setupNotificationTest(t)

	created, err := svc.Create(userID, dto.CreateNotificationChannelRequest{
		Type:    "email",
		Content: "delete@example.com",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	if err := svc.Delete(created.ID, userID); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	channels, err := svc.List(userID)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(channels) != 1 {
		t.Errorf("Expected 1 channel after delete (seeded channel remains), got %d", len(channels))
	}
}

func TestNotificationUpdate(t *testing.T) {
	svc, userID := setupNotificationTest(t)

	created, err := svc.Create(userID, dto.CreateNotificationChannelRequest{
		Type:          "email",
		Label:         "Old Label",
		Content:       "old@example.com",
		PreferredTime: "09:00",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	updated, err := svc.Update(created.ID, userID, dto.UpdateNotificationChannelRequest{
		Label:         "New Label",
		Content:       "old@example.com",
		PreferredTime: "10:00",
	})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	if updated.Label != "New Label" {
		t.Errorf("Expected label 'New Label', got '%s'", updated.Label)
	}
	if updated.PreferredTime != "10:00" {
		t.Errorf("Expected preferred_time '10:00', got '%s'", updated.PreferredTime)
	}
	if updated.Content != "old@example.com" {
		t.Errorf("Expected content unchanged, got '%s'", updated.Content)
	}
}

func TestNotificationUpdateContentResetsVerification(t *testing.T) {
	db := testutil.SetupTestDB(t)
	cfg := testutil.TestJWTConfig()
	authSvc := NewAuthService(db, cfg)
	vaultSvc := NewVaultService(db)

	resp, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "Test", LastName: "User",
		Email: "notif-update-verify@example.com", Password: "password123",
	}, "en")
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}
	userID := resp.User.ID

	_, err = vaultSvc.CreateVault(resp.User.AccountID, userID, dto.CreateVaultRequest{Name: "V"}, "en")
	if err != nil {
		t.Fatalf("CreateVault failed: %v", err)
	}

	svc := NewNotificationService(db)

	created, err := svc.Create(userID, dto.CreateNotificationChannelRequest{
		Type:    "email",
		Label:   "Email Channel",
		Content: "original@example.com",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	var dbCh models.UserNotificationChannel
	db.First(&dbCh, created.ID)
	token := *dbCh.VerificationToken
	if err := svc.Verify(created.ID, userID, token); err != nil {
		t.Fatalf("Verify failed: %v", err)
	}

	verified, err := svc.List(userID)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	var found bool
	for _, ch := range verified {
		if ch.ID == created.ID {
			found = true
			if ch.VerifiedAt == nil {
				t.Fatal("Expected channel to be verified before update")
			}
		}
	}
	if !found {
		t.Fatal("Created channel not found in list")
	}

	updated, err := svc.Update(created.ID, userID, dto.UpdateNotificationChannelRequest{
		Label:   "Email Channel",
		Content: "changed@example.com",
	})
	if err != nil {
		t.Fatalf("Update with changed content failed: %v", err)
	}
	if updated.VerifiedAt != nil {
		t.Error("Expected VerifiedAt to be nil after content change")
	}
	if updated.Active {
		t.Error("Expected channel to be inactive after content change")
	}
	if updated.Content != "changed@example.com" {
		t.Errorf("Expected content 'changed@example.com', got '%s'", updated.Content)
	}
}

func TestNotificationUpdateShoutrrrKeepsVerified(t *testing.T) {
	svc, userID := setupNotificationTest(t)

	created, err := svc.Create(userID, dto.CreateNotificationChannelRequest{
		Type:    "shoutrrr",
		Label:   "Telegram Bot",
		Content: "telegram://token@telegram?channels=123",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if !created.Active {
		t.Error("Expected shoutrrr channel to be auto-active")
	}

	updated, err := svc.Update(created.ID, userID, dto.UpdateNotificationChannelRequest{
		Label:   "Telegram Bot Updated",
		Content: "telegram://token@telegram?channels=456",
	})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	if updated.VerifiedAt == nil {
		t.Error("Expected shoutrrr channel to remain verified after content change")
	}
	if updated.Label != "Telegram Bot Updated" {
		t.Errorf("Expected label 'Telegram Bot Updated', got '%s'", updated.Label)
	}
}

func TestNotificationCreateShoutrrrSchedulesExistingReminderWithPreferredTime(t *testing.T) {
	svc, userID, reminderID := setupNotificationReminderScenario(t, "shoutrrr-schedule@example.com")

	created, err := svc.Create(userID, dto.CreateNotificationChannelRequest{
		Type:          "shoutrrr",
		Label:         "Telegram Bot",
		Content:       "telegram://token@telegram?channels=123",
		PreferredTime: "17:45",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if !created.Active {
		t.Fatal("Expected shoutrrr channel to be auto-active")
	}
	if created.VerifiedAt == nil {
		t.Fatal("Expected shoutrrr channel to be auto-verified")
	}

	var scheduled []models.ContactReminderScheduled
	if err := svc.db.Where("user_notification_channel_id = ? AND contact_reminder_id = ?", created.ID, reminderID).
		Find(&scheduled).Error; err != nil {
		t.Fatalf("Load scheduled reminders failed: %v", err)
	}
	if len(scheduled) != 1 {
		t.Fatalf("Expected 1 scheduled reminder for shoutrrr channel, got %d", len(scheduled))
	}
	assertScheduledPreferredTime(t, scheduled[0].ScheduledAt, 17, 45)
}

func TestNotificationCreateTelegramNoVaultSchedulesNothing(t *testing.T) {
	svc, userID := setupNotificationTest(t)

	created, err := svc.Create(userID, dto.CreateNotificationChannelRequest{
		Type:          "telegram",
		Label:         "Telegram Bot",
		Content:       "telegram://token@telegram?channels=123",
		PreferredTime: "07:30",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if !created.Active {
		t.Fatal("Expected telegram channel to be auto-active")
	}
	if created.VerifiedAt == nil {
		t.Fatal("Expected telegram channel to be auto-verified")
	}
	if err := svc.ScheduleAllContactReminders(created.ID, userID); err != nil {
		t.Fatalf("ScheduleAllContactReminders for user without vaults failed: %v", err)
	}

	var scheduledCount int64
	if err := svc.db.Model(&models.ContactReminderScheduled{}).
		Where("user_notification_channel_id = ?", created.ID).
		Count(&scheduledCount).Error; err != nil {
		t.Fatalf("Count scheduled reminders failed: %v", err)
	}
	if scheduledCount != 0 {
		t.Fatalf("Expected no scheduled reminders for user with no vaults, got %d", scheduledCount)
	}
}

func TestNotificationUpdatePreferredTimeReschedulesPendingReminder(t *testing.T) {
	svc, userID, reminderID := setupNotificationReminderScenario(t, "preferred-time-reschedule@example.com")

	created, err := svc.Create(userID, dto.CreateNotificationChannelRequest{
		Type:          "shoutrrr",
		Label:         "Telegram Bot",
		Content:       "telegram://token@telegram?channels=123",
		PreferredTime: "08:15",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if err := svc.ScheduleAllContactReminders(created.ID, userID); err != nil {
		t.Fatalf("Initial ScheduleAllContactReminders failed: %v", err)
	}

	var original models.ContactReminderScheduled
	if err := svc.db.Where("user_notification_channel_id = ? AND contact_reminder_id = ? AND triggered_at IS NULL", created.ID, reminderID).
		First(&original).Error; err != nil {
		t.Fatalf("Load original scheduled reminder failed: %v", err)
	}
	assertScheduledPreferredTime(t, original.ScheduledAt, 8, 15)

	updated, err := svc.Update(created.ID, userID, dto.UpdateNotificationChannelRequest{
		Label:         "Telegram Bot",
		Content:       "telegram://token@telegram?channels=123",
		PreferredTime: "18:30",
	})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	if updated.PreferredTime != "18:30" {
		t.Fatalf("Expected preferred_time '18:30', got '%s'", updated.PreferredTime)
	}

	var scheduled []models.ContactReminderScheduled
	if err := svc.db.Where("user_notification_channel_id = ? AND contact_reminder_id = ? AND triggered_at IS NULL", created.ID, reminderID).
		Order("id ASC").
		Find(&scheduled).Error; err != nil {
		t.Fatalf("Load rescheduled reminders failed: %v", err)
	}
	if len(scheduled) != 1 {
		t.Fatalf("Expected 1 pending schedule after preferred_time update, got %d", len(scheduled))
	}
	if scheduled[0].ID == original.ID {
		t.Fatal("Expected preferred_time update to replace the pending scheduled reminder")
	}
	assertScheduledPreferredTime(t, scheduled[0].ScheduledAt, 18, 30)
}

func TestNotificationPreferredTimeInvalidDefaultsToNine(t *testing.T) {
	svc, userID, reminderID := setupNotificationReminderScenario(t, "invalid-preferred-time@example.com")

	created, err := svc.Create(userID, dto.CreateNotificationChannelRequest{
		Type:          "shoutrrr",
		Label:         "Telegram Bot",
		Content:       "telegram://token@telegram?channels=123",
		PreferredTime: "25:99",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if err := svc.ScheduleAllContactReminders(created.ID, userID); err != nil {
		t.Fatalf("ScheduleAllContactReminders failed: %v", err)
	}

	var scheduled models.ContactReminderScheduled
	if err := svc.db.Where("user_notification_channel_id = ? AND contact_reminder_id = ? AND triggered_at IS NULL", created.ID, reminderID).
		First(&scheduled).Error; err != nil {
		t.Fatalf("Load scheduled reminder failed: %v", err)
	}
	assertScheduledPreferredTime(t, scheduled.ScheduledAt, 9, 0)
}

func TestNotificationUpdateNotFound(t *testing.T) {
	svc, userID := setupNotificationTest(t)

	_, err := svc.Update(9999, userID, dto.UpdateNotificationChannelRequest{
		Label:   "Whatever",
		Content: "test@example.com",
	})
	if err != ErrNotificationChannelNotFound {
		t.Errorf("Expected ErrNotificationChannelNotFound, got %v", err)
	}
}

func TestNotificationNotFound(t *testing.T) {
	svc, userID := setupNotificationTest(t)

	err := svc.Delete(9999, userID)
	if err != ErrNotificationChannelNotFound {
		t.Errorf("Delete: expected ErrNotificationChannelNotFound, got %v", err)
	}

	_, err = svc.Toggle(9999, userID)
	if err != ErrNotificationChannelNotFound {
		t.Errorf("Toggle: expected ErrNotificationChannelNotFound, got %v", err)
	}
}

func TestNotificationCreateGeneratesVerificationToken(t *testing.T) {
	svc, userID := setupNotificationTest(t)

	ch, err := svc.Create(userID, dto.CreateNotificationChannelRequest{
		Type:    "email",
		Content: "verify@example.com",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	var dbCh models.UserNotificationChannel
	if err := svc.db.First(&dbCh, ch.ID).Error; err != nil {
		t.Fatalf("Failed to load channel: %v", err)
	}
	if dbCh.VerificationToken == nil || *dbCh.VerificationToken == "" {
		t.Error("Expected VerificationToken to be set")
	}
}

func TestNotificationVerifySchedulesReminders(t *testing.T) {
	db := testutil.SetupTestDB(t)
	cfg := testutil.TestJWTConfig()
	authSvc := NewAuthService(db, cfg)
	vaultSvc := NewVaultService(db)

	resp, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "Test", LastName: "User",
		Email: "verify-schedule@example.com", Password: "password123",
	}, "en")
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	vault, err := vaultSvc.CreateVault(resp.User.AccountID, resp.User.ID, dto.CreateVaultRequest{Name: "V"}, "en")
	if err != nil {
		t.Fatalf("CreateVault failed: %v", err)
	}

	contactSvc := NewContactService(db)
	contact, err := contactSvc.CreateContact(vault.ID, resp.User.ID, dto.CreateContactRequest{FirstName: "John"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	reminderSvc := NewReminderService(db)
	day, month := 15, 6
	_, err = reminderSvc.Create(contact.ID, vault.ID, dto.CreateReminderRequest{
		Label: "Birthday", Day: &day, Month: &month, Type: "one_time",
	})
	if err != nil {
		t.Fatalf("Create reminder failed: %v", err)
	}

	notifSvc := NewNotificationService(db)
	ch, err := notifSvc.Create(resp.User.ID, dto.CreateNotificationChannelRequest{
		Type: "email", Content: "verify-sched@example.com", PreferredTime: "09:00",
	})
	if err != nil {
		t.Fatalf("Create notification channel failed: %v", err)
	}

	var dbCh models.UserNotificationChannel
	db.First(&dbCh, ch.ID)
	token := *dbCh.VerificationToken

	if err := notifSvc.Verify(ch.ID, resp.User.ID, token); err != nil {
		t.Fatalf("Verify failed: %v", err)
	}

	var scheduledCount int64
	db.Model(&models.ContactReminderScheduled{}).
		Where("user_notification_channel_id = ?", ch.ID).
		Count(&scheduledCount)
	if scheduledCount == 0 {
		t.Error("Expected at least 1 scheduled reminder after Verify")
	}
}

// PR #308 review: email_verified_at is also set when nobody proved the mailbox
// (registration without required verification, inviter-visible invite links).
// Such an account must not switch on its login address without the channel
// verification mail, otherwise it can make this instance mail a stranger.
func TestNotificationToggle_UnprovenLoginAddressNeedsVerification(t *testing.T) {
	db := testutil.SetupTestDB(t)
	authSvc := NewAuthService(db, testutil.TestJWTConfig())
	if _, err := authSvc.Register(dto.RegisterRequest{FirstName: "First", Email: "first@example.test", Password: "password123"}, "en"); err != nil {
		t.Fatal(err)
	}
	squatter, err := authSvc.Register(dto.RegisterRequest{FirstName: "Squatter", Email: "stranger@example.test", Password: "password123"}, "en")
	if err != nil {
		t.Fatal(err)
	}
	var user models.User
	if err := db.First(&user, "id = ?", squatter.User.ID).Error; err != nil {
		t.Fatal(err)
	}
	if user.EmailVerifiedAt == nil || !user.EmailOwnershipUnproven {
		t.Fatalf("precondition: verified=%v unproven=%v", user.EmailVerifiedAt, user.EmailOwnershipUnproven)
	}
	svc := NewNotificationService(db)
	created, err := svc.Create(user.ID, dto.CreateNotificationChannelRequest{Type: "email", Content: "stranger@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Toggle(created.ID, user.ID); !errors.Is(err, ErrNotificationChannelNotVerified) {
		t.Fatalf("Toggle = %v, want ErrNotificationChannelNotVerified", err)
	}
	var stored models.UserNotificationChannel
	if err := db.First(&stored, created.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Active || stored.VerifiedAt != nil {
		t.Fatalf("channel must stay inactive and unverified: active=%v verified=%v", stored.Active, stored.VerifiedAt)
	}
}

func TestNotificationRepeatVerificationPreservesDueReminder(t *testing.T) {
	for _, scenario := range []string{"awaiting_scan", "retry_after_failure", "paused"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			svc := NewNotificationService(ctx.db)
			if _, err := svc.Toggle(reminderChannelForTest(t, ctx).ID, ctx.userID); err != nil {
				t.Fatal(err)
			}
			atReminderTime(t, "2026-06-01 08:00", func(t *testing.T) {
				r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
					Label: "Visit", Type: "one_time", Year: new(2026), Month: new(6), Day: new(1),
				})
				if err != nil {
					t.Fatal(err)
				}
				ch, err := svc.Create(ctx.userID, dto.CreateNotificationChannelRequest{Type: "email", Content: "visit@example.test", PreferredTime: "09:00"})
				if err != nil {
					t.Fatal(err)
				}
				var original models.UserNotificationChannel
				if err := ctx.db.First(&original, ch.ID).Error; err != nil || original.VerificationToken == nil || original.Active {
					t.Fatalf("expected unverified channel: %v", err)
				}
				token := *original.VerificationToken
				verify := func() {
					t.Helper()
					if err := svc.Verify(ch.ID, ctx.userID, token); err != nil {
						t.Fatal(err)
					}
				}
				verify()
				verified := time.Now()
				due := onlyPendingReminder(t, ctx, r.ID)
				if due.UserNotificationChannelID != ch.ID || !due.ScheduledAt.Equal(verified.Add(time.Hour)) {
					t.Fatal("first confirmation did not schedule the visit")
				}
				time.Sleep(61 * time.Minute)
				failures := 0
				if scenario == "retry_after_failure" {
					failed := &mockMailer{sendErr: errors.New("offline")}
					NewReminderSchedulerService(ctx.db, failed, nil).ProcessDueReminders()
					if len(failed.calls) != 1 {
						t.Fatal("missing failure attempt")
					}
					failures = 1
				}
				paused := scenario == "paused"
				if paused {
					if _, err := svc.Toggle(ch.ID, ctx.userID); err != nil {
						t.Fatal(err)
					}
				}
				if err := svc.Verify(ch.ID, ctx.userID, "wrong"); !errors.Is(err, ErrInvalidVerificationToken) {
					t.Errorf("wrong token: %v", err)
				}
				if err := svc.Verify(ch.ID, "another-user", token); !errors.Is(err, ErrNotificationChannelNotFound) {
					t.Errorf("other user: %v", err)
				}
				verify()
				var current models.UserNotificationChannel
				if err := ctx.db.First(&current, ch.ID).Error; err != nil {
					t.Fatal(err)
				}
				if current.VerifiedAt == nil || !current.VerifiedAt.Equal(verified) || current.Active == paused || current.Fails != failures {
					t.Errorf("reverification changed verified_at=%v active=%v fails=%d", current.VerifiedAt, current.Active, current.Fails)
				}
				if got := onlyPendingReminder(t, ctx, r.ID); got.ID != due.ID || !got.ScheduledAt.Equal(due.ScheduledAt) {
					t.Error("replaced pending delivery")
				}
				m := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, m, nil)
				scheduler.ProcessDueReminders()
				scheduler.ProcessDueReminders()
				if (paused && len(m.calls) != 0) || (!paused && (len(m.calls) != 1 || m.calls[0].To != original.Content)) {
					t.Errorf("paused=%v deliveries=%+v", paused, m.calls)
				}
			})
		})
	}
}

func TestNotificationEquivalentTimePreservesDueReminder(t *testing.T) {
	for _, tc := range []struct {
		from, to string
		retry    bool
	}{
		{"", "09:00", false}, {"09:00", "", false},
		{"", "09:00", true}, {"09:00", "", true},
	} {
		name := "due_"
		if tc.retry {
			name = "retry_"
		}
		t.Run(name+tc.from+"_to_"+tc.to, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-06-01 08:00", func(t *testing.T) {
				ch := reminderChannelForTest(t, ctx)
				svc := NewNotificationService(ctx.db)
				req := dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: tc.from}
				if _, err := svc.Update(ch.ID, ctx.userID, req); err != nil {
					t.Fatal(err)
				}
				r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
					Label: "Visit", Type: "one_time", Year: new(2026), Month: new(6), Day: new(1),
				})
				if err != nil {
					t.Fatal(err)
				}
				due := onlyPendingReminder(t, ctx, r.ID)
				time.Sleep(61 * time.Minute)
				if tc.retry {
					failed := &mockMailer{sendErr: errors.New("offline")}
					NewReminderSchedulerService(ctx.db, failed, nil).ProcessDueReminders()
					if len(failed.calls) != 1 || reminderChannelForTest(t, ctx).Fails != 1 {
						t.Fatal("missing failed attempt")
					}
				}
				req.Label, req.PreferredTime = "Primary", tc.to
				updated, err := svc.Update(ch.ID, ctx.userID, req)
				if err != nil || updated.Label != req.Label || updated.PreferredTime != tc.to {
					t.Fatalf("channel update %+v %v", updated, err)
				}
				after := onlyPendingReminder(t, ctx, r.ID)
				if after.ID != due.ID || !after.ScheduledAt.Equal(due.ScheduledAt) {
					t.Errorf("replaced pending %d with %d", due.ID, after.ID)
				}
				m := &mockMailer{}
				scan := NewReminderSchedulerService(ctx.db, m, nil)
				scan.ProcessDueReminders()
				scan.ProcessDueReminders()
				if len(m.calls) != 1 || m.calls[0].To != ch.Content || reminderChannelForTest(t, ctx).Fails != 0 {
					t.Errorf("unexpected delivery after edit: %+v", m.calls)
				}
			})
		})
	}
}
