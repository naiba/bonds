package services

import (
	"errors"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

func TestCreateImportantDate_StoresDatePrecisionVariants(t *testing.T) {
	ctx := setupImportantDateTest(t)

	tests := []struct {
		name      string
		precision string
		day       *int
		month     *int
		year      *int
	}{
		{name: "full date", precision: "full", day: intPtr(15), month: intPtr(6), year: intPtr(1990)},
		{name: "month and year", precision: "month", month: intPtr(6), year: intPtr(1990)},
		{name: "year only", precision: "year", year: intPtr(1990)},
		{name: "month and day", precision: "month_day", day: intPtr(15), month: intPtr(6)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
				Label:         tt.name,
				DatePrecision: tt.precision,
				Day:           tt.day,
				Month:         tt.month,
				Year:          tt.year,
			})
			if err != nil {
				t.Fatalf("Create failed: %v", err)
			}
			if date.DatePrecision != tt.precision {
				t.Fatalf("Expected date_precision %q, got %q", tt.precision, date.DatePrecision)
			}
			assertOptionalInt(t, "day", date.Day, tt.day)
			assertOptionalInt(t, "month", date.Month, tt.month)
			assertOptionalInt(t, "year", date.Year, tt.year)

			var stored models.ContactImportantDate
			if err := ctx.db.First(&stored, date.ID).Error; err != nil {
				t.Fatalf("Load stored important date failed: %v", err)
			}
			if stored.DatePrecision != tt.precision {
				t.Fatalf("Expected stored date_precision %q, got %q", tt.precision, stored.DatePrecision)
			}
		})
	}
}

func TestCreateImportantDate_StoresYearlessLunarLeapMonth(t *testing.T) {
	ctx := setupImportantDateTest(t)

	originalDay, originalMonth := 30, -6
	date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label:         "Leap-month anniversary",
		DatePrecision: importantDatePrecisionMonthDay,
		Day:           &originalDay,
		Month:         &originalMonth,
		CalendarType:  "lunar",
		OriginalDay:   &originalDay,
		OriginalMonth: &originalMonth,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if date.CalendarType != "lunar" {
		t.Fatalf("Expected lunar calendar type, got %q", date.CalendarType)
	}
	assertOptionalInt(t, "original day", date.OriginalDay, &originalDay)
	assertOptionalInt(t, "original month", date.OriginalMonth, &originalMonth)
	if date.OriginalYear != nil {
		t.Fatalf("Expected no original year, got %v", date.OriginalYear)
	}
	if date.Year != nil {
		t.Fatalf("Expected month_day precision to clear projected year, got %v", date.Year)
	}
	if date.Month == nil || *date.Month < 1 || *date.Month > 12 || date.Day == nil || *date.Day < 1 || *date.Day > 31 {
		t.Fatalf("Expected a valid Gregorian storage projection, got month=%v day=%v", date.Month, date.Day)
	}
}

func TestCreateImportantDate_RejectsPrecisionFieldMismatch(t *testing.T) {
	ctx := setupImportantDateTest(t)

	tests := []struct {
		name      string
		precision string
		day       *int
		month     *int
		year      *int
	}{
		{name: "full date requires day", precision: "full", month: intPtr(6), year: intPtr(1990)},
		{name: "month precision cannot carry day", precision: "month", day: intPtr(15), month: intPtr(6), year: intPtr(1990)},
		{name: "year precision cannot carry month", precision: "year", month: intPtr(6), year: intPtr(1990)},
		{name: "month-day precision cannot carry year", precision: "month_day", day: intPtr(15), month: intPtr(6), year: intPtr(1990)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
				Label:         tt.name,
				DatePrecision: tt.precision,
				Day:           tt.day,
				Month:         tt.month,
				Year:          tt.year,
			})
			if !errors.Is(err, ErrImportantDateInvalidPrecision) {
				t.Fatalf("Expected ErrImportantDateInvalidPrecision, got %v", err)
			}
		})
	}
}

