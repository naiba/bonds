package services

import (
	"testing"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func TestCSVImportCalendarBounds(t *testing.T) {
	svc, db, vault, user := setupCSVImportTest(t)
	input := csvData([]string{"name", "birthday"},
		[]string{"Zero", "0000-01-01"}, []string{"Overflow", "10000-01-01"}, []string{"Impossible", "1999-04-31"},
		[]string{"First", "0001-01-01"}, []string{"Leap", "2000-02-29"}, []string{"Last", "9999-12-31"})
	result, err := svc.Import(vault, user, input, dto.CSVColumnMapping{FirstName: "name", Birthday: "birthday"})
	if err != nil || result.ImportedContacts != 6 || len(result.Errors) != 3 {
		t.Errorf("import: %+v, %v", result, err)
	}
	checkEditableImportedDates(t, db, vault, false)
}

func TestMonicaImportCalendarBounds(t *testing.T) {
	svc, vault, user, _ := setupMonicaImportTest(t)
	input := `{"version":"1.0-preview.1","account":{"uuid":"account","data":[{"count":7,"type":"contacts","values":[
 {"uuid":"zero","properties":{"first_name":"Zero","birthdate":{"date":"0000-01-01"},"deceased_date":"0000-01-01T00:00:00Z","first_met_date":"0000-01-01"},"data":[{"type":"reminders","count":2,"values":[
 {"uuid":"invalid","properties":{"title":"Invalid","initial_date":"0000-01-01"}},{"uuid":"undated","properties":{"title":"Undated"}}]}]},
 {"uuid":"overflow","properties":{"first_name":"Overflow","birthdate":"10000-01-01"}},
 {"uuid":"impossible","properties":{"first_name":"Impossible","birthdate":"1999-04-31"}},
 {"uuid":"first","properties":{"first_name":"First","birthdate":"0001-01-01"}},
 {"uuid":"leap","properties":{"first_name":"Leap","birthdate":"2000-02-29T00:00:00Z"}},
 {"uuid":"last","properties":{"first_name":"Last","deceased_date":"9999-12-31"}},
 {"uuid":"unknown","properties":{"first_name":"Unknown","birthdate":{"is_year_unknown":true,"date":"0000-02-29"}}}
 ]}]}}`
	result, err := svc.Import(vault, user, []byte(input))
	if err != nil || result.ImportedContacts != 7 || len(result.Errors) != 6 {
		t.Errorf("import: %+v, %v", result, err)
	}
	checkEditableImportedDates(t, svc.DB, vault, true)
	var zero models.Contact
	if err := svc.DB.First(&zero, "vault_id = ? AND first_name = ?", vault, "Zero").Error; err != nil || zero.FirstMetAt != nil {
		t.Errorf("first met: %v, %v", zero.FirstMetAt, err)
	}
	var reminders []models.ContactReminder
	if err := svc.DB.Where("contact_id = ?", zero.ID).Find(&reminders).Error; err != nil || len(reminders) != 1 || reminders[0].Label != "Undated" || reminders[0].Year != nil {
		t.Errorf("reminders: %+v, %v", reminders, err)
	}
}

func checkEditableImportedDates(t *testing.T, db *gorm.DB, vault string, yearless bool) {
	t.Helper()
	want := map[string][3]int{"First": {1, 1, 1}, "Leap": {2000, 2, 29}, "Last": {9999, 12, 31}}
	if yearless {
		want["Unknown"] = [3]int{0, 2, 29}
	}
	var dates []models.ContactImportantDate
	if err := db.Find(&dates).Error; err != nil {
		t.Fatal(err)
	}
	for _, d := range dates {
		var contact models.Contact
		if err := db.First(&contact, "id = ?", d.ContactID).Error; err != nil {
			t.Fatal(err)
		}
		key := ptrToStr(contact.FirstName)
		date, ok := want[key]
		if !ok {
			t.Errorf("unexpected date for %s", key)
			continue
		}
		delete(want, key)
		saved, err := NewImportantDateService(db).Update(d.ID, d.ContactID, vault, dto.UpdateImportantDateRequest{Label: "Renamed", ContactImportantDateTypeID: d.ContactImportantDateTypeID, Year: d.Year, Month: d.Month, Day: d.Day})
		if err != nil || saved.Label != "Renamed" || saved.Month == nil || *saved.Month != date[1] || saved.Day == nil || *saved.Day != date[2] {
			t.Errorf("edit %s: %+v, %v", key, saved, err)
		} else if date[0] == 0 {
			if saved.Year != nil || saved.DatePrecision != "month_day" {
				t.Errorf("lost yearless date: %+v", saved)
			}
		} else if saved.Year == nil || *saved.Year != date[0] || saved.DatePrecision != "full" {
			t.Errorf("wrong year: %+v", saved)
		}
	}
	if len(want) != 0 {
		t.Errorf("missing dates: %v", want)
	}
}

func TestMonicaOptionalFieldsPreserveBirthday(t *testing.T) {
	svc, vault, user, _ := setupMonicaImportTest(t)
	db := svc.DB
	if db.Dialector.Name() != "postgres" {
		t.Skip("PostgreSQL rejects embedded NUL in text")
	}
	svc.SetDavPushService(NewDavPushService(db, NewDavClientService(db, ""), NewVCardService(db)))
	input := []byte(`{"version":"1.0-preview.1","account":{"instance":{
    "genders":[{"uuid":"gender","properties":{"name":"invalid\u0000","type":"F"}}],
    "contact_field_types":[{"uuid":"phone","properties":{"protocol":"invalid\u0000","type":"phone"}}]},
    "data":[{"type":"contacts","values":[
    {"uuid":"tag","properties":{"first_name":"Birch","tags":["bad\u0000tag","Family"],"birthdate":"2000-02-29"}},
    {"uuid":"lookup","properties":{"first_name":"Elm","gender":"gender","birthdate":"2000-02-29"},"data":[
    {"type":"addresses","values":[{"properties":{"name":"invalid\u0000","street":"Lane"}}]},
    {"type":"contact_fields","values":[{"properties":{"type":"phone","data":"123"}}]}]}]}]}}`)
	got, err := svc.Import(vault, user, input)
	if err != nil || got.ImportedContacts != 2 || got.ImportedAddresses != 1 || got.SkippedCount != 0 || len(got.Errors) != 1 || got.Errors[0] != `tag "bad\x00tag": could not import tag` {
		t.Fatalf("optional failure lost valid fields or specific error: %+v err=%v", got, err)
	}
	replay, err := svc.Import(vault, user, input)
	if err != nil || replay.ImportedContacts != 0 || replay.SkippedCount != 2 || len(replay.Errors) != 0 {
		t.Fatalf("reimport: %+v err=%v", replay, err)
	}
	var contacts []models.Contact
	if err := db.Find(&contacts).Error; err != nil || len(contacts) != 2 {
		t.Fatalf("contacts=%d err=%v", len(contacts), err)
	}
	for _, c := range contacts {
		var dates []models.ContactImportantDate
		if err := db.Where("contact_id=?", c.ID).Find(&dates).Error; err != nil || len(dates) != 1 || *dates[0].Year != 2000 || *dates[0].Month != 2 || *dates[0].Day != 29 {
			t.Fatalf("dates=%+v err=%v", dates, err)
		}
		var count int64
		if *c.FirstName == "Birch" {
			if err := db.Model(&models.ContactLabel{}).Where("contact_id=? AND label_id IN (SELECT id FROM labels WHERE name=?)", c.ID, "Family").Count(&count).Error; err != nil || count != 1 {
				t.Fatalf("valid labels=%d err=%v", count, err)
			}
		} else {
			if err := db.Model(&models.ContactInformation{}).Where("contact_id=? AND data=?", c.ID, "123").Count(&count).Error; err != nil || count == 0 || c.GenderID == nil {
				t.Fatalf("fallback phone=%d gender=%v err=%v", count, c.GenderID, err)
			}
		}
	}
}

func TestMonicaBirthdayCardReplay(t *testing.T) {
	svc, vault, user, _ := setupMonicaImportTest(t)
	db := svc.DB
	svc.SetDavPushService(NewDavPushService(db, NewDavClientService(db, ""), NewVCardService(db)))
	data := []byte(`{"version":"1.0-preview.1","account":{"instance":{"contact_field_types":[{"uuid":"phone","properties":{"type":"phone"}}]},"data":[{"type":"contacts","values":[{"uuid":"fir","properties":{"first_name":"Fir","birthdate":"2000-02-29","tags":["Family"]},"data":[{"type":"addresses","values":[{"properties":{"street":"Lane"}}]},{"type":"contact_fields","values":[{"properties":{"type":"phone","data":"123"}}]}]}]}]}}`)
	const callback = "test:reject_monica_history"
	if err := db.Callback().Create().Before("gorm:create").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "contact_vault_user" {
			tx.AddError(gorm.ErrInvalidTransaction)
		}
	}); err != nil {
		t.Fatal(err)
	}
	for attempt := range 3 {
		if attempt == 1 {
			if err := db.Callback().Create().Remove(callback); err != nil {
				t.Fatal(err)
			}
		}
		response, err := svc.Import(vault, user, data)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("attempt=%d result=%+v", attempt, response)
		var want int64 = 1
		if attempt == 0 {
			want = 0
		}
		if attempt == 0 && (len(response.Errors) != 1 || response.SkippedCount != 1 || response.ImportedContacts != 0) || attempt > 0 && (len(response.Errors) != 0 || response.ImportedContacts != 2-attempt || response.SkippedCount != attempt-1 || response.ImportedAddresses != 2-attempt) {
			t.Errorf("unexpected result for attempt %d", attempt)
		}
		for _, model := range []any{&models.Contact{}, &models.ContactVaultUser{}, &models.ContactLabel{}, &models.ContactImportantDate{}, &models.ContactAddress{}, &models.ContactInformation{}} {
			var count int64
			if err := db.Model(model).Count(&count).Error; err != nil || count != want {
				t.Errorf("attempt %d %T rows=%d want=%d err=%v", attempt, model, count, want, err)
			}
		}
	}
}

