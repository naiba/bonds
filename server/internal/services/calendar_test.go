package services

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

func setupCalendarTest(t *testing.T) (*CalendarService, string, string, string) {
	t.Helper()
	db := testutil.SetupTestDB(t)
	cfg := testutil.TestJWTConfig()
	authSvc := NewAuthService(db, cfg)
	vaultSvc := NewVaultService(db)

	resp, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "Test",
		LastName:  "User",
		Email:     "calendar-test@example.com",
		Password:  "password123",
	}, "en")
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	vault, err := vaultSvc.CreateVault(resp.User.AccountID, resp.User.ID, dto.CreateVaultRequest{Name: "Test Vault"}, "en")
	if err != nil {
		t.Fatalf("CreateVault failed: %v", err)
	}

	contactSvc := NewContactService(db)
	contact, err := contactSvc.CreateContact(vault.ID, resp.User.ID, dto.CreateContactRequest{FirstName: "John"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	return NewCalendarService(db), vault.ID, resp.User.ID, contact.ID
}

func TestCalendarEmpty(t *testing.T) {
	svc, vaultID, userID, _ := setupCalendarTest(t)

	cal, err := svc.GetCalendar(vaultID, userID, 1, 2025, "en")
	if err != nil {
		t.Fatalf("GetCalendar failed: %v", err)
	}
	if len(cal.ImportantDates) != 0 {
		t.Errorf("Expected 0 important dates, got %d", len(cal.ImportantDates))
	}
	if len(cal.Reminders) != 0 {
		t.Errorf("Expected 0 reminders, got %d", len(cal.Reminders))
	}
}

func TestCalendarWithDates(t *testing.T) {
	db := testutil.SetupTestDB(t)
	cfg := testutil.TestJWTConfig()
	authSvc := NewAuthService(db, cfg)
	vaultSvc := NewVaultService(db)

	resp, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "Test",
		LastName:  "User",
		Email:     "calendar-dates@example.com",
		Password:  "password123",
	}, "en")
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	vault, err := vaultSvc.CreateVault(resp.User.AccountID, resp.User.ID, dto.CreateVaultRequest{Name: "Test Vault"}, "en")
	if err != nil {
		t.Fatalf("CreateVault failed: %v", err)
	}

	contactSvc := NewContactService(db)
	contact, err := contactSvc.CreateContact(vault.ID, resp.User.ID, dto.CreateContactRequest{FirstName: "Jane"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	day := 15
	month := 3
	year := 2025
	importantDate := &models.ContactImportantDate{
		ContactID: contact.ID,
		Label:     "Birthday",
		Day:       &day,
		Month:     &month,
		Year:      &year,
	}
	if err := db.Create(importantDate).Error; err != nil {
		t.Fatalf("Create important date failed: %v", err)
	}

	reminder := &models.ContactReminder{
		ContactID: contact.ID,
		Label:     "Call Jane",
		Year:      &year,
		Day:       &day,
		Month:     &month,
		Type:      "one_time",
	}
	if err := db.Create(reminder).Error; err != nil {
		t.Fatalf("Create reminder failed: %v", err)
	}

	svc := NewCalendarService(db)
	cal, err := svc.GetCalendar(vault.ID, resp.User.ID, 3, 2025, "en")
	if err != nil {
		t.Fatalf("GetCalendar failed: %v", err)
	}
	if len(cal.ImportantDates) != 1 {
		t.Errorf("Expected 1 important date, got %d", len(cal.ImportantDates))
	}
	if len(cal.ImportantDates) > 0 && cal.ImportantDates[0].Label != "Birthday" {
		t.Errorf("Expected label 'Birthday', got '%s'", cal.ImportantDates[0].Label)
	}
	if len(cal.ImportantDates) > 0 && cal.ImportantDates[0].ContactName != "Jane" {
		t.Errorf("Expected contact_name 'Jane', got '%s'", cal.ImportantDates[0].ContactName)
	}
	if len(cal.Reminders) != 1 {
		t.Errorf("Expected 1 reminder, got %d", len(cal.Reminders))
	}
	if len(cal.Reminders) > 0 && cal.Reminders[0].Label != "Call Jane" {
		t.Errorf("Expected label 'Call Jane', got '%s'", cal.Reminders[0].Label)
	}
	if len(cal.Reminders) > 0 && cal.Reminders[0].ContactName != "Jane" {
		t.Errorf("Expected contact_name 'Jane', got '%s'", cal.Reminders[0].ContactName)
	}
}

func TestCalendarWithLunarDates(t *testing.T) {
	db := testutil.SetupTestDB(t)
	cfg := testutil.TestJWTConfig()
	authSvc := NewAuthService(db, cfg)
	vaultSvc := NewVaultService(db)

	resp, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "Test",
		LastName:  "User",
		Email:     "calendar-lunar@example.com",
		Password:  "password123",
	}, "en")
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	vault, err := vaultSvc.CreateVault(resp.User.AccountID, resp.User.ID, dto.CreateVaultRequest{Name: "Test Vault"}, "en")
	if err != nil {
		t.Fatalf("CreateVault failed: %v", err)
	}

	contactSvc := NewContactService(db)
	contact, err := contactSvc.CreateContact(vault.ID, resp.User.ID, dto.CreateContactRequest{FirstName: "Lunar"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	// Lunar 正月十五 2025 → Gregorian Feb 12, 2025
	calType := "lunar"
	origDay := 15
	origMonth := 1
	origYear := 2025
	gregDay := 12
	gregMonth := 2
	gregYear := 2025

	importantDate := &models.ContactImportantDate{
		ContactID:     contact.ID,
		Label:         "Lunar Birthday",
		Day:           &gregDay,
		Month:         &gregMonth,
		Year:          &gregYear,
		CalendarType:  calType,
		OriginalDay:   &origDay,
		OriginalMonth: &origMonth,
		OriginalYear:  &origYear,
	}
	if err := db.Create(importantDate).Error; err != nil {
		t.Fatalf("Create important date failed: %v", err)
	}

	reminder := &models.ContactReminder{
		ContactID:     contact.ID,
		Label:         "Lunar Reminder",
		Day:           &gregDay,
		Month:         &gregMonth,
		Year:          &gregYear,
		CalendarType:  calType,
		OriginalDay:   &origDay,
		OriginalMonth: &origMonth,
		OriginalYear:  &origYear,
		Type:          "one_time",
	}
	if err := db.Create(reminder).Error; err != nil {
		t.Fatalf("Create reminder failed: %v", err)
	}

	svc := NewCalendarService(db)
	cal, err := svc.GetCalendar(vault.ID, resp.User.ID, 2, 2025, "en")
	if err != nil {
		t.Fatalf("GetCalendar failed: %v", err)
	}

	// Assert important date lunar fields
	if len(cal.ImportantDates) != 1 {
		t.Fatalf("Expected 1 important date, got %d", len(cal.ImportantDates))
	}
	d := cal.ImportantDates[0]
	if d.ContactName != "Lunar" {
		t.Errorf("Expected contact_name 'Lunar', got '%s'", d.ContactName)
	}
	if d.Label != "Lunar Birthday" {
		t.Errorf("Expected label 'Lunar Birthday', got '%s'", d.Label)
	}
	if d.CalendarType != "lunar" {
		t.Errorf("Expected CalendarType 'lunar', got '%s'", d.CalendarType)
	}
	if d.OriginalDay == nil || *d.OriginalDay != 15 {
		t.Errorf("Expected OriginalDay 15, got %v", d.OriginalDay)
	}
	if d.OriginalMonth == nil || *d.OriginalMonth != 1 {
		t.Errorf("Expected OriginalMonth 1, got %v", d.OriginalMonth)
	}
	if d.OriginalYear == nil || *d.OriginalYear != 2025 {
		t.Errorf("Expected OriginalYear 2025, got %v", d.OriginalYear)
	}
	if d.Day == nil || *d.Day != 12 {
		t.Errorf("Expected gregorian Day 12, got %v", d.Day)
	}
	if d.Month == nil || *d.Month != 2 {
		t.Errorf("Expected gregorian Month 2, got %v", d.Month)
	}

	// Assert reminder lunar fields
	if len(cal.Reminders) != 1 {
		t.Fatalf("Expected 1 reminder, got %d", len(cal.Reminders))
	}
	r := cal.Reminders[0]
	if r.Label != "Lunar Reminder" {
		t.Errorf("Expected label 'Lunar Reminder', got '%s'", r.Label)
	}
	if r.CalendarType != "lunar" {
		t.Errorf("Expected CalendarType 'lunar', got '%s'", r.CalendarType)
	}
	if r.OriginalDay == nil || *r.OriginalDay != 15 {
		t.Errorf("Expected OriginalDay 15, got %v", r.OriginalDay)
	}
	if r.OriginalMonth == nil || *r.OriginalMonth != 1 {
		t.Errorf("Expected OriginalMonth 1, got %v", r.OriginalMonth)
	}
	if r.OriginalYear == nil || *r.OriginalYear != 2025 {
		t.Errorf("Expected OriginalYear 2025, got %v", r.OriginalYear)
	}
	if r.Day == nil || *r.Day != 12 {
		t.Errorf("Expected gregorian Day 12, got %v", r.Day)
	}
	if r.Month == nil || *r.Month != 2 {
		t.Errorf("Expected gregorian Month 2, got %v", r.Month)
	}
}

func TestCalendarProjectsYearlessLunarDatesForRequestedYear(t *testing.T) {
	svc, vaultID, userID, contactID := setupCalendarTest(t)

	storedDay, storedMonth := 19, 2 // Canonical 2000 projection; not the requested-year occurrence.
	originalDay, originalMonth := 15, 1
	if err := svc.db.Create(&models.ContactImportantDate{
		ContactID:     contactID,
		Label:         "Yearless lunar date",
		DatePrecision: importantDatePrecisionMonthDay,
		Day:           &storedDay,
		Month:         &storedMonth,
		CalendarType:  "lunar",
		OriginalDay:   &originalDay,
		OriginalMonth: &originalMonth,
	}).Error; err != nil {
		t.Fatalf("Create important date failed: %v", err)
	}
	if err := svc.db.Create(&models.ContactReminder{
		ContactID:     contactID,
		Label:         "Yearless lunar reminder",
		Day:           &storedDay,
		Month:         &storedMonth,
		CalendarType:  "lunar",
		OriginalDay:   &originalDay,
		OriginalMonth: &originalMonth,
		Type:          "recurring_year",
	}).Error; err != nil {
		t.Fatalf("Create reminder failed: %v", err)
	}

	calendar2026, err := svc.GetCalendar(vaultID, userID, 3, 2026, "en")
	if err != nil {
		t.Fatalf("GetCalendar 2026 failed: %v", err)
	}
	if len(calendar2026.ImportantDates) != 1 || calendar2026.ImportantDates[0].Day == nil || *calendar2026.ImportantDates[0].Day != 3 {
		t.Fatalf("Expected lunar 1/15 on 2026-03-03, got %+v", calendar2026.ImportantDates)
	}
	if len(calendar2026.Reminders) != 1 || calendar2026.Reminders[0].Day == nil || *calendar2026.Reminders[0].Day != 3 {
		t.Fatalf("Expected recurring lunar reminder on 2026-03-03, got %+v", calendar2026.Reminders)
	}

	wrongMonth2026, err := svc.GetCalendar(vaultID, userID, 2, 2026, "en")
	if err != nil {
		t.Fatalf("GetCalendar wrong month failed: %v", err)
	}
	if len(wrongMonth2026.ImportantDates) != 0 || len(wrongMonth2026.Reminders) != 0 {
		t.Fatalf("Expected canonical projection month to be ignored in 2026, got dates=%d reminders=%d", len(wrongMonth2026.ImportantDates), len(wrongMonth2026.Reminders))
	}

	calendar2027, err := svc.GetCalendar(vaultID, userID, 2, 2027, "en")
	if err != nil {
		t.Fatalf("GetCalendar 2027 failed: %v", err)
	}
	if len(calendar2027.ImportantDates) != 1 || calendar2027.ImportantDates[0].Day == nil || *calendar2027.ImportantDates[0].Day != 20 {
		t.Fatalf("Expected lunar 1/15 on 2027-02-20, got %+v", calendar2027.ImportantDates)
	}
	if len(calendar2027.Reminders) != 1 || calendar2027.Reminders[0].Day == nil || *calendar2027.Reminders[0].Day != 20 {
		t.Fatalf("Expected recurring lunar reminder on 2027-02-20, got %+v", calendar2027.Reminders)
	}
}

func TestCalendarDayFiltersOneTimeRemindersByYear(t *testing.T) {
	svc, vaultID, userID, contactID := setupCalendarTest(t)
	day, month, year := 15, 3, 2025
	if err := svc.db.Create(&models.ContactReminder{
		ContactID: contactID,
		Label:     "Only in 2025",
		Day:       &day,
		Month:     &month,
		Year:      &year,
		Type:      "one_time",
	}).Error; err != nil {
		t.Fatalf("Create reminder failed: %v", err)
	}

	wrongYear, err := svc.GetCalendarDay(vaultID, userID, 2026, month, day, "en")
	if err != nil {
		t.Fatalf("GetCalendarDay wrong year failed: %v", err)
	}
	if len(wrongYear.Reminders) != 0 {
		t.Fatalf("Expected no one-time reminders in 2026, got %+v", wrongYear.Reminders)
	}

	matchingYear, err := svc.GetCalendarDay(vaultID, userID, year, month, day, "en")
	if err != nil {
		t.Fatalf("GetCalendarDay matching year failed: %v", err)
	}
	if len(matchingYear.Reminders) != 1 {
		t.Fatalf("Expected one reminder in 2025, got %+v", matchingYear.Reminders)
	}
}

func TestCalendarUsesVaultNameOrderOverride(t *testing.T) {
	db := testutil.SetupTestDB(t)
	cfg := testutil.TestJWTConfig()
	authSvc := NewAuthService(db, cfg)
	vaultSvc := NewVaultService(db)

	resp, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "Test",
		LastName:  "User",
		Email:     "calendar-name-order@example.com",
		Password:  "password123",
	}, "en")
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	vault, err := vaultSvc.CreateVault(resp.User.AccountID, resp.User.ID, dto.CreateVaultRequest{Name: "Name Order Vault"}, "en")
	if err != nil {
		t.Fatalf("CreateVault failed: %v", err)
	}

	override := "%last_name%, %first_name% {nickname? (%nickname%)}"
	if err := db.Model(&models.User{}).Where("id = ?", resp.User.ID).Update("name_order", override).Error; err != nil {
		t.Fatalf("update user name order failed: %v", err)
	}

	contactSvc := NewContactService(db)
	contact, err := contactSvc.CreateContact(vault.ID, resp.User.ID, dto.CreateContactRequest{
		FirstName: "Jane",
		LastName:  "Doe",
		Nickname:  "JD",
	})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	day := 15
	month := 3
	year := 2025
	if err := db.Create(&models.ContactImportantDate{
		ContactID: contact.ID,
		Label:     "Birthday",
		Day:       &day,
		Month:     &month,
		Year:      &year,
	}).Error; err != nil {
		t.Fatalf("Create important date failed: %v", err)
	}
	if err := db.Create(&models.ContactReminder{
		ContactID: contact.ID,
		Label:     "Call Jane",
		Year:      &year,
		Day:       &day,
		Month:     &month,
		Type:      "one_time",
	}).Error; err != nil {
		t.Fatalf("Create reminder failed: %v", err)
	}

	svc := NewCalendarService(db)
	cal, err := svc.GetCalendar(vault.ID, resp.User.ID, 3, 2025, "en")
	if err != nil {
		t.Fatalf("GetCalendar failed: %v", err)
	}
	if len(cal.ImportantDates) != 1 {
		t.Fatalf("Expected 1 important date, got %d", len(cal.ImportantDates))
	}
	if cal.ImportantDates[0].ContactName != "Doe, Jane (JD)" {
		t.Errorf("Expected important date contact_name to use vault name_order override, got %q", cal.ImportantDates[0].ContactName)
	}
	if len(cal.Reminders) != 1 {
		t.Fatalf("Expected 1 reminder, got %d", len(cal.Reminders))
	}
	if cal.Reminders[0].ContactName != "Doe, Jane (JD)" {
		t.Errorf("Expected reminder contact_name to use vault name_order override, got %q", cal.Reminders[0].ContactName)
	}
}

