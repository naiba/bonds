package dav

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
)

// The ordinary creator owns the destination contact. Let it request shared
// publication only once PUT holds exclusive publication for a different UID.
func TestCalDAVOccupiedNameDuringDateCreation(t *testing.T) {
	for _, condition := range []string{"If-None-Match", "If-Match"} {
		t.Run(condition, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVTest(t)
			if db.Dialector.Name() != "postgres" {
				t.Skip("PostgreSQL advisory and contact row locks")
			}
			first := createTestContact(t, db, vault, user, "River", "Calendar")
			owner := createTestContact(t, db, vault, user, "Forest", "Calendar")
			if first.ID > owner.ID {
				owner = first
			}
			svc := services.NewImportantDateService(db)
			req := dto.CreateImportantDateRequest{Label: "Anniversary", DatePrecision: "full", Year: new(2012), Month: new(2), Day: new(29)}
			existing, err := svc.Create(owner.ID, vault, req)
			if err != nil {
				t.Fatal(err)
			}
			objects, err := b.ListCalendarObjects(ctx, "/dav/calendars/"+user+"/"+vault+"/", nil)
			if err != nil || len(objects) != 1 {
				t.Fatal("list destination", err)
			}
			inserted, exclusive := make(chan struct{}), make(chan struct{})
			if err := db.Callback().Create().After("gorm:create").Register("calendar:await_publication", func(tx *gorm.DB) {
				if tx.Statement.Table == "contact_important_dates" {
					close(inserted)
					select {
					case <-exclusive:
					case <-time.After(5 * time.Second):
						t.Error("PUT did not acquire publication")
					}
				}
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.Callback().Raw().After("gorm:raw").Register("calendar:notify_publication", func(tx *gorm.DB) {
				if tx.Error == nil && strings.Contains(tx.Statement.SQL.String(), "pg_advisory_xact_lock(") && len(tx.Statement.Vars) == 1 && tx.Statement.Vars[0] == "bonds:calendar:publication:"+vault {
					close(exclusive)
				}
			}); err != nil {
				t.Fatal(err)
			}
			req.Label, req.Day, req.RemindMe = "Independent", new(20), new(true)
			done := make(chan error, 1)
			go func() { _, err := svc.Create(owner.ID, vault, req); done <- err }()
			select {
			case <-inserted:
			case err := <-done:
				t.Fatal("creation did not reach publication", err)
			}
			header := http.Header{}
			header.Set(condition, "*")
			if condition == "If-Match" {
				header.Set(condition, `"stale"`)
			}
			calendarRequest(t, b, ctx, http.MethodPut, objects[0].Path, calendarGreeting("VEVENT"), http.StatusPreconditionFailed, header)
			if err := <-done; err != nil {
				t.Fatal("ordinary date creation failed", err)
			}
			state := calendarSnapshot(t, db)
			if len(state.Dates) != 2 || len(state.Reminders) != 1 || len(state.Schedules) != 1 || state.Schedules[0].ContactReminderID != state.Reminders[0].ID || state.Reminders[0].ImportantDateID == nil {
				t.Fatalf("expected both dates and a scheduled reminder, got %+v", state)
			}
			for _, date := range state.Dates {
				if date.ContactID != owner.ID || date.Day == nil || (date.ID == existing.ID && *date.Day != 29) || (date.ID != existing.ID && (*date.Day != 20 || date.ID != *state.Reminders[0].ImportantDateID)) {
					t.Fatalf("unexpected date %+v", date)
				}
			}
		})
	}
}
