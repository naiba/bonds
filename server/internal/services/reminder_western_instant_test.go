package services

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func TestWesternOneTimeRescheduling(t *testing.T) {
	for _, change := range []string{"preference", "timezone", "member", "audience"} {
		t.Run(change, func(t *testing.T) {
			ctx := setupVaultUserReminderSchedulingTest(t)
			db := ctx.service.db
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			const west = "America/Los_Angeles"
			zone, hour := west, "18:00"
			if change == "preference" {
				hour = "14:00"
			}
			if change == "timezone" {
				zone = "UTC"
			}
			check(db.Model(&models.User{}).Where("id=?", ctx.userID).Update("timezone", zone).Error)
			check(db.Model(&models.UserNotificationChannel{}).Where("id=?", ctx.channelID).Update("preferred_time", hour).Error)
			check(db.Model(&models.UserNotificationChannel{}).Where("user_id=?", ctx.ownerID).Updates(map[string]any{"active": true, "preferred_time": "08:00", "verified_at": time.Now()}).Error)
			join := func() error {
				_, err := ctx.service.Add(ctx.vaultID, dto.AddVaultUserRequest{Email: ctx.userEmail, Permission: models.PermissionEditor})
				return err
			}
			if change != "member" {
				check(join())
			}
			req := dto.CreateReminderRequest{Label: "Sunset", Year: new(9999), Month: new(12), Day: new(31), Type: "one_time", Audience: models.ReminderAudienceAllVaultUsers}
			if change == "audience" {
				req.Audience = models.ReminderAudienceSelectedUsers
				req.SelectedUserIDs = []string{ctx.ownerID}
			}
			r := ctx.createReminder(t, req)
			pending := func() []models.ContactReminderScheduled {
				var rows []models.ContactReminderScheduled
				check(db.Where("contact_reminder_id=? AND triggered_at IS NULL", r.ID).Order("id").Find(&rows).Error)
				return rows
			}
			old := pending()
			count := 1
			if change == "timezone" || change == "preference" {
				count++
			}
			if len(old) != count {
				t.Fatalf("expected %d initial schedules, got %d", count, len(old))
			}
			var err error
			switch change {
			case "member":
				err = join()
			case "audience":
				_, err = NewReminderService(db).Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{Label: req.Label, Type: req.Type, Day: req.Day, Month: req.Month, Year: req.Year, Audience: new(models.ReminderAudienceAllVaultUsers)})
			case "timezone":
				err = NewPreferenceService(db).UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: west})
			case "preference":
				var ch models.UserNotificationChannel
				check(db.First(&ch, ctx.channelID).Error)
				_, err = NewNotificationService(db).Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "18:00"})
			}
			rows := pending()
			t.Logf("%s %s result=%v pending before=%d after=%d", db.Dialector.Name(), change, err, len(old), len(rows))
			if db.Dialector.Name() == "postgres" {
				check(err)
				if len(rows) != 2 {
					t.Fatal("lost a recipient")
				}
				for _, row := range rows {
					if row.UserNotificationChannelID == ctx.channelID && row.ScheduledAt.Equal(time.Date(10000, 1, 1, 2, 0, 0, 0, time.UTC)) {
						return
					}
				}
				t.Fatal("missing western delivery")
			}
			if !errors.Is(err, ErrReminderInvalidDate) || len(rows) != len(old) {
				t.Fatal("unrepresentable change committed")
			}
			for i, row := range rows {
				if old[i].ID != row.ID || !row.ScheduledAt.Equal(old[i].ScheduledAt) {
					t.Fatal("previous schedule replaced")
				}
			}
			var user models.User
			var ch models.UserNotificationChannel
			var saved models.ContactReminder
			var members int64
			check(db.First(&user, "id=?", ctx.userID).Error)
			check(db.First(&ch, ctx.channelID).Error)
			check(db.First(&saved, r.ID).Error)
			check(db.Model(&models.UserVault{}).Where("vault_id=? AND user_id=?", ctx.vaultID, ctx.userID).Count(&members).Error)
			if ptrToStr(user.Timezone) != zone || ptrToStr(ch.PreferredTime) != hour || saved.Audience != req.Audience || (members == 0) != (change == "member") {
				t.Fatal("partial change")
			}
		})
	}
}

