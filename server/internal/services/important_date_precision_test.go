package services

import (
	"errors"
	"testing"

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
	for _, originalYear := range []*int{nil, new(2000)} {
		d := models.ContactImportantDate{ContactID: ctx.contactID, Label: "Mid-Autumn", CalendarType: "lunar", DatePrecision: "full", Year: new(2000), Month: new(9), Day: new(12), OriginalYear: originalYear, OriginalMonth: new(8), OriginalDay: new(15)}
		if err := ctx.db.Create(&d).Error; err != nil {
			t.Fatal(err)
		}
	}
	dates, err := ctx.svc.List(ctx.contactID, ctx.vaultID)
	if err != nil || len(dates) != 2 {
		t.Fatalf("dates: %+v %v", dates, err)
	}
	report, err := NewReportService(ctx.db).ImportantDatesReport(ctx.vaultID, ctx.userID)
	if err != nil || len(report) != 2 {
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
	dimension, err := NewReportService(ctx.db).ageDimension([]string{ctx.contactID}, 1)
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
