package services

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/naiba/bonds/internal/database"
	"github.com/naiba/bonds/internal/models"
)

func TestLunarReminderProjectionOnUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name string
		y    *int
		m, d int
		want string
	}{
		{"impossible", new(2028), 4, 31, ""},
		{"legacy_full", new(2028), 10, 3, "2028-10-03"},
		{"old_projection", new(0), 10, 2, "2028-10-03"},
		{"yearless", nil, 10, 3, "2028-10-03"},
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
			var ch models.UserNotificationChannel
			check(db.First(&ch, "user_id=?", ctx.userID).Error)

			check(db.Migrator().DropTable("contact_reminder_starts"))
			check(db.Migrator().DropColumn(&models.ContactReminderScheduled{}, "start_date"))
			check(db.Migrator().DropColumn(&models.ContactReminder{}, "date_changed_at"))
			synctest.Test(t, func(t *testing.T) {
				check := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(time.Date(2028, 1, 1, 8, 0, 0, 0, time.UTC).Sub(time.Now()))
				check(db.Model(&ch).Updates(map[string]any{"active": false, "verified_at": time.Now().UTC()}).Error)
				r := models.ContactReminder{ContactID: ctx.contactID, Label: "Festival", Type: "one_time", Year: tc.y, Month: &tc.m, Day: &tc.d, CalendarType: "lunar", OriginalMonth: new(8), OriginalDay: new(15), Audience: models.ReminderAudienceAllVaultUsers}
				check(db.Omit("DateChangedAt").Create(&r).Error)
				check(database.AutoMigrate(db))
				for range 2 {
					BackfillImportantDateReminderSchedules(db)
				}
				_, err := NewNotificationService(db).Toggle(ch.ID, ctx.userID)
				check(err)
				BackfillImportantDateReminderSchedules(db)
				var pending []models.ContactReminderScheduled
				check(db.Where("contact_reminder_id=? AND triggered_at IS NULL", r.ID).Find(&pending).Error)
				var dates []string
				for _, row := range pending {
					dates = append(dates, row.ScheduledAt.UTC().Format(time.DateOnly))
				}
				cal, err := NewCalendarService(db).GetCalendar(ctx.vaultID, ctx.userID, 4, 2028, "en")
				check(err)
				feed, err := NewCalendarICSService(db).ExportVault(ctx.vaultID, ctx.userID)
				check(err)
				var starts []string
				for _, line := range strings.Split(string(feed), "\r\n") {
					if strings.HasPrefix(line, "DTSTART") {
						starts = append(starts, line)
					}
				}
				t.Logf("%s start=%v April events=%d pending=%v", db.Dialector.Name(), starts, len(cal.Reminders), dates)
				mail := &mockMailer{}
				scheduler := NewReminderSchedulerService(db, mail, nil)
				for _, day := range []string{"2028-04-30", "2028-10-03"} {
					instant, err := time.Parse(time.DateOnly, day)
					check(err)
					time.Sleep(instant.Add(10 * time.Hour).Sub(time.Now()))
					for range 2 {
						scheduler.ProcessDueReminders()
					}
					dated := len(mail.calls) == 1 && strings.Contains(mail.calls[0].Body, day)
					t.Logf("after %s twice, sent=%d, body has current day=%t", day, len(mail.calls), dated)
					if tc.want == day && (len(mail.calls) != 1 || !dated) {
						t.Errorf("expected one delivery for %s", day)
					}
					if (tc.want == "" || day < tc.want) && len(mail.calls) > 0 {
						t.Error("unexpected delivery")
					}
				}
				if tc.want == "" && (len(starts) != 0 || len(cal.Reminders) != 0 || len(dates) != 0) {
					t.Errorf("invented occurrence for impossible Gregorian fallback")
				}
				if tc.want != "" && (len(starts) != 1 || !strings.HasSuffix(starts[0], ":20281003") || len(dates) != 1 || dates[0] != tc.want) {
					t.Errorf("valid start not recovered")
				}
			})
		})
	}
}

