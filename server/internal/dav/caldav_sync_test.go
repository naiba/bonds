package dav

import (
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/emersion/go-webdav/caldav"
	"github.com/naiba/bonds/internal/config"
	"github.com/naiba/bonds/internal/database"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
)

func TestCalDAVConditionalBirthdayEdit(t *testing.T) {
	for _, change := range []string{"rename", "date", "rename_during_put", "date_during_put"} {
		t.Run(change, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVTest(t)
			c := createTestContact(t, db, vault, user, "Alice", "Calendar")
			svc := services.NewImportantDateService(db)
			d, err := svc.Create(c.ID, vault, dto.CreateImportantDateRequest{
				Label: "Birthday", Year: new(2001), Month: new(8), Day: new(15), DatePrecision: "full", RemindMe: new(true),
			})
			if err != nil {
				t.Fatal(err)
			}
			root := "/dav/calendars/" + user + "/" + vault + "/"
			objects, err := b.ListCalendarObjects(ctx, root, nil)
			if err != nil || len(objects) != 1 {
				t.Fatalf("initial list: %d, %v", len(objects), err)
			}
			path := objects[0].Path
			old := calendarRequest(t, b, ctx, "GET", path, "", 200)
			tag := old.Header().Get("ETag")
			if tag == "" || !strings.Contains(old.Body.String(), "Alice Calendar - Birthday") {
				t.Fatal("missing initial version or contact name")
			}

			var saved calendarRecords
			save := func() {
				t.Helper()
				if strings.HasPrefix(change, "rename") {
					if err := db.Model(&c).Update("first_name", "Betty").Error; err != nil {
						t.Fatal(err)
					}
				} else {
					if _, err := svc.Update(d.ID, c.ID, vault, dto.UpdateImportantDateRequest{
						Label: "Birthday", Year: new(2001), Month: new(8), Day: new(16), DatePrecision: "full", RemindMe: new(true),
					}); err != nil {
						t.Fatal(err)
					}
				}
				saved = calendarSnapshot(t, db)
			}
			if strings.HasSuffix(change, "_during_put") {
				// The previously fetched ETag still matches at discovery. Commit a
				// competing edit before the calendar writer acquires its locks.
				const hook = "caldav:save_after_event_discovery"
				changed := false
				if err := db.Callback().Query().After("gorm:after_query").Register(hook, func(tx *gorm.DB) {
					row, ok := tx.Statement.Dest.(*models.ContactImportantDate)
					if !changed && ok && row.ID == d.ID {
						changed = true
						save()
					}
				}); err != nil {
					t.Fatal(err)
				}
				defer db.Callback().Query().Remove(hook)
			} else {
				save()
			}
			calendarRequest(t, b, ctx, "PUT", path, old.Body.String(), 412, http.Header{"If-Match": {tag}})
			if len(saved.Dates) != 1 || len(saved.Reminders) != 1 || len(saved.Schedules) != 1 ||
				saved.Reminders[0].ImportantDateID == nil || *saved.Reminders[0].ImportantDateID != d.ID ||
				saved.Schedules[0].ContactReminderID != saved.Reminders[0].ID || saved.Schedules[0].TriggeredAt != nil {
				t.Fatal("expected a saved birthday with a linked pending reminder")
			}
			if !reflect.DeepEqual(saved, calendarSnapshot(t, db)) {
				t.Fatal("stale PUT changed the date, reminder or schedule")
			}
			fresh := calendarRequest(t, b, ctx, "GET", path, "", 200)
			current := fresh.Header().Get("ETag")
			if current == "" || current == tag {
				t.Fatal("saved edit did not change the representation validator")
			}
			// A client-chosen filename need not equal the component UID.
			body := strings.Replace(fresh.Body.String(), "Birthday", "Anniversary", 1)
			put := calendarRequest(t, b, ctx, "PUT", root+"birthday-calendar", body, 201, http.Header{"If-Match": {current}})
			after := calendarRequest(t, b, ctx, "GET", path, "", 200)
			if put.Header().Get("ETag") != after.Header().Get("ETag") || put.Header().Get("ETag") == current {
				t.Fatal("accepted edit did not return the new GET validator")
			}
			body = strings.ReplaceAll(strings.ReplaceAll(after.Body.String(), "20010815", "20010817"), "20010816", "20010817")
			calendarRequest(t, b, ctx, "PUT", path, body, 201)
			state := calendarSnapshot(t, db)
			if len(state.Dates) != 1 || len(state.Reminders) != 1 || len(state.Schedules) != 1 ||
				state.Dates[0].Label != "Anniversary" || state.Reminders[0].Label != "Anniversary" ||
				state.Dates[0].Day == nil || *state.Dates[0].Day != 17 || state.Reminders[0].Day == nil || *state.Reminders[0].Day != 17 ||
				state.Schedules[0].ScheduledAt.Day() != 17 || state.Schedules[0].TriggeredAt != nil {
				t.Fatalf("accepted edits did not reach the date and pending reminder: %+v", state)
			}
		})
	}
}

