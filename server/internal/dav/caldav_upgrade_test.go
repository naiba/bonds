package dav

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/database"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
)

func legacyCalendarDatabase(t *testing.T, db *gorm.DB) {
	t.Helper()
	// The old schema had no publication migration or feed-only UUIDs.
	if err := db.Where("name = ?", "calendar_publication_and_reminders").Delete(&models.DataMigration{}).Error; err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"contact_reminders", "activities"} {
		if err := db.Exec("DROP INDEX IF EXISTS idx_" + table + "_uuid").Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec("ALTER TABLE " + table + " DROP COLUMN uuid").Error; err != nil {
			t.Fatal(err)
		}
	}
	if db.Dialector.Name() == "postgres" {
		// Close prepared statements tied to the old table layouts.
		pool, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		pool.SetMaxIdleConns(0)
		pool.SetMaxIdleConns(2)
	}
}

func TestCalDAVLegacyCalendarUpgrade(t *testing.T) {
	b, db, ctx, vault, user := setupCalDAVTest(t)
	owner := createTestContact(t, db, vault, user, "Calendar", "Upgrade")
	root := "/dav/calendars/" + user + "/" + vault + "/"
	published := map[string]string{}
	for _, item := range []struct{ uid, name string }{
		{"bonds-important-date-1", "bonds-important-date-1.ics"},
		{"bonds-task-6", "shopping.ics"},
		{"bonds-reminder-1", "invitation.ics"},
		{"bonds-activity-1", "family.ics"},
		{"itinerary", "bonds-important-date-2.ics"},
	} {
		body := strings.Replace(calendarGreeting("VTODO"), "UID:greeting", "UID:"+item.uid, 1)
		put := calendarRequest(t, b, ctx, "PUT", root+item.name, body, 201)
		tag := put.Header().Get("ETag")
		if tag == "" {
			t.Fatal("missing task ETag")
		}
		published[root+item.name] = tag
	}
	// A legacy insert did not reserve the derived UID or the default filename.
	first := models.ContactImportantDate{ContactID: owner.ID, Label: "Birthday", DatePrecision: "month_day", Month: new(8), Day: new(15), RemindMe: true}
	second := models.ContactImportantDate{ContactID: owner.ID, Label: "Trip", DatePrecision: "month_day", Month: new(3), Day: new(1), UUID: new("")}
	task := models.ContactTask{VaultID: vault, Label: "Send card"}
	event := models.Activity{VaultID: vault, Title: "Dinner", StartDate: new(time.Now().UTC())}
	for _, row := range []any{&first, &second, &task, &event} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	reminder := models.ContactReminder{ContactID: owner.ID, ImportantDateID: &first.ID, Label: "Birthday", Type: "recurring_year", Month: first.Month, Day: first.Day}
	if err := db.Create(&reminder).Error; err != nil {
		t.Fatal(err)
	}
	other, err := services.NewVaultService(db).CreateVault(AccountIDFromContext(ctx), user, dto.CreateVaultRequest{Name: "Other"}, "en")
	if err != nil {
		t.Fatal(err)
	}
	otherOwner := createTestContact(t, db, other.ID, user, "Other", "Guest")
	separate := models.ContactImportantDate{ContactID: otherOwner.ID, Label: "Separate", DatePrecision: "month_day", Month: new(4), Day: new(3)}
	if err := db.Create(&separate).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&models.ContactTask{VaultID: vault, Label: "Elsewhere", UUID: new(services.CalendarUID(nil, "important-date", separate.ID))}).Error; err != nil {
		t.Fatal(err)
	}
	db = calendarWriterDB(t, db)
	b = NewCalDAVBackend(db)
	legacyCalendarDatabase(t, db)
	var feed map[string]string
	var prior map[string]string
	for pass := 0; pass < 2; pass++ {
		if err := database.AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		services.BackfillImportantDateReminderSchedules(db)
		for path, tag := range published {
			got := calendarRequest(t, b, ctx, "GET", path, "", 200)
			if got.Header().Get("ETag") != tag || !strings.Contains(got.Body.String(), "BEGIN:VTODO") {
				t.Fatalf("lost published task %s", path)
			}
		}
		initial := calendarFeedIdentities(t, db, vault, user, 11)
		if initial["bonds-important-date-1"] != "Card" || initial["bonds-task-6"] != "Card" ||
			initial["bonds-activity-1"] != "Card" || initial["bonds-reminder-1"] != "Card" ||
			!strings.Contains(initial["bonds-important-date-2"], "Trip") || (pass > 0 && !reflect.DeepEqual(initial, feed)) {
			t.Fatalf("changed feed identity: %v", initial)
		}
		feed = initial
		foreign := calendarFeedIdentities(t, db, other.ID, user, 1)
		if !strings.Contains(foreign[services.CalendarUID(nil, "important-date", separate.ID)], "Separate") {
			t.Fatal("cross-vault collision")
		}
		const query = `<c:calendar-query xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:d="DAV:"><d:prop><d:getetag/></d:prop><c:filter><c:comp-filter name="VCALENDAR"/></c:filter></c:calendar-query>`
		reports := make(chan *httptest.ResponseRecorder, 2)
		start := make(chan struct{})
		for range 2 {
			go func() {
				req := httptest.NewRequest("REPORT", root, strings.NewReader(query)).WithContext(ctx)
				req.Header.Set("Content-Type", "application/xml")
				rec := httptest.NewRecorder()
				<-start
				newCalDAVHandler(b).ServeHTTP(rec, req)
				reports <- rec
			}()
		}
		close(start)
		replies := []*httptest.ResponseRecorder{<-reports, <-reports}
		objects, err := b.ListCalendarObjects(ctx, root, nil)
		if err != nil || len(objects) != 9 {
			t.Fatalf("list: %d, %v", len(objects), err)
		}
		paths := map[string]string{}
		for _, obj := range objects {
			got := calendarRequest(t, b, ctx, "GET", obj.Path, "", 200)
			tag := got.Header().Get("ETag")
			if paths[obj.Path] != "" || tag != "\""+obj.ETag+"\"" {
				t.Fatalf("duplicate or unreadable %q", obj.Path)
			}
			paths[obj.Path] = tag
			for _, reply := range replies {
				if reply.Code != 207 || strings.Count(reply.Body.String(), obj.Path) != 1 || !strings.Contains(reply.Body.String(), obj.ETag) {
					t.Fatalf("bad REPORT for %s: %d", obj.Path, reply.Code)
				}
			}
		}
		if pass > 0 && !reflect.DeepEqual(prior, paths) || !reflect.DeepEqual(feed, calendarFeedIdentities(t, db, vault, user, 11)) {
			t.Fatal("identity changed after publication")
		}
		prior = paths
	}
}

