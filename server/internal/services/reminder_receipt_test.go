package services

import (
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func TestBirthdayReceiptAfterDisablingAnnualReminder(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
		id := decemberBirthdayReminder(t, ctx)
		ch := reminderChannelForTest(t, ctx)
		if err := ctx.db.Model(&ch).Update("fails", 9).Error; err != nil {
			t.Fatal(err)
		}
		var linked models.ContactReminder
		if err := ctx.db.First(&linked, id).Error; err != nil || linked.ImportantDateID == nil {
			t.Fatalf("linked birthday: %v", err)
		}
		mail := &preferenceChangeMailer{change: func() {
			_, err := ctx.svc.Update(*linked.ImportantDateID, ctx.contactID, ctx.vaultID, dto.UpdateImportantDateRequest{
				Label: "Birthday", Year: new(1990), Month: new(12), Day: new(19), RemindMe: new(false),
			})
			if err != nil {
				t.Fatal(err)
			}
		}}
		time.Sleep(time.Hour)
		scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
		scheduler.ProcessDueReminders()
		time.Sleep(time.Minute)
		scheduler.ProcessDueReminders()
		logs, err := NewNotificationService(ctx.db).ListLogs(ch.ID, ctx.userID)
		if err != nil || len(mail.calls) != 1 || len(logs) != 1 || logs[0].Error != "" || logs[0].Payload != mail.calls[0].Body || logs[0].SubjectLine != mail.calls[0].Subject {
			t.Errorf("sends=%d, receipts=%+v: %v", len(mail.calls), logs, err)
		}
		if got := reminderChannelForTest(t, ctx); got.Fails != 0 || !got.Active {
			t.Errorf("fails=%d active=%t", got.Fails, got.Active)
		}
		assertRecipientCount(t, ctx.db, &models.ContactReminder{}, "important_date_id", *linked.ImportantDateID, 0)
		assertRecipientCount(t, ctx.db, &models.ContactReminderScheduled{}, "contact_reminder_id", id, 0)
		var saved models.ContactImportantDate
		if err := ctx.db.First(&saved, *linked.ImportantDateID).Error; err != nil || saved.RemindMe {
			t.Errorf("annual reminder restored: %v", err)
		}
	})
}

