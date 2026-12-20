package services

import (
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"
	"github.com/naiba/bonds/internal/database"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

func TestReminderStartSurvivesChannelChanges(t *testing.T) {
	for _, change := range []string{"active", "paused_rename", "created_paused", "replaced_channel"} {
		t.Run(change, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-12-19 12:00", func(t *testing.T) {
				ch := reminderChannelForTest(t, ctx)
				if err := ctx.db.Model(&ch).Updates(map[string]any{"verified_at": time.Now(), "preferred_time": "18:00"}).Error; err != nil {
					t.Fatal(err)
				}
				ns := NewNotificationService(ctx.db)
				toggle := func(active bool) {
					t.Helper()
					if got, err := ns.Toggle(ch.ID, ctx.userID); err != nil || got.Active != active {
						t.Fatalf("toggle to %v: %+v %v", active, got, err)
					}
				}
				if change == "created_paused" {
					toggle(false)
				}
				svc := NewReminderService(ctx.db)
				r, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Visit", Type: "one_time", Month: new(12), Day: new(19)})
				if err != nil {
					t.Fatal(err)
				}
				check := func() {
					t.Helper()
					if dt := exportedReminder(t, ctx, r.ID).Get(ical.PropDateTimeStart); dt == nil || dt.Value != "20261219" {
						t.Errorf("one-time DTSTART changed: %v", dt)
					}
					for year, want := range map[int]int{2026: 1, 2027: 0} {
						cal, err := NewCalendarService(ctx.db).GetCalendarDay(ctx.vaultID, ctx.userID, year, 12, 19, "en")
						if err != nil || len(cal.Reminders) != want {
							t.Errorf("calendar %d: %+v %v", year, cal, err)
						}
					}
				}
				check()
				if change == "paused_rename" {
					toggle(false)
				}
				if change == "replaced_channel" {
					if err := ns.Delete(ch.ID, ctx.userID); err != nil {
						t.Fatal(err)
					}
				}
				if err := NewPreferenceService(ctx.db).UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: "Pacific/Kiritimati"}); err != nil {
					t.Fatal(err)
				}
				check()
				switch change {
				case "paused_rename", "created_paused":
					if _, err := svc.Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{Label: "Renamed", Type: r.Type, Month: r.Month, Day: r.Day}); err != nil {
						t.Fatal(err)
					}
					check()
					toggle(true)
				case "replaced_channel":
					if _, err := ns.Create(ctx.userID, dto.CreateNotificationChannelRequest{Type: "telegram", Content: "12345", PreferredTime: "18:00"}); err != nil {
						t.Fatal(err)
					}
				default:
					if _, err := ns.Update(ch.ID, ctx.userID, dto.UpdateNotificationChannelRequest{Content: ch.Content, PreferredTime: "19:00"}); err != nil {
						t.Fatal(err)
					}
				}
				check()
				// A label edit must preserve only the continuously active
				// channel's pending delivery, never revive a paused one.
				if _, err := svc.Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{Label: "New title", Type: r.Type, Month: r.Month, Day: r.Day}); err != nil {
					t.Fatal(err)
				}
				check()
				mail := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
				scheduler.ProcessDueReminders()
				scheduler.ProcessDueReminders()
				if change == "active" {
					if len(mail.calls) != 1 || mail.calls[0].To != ch.Content || !strings.Contains(mail.calls[0].Body, "2026-12-19") {
						t.Fatalf("expected the original active delivery exactly once: %+v", mail.calls)
					}
				} else if len(mail.calls) != 0 {
					t.Fatalf("expired delivery revived: %+v", mail.calls)
				}
				var count int64
				if err := ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ? AND triggered_at IS NULL", r.ID).Count(&count).Error; err != nil || count != 0 {
					t.Errorf("expired occurrence left %d pending rows: %v", count, err)
				}
				items, err := NewVaultReminderService(ctx.db).List(ctx.vaultID, ctx.userID)
				if err != nil || len(items) != 1 || items[0].NextOccurrence != nil {
					t.Errorf("expired visit still upcoming: %+v %v", items, err)
				}
			})
		})
	}
}