func TestWesternOneTimeReceiptRecovery(t *testing.T) {
	testLastCalendarDelivery(t, "one_time")
}

func TestLastAnnualOccurrence(t *testing.T) {
	testLastCalendarDelivery(t, "recurring_year")
}

func testLastCalendarDelivery(t *testing.T, kind string) {
	ctx := setupImportantDateTest(t)
	ch := reminderChannelForTest(t, ctx)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(ctx.db.Model(&models.User{}).Where("id=?", ctx.userID).Update("timezone", "America/Los_Angeles").Error)
	hour := "18:00"
	due := time.Date(10000, 1, 1, 2, 0, 0, 0, time.UTC)
	if ctx.db.Dialector.Name() == "sqlite" {
		hour = "14:00"
		due = due.Add(-4 * time.Hour)
	}
	check(ctx.db.Model(&ch).Updates(map[string]any{"preferred_time": hour, "verified_at": time.Now()}).Error)
	r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Sunset", Type: kind, Year: new(9999), Month: new(12), Day: new(31)})
	check(err)
	row := onlyPendingReminder(t, ctx, r.ID)
	if !row.ScheduledAt.Equal(due) {
		t.Fatal(row.ScheduledAt)
	}
	db := ctx.db.Session(&gorm.Session{NowFunc: func() time.Time { return due }})
	blocked := true
	const hook = "test:western_history_outage"
	check(db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*models.UserNotificationSent); ok && blocked {
			tx.AddError(errors.New("history unavailable"))
		}
	}))
	defer db.Callback().Create().Remove(hook)
	mail := &mockMailer{}
	run := func() { NewReminderSchedulerService(db, mail, nil).ProcessDueReminders() }
	run()
	var claim models.ContactReminderDeliveryClaim
	check(db.First(&claim, "contact_reminder_id=?", r.ID).Error)
	if claim.Receipt == nil || len(mail.calls) != 1 {
		t.Fatalf("missing receipt after %d sends", len(mail.calls))
	}
	var receipt reminderReceipt
	check(json.Unmarshal([]byte(*claim.Receipt), &receipt))
	if receipt.Day.Format(time.DateOnly) != "9999-12-31" {
		t.Fatal(receipt.Day)
	}
	check(db.Model(&claim).UpdateColumn("heartbeat_at", time.Unix(0, 0)).Error)
	blocked = false
	run()
	run()
	var saved models.ContactReminder
	var rows []models.ContactReminderScheduled
	var history []models.UserNotificationSent
	check(db.First(&saved, r.ID).Error)
	check(db.Where("contact_reminder_id=?", r.ID).Find(&rows).Error)
	check(db.Where("user_notification_channel_id=?", ch.ID).Find(&history).Error)
	t.Logf("due=%s day=%s sends=%d logs=%d count=%d rows=%d", due, receipt.Day, len(mail.calls), len(history), saved.NumberTimesTriggered, len(rows))
	if len(mail.calls) != 1 || len(history) != 1 || !history[0].SentAt.Equal(due) || saved.NumberTimesTriggered != 1 || len(rows) != 1 || rows[0].TriggeredAt == nil || !rows[0].TriggeredAt.Equal(due) || ptrToStr(rows[0].StartDate) != "9999-12-31" {
		t.Fatal("did not recover exactly one delivery")
	}
	assertRecipientCount(t, db, &models.ContactReminderDeliveryClaim{}, "contact_reminder_id", r.ID, 0)
}