func TestCalDAVMonicaNoteUpgrade(t *testing.T) {
	b, db, ctx, vault, user := setupCalDAVTest(t)
	owner := createTestContact(t, db, vault, user, "Calendar", "Guest")
	path := "/dav/calendars/" + user + "/" + vault + "/birthday.ics"
	body := strings.Replace(calendarGreeting("VEVENT"), "UID:greeting", "UID:bonds-activity-1", 1)
	put := calendarRequest(t, b, ctx, "PUT", path, body, 201)
	note := models.Note{ContactID: owner.ID, VaultID: vault, SourceType: new("monica_activity"), SourceUUID: new("meal"), HappenedAt: new(time.Now().UTC()), Body: "[Activity: Dining] Dinner"}
	if err := db.Create(&note).Error; err != nil {
		t.Fatal(err)
	}
	var original map[string]string
	for pass := 0; pass < 2; pass++ {
		if err := models.BackfillMonicaActivityNotes(db); err != nil {
			t.Fatal(err)
		}
		got := calendarRequest(t, b, ctx, "GET", path, "", 200)
		feed := calendarFeedIdentities(t, db, vault, user, 2)
		if got.Header().Get("ETag") != put.Header().Get("ETag") || !strings.Contains(feed["bonds-activity-1"], "Card") || pass > 0 && !reflect.DeepEqual(feed, original) {
			t.Fatalf("reassigned published UID: %v", feed)
		}
		original = feed
	}
}