func TestMonicaBirthdayFieldRetry(t *testing.T) {
	svc, vault, user, _ := setupMonicaImportTest(t)
	db := svc.DB
	svc.SetDavPushService(NewDavPushService(db, NewDavClientService(db, ""), NewVCardService(db)))
	const hook = "test:fail_secondary_card_fields"
	if err := db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
		switch row := tx.Statement.Dest.(type) {
		case *models.Address:
			if ptrToStr(row.Line1) == "Second" {
				tx.AddError(gorm.ErrInvalidTransaction)
			}
		case *models.ContactInformation:
			if row.Data == "456" {
				tx.AddError(gorm.ErrInvalidTransaction)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	input := []byte(`{"version":"1.0-preview.1","account":{"instance":{"contact_field_types":[{"uuid":"phone","properties":{"type":"phone"}}]},"data":[{"type":"contacts","values":[{"uuid":"garden","properties":{"first_name":"Elm","birthdate":"2000-02-29"},"data":[
	{"type":"addresses","values":[{"properties":{"street":"First"}},{"properties":{"street":"Second"}}]},
	{"type":"contact_fields","values":[{"properties":{"type":"phone","data":"123"}},{"properties":{"type":"phone","data":"456"}}]}
	]}]}]}}`)
	for attempt := range 3 {
		if attempt == 1 {
			if err := db.Callback().Create().Remove(hook); err != nil {
				t.Fatal(err)
			}
		}
		response, err := svc.Import(vault, user, input)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("attempt=%d result=%+v", attempt, response)
		if attempt == 0 && (response.ImportedContacts != 1 || len(response.Errors) != 2) || attempt != 0 && (response.SkippedCount != 1 || response.ImportedContacts != 0 || len(response.Errors) != 0) || response.ImportedAddresses != min(1, 2-attempt) {
			t.Errorf("incorrect field retry counts")
		}
		calendarRowCount(t, db, &models.ContactImportantDate{}, 1)
		for i, street := range []string{"First", "Second"} {
			want := int64(1)
			if i == 1 && attempt == 0 {
				want = 0
			}
			calendarRowCount(t, db.Where("line1=?", street), &models.Address{}, want)
			calendarRowCount(t, db.Where("data=?", []string{"123", "456"}[i]), &models.ContactInformation{}, want)
		}
		calendarRowCount(t, db, &models.ContactAddress{}, int64(min(2, attempt+1)))
	}
}
