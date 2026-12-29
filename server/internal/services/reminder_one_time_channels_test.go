package services

import (
	"testing"
	"time"

	"github.com/emersion/go-ical"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

func TestVaultReminderOneTimeChannels(t *testing.T) {
	for _, scenario := range []string{"legacy", "reversed", "morning_confirmed", "evening_confirmed", "confirmed", "disabled", "morning_sent", "same_channel_repeat", "removed_morning", "interrupted_upgrade"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
				morning := reminderChannelForTest(t, ctx)
				evening := addEveningChannel(t, ctx)
				r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
					Label: "Train", Type: "one_time", Year: new(2026), Month: new(12), Day: new(19),
				})
				if err != nil {
					t.Fatal(err)
				}
				const day = "2026-12-19"
				mail := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
				sent := scenario == "morning_sent" || scenario == "removed_morning" || scenario == "same_channel_repeat"
				if sent {
					time.Sleep(time.Hour)
					scheduler.ProcessDueReminders()
					if len(mail.calls) != 1 || mail.calls[0].To != morning.Content {
						t.Fatalf("expected only morning delivery: %+v", mail.calls)
					}
				}
				for _, ch := range []models.UserNotificationChannel{morning, evening} {
					if scenario == "confirmed" || (scenario == "morning_confirmed" && ch.ID == morning.ID) || (scenario == "evening_confirmed" && ch.ID == evening.ID) {
						continue
					}
					changes := map[string]any{"start_date": nil}
					if scenario == "reversed" && ch.ID == morning.ID {
						// The old writer stored a later time than the current preference.
						changes["scheduled_at"] = time.Now().Add(12 * time.Hour)
					}
					if scenario == "same_channel_repeat" && ch.ID == evening.ID {
						changes["user_notification_channel_id"] = morning.ID
					}
					res := ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ? AND user_notification_channel_id = ?", r.ID, ch.ID).UpdateColumns(changes)
					if res.Error != nil || res.RowsAffected != 1 {
						t.Fatalf("legacy row: %d, %v", res.RowsAffected, res.Error)
					}
				}
				switch scenario {
				case "disabled":
					if err := ctx.db.Model(&evening).Update("active", false).Error; err != nil {
						t.Fatal(err)
					}
				case "same_channel_repeat":
					if err := ctx.db.Model(&morning).Update("preferred_time", "18:00").Error; err != nil {
						t.Fatal(err)
					}
				case "removed_morning":
					if err := NewNotificationService(ctx.db).Delete(morning.ID, ctx.userID); err != nil {
						t.Fatal(err)
					}
				}
				check := func(hour int) {
					t.Helper()
					items, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
					if err != nil || len(items) != 1 || items[0].ID != r.ID {
						t.Fatalf("list: %+v, %v", items, err)
					}
					got := items[0].NextOccurrence
					if hour == 0 {
						if got != nil {
							t.Errorf("at %v next_occurrence = %q, want no upcoming delivery", time.Now(), *got)
						}
						return
					}
					if ptrToStr(got) != day {
						t.Errorf("at %v next_occurrence = %q, want %s for %02d:00", time.Now(), ptrToStr(got), day, hour)
					}
					// Same-day channel order is not visible in the date-only DTO.
					snapshot, err := readVaultCalendar(ctx.db, ctx.vaultID, ctx.userID, true, nil)
					if err != nil {
						t.Fatal(err)
					}
					if next := snapshot.schedules[r.ID]; next.delivered || !next.instant.Equal(time.Date(2026, 12, 19, hour, 0, 0, 0, time.UTC)) {
						t.Errorf("at %v selected %v (sent=%t), want pending %02d:00", time.Now(), next.instant, next.delivered, hour)
					}
				}
				if !sent {
					check(9)
					time.Sleep(time.Hour)
					check(9)
				}
				time.Sleep(3 * time.Hour)
				later := 18
				if scenario == "disabled" || scenario == "same_channel_repeat" {
					later = 0
				}
				check(later)
				if scenario == "interrupted_upgrade" {
					interruptReminderUpgrade(t, ctx.db, 1)
					checkOnlyReminderDay(t, ctx, r.ID, day)
					var legacy int64
					if err := ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ? AND start_date IS NULL", r.ID).Count(&legacy).Error; err != nil || legacy != 2 {
						t.Fatalf("after rollback and read: %d legacy rows, %v", legacy, err)
					}
					for range 2 {
						BackfillImportantDateReminderSchedules(ctx.db)
					}
					scheduler.ProcessDueReminders()
					if len(mail.calls) != 1 || mail.calls[0].To != morning.Content {
						t.Fatalf("expected one morning delivery after restart: %+v", mail.calls)
					}
					check(18)
				}
				time.Sleep(6 * time.Hour)
				check(later)
				time.Sleep(time.Second)
				check(0)
				if dt := exportedReminder(t, ctx, r.ID).Get(ical.PropDateTimeStart); dt == nil || dt.Value != "20261219" {
					t.Errorf("expired reminder lost its calendar date: %v", dt)
				}
				if scenario == "interrupted_upgrade" {
					for range 2 {
						NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
					}
					var rows []models.ContactReminderScheduled
					if err := ctx.db.Where("contact_reminder_id = ?", r.ID).Find(&rows).Error; err != nil || len(rows) != 2 || len(mail.calls) != 2 || mail.calls[1].To != evening.Content {
						t.Fatalf("expected one delivery per channel: %+v %+v %v", mail.calls, rows, err)
					}
					for _, row := range rows {
						if row.TriggeredAt == nil || ptrToStr(row.StartDate) != day {
							t.Errorf("unexpected history: %+v", row)
						}
					}
					check(0)
				}
			})
		})
	}
}

func TestVaultReminderBeforeRecipientStartBackfill(t *testing.T) {
	for _, channel := range []string{"active_morning", "disabled_morning"} {
		t.Run(channel, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-19 12:00", func(t *testing.T) {
				morning := reminderChannelForTest(t, ctx)
				evening := addEveningChannel(t, ctx)
				// Before date_changed_at, the one-off could be selected years after
				// creation. The two legacy channels even chose different years.
				r := models.ContactReminder{
					ContactID: ctx.contactID, Label: "Train", Type: "one_time", Month: new(12), Day: new(19),
					CreatedAt: time.Now().AddDate(-3, 0, 0),
				}
				if err := ctx.db.Create(&r).Error; err != nil {
					t.Fatal(err)
				}
				rows := []models.ContactReminderScheduled{
					{ContactReminderID: r.ID, UserNotificationChannelID: morning.ID, ScheduledAt: time.Now().Add(-3 * time.Hour)},
					{ContactReminderID: r.ID, UserNotificationChannelID: evening.ID, ScheduledAt: time.Now().AddDate(1, 0, 0).Add(6 * time.Hour)},
				}
				if err := ctx.db.Create(&rows).Error; err != nil {
					t.Fatal(err)
				}
				if channel == "disabled_morning" {
					// This row still establishes the year, but cannot send.
					if err := ctx.db.Model(&morning).Update("active", false).Error; err != nil {
						t.Fatal(err)
					}
				}
				checkOnlyReminderDay(t, ctx, r.ID, "2026-12-19")
				BackfillImportantDateReminderSchedules(ctx.db)
				checkOnlyReminderDay(t, ctx, r.ID, "2026-12-19")
			})
		})
	}
}