func TestLunarPartialUpgradeRepairsRecipient(t *testing.T) {
	ctx := setupImportantDateTest(t)
	db := ctx.db
	atReminderTime(t, "2028-01-01 08:00", func(t *testing.T) {
		ch := reminderChannelForTest(t, ctx)
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		check(db.Model(&ch).Updates(map[string]any{"active": true, "verified_at": time.Now().UTC()}).Error)
		var birth models.ContactImportantDateType
		check(db.First(&birth, "vault_id=? AND internal_type=?", ctx.vaultID, "birthdate").Error)
		d := models.ContactImportantDate{ContactID: ctx.contactID, ContactImportantDateTypeID: &birth.ID, Label: "Festival", CalendarType: "lunar", Year: new(0), Month: new(10), Day: new(2), OriginalMonth: new(8), OriginalDay: new(15)}
		check(db.Create(&d).Error)
		var yearly uint
		for _, kind := range []string{"one_time", "recurring_year"} {
			r := models.ContactReminder{ContactID: ctx.contactID, Label: kind, Type: kind, Year: d.Year, Month: d.Month, Day: d.Day, CalendarType: "lunar", OriginalMonth: d.OriginalMonth, OriginalDay: d.OriginalDay, Audience: models.ReminderAudienceAllVaultUsers}
			if kind == "recurring_year" {
				r.ImportantDateID = &d.ID
			}
			check(db.Create(&r).Error)
			if r.ImportantDateID != nil {
				yearly = r.ID
			}
			check(db.Create(&models.ContactReminderStart{ContactReminderID: r.ID, UserID: ctx.userID, StartDate: "0000-10-02"}).Error)
			if kind == "one_time" {
				check(db.Create(&models.ContactReminderScheduled{ContactReminderID: r.ID, UserNotificationChannelID: ch.ID, ScheduledAt: time.Date(2028, 1, 2, 9, 0, 0, 0, time.UTC), StartDate: new("2028-01-02")}).Error)
			}
		}
		for range 2 {
			BackfillImportantDateReminderSchedules(db)
		}
		var starts []models.ContactReminderStart
		check(db.Find(&starts).Error)
		if len(starts) != 2 {
			t.Fatalf("recipient starts: %+v", starts)
		}
		for _, start := range starts {
			if start.StartDate != "2028-10-03" {
				t.Errorf("stale recipient start %q", start.StartDate)
			}
		}
		c, err := NewContactService(db).GetContact(ctx.contactID, ctx.userID, ctx.vaultID)
		check(err)
		if c.Age != nil || c.Birthdate == nil || c.Birthdate.Year != nil || c.Birthdate.DatePrecision != "month_day" || *c.Birthdate.OriginalMonth != 8 || *c.Birthdate.OriginalDay != 15 {
			t.Error("lost yearless birthday")
		}
		feed, err := NewCalendarICSService(db).ExportVault(ctx.vaultID, ctx.userID)
		check(err)
		if strings.Count(string(feed), "DTSTART;VALUE=DATE:20281003") != 3 {
			t.Error("expected three festival events")
		}
		mail := &mockMailer{}
		scheduler := NewReminderSchedulerService(db, mail, nil)
		for _, day := range []string{"2028-01-02", "2028-10-03"} {
			instant, err := time.Parse(time.DateOnly, day)
			check(err)
			time.Sleep(instant.Add(11 * time.Hour).Sub(time.Now()))
			for range 2 {
				scheduler.ProcessDueReminders()
			}
			if day == "2028-01-02" && len(mail.calls) != 0 || day == "2028-10-03" && len(mail.calls) != 2 {
				t.Errorf("%v: %d deliveries", time.Now(), len(mail.calls))
			}
		}
		BackfillImportantDateReminderSchedules(db)
		var pending []models.ContactReminderScheduled
		check(db.Where("triggered_at IS NULL").Find(&pending).Error)
		if len(pending) != 1 || pending[0].ContactReminderID != yearly || pending[0].ScheduledAt.UTC().Format(time.DateOnly) != "2029-09-22" {
			t.Errorf("wrong successor: %+v", pending)
		}
	})
}

func TestLunarSourceBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		year, month, day     int
		source               *int
		lunarMonth, lunarDay int
		yearless, valid      bool
	}{
		{"old_late_month", 1, 1, 10, nil, 11, 27, true, true},
		{"known_first_year", 1, 1, 11, nil, 11, 27, false, true},
		{"reform_gap", 1582, 10, 10, nil, 8, 15, false, true},
		{"explicit_zero", 0, 10, 2, new(0), 8, 15, false, false},
		{"impossible", 2028, 4, 31, nil, 8, 15, false, false},
		{"out_of_range", 10000, 1, 1, nil, 8, 15, false, false},
		{"late_overflow", 9999, 12, 31, new(9999), 12, 30, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := models.ContactImportantDate{Year: &tc.year, Month: &tc.month, Day: &tc.day, CalendarType: "lunar", OriginalYear: tc.source, OriginalMonth: &tc.lunarMonth, OriginalDay: &tc.lunarDay}
			r := models.ContactReminder{Type: "one_time", Year: d.Year, Month: d.Month, Day: d.Day, CalendarType: d.CalendarType, OriginalYear: d.OriginalYear, OriginalMonth: d.OriginalMonth, OriginalDay: d.OriginalDay}
			if ImportantDateHasCalendarDay(&d) != tc.valid || hasReminderDate(&r) != tc.valid || isYearlessLunarReminder(&r) != tc.yearless {
				t.Fatalf("date=%t reminder=%t yearless=%t", ImportantDateHasCalendarDay(&d), hasReminderDate(&r), isYearlessLunarReminder(&r))
			}
			start := reminderSeriesStart(&r, time.Date(2028, 1, 1, 8, 0, 0, 0, time.UTC))
			if !tc.valid && !start.IsZero() || tc.valid && !tc.yearless && (start.Year() != tc.year || int(start.Month()) != tc.month || start.Day() != tc.day) {
				t.Fatalf("unexpected series start %v", start)
			}
		})
	}
}
