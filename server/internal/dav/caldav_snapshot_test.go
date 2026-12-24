package dav

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/naiba/bonds/internal/models"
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
			after := calendarRequest(t, b, ctx, "REPORT", root, body, 207)
			if strings.Count(after.Body.String(), file) != 1 || !strings.Contains(after.Body.String(), "BEGIN:VTODO") || strings.Contains(after.Body.String(), "BEGIN:VEVENT") {
				t.Fatal("invalid final snapshot", after.Body.String())
			}
		})
	}
}
