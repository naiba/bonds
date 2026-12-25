package services

import (
	"testing"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

func TestProfileViewerClockAtSkippedBrowserHour(t *testing.T) {
	f := setupInsightsTest(t, "clock@example.com")
	id := f.contact(t, "Violet")
	birth := f.lookupID(t, "contact_important_date_types", "internal_type", "birthdate")
	if err := f.db.Model(&models.User{}).Where("id = ?", f.userID).Update("timezone", "Atlantic/Cape_Verde").Error; err != nil {
		t.Fatal(err)
	}
	_, err := NewImportantDateService(f.db).Create(id, f.vaultID, dto.CreateImportantDateRequest{
		Label: "Birthdate", ContactImportantDateTypeID: &birth, Year: new(2002), Month: new(3), Day: new(28),
		DatePrecision: "full", CalendarType: "gregorian", RemindMe: new(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	contacts := NewContactService(f.db)
	for _, tc := range []struct {
		instant, wall, band string
		age                 int
	}{
		{"2027-03-27 23:30", "2027-03-27 22:30", "18_24", 24},
		{"2027-03-28 00:30", "2027-03-27 23:30", "18_24", 24},
		{"2027-03-28 01:30", "2027-03-28 00:30", "25_34", 25},
	} {
		t.Run(tc.instant, func(t *testing.T) {
			atReminderTime(t, tc.instant, func(t *testing.T) {
				viewer, err := GetCalendarViewer(f.db, f.userID)
				if err != nil {
					t.Fatal(err)
				}
				actual := viewer.Now.Format("2006-01-02 15:04")
				if actual != tc.wall {
					t.Fatalf("expected %s got %s", tc.wall, actual)
				}
				list, _, err := contacts.ListContacts(f.vaultID, f.userID, 1, 10, "", "", "all")
				if err != nil || len(list) != 1 || list[0].Age == nil {
					t.Fatal("missing list age", err)
				}
				profile, err := contacts.GetContact(id, f.userID, f.vaultID)
				if err != nil || profile.Age == nil {
					t.Fatal("missing profile age", err)
				}
				report, err := f.service.DemographicsReport(f.vaultID, f.userID, "en")
				if err != nil {
					t.Fatal(err)
				}
				ages := f.dimension(t, report, demographicAge)
				t.Logf("instant=%s UTC wall=%s contact=%d list=%d buckets=%+v", tc.instant, actual, *profile.Age, *list[0].Age, ages.Buckets)
				if *list[0].Age != tc.age || *profile.Age != tc.age || ages.Known != 1 || ages.Unset != 0 || len(ages.Buckets) != 1 || ages.Buckets[0].Value != tc.band || ages.Buckets[0].Count != 1 {
					t.Fatal("wrong age on viewer day")
				}
			})
		})
	}
}
