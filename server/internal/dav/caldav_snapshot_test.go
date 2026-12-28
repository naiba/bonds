package dav

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
)

// These callbacks commit a concurrent write before the read returns.
// SQLite needs a second connection and WAL to preserve the reader's snapshot.
func setupCalDAVSnapshotTest(t *testing.T) (*CalDAVBackend, *gorm.DB, context.Context, string, string) {
	t.Helper()
	_, db, ctx, vault, user := setupCalDAVTest(t)
	db = calendarWriterDB(t, db)
	return NewCalDAVBackend(db), db, ctx, vault, user
}

func TestCalDAVSnapshotDuringReplacement(t *testing.T) {
	for _, method := range []string{"REPORT", "GET", "HEAD"} {
		t.Run(method, func(t *testing.T) {
			b, db, ctx, v, u := setupCalDAVSnapshotTest(t)
			createTestContact(t, db, v, u, "April", "Forrest")
			root := "/dav/calendars/" + u + "/" + v + "/"
			file := root + "greeting.ics"
			body := `<c:calendar-query xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:d="DAV:"><d:prop><d:getetag/><c:calendar-data/></d:prop><c:filter><c:comp-filter name="VCALENDAR"/></c:filter></c:calendar-query>`
			event := calendarRequest(t, b, ctx, "PUT", file, calendarGreeting("VEVENT"), 201)
			before := calendarRequest(t, b, ctx, "REPORT", root, body, 207)
			if strings.Count(before.Body.String(), file) != 1 || !strings.Contains(before.Body.String(), "BEGIN:VEVENT") {
				t.Fatal("invalid initial snapshot", before.Body.String())
			}
			var triggered atomic.Bool
			var taskTag string
			replace := func(tx *gorm.DB) {
				if tx.Statement.Table != "contact_tasks" || !triggered.CompareAndSwap(false, true) {
					return
				}
				calendarRequest(t, b, ctx, "DELETE", file, "", 204)
				calendarRequest(t, b, ctx, "GET", file, "", 404)
				task := calendarRequest(t, b, ctx, "PUT", file, strings.Replace(calendarGreeting("VTODO"), "UID:greeting", "UID:replacement", 1), 201)
				taskTag = task.Header().Get("ETag")
			}
			if e := db.Callback().Query().Before("gorm:query").Register("birthday:exchange", replace); e != nil {
				t.Fatal(e)
			}
			if method == "REPORT" {
				res := calendarRequest(t, b, ctx, "REPORT", root, body, 207)
				if strings.Count(res.Body.String(), file) != 1 || !strings.Contains(res.Body.String(), "BEGIN:VEVENT") || strings.Contains(res.Body.String(), "BEGIN:VTODO") {
					t.Error("ambiguous href in one REPORT")
				}
			} else {
				res := calendarRequest(t, b, ctx, method, file, "", 200)
				tag := res.Header().Get("ETag")
				if tag == "" || tag != event.Header().Get("ETag") || tag == taskTag || method == "GET" && !strings.Contains(res.Body.String(), "BEGIN:VEVENT") {
					t.Error("no matching ETag")
				}
			}
			if !triggered.Load() {
				t.Fatal("replacement missed")
			}
			var dates []models.ContactImportantDate
			if e := db.Find(&dates).Error; e != nil || len(dates) != 0 {
				t.Fatal("old dates", e, len(dates))
			}
			// The same href now names a different object. A cached event
			// version must not allow a client to remove the replacement task.
			calendarRequest(t, b, ctx, "DELETE", file, "", 412, http.Header{"If-Match": {event.Header().Get("ETag")}})
			current := calendarRequest(t, b, ctx, "GET", file, "", 200)
			if taskTag == "" || current.Header().Get("ETag") != taskTag || !strings.Contains(current.Body.String(), "UID:replacement") {
				t.Fatal("replacement task or version changed")
			}
			after := calendarRequest(t, b, ctx, "REPORT", root, body, 207)
			if strings.Count(after.Body.String(), file) != 1 || !strings.Contains(after.Body.String(), "BEGIN:VTODO") || strings.Contains(after.Body.String(), "BEGIN:VEVENT") {
				t.Fatal("invalid final snapshot", after.Body.String())
			}
		})
	}
}