func TestCalDAVInterruptedCalendarUpgrade(t *testing.T) {
	b, db, ctx, vault, user := setupCalDAVTest(t)
	owner := createTestContact(t, db, vault, user, "Calendar", "Recovery")
	root := "/dav/calendars/" + user + "/" + vault + "/"
	date := models.ContactImportantDate{ContactID: owner.ID, Label: "Birthday", DatePrecision: "month_day", Month: new(5), Day: new(2), RemindMe: true}
	task := models.ContactTask{VaultID: vault, Label: "Buy card"}
	if err := db.Create(&date).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&task).Error; err != nil {
		t.Fatal(err)
	}
	// The date displaces the task first. The reverse collision is beyond
	// the first page of claims, after the legacy switch was also repaired.
	taskUID := models.DerivedCalendarUID("task", task.ID)
	dateUID := models.DerivedCalendarUID("important-date", date.ID)
	claimed := models.ContactImportantDate{ContactID: owner.ID, UUID: &taskUID, Label: "Trip", DatePrecision: "month_day", Month: new(8), Day: new(6)}
	if err := db.Create(&claimed).Error; err != nil {
		t.Fatal(err)
	}
	var tasks []models.ContactTask
	for i := range 256 {
		tasks = append(tasks, models.ContactTask{VaultID: vault, Label: "Meeting", UUID: new(fmt.Sprintf("bonds-meeting-%d", i))})
	}
	tasks = append(tasks, models.ContactTask{VaultID: vault, Label: "Itinerary", UUID: &dateUID})
	if err := db.CreateInBatches(tasks, 32).Error; err != nil {
		t.Fatal(err)
	}
	legacyCalendarDatabase(t, db)
	interrupted := errors.New("interrupted calendar upgrade")
	if err := db.Callback().Update().After("gorm:update").Register("calendar:interrupt_date_assignment", func(tx *gorm.DB) {
		fields, _ := tx.Statement.Dest.(map[string]any)
		if tx.Statement.Table == "contact_important_dates" && fields["uuid"] != nil && tx.RowsAffected == 1 {
			tx.AddError(interrupted)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.AutoMigrate(db); !errors.Is(err, interrupted) {
		t.Fatalf("expected interruption on second page, got %v", err)
	}
	if err := db.Callback().Update().Remove("calendar:interrupt_date_assignment"); err != nil {
		t.Fatal(err)
	}
	check := func(completed bool) {
		t.Helper()
		var markers int64
		var birthday models.ContactImportantDate
		var shopping models.ContactTask
		if err := db.Model(&models.DataMigration{}).Where("name = ?", "calendar_publication_and_reminders").Count(&markers).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.First(&birthday, date.ID).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.First(&shopping, task.ID).Error; err != nil {
			t.Fatal(err)
		}
		if (markers == 1) != completed || birthday.RemindMe == completed || (birthday.UUID != nil) != completed || (shopping.UUID != nil) != completed {
			t.Fatalf("partial upgrade: markers=%d remind=%v date=%v task=%v", markers, birthday.RemindMe, birthday.UUID, shopping.UUID)
		}
		if completed {
			for _, resource := range []struct{ uid, label string }{{taskUID, "Trip"}, {dateUID, "Itinerary"}, {*birthday.UUID, "Birthday"}, {*shopping.UUID, "Buy card"}} {
				uid, label := resource.uid, resource.label
				got := calendarRequest(t, b, ctx, "GET", root+uid+".ics", "", 200)
				if !strings.Contains(got.Body.String(), label) || !strings.Contains(got.Body.String(), "UID:"+uid) {
					t.Fatalf("wrong resource at %s, expected %s", uid, label)
				}
			}
		}
	}
	check(false)
	if err := database.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	check(true)
}