func TestUpdateImportantDate_ChangesPrecisionAndClearsStaleFields(t *testing.T) {
	ctx := setupImportantDateTest(t)

	created, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, dto.CreateImportantDateRequest{
		Label:         "Birthday",
		DatePrecision: "full",
		Day:           intPtr(15),
		Month:         intPtr(6),
		Year:          intPtr(1990),
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	updated, err := ctx.svc.Update(created.ID, ctx.contactID, ctx.vaultID, dto.UpdateImportantDateRequest{
		Label:         "Known birth year",
		DatePrecision: "year",
		Year:          intPtr(1990),
	})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	if updated.DatePrecision != "year" {
		t.Fatalf("Expected date_precision year, got %q", updated.DatePrecision)
	}
	if updated.Day != nil || updated.Month != nil {
		t.Fatalf("Expected day/month cleared for year precision, got day=%v month=%v", updated.Day, updated.Month)
	}
	if updated.Year == nil || *updated.Year != 1990 {
		t.Fatalf("Expected year 1990, got %v", updated.Year)
	}
}

func TestImportantDate_RemindMe_DoesNotScheduleWithoutDayAndMonth(t *testing.T) {
	ctx := setupImportantDateTest(t)

	tests := []dto.CreateImportantDateRequest{
		{Label: "year only", DatePrecision: "year", Year: intPtr(1990)},
		{Label: "month and year", DatePrecision: "month", Month: intPtr(6), Year: intPtr(1990)},
		{Label: "invalid lunar month", CalendarType: "lunar", OriginalMonth: new(13), OriginalDay: new(15)},
	}

	for _, req := range tests {
		t.Run(req.Label, func(t *testing.T) {
			req.RemindMe = new(true)
			date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, req)
			if req.CalendarType == "lunar" {
				if err != ErrImportantDateInvalidPrecision || date != nil {
					t.Fatalf("invalid month must be rejected: %+v %v", date, err)
				}
				var count int64
				if err := ctx.db.Model(&models.ContactReminder{}).Where("contact_id = ?", ctx.contactID).Count(&count).Error; err != nil || count != 0 {
					t.Fatalf("unexpected reminders after rejected month: %d %v", count, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Create failed: %v", err)
			}
			if date.RemindMe {
				t.Fatalf("Expected remind_me to stay false when no day is available")
			}

			var count int64
			if err := ctx.db.Model(&models.ContactReminder{}).
				Where("important_date_id = ?", date.ID).
				Count(&count).Error; err != nil {
				t.Fatalf("Count reminders failed: %v", err)
			}
			if count != 0 {
				t.Fatalf("Expected 0 reminders for incomplete date, got %d", count)
			}
		})
	}
}

func assertOptionalInt(t *testing.T, name string, got, want *int) {
	t.Helper()
	if got == nil || want == nil {
		if got != want {
			t.Fatalf("Expected %s %v, got %v", name, want, got)
		}
		return
	}
	if *got != *want {
		t.Fatalf("Expected %s %d, got %d", name, *want, *got)
	}
}

func TestImportantDateLegacyLunarEditPreservesPrecision(t *testing.T) {
	ctx := setupImportantDateTest(t)
	cases := []struct {
		year              int
		day, originalYear *int
	}{
		{2000, new(12), nil},
		{2000, new(12), new(2000)},
		{2026, nil, nil},
		{2026, nil, new(2026)},
	}
	for _, tc := range cases {
		d := models.ContactImportantDate{
			ContactID: ctx.contactID, Label: "Mid-Autumn", CalendarType: "lunar", DatePrecision: "full",
			Year: &tc.year, Month: new(9), Day: tc.day, OriginalYear: tc.originalYear, OriginalMonth: new(8), OriginalDay: new(15),
		}
		if err := ctx.db.Create(&d).Error; err != nil {
			t.Fatal(err)
		}
	}
	dates, err := ctx.svc.List(ctx.contactID, ctx.vaultID)
	if err != nil || len(dates) != len(cases) {
		t.Fatalf("dates: %+v %v", dates, err)
	}
	report, err := NewReportService(ctx.db).ImportantDatesReport(ctx.vaultID, ctx.userID)
	if err != nil || len(report) != len(cases) {
		t.Fatalf("report: %+v %v", report, err)
	}
	for _, d := range report {
		assertOptionalInt(t, "reported year", d.Year, d.OriginalYear)
	}
	for _, d := range dates {
		want := "full"
		if d.OriginalYear == nil {
			want = "month_day"
		}
		if d.DatePrecision != want {
			t.Errorf("precision %s, want %s", d.DatePrecision, want)
		}
		assertOptionalInt(t, "year", d.Year, d.OriginalYear)
		saved, err := ctx.svc.Update(d.ID, ctx.contactID, ctx.vaultID, dto.UpdateImportantDateRequest{
			Label: d.Label, DatePrecision: d.DatePrecision, CalendarType: d.CalendarType, Year: d.Year, Month: d.Month, Day: d.Day, OriginalYear: d.OriginalYear, OriginalMonth: d.OriginalMonth, OriginalDay: d.OriginalDay, RemindMe: new(true),
		})
		if err != nil || saved.DatePrecision != want || saved.CalendarType != "lunar" {
			t.Fatalf("save: %+v %v", saved, err)
		}
		var linked models.ContactReminder
		if err := ctx.db.Where("important_date_id = ?", d.ID).First(&linked).Error; err != nil {
			t.Fatal(err)
		}
		assertOptionalInt(t, "linked year", linked.Year, d.OriginalYear)
		assertOptionalInt(t, "linked original year", linked.OriginalYear, d.OriginalYear)
		assertOptionalInt(t, "linked original month", linked.OriginalMonth, new(8))
		assertOptionalInt(t, "linked original day", linked.OriginalDay, new(15))
	}
}

func TestImportantDateLegacyLunarBirthdayHasNoAge(t *testing.T) {
	ctx := setupImportantDateTest(t)
	var birthday models.ContactImportantDateType
	if err := ctx.db.Where("vault_id = ? AND internal_type = ?", ctx.vaultID, "birthdate").First(&birthday).Error; err != nil {
		t.Fatal(err)
	}
	d := models.ContactImportantDate{
		ContactID: ctx.contactID, Label: "Birthday", ContactImportantDateTypeID: &birthday.ID,
		CalendarType: "lunar", DatePrecision: "full", OriginalMonth: new(8), OriginalDay: new(15),
		Year: new(2000), Month: new(9), Day: new(12),
	}
	if err := ctx.db.Create(&d).Error; err != nil {
		t.Fatal(err)
	}
	contacts := NewContactService(ctx.db)
	detail, err := contacts.GetContact(ctx.contactID, ctx.userID, ctx.vaultID)
	if err != nil {
		t.Fatal(err)
	}
	list, _, err := contacts.ListContacts(ctx.vaultID, ctx.userID, 1, 20, "", "first_name", "")
	if err != nil || len(list) != 1 {
		t.Fatalf("contacts: %+v %v", list, err)
	}
	for _, c := range []*dto.ContactResponse{detail, &list[0]} {
		if c.Birthdate == nil || c.Birthdate.Year != nil || c.Birthdate.DatePrecision != "month_day" || c.Age != nil {
			t.Errorf("contact inferred an age or year from a reference date: birthday=%+v age=%v", c.Birthdate, c.Age)
		}
	}
	dimension, err := NewReportService(ctx.db).ageDimension(calendarContactIDs(ctx.db, ctx.vaultID).Where("id = ?", ctx.contactID), 1, time.Now())
	if err != nil || dimension.Known != 0 || dimension.Unset != 1 {
		t.Errorf("age distribution: %+v %v", dimension, err)
	}
	card, err := NewVCardService(ctx.db).ExportContactToVCard(ctx.contactID, ctx.vaultID)
	if err != nil || card.Value("BDAY") != "--0912" {
		t.Errorf("yearless BDAY: %v %v", card.Value("BDAY"), err)
	}
}

func TestImportantDateLabelPreservesSeparateReminderDay(t *testing.T) {
	ctx := setupImportantDateTest(t)
	req := dto.CreateImportantDateRequest{Label: "Birthday", CalendarType: "lunar", OriginalMonth: new(8), OriginalDay: new(15), RemindMe: new(true)}
	date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, req)
	if err != nil {
		t.Fatal(err)
	}
	var r models.ContactReminder
	if err := ctx.db.First(&r, "important_date_id = ?", date.ID).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := NewReminderService(ctx.db).Update(r.ID, ctx.contactID, ctx.vaultID, dto.UpdateReminderRequest{
		Label: r.Label, Type: r.Type, CalendarType: "lunar", OriginalMonth: new(8), OriginalDay: new(14),
	}); err != nil {
		t.Fatal(err)
	}
	before := onlyPendingReminder(t, ctx, r.ID)
	checkReminder := func(label string) {
		t.Helper()
		var after models.ContactReminder
		if err := ctx.db.First(&after, r.ID).Error; err != nil || after.Label != label {
			t.Fatalf("reminder label %q, want %q: %v", after.Label, label, err)
		}
		assertOptionalInt(t, "independent lunar day", after.OriginalDay, new(14))
		if row := onlyPendingReminder(t, ctx, r.ID); row.ID != before.ID || !row.ScheduledAt.Equal(before.ScheduledAt) {
			t.Errorf("renaming to %q moved reminder from %s to %s", label, before.ScheduledAt, row.ScheduledAt)
		}
	}

	edit := dto.UpdateImportantDateRequest(req)
	edit.Label, edit.RemindMe = "Anniversary", nil
	if _, err := ctx.svc.Update(date.ID, ctx.contactID, ctx.vaultID, edit); err != nil {
		t.Fatal(err)
	}
	checkReminder(edit.Label)

	edit.Label, edit.RemindMe = "Family day", new(true)
	if _, err := NewContactService(ctx.db).UpdateContact(ctx.contactID, ctx.vaultID, ctx.userID, dto.UpdateContactRequest{
		FirstName: "John", ImportantDateChanges: &dto.ImportantDateChangesRequest{
			Update: []dto.UpdateImportantDateWithIDRequest{{ID: date.ID, ImportantDate: edit}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	checkReminder(edit.Label)
}

func TestImportantDateSaveNormalizesLinkedLunarYear(t *testing.T) {
	ctx := setupImportantDateTest(t)
	for _, tc := range []struct {
		name  string
		month int
		year  *int
	}{
		{"yearless", 8, nil},
		{"leap_month", -6, nil},
		{"known_year", 8, new(2000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := dto.CreateImportantDateRequest{Label: "Birthday", CalendarType: "lunar", OriginalMonth: &tc.month, OriginalDay: new(15), OriginalYear: tc.year, RemindMe: new(true)}
			date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, req)
			if err != nil {
				t.Fatal(err)
			}
			var reminder models.ContactReminder
			if err := ctx.db.First(&reminder, "important_date_id = ?", date.ID).Error; err != nil {
				t.Fatal(err)
			}
			before := onlyPendingReminder(t, ctx, reminder.ID)
			// Older versions persisted the projection year on both records.
			if err := ctx.db.Model(&models.ContactImportantDate{}).Where("id = ?", date.ID).
				Updates(map[string]any{"year": 2000, "date_precision": "full", "is_year_unknown": false}).Error; err != nil {
				t.Fatal(err)
			}
			if err := ctx.db.Model(&reminder).Update("year", 2000).Error; err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if _, err := ctx.svc.Update(date.ID, ctx.contactID, ctx.vaultID, dto.UpdateImportantDateRequest(req)); err != nil {
					t.Fatal(err)
				}
				var stored models.ContactImportantDate
				var linked models.ContactReminder
				if err := ctx.db.First(&stored, date.ID).Error; err != nil {
					t.Fatal(err)
				}
				if err := ctx.db.First(&linked, reminder.ID).Error; err != nil {
					t.Fatal(err)
				}
				assertOptionalInt(t, "stored year", stored.Year, tc.year)
				assertOptionalInt(t, "linked year", linked.Year, tc.year)
				assertOptionalInt(t, "linked source year", linked.OriginalYear, tc.year)
				assertOptionalInt(t, "linked source month", linked.OriginalMonth, &tc.month)
				after := onlyPendingReminder(t, ctx, reminder.ID)
				if after.ID != before.ID || !after.ScheduledAt.Equal(before.ScheduledAt) {
					t.Fatalf("unchanged date moved delivery from %v to %v", before, after)
				}
			}
		})
	}
}

func TestImportantDateLunarProjectionKeepsReminder(t *testing.T) {
	for _, editor := range []string{"important_date", "contact", "reminder"} {
		t.Run(editor, func(t *testing.T) {
			ctx := setupImportantDateTest(t)
			atReminderTime(t, "2026-01-01 08:00", func(t *testing.T) {
				req := dto.CreateImportantDateRequest{
					Label: "Mid-Autumn", CalendarType: "lunar", DatePrecision: "full", RemindMe: new(true),
					OriginalYear: new(2026), OriginalMonth: new(8), OriginalDay: new(15),
				}
				date, err := ctx.svc.Create(ctx.contactID, ctx.vaultID, req)
				if err != nil {
					t.Fatal(err)
				}
				var linked models.ContactReminder
				if err := ctx.db.First(&linked, "important_date_id = ?", date.ID).Error; err != nil {
					t.Fatal(err)
				}
				reminders := NewReminderService(ctx.db)
				advance := dto.UpdateReminderRequest{
					Label: linked.Label, Type: linked.Type, CalendarType: "lunar", OriginalMonth: new(8), OriginalDay: new(14),
				}
				if editor == "reminder" {
					advance.OriginalYear = req.OriginalYear
				}
				if _, err := reminders.Update(linked.ID, ctx.contactID, ctx.vaultID, advance); err != nil {
					t.Fatal(err)
				}

				// Legacy rows can contain only the original lunar fields.
				source := ctx.db.Model(&models.ContactImportantDate{}).Where("id = ?", date.ID)
				var start models.ContactReminderStart
				if editor == "reminder" {
					source = ctx.db.Model(&linked)
				} else if err := ctx.db.First(&start, "contact_reminder_id = ? AND user_id = ?", linked.ID, ctx.userID).Error; err != nil {
					t.Fatal(err)
				}
				if result := source.Updates(map[string]any{"year": nil, "month": nil, "day": nil}); result.Error != nil || result.RowsAffected != 1 {
					t.Fatalf("clear projection: rows=%d err=%v", result.RowsAffected, result.Error)
				}
				if editor == "reminder" {
					BackfillImportantDateReminderSchedules(ctx.db)
					var count int64
					if err := ctx.db.Model(&models.ContactReminderStart{}).Where("contact_reminder_id = ?", linked.ID).Count(&count).Error; err != nil || count != 0 {
						t.Errorf("known lunar year should not need a yearless start: %d, %v", count, err)
					}
					view, err := NewCalendarService(ctx.db).GetCalendar(ctx.vaultID, ctx.userID, 0, 2025, "en")
					if err != nil || len(view.Reminders) != 0 {
						t.Errorf("reminder appeared before its original lunar year: %+v, %v", view, err)
					}
				}
				before := onlyPendingReminder(t, ctx, linked.ID)
				due := time.Date(2026, 9, 24, 9, 0, 0, 0, time.UTC)
				if !before.ScheduledAt.Equal(due) {
					t.Fatalf("initial schedule %v, want %v", before.ScheduledAt, due)
				}

				edit := dto.UpdateImportantDateRequest(req)
				edit.Label = "Family celebration"
				switch editor {
				case "important_date":
					edit.RemindMe = nil
					_, err = ctx.svc.Update(date.ID, ctx.contactID, ctx.vaultID, edit)
				case "contact":
					_, err = NewContactService(ctx.db).UpdateContact(ctx.contactID, ctx.vaultID, ctx.userID, dto.UpdateContactRequest{
						FirstName: "John", ImportantDateChanges: &dto.ImportantDateChangesRequest{
							Update: []dto.UpdateImportantDateWithIDRequest{{ID: date.ID, ImportantDate: edit}},
						},
					})
				case "reminder":
					advance.Label = edit.Label
					_, err = reminders.Update(linked.ID, ctx.contactID, ctx.vaultID, advance)
				}
				if err != nil {
					t.Fatal(err)
				}
				var saved models.ContactReminder
				if err := ctx.db.First(&saved, linked.ID).Error; err != nil || saved.Label != edit.Label || saved.ImportantDateID == nil || *saved.ImportantDateID != date.ID {
					t.Fatalf("linked reminder after rename: %+v, %v", saved, err)
				}
				if editor == "reminder" {
					assertOptionalInt(t, "projected reminder year", saved.Year, new(2026))
					assertOptionalInt(t, "projected reminder month", saved.Month, new(9))
					assertOptionalInt(t, "projected reminder day", saved.Day, new(24))
				} else {
					var stored models.ContactImportantDate
					if err := ctx.db.First(&stored, date.ID).Error; err != nil || !stored.RemindMe || stored.Label != edit.Label {
						t.Fatalf("important date after rename: %+v, %v", stored, err)
					}
					assertOptionalInt(t, "projected year", stored.Year, new(2026))
					assertOptionalInt(t, "projected month", stored.Month, new(9))
					assertOptionalInt(t, "projected day", stored.Day, new(25))
					assertOptionalInt(t, "source year", stored.OriginalYear, req.OriginalYear)
					assertOptionalInt(t, "source month", stored.OriginalMonth, req.OriginalMonth)
					assertOptionalInt(t, "source day", stored.OriginalDay, req.OriginalDay)
					var current models.ContactReminderStart
					if err := ctx.db.First(&current, start.ID).Error; err != nil || current != start {
						t.Errorf("recipient start changed from %+v to %+v: %v", start, current, err)
					}
				}
				if after := onlyPendingReminder(t, ctx, linked.ID); after.ID != before.ID || !after.ScheduledAt.Equal(due) {
					t.Errorf("rename moved pending delivery %d at %v to %d at %v", before.ID, due, after.ID, after.ScheduledAt)
				}
				assertOptionalInt(t, "reminder source year", saved.OriginalYear, advance.OriginalYear)
				assertOptionalInt(t, "reminder source month", saved.OriginalMonth, new(8))
				assertOptionalInt(t, "reminder source day", saved.OriginalDay, new(14))
				mailer := &mockMailer{}
				scheduler := NewReminderSchedulerService(ctx.db, mailer, nil)
				for _, scan := range []time.Time{due, due.AddDate(0, 0, 1)} {
					time.Sleep(scan.Sub(time.Now()))
					scheduler.ProcessDueReminders()
					if len(mailer.calls) != 1 {
						t.Errorf("sent %d reminders by %v, want one", len(mailer.calls), scan)
					}
				}
			})
		})
	}
}

func TestImportantDateListLunarSourcePrecision(t *testing.T) {
	ctx := setupImportantDateTest(t)
	for _, tc := range []struct {
		label, precision string
		month, day       *int
	}{
		{"missing projection and precision", "", nil, nil},
		{"missing projected year", "full", new(9), new(25)},
	} {
		date := models.ContactImportantDate{
			ContactID: ctx.contactID, Label: tc.label, CalendarType: "lunar",
			OriginalYear: new(2026), OriginalMonth: new(8), OriginalDay: new(15),
			DatePrecision: tc.precision, Month: tc.month, Day: tc.day,
		}
		if err := ctx.db.Create(&date).Error; err != nil {
			t.Fatal(err)
		}
	}
	dates, err := ctx.svc.List(ctx.contactID, ctx.vaultID)
	if err != nil || len(dates) != 2 {
		t.Fatalf("list lunar dates: %+v, %v", dates, err)
	}
	for _, date := range dates {
		if date.DatePrecision != "full" || date.Year != nil {
			t.Errorf("%s: lunar year requires full precision without inventing a Gregorian year, got %q, %v", date.Label, date.DatePrecision, date.Year)
		}
		assertOptionalInt(t, "source year", date.OriginalYear, new(2026))
	}
}

func TestImportantDateAgeRequiresValidBirthday(t *testing.T) {
	ctx := setupImportantDateTest(t)
	var kind models.ContactImportantDateType
	if err := ctx.db.Where("vault_id = ? AND internal_type = ?", ctx.vaultID, "birthdate").First(&kind).Error; err != nil {
		t.Fatal(err)
	}
	contacts := NewContactService(ctx.db)
	// Hold the instant fixed across the host's year boundary. The test
	// viewer is in UTC, even when the host is already in January.
	instant := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	thisYear := instant.Year()
	if err := ctx.db.Model(&models.User{}).Where("id = ?", ctx.userID).Update("timezone", "UTC").Error; err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                  string
		year, month, day, age *int
		band                  string
	}{
		{"zero_year", new(0), new(1), new(1), nil, ""},
		{"out_of_range_month", new(1980), new(13), nil, nil, ""},
		{"invalid_day", new(1999), new(4), new(31), nil, ""},
		{"invalid_leap_day", new(1999), new(2), new(29), nil, ""},
		{"unknown_year", nil, new(2), new(29), nil, ""},
		{"first_year", new(1), new(1), new(1), new(thisYear - 1), "65_plus"},
		{"newborn", new(thisYear), new(1), new(1), new(0), "0_17"},
		{"year", new(thisYear - 30), nil, nil, nil, "25_34"},
		{"month", new(thisYear - 30), new(7), nil, nil, "25_34"},
	} {
		check := func(t *testing.T) {
			d := models.ContactImportantDate{ContactID: ctx.contactID, Label: "Birthday", ContactImportantDateTypeID: &kind.ID, Year: tc.year, Month: tc.month, Day: tc.day, IsYearUnknown: tc.year == nil}
			if err := ctx.db.Create(&d).Error; err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := ctx.db.Unscoped().Delete(&d).Error; err != nil {
					t.Error(err)
				}
			})
			detail, err := contacts.GetContact(ctx.contactID, ctx.userID, ctx.vaultID)
			if err != nil {
				t.Fatal(err)
			}
			list, _, err := contacts.ListContacts(ctx.vaultID, ctx.userID, 1, 20, "", "first_name", "")
			if err != nil || len(list) != 1 {
				t.Fatalf("contacts: %v, %v", list, err)
			}
			for view, c := range map[string]*dto.ContactResponse{"detail": detail, "list": &list[0]} {
				if c.Birthdate == nil || c.Birthdate.ID != d.ID {
					t.Fatalf("%s lost birthday: %+v", view, c.Birthdate)
				}
				if tc.age == nil && c.Age != nil {
					t.Errorf("%s inferred age %d from incomplete or invalid birthday", view, *c.Age)
				} else {
					assertOptionalInt(t, view+" age", c.Age, tc.age)
				}
			}
			report, err := NewReportService(ctx.db).DemographicsReport(ctx.vaultID, ctx.userID, "en")
			if err != nil || report.TotalContacts != 1 {
				t.Fatalf("report: %+v, %v", report, err)
			}
			for _, a := range report.Dimensions {
				if a.Key != "age" {
					continue
				}
				if tc.band == "" {
					if a.Known != 0 || a.Unset != 1 || len(a.Buckets) != 0 {
						t.Errorf("expected unknown age: %+v", a)
					}
				} else if a.Known != 1 || a.Unset != 0 || len(a.Buckets) != 1 || a.Buckets[0].Value != tc.band || a.Buckets[0].Count != 1 {
					t.Errorf("expected age band %s: %+v", tc.band, a)
				}
				return
			}
			t.Error("report missing age dimension")
		}
		t.Run(tc.name, func(t *testing.T) {
			atReminderTime(t, instant.Format("2006-01-02 15:04"), check)
		})
	}
}

