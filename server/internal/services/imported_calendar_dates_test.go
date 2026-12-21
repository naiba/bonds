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