func TestCalDAVFirstSyncIdentity(t *testing.T) {
	for _, kind := range []string{"event", "task"} {
		t.Run(kind, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVTest(t)
			root := "/dav/calendars/" + user + "/" + vault + "/"
			c := createTestContact(t, db, vault, user, "Calendar", "Guest")
			table := "contact_important_dates"
			if kind == "event" {
				if _, err := services.NewImportantDateService(db).Create(c.ID, vault, dto.CreateImportantDateRequest{
					Label: "Birthday", Month: new(8), Day: new(15), DatePrecision: "month_day", RemindMe: new(true),
				}); err != nil {
					t.Fatal(err)
				}
			} else {
				table = "contact_tasks"
				if err := db.Create(&models.ContactTask{VaultID: vault, UUID: new(""), Label: "Send card"}).Error; err != nil {
					t.Fatal(err)
				}
			}
			// Both clients have read the empty UID. Finish the REPORT just
			// before the other client's first UPDATE reaches the database.
			const hook = "caldav:report_before_uid_assignment"
			var report []caldav.CalendarObject
			started := false
			if err := db.Callback().Update().Before("gorm:begin_transaction").Register(hook, func(tx *gorm.DB) {
				if !started && tx.Statement.Table == table {
					started = true
					var err error
					report, err = b.QueryCalendarObjects(ctx, root, nil)
					tx.AddError(err)
				}
			}); err != nil {
				t.Fatal(err)
			}
			defer db.Callback().Update().Remove(hook)
			list, err := b.ListCalendarObjects(ctx, root, nil)
			if err != nil || len(report) != 1 || len(list) != 1 {
				t.Fatalf("REPORT=%d list=%d err=%v", len(report), len(list), err)
			}
			first, second := report[0], list[0]
			if first.Path == "" || first.ETag == "" || first.Path != second.Path || first.ETag != second.ETag {
				t.Fatalf("first sync returned different identities: %s %s, %s %s", first.Path, first.ETag, second.Path, second.ETag)
			}
			before := calendarSnapshot(t, db)
			for _, object := range []caldav.CalendarObject{first, second} {
				get := calendarRequest(t, b, ctx, "GET", object.Path, "", 200)
				tag := get.Header().Get("ETag")
				if tag != `"`+object.ETag+`"` {
					t.Fatal("listed version differs from GET")
				}
				calendarRequest(t, b, ctx, "PUT", object.Path, get.Body.String(), 201, http.Header{"If-Match": {tag}})
			}
			after := calendarSnapshot(t, db)
			if kind == "event" {
				if len(before.Dates) != 1 || len(before.Reminders) != 1 || len(before.Schedules) != 1 || len(before.Starts) != 1 ||
					before.Dates[0].Year != nil || before.Dates[0].DatePrecision != "month_day" || before.Reminders[0].Year != nil ||
					before.Reminders[0].ImportantDateID == nil || *before.Reminders[0].ImportantDateID != before.Dates[0].ID ||
					!reflect.DeepEqual(before, after) {
					t.Fatal("first sync changed the yearless birthday or linked reminder")
				}
			} else if !reflect.DeepEqual(before, after) || len(after.Tasks) != 1 {
				t.Fatal("unmodified sync changed the task")
			}
		})
	}
}

func calendarGreeting(kind string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Bonds//EN\r\nBEGIN:" + kind +
		"\r\nUID:greeting\r\nDTSTAMP:20010815T000000Z\r\nDTSTART;VALUE=DATE:20010815\r\nSUMMARY:Card\r\nEND:" + kind + "\r\nEND:VCALENDAR\r\n"
}

func TestCalDAVPutConditions(t *testing.T) {
	for _, kind := range []string{"VEVENT", "VTODO"} {
		t.Run(kind, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVTest(t)
			createTestContact(t, db, vault, user, "Calendar", "Guest")
			path := "/dav/calendars/" + user + "/" + vault + "/greeting.ics"
			body := calendarGreeting(kind)
			for _, tag := range []string{"*", `"deleted"`} {
				calendarRequest(t, b, ctx, "PUT", path, body, 412, http.Header{"If-Match": {tag}})
				calendarRequest(t, b, ctx, "GET", path, "", 404)
			}
			put := calendarRequest(t, b, ctx, "PUT", path, body, 201, http.Header{"If-None-Match": {"*"}})
			get := calendarRequest(t, b, ctx, "GET", path, "", 200)
			tag := get.Header().Get("ETag")
			if tag == "" || tag != put.Header().Get("ETag") {
				t.Fatal("creation and retrieval validators differ")
			}
			edit := strings.Replace(body, "Card", "Gift", 1)
			before := calendarSnapshot(t, db)
			for _, condition := range []string{"*", tag} {
				calendarRequest(t, b, ctx, "PUT", path, edit, 412, http.Header{"If-None-Match": {condition}})
			}
			if !reflect.DeepEqual(before, calendarSnapshot(t, db)) {
				t.Fatal("failed creation precondition changed calendar data")
			}
			// Two different representations can have the same second-level DTSTAMP.
			var row any = &models.ContactImportantDate{}
			if kind == "VTODO" {
				row = &models.ContactTask{}
			}
			if err := db.Model(row).Where("uuid = ?", "greeting").UpdateColumn("label", "Letter").Error; err != nil {
				t.Fatal(err)
			}
			calendarRequest(t, b, ctx, "PUT", path, edit, 412, http.Header{"If-Match": {tag}})
			current := calendarRequest(t, b, ctx, "GET", path, "", 200)
			if !strings.Contains(current.Body.String(), "Letter") || current.Header().Get("ETag") == tag {
				t.Fatal("stale update overwrote a same-second edit")
			}
			calendarRequest(t, b, ctx, "PUT", path, edit, 201, http.Header{"If-Match": {"*"}, "If-None-Match": {tag}})
			if !strings.Contains(calendarRequest(t, b, ctx, "GET", path, "", 200).Body.String(), "Gift") {
				t.Fatal("valid edit was not applied")
			}
		})
	}
}