func TestConfirmedBirthdayReceiptRecovery(t *testing.T) {
	for _, scenario := range []string{"once", "persistent", "deleted", "redirected", "channel_removed", "removed_after_consumption"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
				id := decemberBirthdayReminder(t, ctx)
				ch := reminderChannelForTest(t, ctx)
				if err := ctx.db.Model(&ch).Update("fails", 9).Error; err != nil {
					t.Fatal(err)
				}
				blocked := true
				failures := 0
				const hook = "test:unavailable_receipt"
				if err := ctx.db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
					if _, ok := tx.Statement.Dest.(*models.UserNotificationSent); ok && blocked {
						failures++
						blocked = scenario != "once"
						tx.AddError(errors.New("notification history unavailable"))
					}
				}); err != nil {
					t.Fatal(err)
				}
				defer ctx.db.Callback().Create().Remove(hook)
				mail := &mockMailer{}
				time.Sleep(time.Hour)
				sentAt := time.Now()
				NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
				if failures == 0 || len(mail.calls) != 1 {
					t.Fatalf("receipt faults=%d sends=%d", failures, len(mail.calls))
				}
				var pending models.ContactReminderDeliveryClaim
				if err := ctx.db.First(&pending, "contact_reminder_id = ?", id).Error; err != nil || pending.Receipt == nil || strings.Contains(*pending.Receipt, ch.Content) {
					t.Fatal("expected a recoverable receipt without the channel address")
				}
				if scenario == "channel_removed" {
					if err := NewNotificationService(ctx.db).Delete(ch.ID, ctx.userID); err != nil {
						t.Fatal(err)
					}
				}
				if scenario == "deleted" {
					if err := NewReminderService(ctx.db).Delete(id, ctx.contactID, ctx.vaultID); err != nil {
						t.Fatal(err)
					}
				}
				if scenario == "redirected" {
					if err := ctx.db.Model(&ch).Updates(map[string]any{"content": "new@example.com", "fails": 2}).Error; err != nil {
						t.Fatal(err)
					}
				}
				// Age the claim on the database clock. A confirmed delivery must
				// survive the ordinary recovery window for abandoned sends.
				if err := ctx.db.Model(&models.ContactReminderDeliveryClaim{}).Where("contact_reminder_id = ?", id).UpdateColumn("heartbeat_at", time.Unix(0, 0)).Error; err != nil {
					t.Fatal(err)
				}
				for range 3 {
					time.Sleep(4 * time.Minute)
					NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
					blocked = false
				}
				if scenario != "once" && scenario != "channel_removed" && failures < 2 {
					t.Errorf("expected repeated receipt outage, got %d faults", failures)
				}
				// An overlapping scan may have seen the same confirmation before
				// another worker committed. Consuming that stale copy is a no-op.
				var receipt reminderReceipt
				if err := json.Unmarshal([]byte(*pending.Receipt), &receipt); err != nil {
					t.Fatal(err)
				}
				if err := applyReminderReceipt(ctx.db, &pending, &receipt); err != nil {
					t.Fatal(err)
				}
				if scenario == "removed_after_consumption" {
					if err := NewNotificationService(ctx.db).Delete(ch.ID, ctx.userID); err != nil {
						t.Fatal(err)
					}
				}
				if scenario == "channel_removed" || scenario == "removed_after_consumption" {
					// The sender missed the commit response. Another replica
					// consumed it before the sender could persist the same ID again.
					for range 2 {
						if err := persistReminderReceipt(ctx.db, &pending, &receipt); err != nil {
							t.Fatal(err)
						}
						NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
					}

					assertRecipientCount(t, ctx.db, &models.UserNotificationSent{}, "user_notification_channel_id", ch.ID, 0)
					assertRecipientCount(t, ctx.db, &models.ContactReminderScheduled{}, "user_notification_channel_id", ch.ID, 0)
					assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "contact_reminder_id", id, 0)
					var tracked models.ContactReminder
					if err := ctx.db.First(&tracked, id).Error; err != nil || len(mail.calls) != 1 || tracked.NumberTimesTriggered != 1 || tracked.LastTriggeredAt == nil || !tracked.LastTriggeredAt.Equal(sentAt) {
						t.Fatalf("sends=%d count=%d last=%v err=%v", len(mail.calls), tracked.NumberTimesTriggered, tracked.LastTriggeredAt, err)
					}
					assertRecipientCount(t, ctx.db, &models.ContactReminderAcceptance{}, "contact_reminder_id", id, 1)
					if err := NewReminderService(ctx.db).Delete(id, ctx.contactID, ctx.vaultID); err != nil {
						t.Fatal(err)
					}
					assertRecipientCount(t, ctx.db, &models.ContactReminderAcceptance{}, "contact_reminder_id", id, 0)
					return
				}
				logs, err := NewNotificationService(ctx.db).ListLogs(ch.ID, ctx.userID)
				if err != nil || len(mail.calls) != 1 || len(logs) != 1 || logs[0].Error != "" || !logs[0].SentAt.Equal(sentAt) || logs[0].Payload != mail.calls[0].Body || logs[0].SubjectLine != mail.calls[0].Subject {
					t.Errorf("receipt faults=%d, sends=%d logs=%+v: %v", failures, len(mail.calls), logs, err)
				}
				want := 0
				if scenario == "redirected" {
					want = 2
				}
				if got := reminderChannelForTest(t, ctx); got.Fails != want || !got.Active {
					t.Errorf("fails=%d active=%t", got.Fails, got.Active)
				}
				assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "contact_reminder_id", id, 0)
				if scenario == "deleted" {
					assertRecipientCount(t, ctx.db, &models.ContactReminderScheduled{}, "contact_reminder_id", id, 0)
					return
				}
				var tracked models.ContactReminder
				if err := ctx.db.First(&tracked, id).Error; err != nil || tracked.NumberTimesTriggered != 1 || tracked.LastTriggeredAt == nil || !tracked.LastTriggeredAt.Equal(sentAt) {
					t.Errorf("tracking count=%d last=%v: %v", tracked.NumberTimesTriggered, tracked.LastTriggeredAt, err)
				}
				var rows []models.ContactReminderScheduled
				if err := ctx.db.Where("contact_reminder_id = ?", id).Order("scheduled_at").Find(&rows).Error; err != nil || len(rows) != 2 || rows[0].TriggeredAt == nil || !rows[0].TriggeredAt.Equal(sentAt) || rows[1].TriggeredAt != nil || ptrToStr(rows[1].StartDate) != "2027-12-19" {
					t.Errorf("expected one original delivery and one successor, got %d rows: %v", len(rows), err)
				}
			})
		})
	}
}

