package services

import (
	"testing"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

// A birthday added after a move belongs only to the destination. Neither a
// stale ID list nor a second snapshot may attribute it to the old vault.
func TestCalendarReportMove(t *testing.T) {
	for _, view := range []string{"dates", "overview", "demographics"} {
		for _, direction := range []string{"out", "in"} {
			t.Run(view+"/"+direction, func(t *testing.T) {
				db := calendarMoveDB(t)
				move, id, src, dst, user := setupContactMoveWithDB(t, db)
				check := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				_, err := NewContactService(db).CreateContact(dst, user, dto.CreateContactRequest{FirstName: "Resident"})
				check(err)
				svc := NewReportService(db)
				read := func(vault string, contacts, birthdays int) {
					t.Helper()
					switch view {
					case "dates":
						rows, err := svc.ImportantDatesReport(vault, user)
						check(err)
						if len(rows) != birthdays || birthdays == 1 && (rows[0].ContactID != id || rows[0].Label != "Birthday") {
							t.Fatalf("dates %+v, want %d", rows, birthdays)
						}
					case "overview":
						overview, err := svc.Overview(vault, user)
						check(err)
						if overview.TotalContacts != contacts || overview.TotalImportantDates != birthdays {
							t.Fatalf("overview %+v, want %d contacts, %d birthdays", overview, contacts, birthdays)
						}
					case "demographics":
						ages, err := svc.DemographicsReport(vault, user, "en")
						check(err)
						if ages.TotalContacts != contacts {
							t.Fatalf("contacts %d, want %d", ages.TotalContacts, contacts)
						}
						if contacts != 0 {
							assertKnownBirthdays(t, ages, birthdays)
						}
					}
				}
				moved := false
				check(db.Callback().Query().After("gorm:after_query").Register("reports:move_after_contacts", func(tx *gorm.DB) {
					if moved || tx.Statement.Table != "contacts" {
						return
					}
					moved = true
					_, err := move.Move(id, src, dst, user)
					check(err)
					var kind models.ContactImportantDateType
					check(db.First(&kind, "vault_id=? AND internal_type=?", dst, "birthdate").Error)
					_, err = NewImportantDateService(db).Create(id, dst, dto.CreateImportantDateRequest{Label: "Birthday", ContactImportantDateTypeID: &kind.ID, DatePrecision: "full", Year: new(1992), Month: new(4), Day: new(9), RemindMe: new(true)})
					check(err)
				}))
				vault := src
				if direction == "in" {
					vault = dst
				}
				read(vault, 1, 0)
				if !moved {
					t.Fatal("move was not interleaved")
				}
				read(src, 0, 0)
				read(dst, 2, 1)
				check(db.Model(&models.Contact{}).Where("id=?", id).UpdateColumn("listed", false).Error)
				// The dates report includes unlisted contacts. Overview and demographics do not.
				want := 0
				if view == "dates" {
					want = 1
				}
				read(dst, 1, want)
				check(db.Delete(&models.Contact{}, "id=?", id).Error)
				read(dst, 1, 0)
			})
		}
	}
}
func assertKnownBirthdays(t *testing.T, summary *dto.DemographicsReportResponse, want int) {
	t.Helper()
	for _, dim := range summary.Dimensions {
		if dim.Key == "age" {
			if dim.Known != want {
				t.Fatalf("known ages %d, want %d", dim.Known, want)
			}
			return
		}
	}
	t.Fatal("missing age dimension")
}