func TestParseIntParam(t *testing.T) {
	if v := ParseIntParam("", 5); v != 5 {
		t.Errorf("Expected default 5 for empty string, got %d", v)
	}
	if v := ParseIntParam("abc", 10); v != 10 {
		t.Errorf("Expected default 10 for invalid string, got %d", v)
	}
	if v := ParseIntParam("42", 0); v != 42 {
		t.Errorf("Expected 42, got %d", v)
	}
}

func TestCalendarInvalidMonth(t *testing.T) {
	svc, vault, user, _ := setupCalendarTest(t)
	for _, month := range []int{-1, 0, 13} {
		if month != 0 {
			if view, err := svc.GetCalendar(vault, user, month, 2027, "en"); err != ErrInvalidCalendarMonth || view != nil {
				t.Errorf("calendar accepted month %d", month)
			}
		}
		if view, err := svc.GetCalendarMonth(vault, user, 2027, month, "en"); err != ErrInvalidCalendarMonth || view != nil {
			t.Errorf("month view accepted month %d", month)
		}
		if view, err := svc.GetCalendarDay(vault, user, 2027, month, 1, "en"); err != ErrInvalidCalendarMonth || view != nil {
			t.Errorf("day view accepted month %d", month)
		}
	}
}

func TestCalendarInvalidYear(t *testing.T) {
	svc, vault, user, _ := setupCalendarTest(t)
	for _, year := range []int{-1, 0, 10000} {
		if year != 0 {
			if view, err := svc.GetCalendar(vault, user, 0, year, "en"); err != ErrInvalidCalendarYear || view != nil {
				t.Errorf("calendar year %d: expected invalid year, got %+v, %v", year, view, err)
			}
		}
		if view, err := svc.GetCalendarMonth(vault, user, year, 1, "en"); err != ErrInvalidCalendarYear || view != nil {
			t.Errorf("month view year %d: expected invalid year, got %+v, %v", year, view, err)
		}
		if view, err := svc.GetCalendarDay(vault, user, year, 1, 1, "en"); err != ErrInvalidCalendarYear || view != nil {
			t.Errorf("day view year %d: expected invalid year, got %+v, %v", year, view, err)
		}
	}
}