func TestReminderNewChannelSharesRecipientStart(t *testing.T) {
	ctx := setupImportantDateTest(t)
	atReminderTime(t, "2026-01-01 01:30", func(t *testing.T) {
		prefs := NewPreferenceService(ctx.db)
		if err := prefs.UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: "America/New_York"}); err != nil {
			t.Fatal(err)
		}
		svc := NewReminderService(ctx.db)
		r, err := svc.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Weekly", Type: "recurring_week", Month: new(12), Day: new(31)})
		if err != nil {
			t.Fatal(err)
		}
		if err := prefs.UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: "UTC"}); err != nil {
			t.Fatal(err)
		}
		first := onlyPendingReminder(t, ctx, r.ID)
		if first.ScheduledAt.UTC().Format("2006-01-02 15:04") != "2026-01-07 09:00" {
			t.Fatal(first.ScheduledAt)
		}
		next, err := NewNotificationService(ctx.db).Create(ctx.userID, dto.CreateNotificationChannelRequest{Type: "telegram", Content: "12345", PreferredTime: "18:00"})
		if err != nil {
			t.Fatal(err)
		}
		check := func(start, day string) {
			t.Helper()
			if dt := exportedReminder(t, ctx, r.ID).Get(ical.PropDateTimeStart); dt == nil || dt.Value != start {
				t.Errorf("weekly DTSTART %v, want %s", dt, start)
			}
			var rows []models.ContactReminderScheduled
			if err := ctx.db.Where("contact_reminder_id = ? AND triggered_at IS NULL", r.ID).Order("user_notification_channel_id").Find(&rows).Error; err != nil || len(rows) != 2 {
				t.Fatalf("pending count %d: %v", len(rows), err)
			}
			if rows[0].UserNotificationChannelID != first.UserNotificationChannelID || rows[1].UserNotificationChannelID != next.ID || rows[0].ScheduledAt.UTC().Format("2006-01-02 15:04") != day+" 09:00" || rows[1].ScheduledAt.UTC().Format("2006-01-02 15:04") != day+" 18:00" {
				t.Errorf("expected both channels on %s, got %v and %v", day, rows[0].ScheduledAt, rows[1].ScheduledAt)
			}
		}
		check("20251231", "2026-01-07")
		if _, err := svc.Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{Label: "Rescheduled", Type: r.Type, Month: new(1), Day: new(2)}); err != nil {
			t.Fatal(err)
		}
		check("20260102", "2026-01-02")
		if err := prefs.UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: "America/New_York"}); err != nil {
			t.Fatal(err)
		}
		if dt := exportedReminder(t, ctx, r.ID).Get(ical.PropDateTimeStart); dt == nil || dt.Value != "20260102" {
			t.Errorf("edited series lost its new start: %v", dt)
		}
		if err := svc.Delete(r.ID, ctx.contactID, ctx.vaultID); err != nil {
			t.Fatal(err)
		}
		var remaining int64
		if err := ctx.db.Model(&models.ContactReminderStart{}).Where("contact_reminder_id = ?", r.ID).Count(&remaining).Error; err != nil || remaining != 0 {
			t.Errorf("deleted reminder left %d starts: %v", remaining, err)
		}
	})
}