func TestCalDAVCreateIfAbsentRace(t *testing.T) {
	for _, kind := range []string{"VEVENT", "VTODO"} {
		t.Run(kind, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVTest(t)
			c := createTestContact(t, db, vault, user, "Calendar", "Guest")
			path := "/dav/calendars/" + user + "/" + vault + "/greeting.ics"
			body := calendarGreeting(kind)
			create := http.Header{"If-None-Match": {"*"}}
			const hook = "caldav:concurrent_creation"
			created := false
			if err := db.Callback().Query().After("gorm:after_query").Register(hook, func(tx *gorm.DB) {
				owner, ok := tx.Statement.Dest.(*models.Contact)
				if !created && ok && owner.ID == c.ID {
					created = true
					calendarRequest(t, b, ctx, "PUT", path, body, 201, create)
				}
			}); err != nil {
				t.Fatal(err)
			}
			defer db.Callback().Query().Remove(hook)
			calendarRequest(t, b, ctx, "PUT", path, strings.Replace(body, "Card", "Letter", 1), 412, create)
			state := calendarSnapshot(t, db)
			if !created || len(state.Dates)+len(state.Tasks) != 1 || !strings.Contains(calendarRequest(t, b, ctx, "GET", path, "", 200).Body.String(), "Card") {
				t.Fatal("racing PUT created a duplicate or changed the winner")
			}
		})
	}
}

// The default in-memory SQLite fixture only has one connection. Exercise
// competing requests using the same file-backed database as the server.
func calendarWriterDB(t *testing.T, db *gorm.DB) *gorm.DB {
	t.Helper()
	if db.Dialector.Name() == "sqlite" {
		file := filepath.Join(t.TempDir(), "calendar.db")
		if err := db.Exec("VACUUM INTO ?", file).Error; err != nil {
			t.Fatal(err)
		}
		var err error
		db, err = database.Connect(&config.DatabaseConfig{Driver: "sqlite", DSN: file}, false)
		if err != nil {
			t.Fatal(err)
		}
		pool, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pool.Close() })
	}
	return db
}

func TestCalDAVPutWithPendingWriter(t *testing.T) {
	b, db, ctx, vault, user := setupCalDAVTest(t)
	c := createTestContact(t, db, vault, user, "Alice", "Calendar")
	path := "/dav/calendars/" + user + "/" + vault + "/greeting.ics"
	calendarRequest(t, b, ctx, "PUT", path, calendarGreeting("VEVENT"), 201)
	db = calendarWriterDB(t, db)
	b = NewCalDAVBackend(db)
	get := calendarRequest(t, b, ctx, "GET", path, "", 200)
	writer := db.Begin()
	if writer.Error != nil {
		t.Fatal(writer.Error)
	}
	defer writer.Rollback()
	if err := writer.Model(&c).Update("first_name", "Betty").Error; err != nil {
		t.Fatal(err)
	}
	const hook = "caldav:commit_pending_rename"
	committed := false
	commit := func(tx *gorm.DB) {
		if !committed {
			committed = true
			tx.AddError(writer.Commit().Error)
		}
	}
	if db.Dialector.Name() == "sqlite" {
		if err := db.Callback().Raw().Before("gorm:raw").Register(hook, commit); err != nil {
			t.Fatal(err)
		}
		if err := db.Callback().Update().Before("gorm:update").Register(hook, commit); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := db.Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
			if _, locking := tx.Statement.Clauses["FOR"]; locking {
				commit(tx)
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
	body := strings.Replace(get.Body.String(), "Card", "Gift", 1)
	calendarRequest(t, b, ctx, "PUT", path, body, 412, http.Header{"If-Match": {get.Header().Get("ETag")}})
	current := calendarRequest(t, b, ctx, "GET", path, "", 200)
	if !committed || !strings.Contains(current.Body.String(), "Betty Calendar - Card") {
		t.Fatalf("expected the rename alone to survive, got %s", current.Body.String())
	}
}