func TestCalendarValidatesAnniversarySourceBeforeProjection(t *testing.T) {
	svc, vault, user, contact := setupCalendarTest(t)
	for _, d := range []models.ContactImportantDate{
		{Label: "InvalidApril", Year: new(1999), Month: new(4), Day: new(31)},
		{Label: "InvalidLeap", Year: new(1999), Month: new(2), Day: new(29)},
		{Label: "InvalidYear", Year: new(0), Month: new(4), Day: new(1)},
		{Label: "Leap", Year: new(2000), Month: new(2), Day: new(29)},
		{Label: "Yearless", Month: new(2), Day: new(29)},
	} {
		d.ContactID = contact
		if err := svc.db.Create(&d).Error; err != nil {
			t.Fatal(err)
		}
		r := models.ContactReminder{ContactID: contact, ImportantDateID: &d.ID, Label: d.Label + "Reminder", Type: "recurring_year", Year: d.Year, Month: d.Month, Day: d.Day}
		if err := svc.db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, year := range []int{2027, 2028} {
		day := 28
		if year == 2028 {
			day = 29
		}
		annual, err := svc.GetCalendar(vault, user, 0, year, "en")
		if err != nil || len(annual.ImportantDates) != 2 || len(annual.Reminders) != 2 {
			t.Errorf("%d annual: %+v, %v", year, annual, err)
		}
		april, err := svc.GetCalendarMonth(vault, user, year, 4, "en")
		if err != nil || len(april.ImportantDates) != 0 || len(april.Reminders) != 0 {
			t.Errorf("%d April: %+v, %v", year, april, err)
		}
		leap, err := svc.GetCalendarDay(vault, user, year, 2, day, "en")
		if err != nil || len(leap.ImportantDates) != 2 || len(leap.Reminders) != 2 {
			t.Errorf("%d February %d: %+v, %v", year, day, leap, err)
			continue
		}
		for _, date := range leap.ImportantDates {
			if date.Label != "Leap" && date.Label != "Yearless" {
				t.Errorf("projected %q on February %d", date.Label, day)
			}
		}
		for _, reminder := range leap.Reminders {
			if reminder.Label != "LeapReminder" && reminder.Label != "YearlessReminder" {
				t.Errorf("projected %q on February %d", reminder.Label, day)
			}
		}
	}
	ics, err := NewCalendarICSService(svc.db).ExportVault(vault, user)
	if err != nil || strings.Contains(string(ics), "Invalid") || strings.Count(string(ics), "BEGIN:VEVENT") != 4 {
		t.Errorf("export: %s, %v", ics, err)
	}
	defs, err := svc.GetCalendar(vault, user, 0, 0, "en")
	if err != nil || len(defs.ImportantDates) != 5 {
		t.Fatalf("definitions: %+v, %v", defs, err)
	}
	for _, d := range defs.ImportantDates {
		if d.Label == "InvalidApril" && d.Day != nil && *d.Day == 31 {
			return
		}
	}
	t.Fatal("lost original April 31 definition")
}

// The definitions endpoint can be used to edit a reminder. Returning the
// clamped first occurrence changes the monthly anchor on a round trip.
func TestCalendarLeapReminderDefinitions(t *testing.T) {
	for _, kind := range []string{"one_time", "recurring_week", "recurring_month", "recurring_year"} {
		t.Run(kind, func(t *testing.T) {
			c := setupImportantDateTest(t)
			atReminderTime(t, "2025-01-10 10:00", func(t *testing.T) {
				date, err := c.svc.Create(c.contactID, c.vaultID, dto.CreateImportantDateRequest{Label: "Leap day", DatePrecision: "month_day", CalendarType: "gregorian", Month: new(2), Day: new(29), RemindMe: new(true)})
				if err != nil {
					t.Fatal(err)
				}
				var linked models.ContactReminder
				if err := c.db.First(&linked, "important_date_id = ?", date.ID).Error; err != nil {
					t.Fatal(err)
				}
				save := func(y, m, d *int) {
					t.Helper()
					_, err := NewReminderService(c.db).Update(linked.ID, c.contactID, c.vaultID, dto.UpdateReminderRequest{Label: linked.Label, Type: kind, CalendarType: "gregorian", Year: y, Month: m, Day: d})
					if err != nil {
						t.Fatal(err)
					}
				}
				save(nil, new(2), new(29))
				read := func(month, year int) dto.CalendarReminderItem {
					t.Helper()
					list, err := NewCalendarService(c.db).GetCalendar(c.vaultID, c.userID, month, year, "en")
					if err != nil || len(list.Reminders) != 1 || list.Reminders[0].ID != linked.ID {
						t.Fatalf("calendar %d/%d: %+v %v", year, month, list, err)
					}
					return list.Reminders[0]
				}
				for _, month := range []int{0, 2} {
					def := read(month, 0)
					if def.Year != nil || def.Month == nil || *def.Month != 2 || def.Day == nil || *def.Day != 29 {
						t.Errorf("expected --02-29 definition, got %+v", def)
					}
					if month == 2 {
						save(def.Year, def.Month, def.Day)
					}
				}
				if feb := read(2, 2025); feb.Day == nil || *feb.Day != 28 {
					t.Errorf("non-leap occurrence %+v", feb)
				}
				if got := onlyPendingReminder(t, c, linked.ID); ptrToStr(got.StartDate) != "2025-02-28" {
					t.Errorf("pending %+v", got)
				}
				if kind == "recurring_month" && *read(3, 2025).Day != 29 {
					t.Error("monthly reminder lost day 29 after saving the definition")
				}
			})
		})
	}
}

func TestCalendarImportedReminderDefinitions(t *testing.T) {
	for _, source := range []string{"unknown", "2027-01-01"} {
		t.Run(source, func(t *testing.T) {
			cal, vault, user, _ := setupCalendarTest(t)
			data := strings.Replace(string(monicaScheduledReminderFixture), "2027-01-01", source, 1)
			result, err := NewMonicaImportService(cal.db, "").Import(vault, user, []byte(data))
			if err != nil || result.ImportedReminders != 1 || len(result.Errors) != 0 {
				t.Fatalf("import: %+v %v", result, err)
			}
			var row models.ContactReminder
			if err := cal.db.First(&row).Error; err != nil {
				t.Fatal(err)
			}
			for _, query := range []struct{ month, year int }{{}, {1, 0}, {2, 0}, {0, 2027}, {1, 2027}} {
				got, err := cal.GetCalendar(vault, user, query.month, query.year, "en")
				if err != nil {
					t.Fatal(err)
				}
				undated := source == "unknown"
				want := 1
				if query.month == 2 || undated && (query.month != 0 || query.year != 0) {
					want = 0
				}
				if len(got.Reminders) != want || len(got.ImportantDates) != 0 {
					t.Fatalf("query %+v got %+v, want %d reminders", query, got, want)
				}
				if want == 0 {
					continue
				}
				r := got.Reminders[0]
				if r.ID != row.ID || r.ContactID != row.ContactID || r.Label != "Call annually" || r.Type != "recurring_year" {
					t.Fatalf("wrong definition: %+v", r)
				}
				if undated && (r.Year != nil || r.Month != nil || r.Day != nil) ||
					!undated && (r.Year == nil || *r.Year != 2027 || r.Month == nil || *r.Month != 1 || r.Day == nil || *r.Day != 1) {
					t.Fatalf("incorrect date: %+v", r)
				}
			}
		})
	}
}

func TestCalendarDefinitionScheduleReads(t *testing.T) {
	svc, vaultID, userID, contactID := setupCalendarTest(t)
	reminder := models.ContactReminder{
		ContactID: contactID, Label: "Visit", Type: "one_time",
		Year: new(2030), Month: new(3), Day: new(15),
	}
	if err := svc.db.Create(&reminder).Error; err != nil {
		t.Fatal(err)
	}

	unavailable := errors.New("schedule unavailable")
	fail := true
	reads := 0
	if err := svc.db.Callback().Query().Before("gorm:query").Register("test:calendar_schedule_reads", func(tx *gorm.DB) {
		switch tx.Statement.Table {
		case "contact_reminder_starts", "contact_reminder_scheduled":
			reads++
			if fail {
				tx.AddError(unavailable)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}

	for _, month := range []int{0, 3, 4} {
		cal, err := svc.GetCalendar(vaultID, userID, month, 0, "en")
		if err != nil || reads != 0 {
			t.Errorf("month %d: definitions should not read schedules, reads=%d err=%v", month, reads, err)
			continue
		}
		if month == 4 {
			if len(cal.Reminders) != 0 {
				t.Errorf("unexpected April reminder: %+v", cal.Reminders)
			}
		} else if len(cal.Reminders) != 1 || cal.Reminders[0].ID != reminder.ID ||
			cal.Reminders[0].Year == nil || *cal.Reminders[0].Year != 2030 ||
			cal.Reminders[0].Month == nil || *cal.Reminders[0].Month != 3 ||
			cal.Reminders[0].Day == nil || *cal.Reminders[0].Day != 15 {
			t.Errorf("month %d: changed definition: %+v", month, cal.Reminders)
		}
	}

	ics := NewCalendarICSService(svc.db)
	if _, err := svc.GetCalendar(vaultID, userID, 3, 2030, "en"); !errors.Is(err, unavailable) {
		t.Errorf("expanded calendar ignored schedule error: %v", err)
	}
	if _, err := ics.ExportVault(vaultID, userID); !errors.Is(err, unavailable) {
		t.Errorf("export ignored schedule error: %v", err)
	}
	dashboard := NewVaultReminderService(svc.db)
	if _, err := dashboard.List(vaultID, userID); !errors.Is(err, unavailable) {
		t.Errorf("upcoming reminders ignored schedule error: %v", err)
	}
	fail = false
	items, err := dashboard.List(vaultID, userID)
	if err != nil || len(items) != 1 || items[0].ID != reminder.ID {
		t.Fatalf("reminder list after recovery: %+v err=%v", items, err)
	}
	cal, err := svc.GetCalendar(vaultID, userID, 3, 2030, "en")
	if err != nil || len(cal.Reminders) != 1 || cal.Reminders[0].ID != reminder.ID {
		t.Fatalf("expanded calendar after recovery: %+v err=%v", cal, err)
	}
	feed, err := ics.ExportVault(vaultID, userID)
	if err != nil || strings.Count(string(feed), "DTSTART;VALUE=DATE:20300315") != 1 {
		t.Errorf("export after recovery: %s err=%v", feed, err)
	}
}

func TestCalendarLunarAnniversaryProjection(t *testing.T) {
	svc, vault, user, contact := setupCalendarTest(t)
	// Both definitions are valid in the source year. Only lunar 2/2 has
	// a real March 1 occurrence in 1500, even though 2/1 maps to Feb 29.
	for day, label := range []string{"Missing", "March"} {
		d := models.ContactImportantDate{
			ContactID: contact, Label: label, CalendarType: "lunar",
			Year: new(1499), Month: new(3), Day: new(12 + day),
			OriginalYear: new(1499), OriginalMonth: new(2), OriginalDay: new(1 + day),
		}
		if err := svc.db.Create(&d).Error; err != nil {
			t.Fatal(err)
		}
		r := models.ContactReminder{
			ContactID: contact, ImportantDateID: &d.ID, Label: label, Type: "recurring_year",
			CalendarType: d.CalendarType, Year: d.Year, Month: d.Month, Day: d.Day,
			OriginalYear: d.OriginalYear, OriginalMonth: d.OriginalMonth, OriginalDay: d.OriginalDay,
		}
		if err := svc.db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
		if day == 0 {
			event := ImportantDateEvent(&d, "Calendar", 1499, 3)
			if event == nil {
				t.Fatal("lost valid start")
			}
			if dates := event.Props.Get("RDATE"); dates == nil || dates.Value != "14990312,15010218" {
				t.Errorf("invalid exported anniversary list: %+v", dates)
			}
		}
	}
	for _, scope := range []string{"year", "month", "day"} {
		t.Run(scope, func(t *testing.T) {
			var result *dto.CalendarResponse
			var err error
			switch scope {
			case "year":
				result, err = svc.GetCalendar(vault, user, 0, 1500, "en")
			case "month":
				result, err = svc.GetCalendarMonth(vault, user, 1500, 3, "en")
			case "day":
				result, err = svc.GetCalendarDay(vault, user, 1500, 3, 1, "en")
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(result.ImportantDates) != 1 || result.ImportantDates[0].Label != "March" ||
				len(result.Reminders) != 1 || result.Reminders[0].Label != "March" {
				t.Errorf("expected only March and its reminder: %+v", result)
			}
		})
	}
	next, err := svc.GetCalendarDay(vault, user, 1501, 2, 18, "en")
	if err != nil || len(next.ImportantDates) != 1 || next.ImportantDates[0].Label != "Missing" ||
		len(next.Reminders) != 1 || next.Reminders[0].Label != "Missing" {
		t.Errorf("next valid occurrence: %+v, %v", next, err)
	}
}

func TestCalendarLunarImportantDateStoredStart(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		year, month, day, lunarMonth int
		firstYear, nextYear          []string
	}{
		{"earlier", 2025, 6, 1, 1, []string{"06-01"}, []string{"02-17"}},
		{"previous_day", 2024, 2, 11, 1, []string{"02-11"}, []string{"01-29"}},
		{"equal", 2025, 1, 29, 1, []string{"01-29"}, []string{"02-17"}},
		{"later", 2025, 6, 1, 8, []string{"06-01", "09-22"}, []string{"09-11"}},
		{"final_year", 9999, 6, 1, 1, []string{"06-01"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, vault, user, contact := setupCalendarTest(t)
			d := models.ContactImportantDate{ContactID: contact, Label: "Anniversary", Year: &tc.year, Month: &tc.month, Day: &tc.day, CalendarType: "lunar", OriginalMonth: &tc.lunarMonth, OriginalDay: new(1)}
			if err := svc.db.Create(&d).Error; err != nil {
				t.Fatal(err)
			}
			check := func(scope string, res *dto.CalendarResponse, err error, want []string) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, date := range res.ImportantDates {
					if date.ID != d.ID || date.Year == nil || *date.Year != tc.year || date.OriginalYear != nil || date.Month == nil || date.Day == nil {
						t.Fatalf("source date changed: %+v", date)
					}
					got = append(got, fmt.Sprintf("%02d-%02d", *date.Month, *date.Day))
				}
				t.Logf("%s %s got=%v want=%v", svc.db.Dialector.Name(), scope, got, want)
				if !slices.Equal(got, want) {
					t.Errorf("%s got %v, want %v", scope, got, want)
				}
			}
			start := tc.firstYear[:1]
			res, err := svc.GetCalendar(vault, user, 0, tc.year, "en")
			check("year", res, err, tc.firstYear)
			res, err = svc.GetCalendar(vault, user, 0, tc.year-1, "en")
			check("before", res, err, nil)
			res, err = svc.GetCalendarMonth(vault, user, tc.year, tc.month, "en")
			check("month", res, err, start)
			res, err = svc.GetCalendarDay(vault, user, tc.year, tc.month, tc.day, "en")
			check("day", res, err, start)
			if tc.nextYear != nil {
				res, err = svc.GetCalendar(vault, user, 0, tc.year+1, "en")
				check("next", res, err, tc.nextYear)
			}
		})
	}
}

func TestCalendarLunarReferenceYearIsNotAStart(t *testing.T) {
	svc, vault, user, contact := setupCalendarTest(t)
	// The old converter cached lunar New Year as 2000-02-05 even without a year.
	for _, year := range []*int{nil, new(2000)} {
		d := models.ContactImportantDate{ContactID: contact, Label: "New Year", Year: year, Month: new(2), Day: new(5), CalendarType: "lunar", OriginalMonth: new(1), OriginalDay: new(1)}
		if err := svc.db.Create(&d).Error; err != nil {
			t.Fatal(err)
		}
	}
	for year, want := range map[int][2]int{1999: {2, 16}, 2000: {2, 5}, 2025: {1, 29}} {
		view, err := svc.GetCalendar(vault, user, 0, year, "en")
		if err != nil || len(view.ImportantDates) != 2 {
			t.Fatalf("year %d: %+v %v", year, view, err)
		}
		for _, date := range view.ImportantDates {
			if date.Year != nil || date.OriginalYear != nil || date.Day == nil || date.Month == nil || *date.Month != want[0] || *date.Day != want[1] {
				t.Errorf("year %d: expected %v without a start, got %+v", year, want, date)
			}
		}
	}
}