func TestWeeklyReminderAcrossMidnightGap(t *testing.T) {
	for _, zone := range []string{"America/Nuuk", "America/New_York"} {
		t.Run(zone, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			loc, err := time.LoadLocation(zone)
			if err != nil {
				t.Fatal(err)
			}
			atReminderTime(t, "2025-03-29 12:00", func(t *testing.T) {
				if err := NewPreferenceService(ctx.db).UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: zone}); err != nil {
					t.Fatal(err)
				}
				ch := reminderChannelForTest(t, ctx)
				if _, err := NewNotificationService(ctx.db).Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "23:30"}); err != nil {
					t.Fatal(err)
				}
				r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Saturday call", Year: new(2025), Month: new(3), Day: new(29), Type: "recurring_week"})
				if err != nil {
					t.Fatal(err)
				}
				mail := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
				for i, day := range []string{"2025-03-29", "2025-04-05", "2025-04-12"} {
					wall := day + " 23:30"
					if i == 0 && zone == "America/Nuuk" {
						wall = "2025-03-30 00:30"
					}
					row := onlyPendingReminder(t, ctx, r.ID)
					if got := row.ScheduledAt.In(loc).Format("2006-01-02 15:04"); got != wall || ptrToStr(row.StartDate) != day {
						t.Errorf("occurrence=%s at %s, want %s at %s", ptrToStr(row.StartDate), got, day, wall)
					}
					items, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
					if err != nil || len(items) != 1 || ptrToStr(items[0].NextOccurrence) != day {
						t.Errorf("dashboard expected %s: %+v %v", day, items, err)
					}
					date, err := time.Parse(time.DateOnly, day)
					if err != nil {
						t.Fatal(err)
					}
					cal, err := NewCalendarService(ctx.db).GetCalendarDay(ctx.vaultID, ctx.userID, date.Year(), int(date.Month()), date.Day(), "en")
					if err != nil || len(cal.Reminders) != 1 || cal.Reminders[0].ID != r.ID {
						t.Fatalf("calendar %s: %+v %v", day, cal, err)
					}
					if i == 2 {
						break
					}
					fire, err := time.ParseInLocation("2006-01-02 15:04", wall, loc)
					if err != nil {
						t.Fatal(err)
					}
					time.Sleep(fire.Sub(time.Now()) - time.Minute)
					scheduler.ProcessDueReminders()
					if len(mail.calls) != i {
						t.Fatalf("early delivery on %s", day)
					}
					time.Sleep(time.Minute)
					scheduler.ProcessDueReminders()
					if len(mail.calls) != i+1 || !strings.Contains(mail.calls[i].Body, day) {
						t.Errorf("expected delivery for %s: %+v", day, mail.calls)
					}
					var sent models.ContactReminderScheduled
					if err := ctx.db.First(&sent, row.ID).Error; err != nil || sent.TriggeredAt == nil || !sent.TriggeredAt.Equal(fire) || ptrToStr(sent.StartDate) != day {
						t.Errorf("history expected %s at %v: %v", day, fire, err)
					}
				}
				logs, err := NewNotificationService(ctx.db).ListLogs(ch.ID, ctx.userID)
				if err != nil || len(logs) != 2 || !strings.Contains(logs[0].Payload, "2025-04-05") || !strings.Contains(logs[1].Payload, "2025-03-29") {
					t.Errorf("Saturday receipts: %+v %v", logs, err)
				}
			})
		})
	}
}