func TestLegacyLunarBirthdaySource(t *testing.T) {
	ctx := setupImportantDateTest(t)
	var kind models.ContactImportantDateType
	if err := ctx.db.Where("vault_id = ? AND internal_type = ?", ctx.vaultID, "birthdate").First(&kind).Error; err != nil {
		t.Fatal(err)
	}
	contacts := NewContactService(ctx.db)
	for _, tc := range []struct {
		name       string
		sourceYear *int
	}{
		{"reference_year", nil},
		{"known_year", new(2000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Older converters clamped lunar day 31 to the end of the month.
			d := models.ContactImportantDate{
				ContactID: ctx.contactID, Label: "Birthday", ContactImportantDateTypeID: &kind.ID,
				CalendarType: "lunar", DatePrecision: "full", OriginalYear: tc.sourceYear,
				OriginalMonth: new(1), OriginalDay: new(31), Year: new(2000), Month: new(3), Day: new(5),
			}
			if err := ctx.db.Create(&d).Error; err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := ctx.db.Unscoped().Delete(&d).Error; err != nil {
					t.Error(err)
				}
			})
			detail, err := contacts.GetContact(ctx.contactID, ctx.userID, ctx.vaultID)
			if err != nil {
				t.Fatal(err)
			}
			list, _, err := contacts.ListContacts(ctx.vaultID, ctx.userID, 1, 20, "", "first_name", "")
			if err != nil || len(list) != 1 {
				t.Fatalf("contacts: %+v %v", list, err)
			}
			for view, c := range map[string]*dto.ContactResponse{"detail": detail, "list": &list[0]} {
				if c.Age != nil {
					t.Errorf("%s computed age %d from invalid lunar source", view, *c.Age)
				}
				if c.Birthdate == nil || c.Birthdate.ID != d.ID {
					t.Fatalf("%s lost the birthday", view)
				}
				b := c.Birthdate
				assertOptionalInt(t, view+" source day", b.OriginalDay, d.OriginalDay)
				assertOptionalInt(t, view+" source month", b.OriginalMonth, d.OriginalMonth)
				assertOptionalInt(t, view+" source year", b.OriginalYear, tc.sourceYear)
				if tc.sourceYear == nil && (b.Year != nil || b.DatePrecision != "month_day") {
					t.Errorf("%s inferred a year from an invalid yearless source: %+v", view, b)
				}
			}
			dimension, err := NewReportService(ctx.db).ageDimension(calendarContactIDs(ctx.db, ctx.vaultID).Where("id = ?", ctx.contactID), 1, time.Now())
			if err != nil || dimension.Known != 0 || dimension.Unset != 1 || len(dimension.Buckets) != 0 {
				t.Errorf("unexpected age band: %+v %v", dimension, err)
			}
			edit := dto.UpdateImportantDateRequest{
				Label: d.Label, ContactImportantDateTypeID: &kind.ID, CalendarType: "lunar",
				DatePrecision: "month_day", OriginalMonth: d.OriginalMonth, OriginalDay: d.OriginalDay,
			}
			if _, err := ctx.svc.Update(d.ID, ctx.contactID, ctx.vaultID, edit); !errors.Is(err, ErrImportantDateInvalidPrecision) {
				t.Fatalf("invalid source accepted: %v", err)
			}
			edit.OriginalDay = new(30)
			saved, err := ctx.svc.Update(d.ID, ctx.contactID, ctx.vaultID, edit)
			if err != nil || saved.Year != nil || saved.DatePrecision != "month_day" {
				t.Fatalf("correction: %+v %v", saved, err)
			}
			assertOptionalInt(t, "corrected lunar day", saved.OriginalDay, new(30))
		})
	}
}