// Reproduce the legacy database left by renaming a delivered yearless
// one-off. The old scheduler rolled only the morning channel into next year.
func TestReminderUpgradeConsumedOneTime(t *testing.T) {
	ctx := setupImportantDateTest(t)
	ch := reminderChannelForTest(t, ctx)
	later := addEveningChannel(t, ctx)
	useLegacyReminderSchema(t, ctx.db)
	atReminderTime(t, "2026-12-19 10:02", func(t *testing.T) {
		created := time.Now().Add(-122 * time.Minute)
		sent := created.Add(61 * time.Minute)
		if err := ctx.db.Exec("INSERT INTO contact_reminders (contact_id, label, type, month, day, created_at, updated_at, last_triggered_at, number_times_triggered) VALUES (?, 'Renamed', 'one_time', 12, 19, ?, ?, ?, 1)", ctx.contactID, created, sent.Add(time.Hour), sent).Error; err != nil {
			t.Fatal(err)
		}
		var id uint
		if err := ctx.db.Model(&models.ContactReminder{}).Select("id").Where("contact_id = ?", ctx.contactID).Scan(&id).Error; err != nil {
			t.Fatal(err)
		}
		morning := created.Add(time.Hour)
		if err := ctx.db.Exec("INSERT INTO contact_reminder_scheduled (user_notification_channel_id,contact_reminder_id,scheduled_at,triggered_at) VALUES (?,?,?,?),(?,?,?,NULL),(?,?,?,NULL)", ch.ID, id, morning, sent, ch.ID, id, morning.AddDate(1, 0, 0), later.ID, id, created.Add(10*time.Hour)).Error; err != nil {
			t.Fatal(err)
		}
		m := &mockMailer{}
		s := NewReminderSchedulerService(ctx.db, m, nil)
		for range 2 {
			if err := database.AutoMigrate(ctx.db); err != nil {
				t.Fatal(err)
			}
			BackfillImportantDateReminderSchedules(ctx.db)
			s.ProcessDueReminders()
			var rows []models.ContactReminderScheduled
			if err := ctx.db.Where("contact_reminder_id = ?", id).Order("id").Find(&rows).Error; err != nil {
				t.Fatal(err)
			}
			if len(rows) != 2 || len(m.calls) != 0 {
				t.Fatalf("after upgrade: rows=%d sends=%d", len(rows), len(m.calls))
			}
			if rows[0].UserNotificationChannelID != ch.ID || rows[0].TriggeredAt == nil || !rows[0].TriggeredAt.Equal(sent) || !rows[0].ScheduledAt.Equal(morning) {
				t.Fatalf("changed morning history: %s triggered %v", rows[0].ScheduledAt, rows[0].TriggeredAt)
			}
			if rows[1].TriggeredAt != nil || rows[1].UserNotificationChannelID != later.ID || !rows[1].ScheduledAt.Equal(created.Add(10*time.Hour)) {
				t.Fatalf("lost evening schedule: %s triggered %v", rows[1].ScheduledAt, rows[1].TriggeredAt)
			}
		}
		time.Sleep(8 * time.Hour)
		s.ProcessDueReminders()
		BackfillImportantDateReminderSchedules(ctx.db)
		time.Sleep(366 * 24 * time.Hour)
		s.ProcessDueReminders()
		if len(m.calls) != 1 || m.calls[0].To != later.Content {
			t.Fatalf("only evening delivery was outstanding: %+v", m.calls)
		}
	})
}

// Creation can be in different calendar years for two recipients. Even
// without an active channel, neither recipient should inherit the other's year.
func TestReminderStartIsPerRecipient(t *testing.T) {
	ctx := setupReminderAudienceTest(t)
	member := ctx.createVaultMember(t, "calendar-member@example.com")
	prefs := NewPreferenceService(ctx.db)
	atReminderTime(t, "2026-01-01 01:30", func(t *testing.T) {
		if err := prefs.UpdateTimezone(ctx.ownerID, dto.UpdateTimezoneRequest{Timezone: "America/New_York"}); err != nil {
			t.Fatal(err)
		}
		r, err := ctx.service.Create(ctx.contactID, ctx.vaultID, dto.CreateReminderRequest{Label: "Weekly", Type: "recurring_week", Month: new(12), Day: new(31)})
		if err != nil {
			t.Fatal(err)
		}
		for user, want := range map[string]string{ctx.ownerID: "20251231", member: "20261231"} {
			if err := prefs.UpdateTimezone(user, dto.UpdateTimezoneRequest{Timezone: "UTC"}); err != nil {
				t.Fatal(err)
			}
			view := importantDateTestCtx{db: ctx.db, vaultID: ctx.vaultID, userID: user, contactID: ctx.contactID}
			if start := exportedReminder(t, view, r.ID).Get(ical.PropDateTimeStart); start == nil || start.Value != want {
				t.Errorf("viewer DTSTART %v, want %s", start, want)
			}
		}
		if _, err := ctx.service.Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{Label: r.Label, Type: r.Type, Month: r.Month, Day: r.Day, Year: new(2030)}); err != nil {
			t.Fatal(err)
		}
		var count int64
		if err := ctx.db.Model(&models.ContactReminderStart{}).Where("contact_reminder_id = ?", r.ID).Count(&count).Error; err != nil || count != 0 {
			t.Errorf("explicit year retained %d recipient starts: %v", count, err)
		}
	})
}

