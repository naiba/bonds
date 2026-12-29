package services

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func TestLunarReminderIntervalProjection(t *testing.T) {
	// Lunar 2/1 in 1500 projects to Julian February 29. Only whole
	// intervals from the original lunar year may follow the missing day.
	for _, tc := range []struct {
		name, origin, due, want string
		interval                int
	}{
		{"inside_interval", "1499-03-12", "1499-03-12", "1501-02-18", 2},
		{"on_interval", "1498-02-21", "1498-02-21", "1502-03-09", 2},
		{"seek_across_gap", "1492-02-28", "1496-02-14", "1504-02-16", 4},
		{"annual", "1499-03-12", "1499-03-12", "1501-02-18", 1},
		{"ordinary", "1501-02-18", "1501-02-18", "1503-02-26", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			parse := func(value string) time.Time {
				t.Helper()
				day, err := time.Parse(time.DateOnly, value)
				check(err)
				return day
			}
			start, due, want := parse(tc.origin), parse(tc.due), parse(tc.want)
			ch := reminderChannelForTest(t, ctx)
			check(ctx.db.Model(&ch).Update("preferred_time", "09:00").Error)
			r := models.ContactReminder{ContactID: ctx.contactID, Label: "Anniversary", Type: "recurring_year", FrequencyNumber: &tc.interval,
				CalendarType: "lunar", OriginalYear: new(start.Year()), OriginalMonth: new(2), OriginalDay: new(1),
				Year: new(start.Year()), Month: new(int(start.Month())), Day: new(start.Day())}
			check(ctx.db.Create(&r).Error)
			viewer := CalendarViewer{User: models.User{ID: ctx.userID}, Now: due.Add(9 * time.Hour)}
			check(ctx.db.Transaction(func(tx *gorm.DB) error { return scheduleReminderRecipients(tx, &r, viewer.Now.Add(-time.Minute), nil) }))
			row := onlyPendingReminder(t, ctx, r.ID)
			if ptrToStr(row.StartDate) != tc.due || !row.ScheduledAt.Equal(viewer.Now) {
				t.Fatalf("initial: %v", row.ScheduledAt)
			}
			event := icsReminderEvent(&r, start, due.Year())
			dates := event.Props.Get(ical.PropRecurrenceDates)
			if dates == nil || !strings.Contains(dates.Value, due.Format("20060102")+","+want.Format("20060102")+",") {
				t.Errorf("ICS successors: %v", dates)
			}
			calendar := NewCalendarService(ctx.db)
			day, err := calendar.GetCalendarDay(ctx.vaultID, ctx.userID, want.Year(), int(want.Month()), want.Day(), "en")
			check(err)
			if len(day.Reminders) != 1 || day.Reminders[0].ID != r.ID {
				t.Errorf("calendar missing %s", tc.want)
			}
			gap, err := calendar.GetCalendar(ctx.vaultID, ctx.userID, 0, 1500, "en")
			check(err)
			if len(gap.Reminders) != 0 {
				t.Errorf("invalid projection became an event: %+v", gap.Reminders)
			}
			restore := delaySuccessHistory(t, ctx.db, ch.ID)
			mail := &mockMailer{}
			NewReminderSchedulerService(ctx.db, mail, nil).processOne(&row)
			assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "contact_reminder_id", r.ID, 1)
			restore()
			for range 2 {
				check(recoverReminderReceipts(ctx.db))
			}
			if len(mail.calls) != 1 {
				t.Fatalf("got %d sends", len(mail.calls))
			}
			assertRecipientCount(t, ctx.db, &models.UserNotificationSent{}, "user_notification_channel_id", ch.ID, 1)
			next := onlyPendingReminder(t, ctx, r.ID)
			if ptrToStr(next.StartDate) != tc.want || !next.ScheduledAt.Equal(want.Add(9*time.Hour)) {
				t.Errorf("after receipt got %v, want %s at 09:00", next.ScheduledAt, tc.want)
			}
			// Pausing retains pending rows but excludes them from the list. The
			// viewer and a rebuild must now advance past the consumed day.
			_, err = NewNotificationService(ctx.db).Toggle(ch.ID, ctx.userID)
			check(err)
			assertRecipientCount(t, ctx.db, &models.ContactReminderScheduled{}, "contact_reminder_id", r.ID, 2)
			if reminderChannelForTest(t, ctx).Active {
				t.Fatal("channel still active")
			}
			later := parse("1500-06-01")
			if due.After(later) {
				later = due
			}
			for _, now := range []time.Time{viewer.Now, later.Add(12 * time.Hour)} {
				viewer.Now = now
				projections, err := viewer.reminderScheduleDates(ctx.db, []models.ContactReminder{r})
				check(err)
				if got := projections[r.ID]; !got.valid || !got.day.Equal(want) {
					t.Errorf("viewer at %v got %v, want %s", now, got.day, tc.want)
				}
				pending, err := pendingReminderSchedule(ctx.db, &r, &ch, now, start)
				check(err)
				if pending == nil {
					t.Errorf("missing schedule at %v", now)
				} else if ptrToStr(pending.StartDate) != tc.want || !pending.ScheduledAt.Equal(want.Add(9*time.Hour)) {
					t.Errorf("rebuilt at %v got %v, want %s", now, pending.ScheduledAt, tc.want)
				}
			}
		})
	}
	t.Run("last_lunar_year", func(t *testing.T) {
		due := time.Date(9998, 2, 19, 0, 0, 0, 0, time.UTC)
		r := models.ContactReminder{Type: "recurring_year", CalendarType: "lunar", OriginalYear: new(9998), OriginalMonth: new(2), OriginalDay: new(1), Year: new(9998), Month: new(2), Day: new(19)}
		for _, interval := range []int{1, 2, math.MaxInt} {
			r.FrequencyNumber = &interval
			for _, next := range []reminderOccurrence{nextScheduleFromStart(&r, nil, due, time.UTC, due), scheduleFromStart(&r, nil, due.Add(24*time.Hour), due)} {
				if next.valid != (interval == 1) || next.valid && next.day.Format(time.DateOnly) != "9999-03-10" {
					t.Errorf("interval %d: %+v", interval, next)
				}
			}
		}
	})
}
