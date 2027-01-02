package services

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
)

// TestRescheduleRecurringReminderRespectsUserTimezone guards the bug where
// the scheduler used the server's local timezone for the "9 AM next year"
// computation. A user in Asia/Tokyo whose server runs UTC was getting
// reminders fire at 09:00 UTC (18:00 their time) instead of 09:00 their
// time (00:00 UTC). After the fix, the rescheduled fire time must reflect
// the user's preference.
func TestRescheduleRecurringReminderRespectsUserTimezone(t *testing.T) {
	db := testutil.SetupTestDB(t)
	cfg := testutil.TestJWTConfig()
	auth := NewAuthService(db, cfg)
	resp, err := auth.Register(dto.RegisterRequest{
		FirstName: "Tokyo",
		LastName:  "User",
		Email:     "tokyo-user@example.com",
		Password:  "password123",
	}, "en")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	tz := "Asia/Tokyo"
	if err := db.Model(&models.User{}).Where("id = ?", resp.User.ID).
		Update("timezone", &tz).Error; err != nil {
		t.Fatalf("set tz: %v", err)
	}

	vault := models.Vault{Name: "Vault", AccountID: resp.User.AccountID}
	if err := db.Create(&vault).Error; err != nil {
		t.Fatalf("vault: %v", err)
	}
	if err := db.Create(&models.UserVault{
		VaultID:    vault.ID,
		UserID:     resp.User.ID,
		Permission: models.PermissionManager,
	}).Error; err != nil {
		t.Fatalf("vault membership: %v", err)
	}
	first, last := "Anniversary", "Person"
	contact := models.Contact{VaultID: vault.ID, FirstName: &first, LastName: &last}
	if err := db.Create(&contact).Error; err != nil {
		t.Fatalf("contact: %v", err)
	}
	origMonth, origDay := 8, 15
	reminder := models.ContactReminder{
		ContactID:     contact.ID,
		Label:         "Mid-Autumn",
		Type:          "recurring_year",
		CalendarType:  "lunar",
		OriginalMonth: &origMonth,
		OriginalDay:   &origDay,
	}
	if err := db.Create(&reminder).Error; err != nil {
		t.Fatalf("reminder: %v", err)
	}
	now := time.Now()
	preferredTime := "16:30"
	channel := models.UserNotificationChannel{
		UserID:        &resp.User.ID,
		Type:          "email",
		Content:       "tokyo-user@example.com",
		PreferredTime: &preferredTime,
		Active:        true,
		VerifiedAt:    &now,
	}
	if err := db.Create(&channel).Error; err != nil {
		t.Fatalf("channel: %v", err)
	}
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatalf("load Asia/Tokyo: %v", err)
	}
	due := time.Now().UTC().Add(-time.Minute)
	if err := db.Create(&models.ContactReminderScheduled{
		UserNotificationChannelID: channel.ID,
		ContactReminderID:         reminder.ID,
		ScheduledAt:               due,
		StartDate:                 new(due.In(tokyo).Format(time.DateOnly)),
	}).Error; err != nil {
		t.Fatalf("scheduled: %v", err)
	}

	mailer := &recordingMailer{}
	NewReminderSchedulerService(db, mailer, nil).ProcessDueReminders()

	var rescheduled models.ContactReminderScheduled
	if err := db.Where("contact_reminder_id = ? AND triggered_at IS NULL", reminder.ID).
		Order("scheduled_at ASC").First(&rescheduled).Error; err != nil {
		t.Fatalf("find rescheduled row: %v", err)
	}

	local := rescheduled.ScheduledAt.In(tokyo)
	if local.Hour() != 16 || local.Minute() != 30 {
		t.Errorf("rescheduled fire time = %s; expected 16:30 in Asia/Tokyo (got %02d:%02d local)",
			rescheduled.ScheduledAt.Format(time.RFC3339), local.Hour(), local.Minute())
	}
	var dueCount int64
	if err := db.Model(&models.ContactReminderScheduled{}).
		Where("id = ? AND scheduled_at <= ?", rescheduled.ID, rescheduled.ScheduledAt.UTC()).
		Count(&dueCount).Error; err != nil {
		t.Fatalf("query recurring schedule at UTC fire instant: %v", err)
	}
	if dueCount != 1 {
		t.Fatalf("recurring schedule is not due at its UTC fire instant %s", rescheduled.ScheduledAt.UTC().Format(time.RFC3339))
	}
}