func TestReminderStartOnJoiningWithoutActiveChannel(t *testing.T) {
	ctx := setupVaultUserReminderSchedulingTest(t)
	db := ctx.service.db
	if err := db.Model(&models.UserNotificationChannel{}).Where("id = ?", ctx.channelID).Update("active", false).Error; err != nil {
		t.Fatal(err)
	}
	atReminderTime(t, "2025-12-31 21:00", func(t *testing.T) {
		r := ctx.createReminder(t, dto.CreateReminderRequest{Label: "Weekly", Type: "recurring_week", Month: new(1), Day: new(2)})
		if _, err := ctx.service.Add(ctx.vaultID, dto.AddVaultUserRequest{Email: ctx.userEmail, Permission: models.PermissionEditor}); err != nil {
			t.Fatal(err)
		}
		if err := NewPreferenceService(db).UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: "UTC"}); err != nil {
			t.Fatal(err)
		}
		if _, err := NewNotificationService(db).Toggle(ctx.channelID, ctx.userID); err != nil {
			t.Fatal(err)
		}
		view := importantDateTestCtx{db: db, vaultID: ctx.vaultID, userID: ctx.userID, contactID: ctx.contactID}
		if dt := exportedReminder(t, view, r.ID).Get(ical.PropDateTimeStart); dt == nil || dt.Value != "20260102" {
			t.Errorf("Tokyo member lost local start: %v", dt)
		}
	})
}

func TestReminderUpgradeWithoutSchedules(t *testing.T) {
	ctx := setupImportantDateTest(t)
	ch := reminderChannelForTest(t, ctx)
	if _, err := NewNotificationService(ctx.db).Toggle(ch.ID, ctx.userID); err != nil {
		t.Fatal(err)
	}
	atReminderTime(t, "2026-12-19 12:00", func(t *testing.T) {
		// Before recipient starts existed, a paused channel left no schedule
		// from which to recover the creation day after a timezone change.
		r := models.ContactReminder{ContactID: ctx.contactID, Label: "Visit", Type: "one_time", Month: new(12), Day: new(19)}
		if err := ctx.db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
		BackfillImportantDateReminderSchedules(ctx.db)
		if err := NewPreferenceService(ctx.db).UpdateTimezone(ctx.userID, dto.UpdateTimezoneRequest{Timezone: "Pacific/Kiritimati"}); err != nil {
			t.Fatal(err)
		}
		BackfillImportantDateReminderSchedules(ctx.db)
		if _, err := NewNotificationService(ctx.db).Create(ctx.userID, dto.CreateNotificationChannelRequest{Type: "telegram", Content: "12345", PreferredTime: "18:00"}); err != nil {
			t.Fatal(err)
		}
		if dt := exportedReminder(t, ctx, r.ID).Get(ical.PropDateTimeStart); dt == nil || dt.Value != "20261219" {
			t.Errorf("DTSTART after migration: %v", dt)
		}
		var count int64
		if err := ctx.db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ?", r.ID).Count(&count).Error; err != nil || count != 0 {
			t.Errorf("expired event has %d schedules: %v", count, err)
		}
	})
}

