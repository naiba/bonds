package services

import (
	"math"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

// With a frequency of 0 (or less) the "next" occurrence equals the current
// one, so the scheduler re-sends the same reminder on every tick.
func TestNextRecurringSchedule_NonPositiveFrequencyStillMovesForward(t *testing.T) {
	base := time.Date(2026, time.March, 10, 9, 0, 0, 0, time.UTC)
	for _, reminderType := range []string{"recurring_week", "recurring_month", "recurring_year"} {
		for _, frequency := range []int{0, -3} {
			reminder := &models.ContactReminder{Type: reminderType, FrequencyNumber: &frequency}

			next, ok := nextRecurringSchedule(reminder, nil, base, time.UTC)

			if !ok {
				t.Fatalf("%s frequency %d: no next schedule", reminderType, frequency)
			}
			if !next.After(base.Add(24 * time.Hour)) {
				t.Errorf("%s frequency %d: next = %s, want a later occurrence than %s", reminderType, frequency, next, base)
			}
		}
	}
}

// Clients (API, MCP, imports) have always been allowed to send 0 here, so the
// request keeps working; the meaningless value is stored as "use the default".
func TestReminder_StoresNonPositiveFrequencyAsDefault(t *testing.T) {
	svc, contactID, vaultID := setupReminderTest(t)
	day, month := 15, 6
	zero := 0

	created, err := svc.Create(contactID, vaultID, dto.CreateReminderRequest{
		Label: "Call", Day: &day, Month: &month, Type: "recurring_month", FrequencyNumber: &zero,
	})
	if err != nil {
		t.Fatalf("Create with frequency 0 must keep working: %v", err)
	}
	if created.FrequencyNumber != nil {
		t.Fatalf("created frequency_number = %d, want nil (default interval)", *created.FrequencyNumber)
	}

	three, negative := 3, -2
	updated, err := svc.Update(created.ID, contactID, vaultID, dto.UpdateReminderRequest{
		Label: "Call", Day: &day, Month: &month, Type: "recurring_month", FrequencyNumber: &three,
	})
	if err != nil || updated.FrequencyNumber == nil || *updated.FrequencyNumber != 3 {
		t.Fatalf("Update with frequency 3: reminder = %+v, err = %v", updated, err)
	}
	updated, err = svc.Update(created.ID, contactID, vaultID, dto.UpdateReminderRequest{
		Label: "Call", Day: &day, Month: &month, Type: "recurring_month", FrequencyNumber: &negative,
	})
	if err != nil {
		t.Fatalf("Update with a negative frequency must keep working: %v", err)
	}
	if updated.FrequencyNumber != nil {
		t.Fatalf("updated frequency_number = %d, want nil (default interval)", *updated.FrequencyNumber)
	}
}

// A successfully sent occurrence must stay consumed even if its successor
// no longer fits the civil date stored by the scheduler.
func TestReminderLastRepresentableOccurrence(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		interval   int
		legacy     bool
		next       string
	}{
		{"year_limit", "recurring_year", 7974, false, "9999-03-12"},
		{"year_overflow", "recurring_year", 7975, false, ""},
		{"legacy_year_overflow", "recurring_year", 8000, true, ""},
		{"month_overflow", "recurring_month", 7975 * 12, false, ""},
		{"week_overflow", "recurring_week", 420000, false, ""},
		{"maximum_interval", "recurring_week", math.MaxInt, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			ch := reminderChannelForTest(t, ctx)
			atReminderTime(t, "2025-03-12 08:59", func(t *testing.T) {
				r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
					Label: "Last visit", Type: tc.kind, Year: new(2025), Month: new(3), Day: new(12), FrequencyNumber: &tc.interval,
				})
				if err != nil {
					t.Fatal(err)
				}
				row := onlyPendingReminder(t, ctx, r.ID)
				if tc.legacy {
					if err := ctx.db.Model(&row).UpdateColumn("start_date", nil).Error; err != nil {
						t.Fatal(err)
					}
					BackfillImportantDateReminderSchedules(ctx.db)
				}
				mail := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
				for range 2 {
					time.Sleep(time.Minute)
					scheduler.ProcessDueReminders()
				}
				check := func() {
					t.Helper()
					var schedules []models.ContactReminderScheduled
					if err := ctx.db.Where("contact_reminder_id = ?", r.ID).Order("id").Find(&schedules).Error; err != nil {
						t.Fatal(err)
					}
					total := 1
					if tc.next != "" {
						total++
					}
					if len(mail.calls) != 1 || mail.calls[0].To != ch.Content || len(schedules) != total || schedules[0].TriggeredAt == nil || ptrToStr(schedules[0].StartDate) != "2025-03-12" {
						t.Fatalf("want one recorded delivery and successor %q, sent %d, schedules %+v", tc.next, len(mail.calls), schedules)
					}
					if total == 2 && (schedules[1].TriggeredAt != nil || ptrToStr(schedules[1].StartDate) != tc.next || schedules[1].ScheduledAt.UTC().Format(time.DateOnly) != tc.next) {
						t.Fatalf("wrong last successor %+v", schedules[1])
					}
					var saved models.ContactReminder
					if err := ctx.db.First(&saved, r.ID).Error; err != nil || saved.NumberTimesTriggered != 1 || saved.LastTriggeredAt == nil {
						t.Fatalf("tracking %+v, %v", saved, err)
					}
					var successes int64
					if err := ctx.db.Model(&models.UserNotificationSent{}).Where("user_notification_channel_id = ? AND error IS NULL", ch.ID).Count(&successes).Error; err != nil || successes != 1 {
						t.Fatalf("success logs %d, %v", successes, err)
					}
					list, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
					if err != nil || len(list) != 1 || ptrToStr(list[0].NextOccurrence) != tc.next {
						t.Fatalf("dashboard want %q, got %+v, %v", tc.next, list, err)
					}
				}
				check()
				if _, err := NewNotificationService(ctx.db).Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "18:00"}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(9 * time.Hour)
				scheduler.ProcessDueReminders()
				check()
			})
		})
	}
}

func TestReminderRejectsUnrepresentableYear(t *testing.T) {
	service, contactID, vaultID := setupReminderTest(t)
	for _, year := range []int{-1, 0, 10000} {
		_, err := service.Create(contactID, vaultID, dto.CreateReminderRequest{
			Label: "Visit", Type: "one_time", Year: &year, Month: new(1), Day: new(1),
		})
		if err != ErrReminderInvalidDate {
			t.Errorf("year %d: expected invalid date, got %v", year, err)
		}
	}
}