// Run the same edits with a UTC recipient and different server clocks.
// time.Local is process-wide and cached, so setting TZ in-process is unsafe.
func TestReminderServerTimezones(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, zone := range []string{"UTC", "Asia/Shanghai", "America/Los_Angeles"} {
		t.Run(zone, func(t *testing.T) {
			if os.Getenv("TZ") != zone {
				cmd := exec.Command(executable, "-test.run=^"+strings.ReplaceAll(t.Name(), "/", "$/^")+"$")
				cmd.Env = append(os.Environ(), "TZ="+zone)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("server in %s: %v\n%s", zone, err, out)
				}
				return
			}
			if time.Local.String() != zone {
				t.Fatalf("server location %s, want %s", time.Local, zone)
			}
			t.Run("future_interval", testFutureReminderInterval)
			t.Run("move_retry", testMovedReminderRetry)
			t.Run("audience", TestReminderAudienceChangeAfterDue)
		})
	}
}

func testFutureReminderInterval(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2028-06-02 08:00", func(t *testing.T) {
		svc := NewReminderService(ctx.db)
		r, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
			Label: "Friday", Type: "recurring_week", Year: new(2028), Month: new(5), Day: new(26),
		})
		if err != nil {
			t.Fatal(err)
		}
		want := time.Now().Add(time.Hour)
		if got := onlyPendingReminder(t, ctx, r.ID).ScheduledAt; !got.Equal(want) {
			t.Fatalf("initial schedule %v, want %v", got, want)
		}
		if _, err := svc.Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{
			Label: r.Label, Type: r.Type, Year: r.Year, Month: r.Month, Day: r.Day, FrequencyNumber: new(2),
		}); err != nil {
			t.Fatal(err)
		}
		mail := &mockMailer{}
		scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
		time.Sleep(time.Hour)
		scheduler.ProcessDueReminders()
		if len(mail.calls) != 0 {
			t.Errorf("sent on the superseded weekly date: %v", mail.calls)
		}
		time.Sleep(7 * 24 * time.Hour)
		scheduler.ProcessDueReminders()
		if len(mail.calls) != 1 || !strings.Contains(mail.calls[0].Body, "2028-06-09") {
			t.Errorf("expected just the June 9 delivery: %v", mail.calls)
		}
	})
}

func testMovedReminderRetry(t *testing.T) {
	move, contact, source, target, owner := setupContactMoveTest(t)
	atReminderTime(t, "2028-06-02 08:00", func(t *testing.T) {
		r, err := NewReminderService(move.db).Create(contact, source, dto.CreateReminderRequest{
			Label: "Visit", Type: "one_time", Year: new(2028), Month: new(6), Day: new(2),
		})
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		mail := &mockMailer{sendErr: errors.New("offline")}
		scheduler := NewReminderSchedulerService(move.db, mail, nil)
		scheduler.ProcessDueReminders()
		if len(mail.calls) != 1 {
			t.Fatalf("initial attempts: %v", mail.calls)
		}
		time.Sleep(time.Minute)
		if _, err := move.Move(contact, source, target, owner); err != nil {
			t.Fatal(err)
		}
		pending := onlyPendingReminder(t, importantDateTestCtx{db: move.db}, r.ID)
		if !pending.ScheduledAt.Equal(time.Now().Add(-time.Minute)) {
			t.Errorf("retry moved to %v", pending.ScheduledAt)
		}
		mail.sendErr = nil
		scheduler.ProcessDueReminders()
		scheduler.ProcessDueReminders()
		if len(mail.calls) != 2 || mail.calls[0].To != mail.calls[1].To || !strings.Contains(mail.calls[1].Body, "2028-06-02") {
			t.Errorf("expected one successful retry for the continuing member: %v", mail.calls)
		}
	})
}