// The provider accepts the original occurrence while a channel rebuild
// replaces its row. A permanent storage limit and an interrupted insert
// must have different recovery behavior.
func TestAnnualDeliveryAfterChannelRebuild(t *testing.T) {
	for _, hour := range []string{"18:00", "14:00"} {
		t.Run(hour, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			ch := reminderChannelForTest(t, ctx)
			atReminderTime(t, "2026-12-31 20:00", func(t *testing.T) {
				check := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				check(ctx.db.Model(&models.User{}).Where("id=?", ctx.userID).Update("timezone", "America/Los_Angeles").Error)
				check(ctx.db.Model(&ch).Updates(map[string]any{"preferred_time": "13:00", "verified_at": time.Now()}).Error)
				r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Winter", Type: "recurring_year", FrequencyNumber: new(7973), Year: new(2026), Month: new(12), Day: new(31)})
				check(err)
				original := onlyPendingReminder(t, ctx, r.ID)
				due := time.Date(2026, 12, 31, 21, 0, 0, 0, time.UTC)
				replacementDue := due.Add(time.Hour)
				if hour == "18:00" {
					replacementDue = due.Add(5 * time.Hour)
				}
				if !original.ScheduledAt.Equal(due) {
					t.Fatal(original)
				}
				time.Sleep(due.Sub(time.Now()))
				failInsert := false
				const hook = "test:successor_outage"
				check(ctx.db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
					if next, ok := tx.Statement.Dest.(*models.ContactReminderScheduled); ok && failInsert && next.ScheduledAt.Year() >= 9999 {
						tx.AddError(errors.New("successor unavailable"))
					}
				}))
				defer ctx.db.Callback().Create().Remove(hook)
				mail := &preferenceChangeMailer{change: func() {
					svc := NewNotificationService(ctx.db)
					_, err := svc.Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: hour})
					check(err)
					if replacement := onlyPendingReminder(t, ctx, r.ID); !replacement.ScheduledAt.Equal(replacementDue) {
						t.Fatalf("did not rebuild: %+v", replacement)
					}
					failInsert = hour == "14:00"
				}}
				run := func() { NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders() }
				run()
				if failInsert {
					var claim models.ContactReminderDeliveryClaim
					check(ctx.db.First(&claim, "contact_reminder_id=?", r.ID).Error)
					if claim.Receipt == nil {
						t.Fatal("temporary failure lost receipt")
					}
					assertRecipientCount(t, ctx.db, &models.UserNotificationSent{}, "user_notification_channel_id", ch.ID, 0)
					failInsert = false
					check(ctx.db.Model(&claim).UpdateColumn("heartbeat_at", time.Unix(0, 0)).Error)
				}
				run()
				run()
				var saved models.ContactReminder
				check(ctx.db.First(&saved, r.ID).Error)
				var rows []models.ContactReminderScheduled
				check(ctx.db.Where("contact_reminder_id=?", r.ID).Order("scheduled_at").Find(&rows).Error)
				t.Logf("%s sends=%d count=%d rows=%+v", ctx.db.Dialector.Name(), len(mail.calls), saved.NumberTimesTriggered, rows)
				if len(mail.calls) != 1 || saved.NumberTimesTriggered != 1 || len(rows) == 0 || rows[0].TriggeredAt == nil || !rows[0].TriggeredAt.Equal(due) {
					t.Fatal("replacement did not settle original delivery once")
				}
				assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "contact_reminder_id", r.ID, 0)
				assertRecipientCount(t, ctx.db, &models.UserNotificationSent{}, "user_notification_channel_id", ch.ID, 1)
				if hour == "18:00" && ctx.db.Dialector.Name() == "sqlite" {
					if len(rows) != 1 {
						t.Fatal("unreadable successor")
					}
				} else if len(rows) != 2 || rows[1].TriggeredAt != nil || !rows[1].ScheduledAt.Equal(replacementDue.AddDate(7973, 0, 0)) {
					t.Fatal("wrong successor")
				}
			})
		})
	}
}