func TestReminderGapUpgradeAndRetry(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2025-03-29 12:00", func(t *testing.T) {
		if err := NewPreferenceService(ctx.db).UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: "America/Nuuk"}); err != nil {
			t.Fatal(err)
		}
		ch := reminderChannelForTest(t, ctx)
		setHour := func(hour string) {
			t.Helper()
			if _, err := NewNotificationService(ctx.db).Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: hour}); err != nil {
				t.Fatal(err)
			}
		}
		setHour("23:30")
		r, err := NewReminderService(ctx.db).Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Saturday call", Year: new(2025), Month: new(3), Day: new(29), Type: "recurring_week", FrequencyNumber: new(2)})
		if err != nil {
			t.Fatal(err)
		}
		row := onlyPendingReminder(t, ctx, r.ID)
		if err := ctx.db.Model(&row).UpdateColumn("start_date", nil).Error; err != nil {
			t.Fatal(err)
		}
		time.Sleep(row.ScheduledAt.Sub(time.Now()) + time.Minute)
		mail := &mockMailer{sendErr: errors.New("unavailable")}
		scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
		scheduler.ProcessDueReminders()
		if len(mail.calls) != 1 || !strings.Contains(mail.calls[0].Body, "2025-03-29") {
			t.Fatalf("first attempt lost on upgrade: %+v", mail.calls)
		}
		mail.sendErr = nil
		setHour("23:45")
		scheduler.ProcessDueReminders()
		if len(mail.calls) != 1 {
			t.Fatal("early retry")
		}
		time.Sleep(14 * time.Minute)
		scheduler.ProcessDueReminders()
		if len(mail.calls) != 2 || !strings.Contains(mail.calls[1].Body, "2025-03-29") {
			t.Errorf("retry drifted: %+v", mail.calls)
		}
		next := onlyPendingReminder(t, ctx, r.ID)
		if ptrToStr(next.StartDate) != "2025-04-12" || next.ScheduledAt.UTC().Format("2006-01-02 15:04") != "2025-04-13 00:45" {
			t.Errorf("successor %s at %v", ptrToStr(next.StartDate), next.ScheduledAt)
		}
	})
}

// An outage can affect both the confirmation and the fallback transaction.
// Only the original sender knows about this success until storage recovers.
func TestConfirmedBirthdayDuringStorageOutage(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2026-12-19 08:00", func(t *testing.T) {
		id := decemberBirthdayReminder(t, ctx)
		ch := reminderChannelForTest(t, ctx)
		var unavailable atomic.Bool
		var faults atomic.Int32
		const hook = "test:unavailable_receipt_storage"
		reject := func(tx *gorm.DB) {
			if unavailable.Load() {
				faults.Add(1)
				tx.AddError(errors.New("receipt storage unavailable"))
			}
		}
		// Start the fault at provider acceptance, after the attempt committed.
		if err := ctx.db.Callback().Update().Before("gorm:update").Register(hook, reject); err != nil {
			t.Fatal(err)
		}
		defer ctx.db.Callback().Update().Remove(hook)
		if err := ctx.db.Callback().Delete().Before("gorm:delete").Register(hook, reject); err != nil {
			t.Fatal(err)
		}
		defer ctx.db.Callback().Delete().Remove(hook)
		mail := &preferenceChangeMailer{change: func() { unavailable.Store(true) }}
		time.Sleep(time.Hour)
		sentAt := time.Now()
		NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
		if len(mail.calls) != 1 || faults.Load() == 0 {
			t.Fatalf("calls=%d faults=%d", len(mail.calls), faults.Load())
		}
		time.Sleep(61 * time.Second)
		unavailable.Store(false)
		time.Sleep(61 * time.Second)

		// The database clock is separate from the virtual scheduler clock.
		if err := ctx.db.Model(&models.ContactReminderDeliveryClaim{}).Where("contact_reminder_id = ?", id).UpdateColumn("heartbeat_at", time.Unix(0, 0)).Error; err != nil {
			t.Fatal(err)
		}
		replica := NewReminderSchedulerService(ctx.db, mail, nil)
		replica.ProcessDueReminders()
		time.Sleep(time.Minute)
		replica.ProcessDueReminders()
		logs, err := NewNotificationService(ctx.db).ListLogs(ch.ID, ctx.userID)
		if err != nil || len(mail.calls) != 1 || len(logs) != 1 || logs[0].Error != "" || !logs[0].SentAt.Equal(sentAt) || logs[0].Payload != mail.calls[0].Body {
			t.Errorf("storage faults=%d calls=%d logs=%d err=%v", faults.Load(), len(mail.calls), len(logs), err)
		}
		assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "contact_reminder_id", id, 0)
		if next := onlyPendingReminder(t, ctx, id); ptrToStr(next.StartDate) != "2027-12-19" {
			t.Fatal("missing successor")
		}
	})
}

