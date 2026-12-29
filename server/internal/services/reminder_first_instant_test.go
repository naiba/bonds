package services

import (
	"errors"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func TestFirstInstantReminder(t *testing.T) {
	for _, tc := range []struct {
		name, hour string
		legacy     bool
		minute     int
	}{
		{"midnight", "00:00", false, 0},
		{"next_minute", "00:01", false, 1},
		{"legacy_midnight", "00:00", true, 0},
		{"legacy_next_minute", "00:01", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			db := ctx.db
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			ch := reminderChannelForTest(t, ctx)
			check(db.Model(&models.User{}).Where("id=?", ctx.userID).Update("timezone", "UTC").Error)
			check(db.Model(&ch).Updates(map[string]any{"preferred_time": tc.hour, "verified_at": time.Now(), "active": true}).Error)
			r, err := NewReminderService(db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{
				Label: "First day", Type: "one_time", Year: new(1), Month: new(1), Day: new(1),
			})
			check(err)
			var saved models.ContactReminder
			check(db.First(&saved, r.ID).Error)
			if saved.Year == nil || *saved.Year != 1 {
				t.Fatal("missing historical reminder")
			}
			// A new entry today is outside the delivery grace period.
			assertRecipientCount(t, db, &models.ContactReminderScheduled{}, "contact_reminder_id", r.ID, 0)
			due := time.Date(1, time.January, 1, 0, tc.minute, 0, 0, time.UTC)
			if tc.legacy {
				// An existing unconverted attempt, unlike a new historical
				// entry, is still owed even when it is overdue.
				check(db.Create(&models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: due}).Error)
			} else {
				// Exercise the same recipient write as creation at its inclusive lower bound.
				check(db.Transaction(func(tx *gorm.DB) error {
					return scheduleReminderRecipients(tx, &saved, due, func(string) bool { return true })
				}))
				pending := onlyPendingReminder(t, ctx, r.ID)
				if !pending.ScheduledAt.Equal(due) || ptrToStr(pending.StartDate) != "0001-01-01" {
					t.Fatal(pending)
				}
			}
			const hook = "test:first_day_history_failure"
			check(db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
				if _, ok := tx.Statement.Dest.(*models.UserNotificationSent); ok {
					tx.AddError(errors.New("history unavailable"))
				}
			}))
			mail := &mockMailer{}
			scan := func() { NewReminderSchedulerService(db, mail, nil).ProcessDueReminders() }
			scan()
			check(db.Callback().Create().Remove(hook))
			if len(mail.calls) != 1 {
				t.Fatalf("expected first attempt, got %d", len(mail.calls))
			}
			var claim models.ContactReminderDeliveryClaim
			check(db.First(&claim, "contact_reminder_id=?", r.ID).Error)
			if claim.Receipt == nil {
				t.Fatal("no durable confirmation")
			}
			check(db.Model(&claim).UpdateColumn("heartbeat_at", time.Unix(0, 0)).Error)
			scan()
			scan()
			var rows []models.ContactReminderScheduled
			check(db.Where("contact_reminder_id=?", r.ID).Find(&rows).Error)
			check(db.First(&saved, r.ID).Error)
			t.Logf("due=%v sends=%d triggered=%d rows=%d", due, len(mail.calls), saved.NumberTimesTriggered, len(rows))
			if len(mail.calls) != 1 || saved.NumberTimesTriggered != 1 || len(rows) != 1 || rows[0].TriggeredAt == nil || !rows[0].ScheduledAt.Equal(due) || ptrToStr(rows[0].StartDate) != "0001-01-01" {
				t.Fatalf("wrong recovered delivery: %+v", rows)
			}
			assertRecipientCount(t, db, &models.UserNotificationSent{}, "user_notification_channel_id", ch.ID, 1)
			assertRecipientCount(t, db, &models.ContactReminderDeliveryClaim{}, "contact_reminder_id", r.ID, 0)
		})
	}
}

func TestFirstInstantRecurringProjection(t *testing.T) {
	ctx := setupImportantDateTest(t)
	db := ctx.db
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ch := reminderChannelForTest(t, ctx)
	check(db.Model(&ch).Updates(map[string]any{"preferred_time": "00:00", "active": true}).Error)
	later := models.UserNotificationChannel{UserID: &ctx.userID, Type: "email", Content: "later@example.org", PreferredTime: new("00:01"), Active: true}
	check(db.Create(&later).Error)
	r := models.ContactReminder{ContactID: ctx.contactID, Type: "recurring_week", Year: new(1), Month: new(1), Day: new(1), Label: "Weekly"}
	check(db.Create(&r).Error)
	first := time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, id := range []uint{ch.ID, later.ID} {
		check(db.Create(&models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: id, ScheduledAt: first.Add(time.Duration(i) * time.Minute)}).Error)
	}
	viewer := CalendarViewer{User: models.User{ID: ctx.userID}, Now: first}
	verify := func(want time.Time) {
		t.Helper()
		dates, err := viewer.reminderScheduleDates(db, []models.ContactReminder{r})
		check(err)
		next, found := dates[r.ID]
		if !found || !next.instant.Equal(want) || !next.day.Equal(want) {
			t.Errorf("expected weekly projection %v, got %v (day %v)", want, next.instant, next.day)
		}
	}
	verify(first)
	// Neither channel has a confirmed pending day yet. A consumed day
	// must advance both projections, even at midnight on the first date.
	check(db.Create(&models.ContactReminderStart{ContactReminderID: r.ID, UserID: ctx.userID, StartDate: "0001-01-01", LastDeliveredDate: new("0001-01-01")}).Error)
	verify(time.Date(1, 1, 8, 0, 0, 0, 0, time.UTC))
}

// A yearless one-off created after its date in the last supported
// year has no representable first occurrence.
func TestFirstInstantDoesNotReplaceExhaustedStart(t *testing.T) {
	ctx := setupImportantDateTest(t)
	ch := reminderChannelForTest(t, ctx)
	ch.PreferredTime = new("00:00")
	var user models.User
	if err := ctx.db.First(&user, "id=?", ctx.userID).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
	r := models.ContactReminder{ContactID: ctx.contactID, Type: "one_time", Label: "Next January", Month: new(1), Day: new(1), DateChangedAt: &now}
	if err := ctx.db.Create(&r).Error; err != nil {
		t.Fatal(err)
	}
	start, err := ensureReminderStart(ctx.db, &r, &user, now)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := pendingReminderSchedule(ctx.db, &r, &ch, now, start)
	if err != nil || pending != nil || ValidCalendarYear(start.Year()) {
		t.Fatalf("exhausted series resolved to %v, pending=%v, error=%v", start, pending, err)
	}
	assertRecipientCount(t, ctx.db, &models.ContactReminderStart{}, "contact_reminder_id", r.ID, 0)
}