func TestReminderUpgradeChannelHistory(t *testing.T) {
	for _, scenario := range []struct {
		kind, upgrade string
		wantSecond    string
	}{
		{"one_time", "2027-04-02 08:00", ""},
		{"one_time", "2026-12-21 18:01", ""},
		{"one_time", "2026-12-21 18:00", "2026-12-19 18:00"},
		{"one_time", "2026-12-19 10:02", "2026-12-19 18:00"},
		{"recurring_year", "2026-12-19 10:02", "2026-12-19 18:00"},
	} {
		t.Run(scenario.kind+"_"+scenario.upgrade, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			ch := reminderChannelForTest(t, ctx)
			later := addEveningChannel(t, ctx)
			if err := ctx.db.Model(&ch).Update("preferred_time", "18:00").Error; err != nil {
				t.Fatal(err)
			}
			atReminderTime(t, scenario.upgrade, func(t *testing.T) {
				morning := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
				r := models.ContactReminder{ContactID: ctx.contactID, Label: "Visit", Type: scenario.kind, Month: new(12), Day: new(19), CreatedAt: morning.Add(-time.Hour)}
				if err := ctx.db.Create(&r).Error; err != nil {
					t.Fatal(err)
				}
				history := models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: morning, TriggeredAt: new(morning.Add(time.Minute))}
				if err := ctx.db.Create(&history).Error; err != nil {
					t.Fatal(err)
				}
				evening := morning.Add(9 * time.Hour)
				if scenario.kind == "recurring_year" {
					// The old preference editor rebuilt the already delivered birthday.
					duplicate := models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: evening}
					if err := ctx.db.Create(&duplicate).Error; err != nil {
						t.Fatal(err)
					}
				} else {
					// Legacy channels could split a single occurrence across two years.
					evening = evening.AddDate(1, 0, 0)
				}
				other := models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: later.ID, ScheduledAt: evening}
				if err := ctx.db.Create(&other).Error; err != nil {
					t.Fatal(err)
				}
				for range 2 {
					BackfillImportantDateReminderSchedules(ctx.db)
				}
				var pending []models.ContactReminderScheduled
				if err := ctx.db.Where("contact_reminder_id = ? AND triggered_at IS NULL", r.ID).Find(&pending).Error; err != nil {
					t.Fatal(err)
				}
				want := map[uint]string{}
				if scenario.wantSecond != "" {
					want[later.ID] = scenario.wantSecond
				}
				if scenario.kind == "recurring_year" {
					want[ch.ID] = "2027-12-19 18:00"
				}
				if len(pending) != len(want) {
					t.Errorf("pending rows=%d, want %d", len(pending), len(want))
				}
				for _, p := range pending {
					if got := p.ScheduledAt.UTC().Format("2006-01-02 15:04"); got != want[p.UserNotificationChannelID] {
						t.Errorf("channel %d scheduled %s, want %s", p.UserNotificationChannelID, got, want[p.UserNotificationChannelID])
					}
					delete(want, p.UserNotificationChannelID)
				}
				m := &mockMailer{}
				time.Sleep(8 * time.Hour)
				NewReminderSchedulerService(ctx.db, m, nil).ProcessDueReminders()
				if scenario.wantSecond == "" {
					if len(m.calls) != 0 {
						t.Errorf("sent %d expired notifications", len(m.calls))
					}
				} else if len(m.calls) != 1 || m.calls[0].To != later.Content {
					t.Errorf("expected only the second channel, got %+v", m.calls)
				}
			})
		})
	}
}