func TestCalDAVMoveBetweenUIDCommits(t *testing.T) {
	for _, kind := range []string{"dates", "tasks", "mixed"} {
		t.Run(kind, func(t *testing.T) {
			b, db, ctx, source, user := setupCalDAVSnapshotTest(t)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			target, err := services.NewVaultService(db).CreateVault(AccountIDFromContext(ctx), user, dto.CreateVaultRequest{Name: "Destination"}, "en")
			check(err)
			c := createTestContact(t, db, source, user, "Calendar", "Guest")
			for i := range 2 {
				if kind == "tasks" || kind == "mixed" && i == 1 {
					_, err = services.NewTaskService(db).Create(c.ID, source, user, dto.CreateTaskRequest{Label: "Send card"})
				} else {
					_, err = services.NewImportantDateService(db).Create(c.ID, source, dto.CreateImportantDateRequest{Label: "Celebration", Year: new(2027), Month: new(4), Day: new(i + 11), RemindMe: new(false)})
				}
				check(err)
			}
			moved := false
			check(db.Callback().Update().After("gorm:commit_or_rollback_transaction").Register("calendar:move_after_assignment", func(tx *gorm.DB) {
				if moved || tx.RowsAffected != 1 || tx.Statement.Table != "contact_important_dates" && tx.Statement.Table != "contact_tasks" {
					return
				}
				moved = true
				_, err := services.NewContactMoveService(db).Move(c.ID, source, target.ID, user)
				check(err)
			}))
			root := "/dav/calendars/" + user + "/"
			report := func(vault string) string {
				body := `<c:calendar-query xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:d="DAV:"><d:prop><d:getetag/><c:calendar-data/></d:prop><c:filter><c:comp-filter name="VCALENDAR"/></c:filter></c:calendar-query>`
				return calendarRequest(t, b, ctx, "REPORT", root+vault+"/", body, 207).Body.String()
			}
			count := func(s string) int { return strings.Count(s, "BEGIN:VCALENDAR") }
			first := count(report(source))
			old, destination := count(report(source)), report(target.ID)
			t.Logf("first=%d source=%d destination=%d", first, old, count(destination))
			if !moved || first != 0 && first != 2 || old != 0 || count(destination) != 2 {
				t.Error("partial calendar during atomic move")
			}
			objects, err := b.ListCalendarObjects(ctx, root+target.ID+"/", nil)
			check(err)
			if len(objects) != 2 || objects[0].Path == objects[1].Path {
				t.Fatal("missing distinct objects")
			}
			for _, obj := range objects {
				got := calendarRequest(t, b, ctx, "GET", obj.Path, "", 200)
				if got.Header().Get("ETag") != "\""+obj.ETag+"\"" || !strings.Contains(destination, obj.Path) || !strings.Contains(destination, obj.ETag) {
					t.Errorf("inconsistent representation %s: %s %s", obj.Path, obj.ETag, got.Header().Get("ETag"))
				}
			}
		})
	}
}

// A subscriber and another first sync can read between UID commits.
// The bookkeeping writes must leave the event and task versions untouched.
func TestCalDAVConcurrentFirstReports(t *testing.T) {
	b, db, ctx, vault, user := setupCalDAVSnapshotTest(t)
	contact := createTestContact(t, db, vault, user, "Iris", "Garden")
	date := models.ContactImportantDate{ContactID: contact.ID, Label: "Bloom", Day: new(9), Month: new(4), Year: new(2028)}
	task := models.ContactTask{VaultID: vault, Label: "Prepare card"}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(db.Create(&date).Error)
	check(db.Create(&task).Error)
	root := "/dav/calendars/" + user + "/" + vault + "/"
	report := func() string {
		body := `<c:calendar-query xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:d="DAV:"><d:prop><d:getetag/><c:calendar-data/></d:prop><c:filter><c:comp-filter name="VCALENDAR"/></c:filter></c:calendar-query>`
		return calendarRequest(t, b, ctx, "REPORT", root, body, 207).Body.String()
	}
	export := func() string {
		calendar, err := services.NewCalendarICSService(db).ExportVault(vault, user)
		check(err)
		return string(calendar)
	}
	before := export()
	var between, other string
	check(db.Callback().Update().After("gorm:commit_or_rollback_transaction").Register("calendar:overlap", func(tx *gorm.DB) {
		if tx.Statement.Table == "contact_important_dates" && tx.RowsAffected == 1 && between == "" {
			between = export()
			other = report()
		}
	}))
	first := report()
	if between != before || export() != before || strings.Count(first, "BEGIN:VCALENDAR") != 2 || first != other || report() != first {
		t.Fatal("first REPORT or ICS identity changed during assignment")
	}
	objects, err := b.ListCalendarObjects(ctx, root, nil)
	check(err)
	if len(objects) != 2 {
		t.Fatal("incomplete collection")
	}
	for _, obj := range objects {
		got := calendarRequest(t, b, ctx, "GET", obj.Path, "", 200)
		if got.Header().Get("ETag") != "\""+obj.ETag+"\"" || !strings.Contains(first, obj.ETag) {
			t.Fatalf("mismatched ETag for %s", obj.Path)
		}
	}
	for _, row := range []any{&date, &task} {
		var stored int64
		check(db.Model(row).Where("uuid IS NOT NULL AND uuid <> ''").Count(&stored).Error)
		if stored != 1 {
			t.Fatal("missing persisted UID")
		}
	}
}
