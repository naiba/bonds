package handlers_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
)

func TestCalendarSubscriptionIdentity(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "calendar@example.org")
	vault := ts.createTestVault(t, token, "Spring").ID
	other := ts.createTestVault(t, token, "Summer").ID
	id := ts.createTestContact(t, token, vault, "April").ID
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	feed := func(book string, want ...string) string {
		t.Helper()
		r := ts.doRequest("GET", "/api/vaults/"+book+"/calendar.ics", "", token)
		out := r.Body.String()
		t.Logf("%s HTTP %d want %v got %q", ts.db.Dialector.Name(), r.Code, want, out)
		if r.Code != 200 {
			t.Fatal(r.Code)
		}
		cal, err := ical.NewDecoder(strings.NewReader(out)).Decode()
		check(err)
		var got []string
		for _, child := range cal.Children {
			uid, err := child.Props.Text(ical.PropUID)
			check(err)
			got = append(got, child.Name+"/"+uid)
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("components %v, want %v", got, want)
		}
		return out
	}
	date := models.ContactImportantDate{ContactID: id, UUID: new("orchid"), CalendarName: new("spring.ics"), Label: "Birthday", Year: new(2001), Month: new(8), Day: new(15)}
	task := models.ContactTask{VaultID: vault, UUID: new("tulip"), CalendarName: new("spring.ics"), Label: "Card"}
	check(ts.db.Create(&date).Error)
	check(ts.db.Create(&task).Error)
	feed(vault, "VEVENT/orchid", "VTODO/tulip")
	// Same UID at different hrefs is ambiguous even for an otherwise empty feed.
	check(ts.db.Model(&task).UpdateColumns(map[string]any{"calendar_name": "second.ics", "uuid": "orchid"}).Error)
	feed(vault)
	activity := models.Activity{Title: "Picnic", VaultID: vault, UUID: new("orchid"), StartDate: new(time.Date(2024, 4, 3, 0, 0, 0, 0, time.UTC))}
	check(ts.db.Create(&activity).Error)
	rem, err := services.NewReminderService(ts.db).Create(id, vault, dto.CreateReminderRequest{Label: "Flowers", Type: "recurring_year", Month: new(5), Day: new(12), Year: new(2000)})
	check(err)
	var pending []models.ContactReminderScheduled
	check(ts.db.Find(&pending, "contact_reminder_id = ? AND triggered_at IS NULL", rem.ID).Error)
	if len(pending) != 1 {
		t.Fatal("expected one active delivery", pending)
	}
	r := models.ContactReminder{ID: rem.ID}
	check(ts.db.Model(&r).UpdateColumn("uuid", "orchid").Error)
	feed(vault)
	check(ts.db.Model(&task).UpdateColumn("uuid", "tulip").Error)
	check(ts.db.Model(&activity).UpdateColumn("uuid", "lily").Error)
	feed(vault, "VTODO/tulip", "VEVENT/lily")
	// An inactive delivery channel alone does not remove a dated reminder.
	// Only a reminder without an effective calendar date stops occupying its UID.
	check(ts.db.Delete(&pending[0]).Error)
	feed(vault, "VTODO/tulip", "VEVENT/lily")
	check(ts.db.Model(&r).UpdateColumn("day", nil).Error)
	out := feed(vault, "VEVENT/orchid", "VTODO/tulip", "VEVENT/lily")
	if !strings.Contains(out, "20010815") || !strings.Contains(out, "FREQ=YEARLY") {
		t.Error("lost recurring birthday")
	}
	check(ts.db.Model(&r).UpdateColumns(map[string]any{"day": 12, "uuid": "iris"}).Error)
	feed(vault, "VEVENT/orchid", "VTODO/tulip", "VEVENT/lily", "VEVENT/iris")
	check(ts.db.Model(&activity).UpdateColumns(map[string]any{"uuid": "orchid", "vault_id": other}).Error)
	feed(vault, "VEVENT/orchid", "VTODO/tulip", "VEVENT/iris")
	feed(other, "VEVENT/orchid")
}