func TestReminderUpgradeMissingRecipientStarts(t *testing.T) {
	ctx := setupReminderAudienceTest(t)
	member := ctx.createVaultMember(t, "selected@example.test")
	atReminderTime(t, "2026-01-01 01:30", func(t *testing.T) {
		if err := NewPreferenceService(ctx.db).UpdateTimezone(ctx.ownerID, dto.UpdateTimezoneRequest{Timezone: "America/New_York"}); err != nil {
			t.Fatal(err)
		}
		weekly := models.ContactReminder{ContactID: ctx.contactID, Type: "recurring_week", Label: "Weekly", Month: new(12), Day: new(31)}
		if err := ctx.db.Create(&weekly).Error; err != nil {
			t.Fatal(err)
		}
		// The other recipient has already migrated and subsequently changed zones.
		existing := models.ContactReminderStart{ContactReminderID: weekly.ID, UserID: member, StartDate: "2024-12-31"}
		if err := ctx.db.Create(&existing).Error; err != nil {
			t.Fatal(err)
		}
		lunar := models.ContactReminder{ContactID: ctx.contactID, Type: "one_time", Label: "Mid-Autumn", Audience: models.ReminderAudienceSelectedUsers, Year: new(2000), Month: new(9), Day: new(12), CalendarType: "lunar", OriginalMonth: new(8), OriginalDay: new(15)}
		if err := ctx.db.Create(&lunar).Error; err != nil {
			t.Fatal(err)
		}
		if err := replaceReminderSelectedUsers(ctx.db, lunar.ID, []string{member}); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			BackfillImportantDateReminderSchedules(ctx.db)
		}
		var starts []models.ContactReminderStart
		if err := ctx.db.Find(&starts).Error; err != nil {
			t.Fatal(err)
		}
		want := map[uint]map[string]string{weekly.ID: {ctx.ownerID: "2025-12-31", member: existing.StartDate}, lunar.ID: {member: "2026-09-25"}}
		if len(starts) != 3 {
			t.Fatalf("unexpected recipient starts: %+v", starts)
		}
		for _, start := range starts {
			if expected := want[start.ContactReminderID][start.UserID]; expected != start.StartDate {
				t.Errorf("unexpected start %+v, want %s", start, expected)
			}
		}
	})
}

func TestReminderSelectedRecipientAfterMove(t *testing.T) {
	for _, join := range []string{"before_due", "after_due", "late_audience_change", "already_in_target", "continuing", "rejoin_source", "never"} {
		t.Run(join, func(t *testing.T) {
			move, contact, source, target, owner := setupContactMoveTest(t)
			db := move.db
			var user models.User
			if err := db.First(&user, "id = ?", owner).Error; err != nil {
				t.Fatal(err)
			}
			ctx := reminderAudienceTestContext{db: db, accountID: user.AccountID, vaultID: source}
			email := "visits@example.com"
			recipient := ctx.createVaultMember(t, email)
			atReminderTime(t, "2028-06-02 08:00", func(t *testing.T) {
				ch := models.UserNotificationChannel{UserID: &recipient, Type: "email", Content: email, Active: true, PreferredTime: new("09:00")}
				if err := db.Create(&ch).Error; err != nil {
					t.Fatal(err)
				}
				r, err := NewReminderService(db).Create(contact, source, dto.CreateReminderRequest{
					Label: "Visit", Type: "one_time", Month: new(6), Day: new(2),
					Audience: models.ReminderAudienceSelectedUsers, SelectedUserIDs: []string{recipient},
				})
				if err != nil {
					t.Fatal(err)
				}
				var member models.UserVault
				if err := db.First(&member, "user_id = ? AND vault_id = ?", recipient, source).Error; err != nil {
					t.Fatal(err)
				}
				if join == "already_in_target" || join == "rejoin_source" {
					if err := NewVaultUsersService(db).Remove(member.ID, source, owner); err != nil {
						t.Fatal(err)
					}
				}
				add := func(vault string) {
					t.Helper()
					if _, err := NewVaultUsersService(db).Add(vault, dto.AddVaultUserRequest{Email: email, Permission: models.PermissionEditor}); err != nil {
						t.Fatal(err)
					}
				}
				if join == "already_in_target" || join == "continuing" {
					add(target)
				}
				if join == "after_due" || join == "already_in_target" || join == "rejoin_source" || join == "continuing" {
					time.Sleep(time.Hour + time.Minute)
				}
				if join == "rejoin_source" {
					add(source)
				} else if _, err := move.Move(contact, source, target, owner); err != nil {
					t.Fatal(err)
				}
				var count, want int64
				if join == "continuing" {
					want = 1
				}
				if err := db.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ? AND triggered_at IS NULL", r.ID).Count(&count).Error; err != nil || count != want {
					t.Errorf("pending=%d want=%d err=%v", count, want, err)
				}
				if join == "before_due" || join == "after_due" {
					add(target)
				}
				if join == "late_audience_change" {
					time.Sleep(time.Hour + time.Minute)
					add(target)
					if _, err := NewReminderService(db).Update(r.ID, contact, target, dto.UpdateReminderRequest{
						Label: r.Label, Month: r.Month, Day: r.Day, Type: r.Type, Audience: new(models.ReminderAudienceAllVaultUsers),
					}); err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(time.Hour)
				mail := &mockMailer{}
				NewReminderSchedulerService(db, mail, nil).ProcessDueReminders()
				if join == "before_due" || join == "continuing" {
					if len(mail.calls) != 1 || mail.calls[0].To != email {
						t.Fatalf("missing future reminder for selected member: %+v", mail.calls)
					}
				} else if len(mail.calls) != 0 {
					t.Fatalf("sent to recipient ineligible when due: %+v", mail.calls)
				}
			})
		})
	}
}