func TestUpdateContactKeepsUnconvertibleLunarBirthday(t *testing.T) {
	ctx := setupImportantDateTest(t)
	var kind models.ContactImportantDateType
	if err := ctx.db.Where("vault_id = ? AND internal_type = ?", ctx.vaultID, "birthdate").First(&kind).Error; err != nil {
		t.Fatal(err)
	}
	d := models.ContactImportantDate{
		ContactID: ctx.contactID, Label: "Birthday", ContactImportantDateTypeID: &kind.ID,
		CalendarType: "lunar", DatePrecision: "full", OriginalMonth: new(9), OriginalDay: new(14),
		Year: new(1582), Month: new(10), Day: new(10),
	}
	if err := ctx.db.Create(&d).Error; err != nil {
		t.Fatal(err)
	}
	contacts := NewContactService(ctx.db)
	if _, err := contacts.UpdateContact(ctx.contactID, ctx.vaultID, ctx.userID, dto.UpdateContactRequest{
		FirstName: "Renamed", ImportantDateChanges: &dto.ImportantDateChangesRequest{},
	}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := contacts.GetContact(ctx.contactID, ctx.userID, ctx.vaultID)
	if err != nil || reloaded.FirstName != "Renamed" || len(reloaded.ImportantDates) != 1 {
		t.Fatalf("reloaded contact: %+v %v", reloaded, err)
	}
	b := reloaded.Birthdate
	if b == nil || b.ID != d.ID || b.CalendarType != "lunar" || b.DatePrecision != "full" || b.OriginalYear != nil {
		t.Fatalf("unexpected birthday: %+v", b)
	}
	assertOptionalInt(t, "year", b.Year, d.Year)
	assertOptionalInt(t, "month", b.Month, d.Month)
	assertOptionalInt(t, "day", b.Day, d.Day)
	assertOptionalInt(t, "lunar month", b.OriginalMonth, d.OriginalMonth)
	assertOptionalInt(t, "lunar day", b.OriginalDay, d.OriginalDay)
}