func TestUpcomingDuringBirthdayReceiptRecovery(t *testing.T) {
	for _, mode := range []string{"disabled", "deleted", "evening", "active", "other-user", "changed-date"} {
		t.Run(mode, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-19 06:00", func(t *testing.T) {
				check := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				ch := reminderChannelForTest(t, ctx)
				check(ctx.db.Model(&ch).Updates(map[string]any{"preferred_time": "07:00", "verified_at": time.Now()}).Error)
				if mode == "evening" {
					addEveningChannel(t, ctx)
				}
				id := decemberBirthdayReminder(t, ctx)
				blocked := true
				const hook = "test:delay_birthday_history"
				check(ctx.db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
					if _, ok := tx.Statement.Dest.(*models.UserNotificationSent); ok && blocked {
						tx.AddError(errors.New("history unavailable"))
					}
				}))
				defer ctx.db.Callback().Create().Remove(hook)
				mail := &mockMailer{}
				time.Sleep(time.Hour)
				NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
				var claim models.ContactReminderDeliveryClaim
				check(ctx.db.First(&claim, "contact_reminder_id=?", id).Error)
				if claim.Receipt == nil || len(mail.calls) != 1 {
					t.Fatal("missing durable confirmation")
				}
				ns := NewNotificationService(ctx.db)
				if mode == "deleted" {
					check(ns.Delete(ch.ID, ctx.userID))
				} else if mode != "active" {
					_, err := ns.Toggle(ch.ID, ctx.userID)
					check(err)
				}
				want := "2027-12-19"
				if mode == "evening" {
					want = "2026-12-19"
				}
				if mode == "other-user" || mode == "changed-date" {
					var receipt reminderReceipt
					check(json.Unmarshal([]byte(*claim.Receipt), &receipt))
					if mode == "other-user" {
						receipt.UserID = "another-member"
					} else {
						receipt.Date = new(18)
					}
					altered, err := json.Marshal(receipt)
					check(err)
					check(ctx.db.Model(&claim).UpdateColumn("receipt", string(altered)).Error)
					want = "2026-12-19"
				}
				list, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
				check(err)
				if len(list) != 1 || list[0].ID != id {
					t.Fatal("missing reminder")
				}
				t.Logf("before history next=%s want=%s", ptrToStr(list[0].NextOccurrence), want)
				if ptrToStr(list[0].NextOccurrence) != want {
					t.Error("wrong upcoming delivery")
				}
				if mode == "other-user" || mode == "changed-date" {
					return
				}
				blocked = false
				for range 2 {
					NewReminderSchedulerService(ctx.db, mail, nil).ProcessDueReminders()
				}
				var r models.ContactReminder
				check(ctx.db.First(&r, id).Error)
				if r.NumberTimesTriggered != 1 || len(mail.calls) != 1 {
					t.Fatalf("count=%d sends=%d", r.NumberTimesTriggered, len(mail.calls))
				}
				assertRecipientCount(t, ctx.db, &models.ContactReminderDeliveryClaim{}, "contact_reminder_id", id, 0)
			})
		})
	}
}