func TestReminderUpgradeBeforeSecondRecipientDelivery(t *testing.T) {
	for _, kind := range []string{"recurring_week", "one_time"} {
		t.Run(kind, func(t *testing.T) {
			ctx := setupReminderAudienceTest(t)
			member := ctx.createVaultMember(t, "evening@example.com")
			var morning models.UserNotificationChannel
			if err := ctx.db.First(&morning, "user_id = ?", ctx.ownerID).Error; err != nil {
				t.Fatal(err)
			}
			late := models.UserNotificationChannel{UserID: &member, Type: "email", Content: "evening@example.com", Active: true, PreferredTime: new("18:00")}
			if err := ctx.db.Create(&late).Error; err != nil {
				t.Fatal(err)
			}
			useLegacyReminderSchema(t, ctx.db)
			atReminderTime(t, "2028-06-02 09:05", func(t *testing.T) {
				sent := time.Date(2028, 6, 2, 9, 0, 0, 0, time.UTC)
				edited := sent.Add(-49 * time.Hour)
				r := models.ContactReminder{ContactID: ctx.contactID, Label: "Visit", Type: kind,
					Month: new(6), Day: new(2), CreatedAt: sent.AddDate(-1, -1, 0), UpdatedAt: sent, LastTriggeredAt: &sent, NumberTimesTriggered: 1}
				if err := ctx.db.Omit("DateChangedAt").Create(&r).Error; err != nil {
					t.Fatal(err)
				}
				rows := []models.ContactReminderScheduled{
					{ContactReminderID: r.ID, UserNotificationChannelID: morning.ID, ScheduledAt: sent, TriggeredAt: &sent, CreatedAt: edited},
					{ContactReminderID: r.ID, UserNotificationChannelID: late.ID, ScheduledAt: sent.Add(9 * time.Hour), CreatedAt: edited},
				}
				if kind == "one_time" {
					// The evening recipient also received last year's annual
					// reminder, before the conversion to a one-off.
					prior := sent.AddDate(-1, 0, 0).Add(9 * time.Hour)
					rows = append(rows, models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: late.ID,
						ScheduledAt: prior, TriggeredAt: &prior, CreatedAt: r.CreatedAt})
				}
				if err := ctx.db.Omit("StartDate").Create(&rows).Error; err != nil {
					t.Fatal(err)
				}
				if err := database.AutoMigrate(ctx.db); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					BackfillImportantDateReminderSchedules(ctx.db)
				}
				view := importantDateTestCtx{db: ctx.db, vaultID: ctx.vaultID, userID: member, contactID: ctx.contactID}
				if start := exportedReminder(t, view, r.ID).Get(ical.PropDateTimeStart); start == nil || start.Value != "20280602" {
					t.Errorf("second recipient DTSTART %v", start)
				}
				mail := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, mail, nil)
				time.Sleep(8*time.Hour + 54*time.Minute)
				scheduler.ProcessDueReminders()
				if len(mail.calls) != 0 {
					t.Fatal("delivered early")
				}
				time.Sleep(time.Minute)
				scheduler.ProcessDueReminders()
				scheduler.ProcessDueReminders()
				if len(mail.calls) != 1 || mail.calls[0].To != late.Content {
					t.Fatalf("evening delivery: %+v", mail.calls)
				}
			})
		})
	}
}
