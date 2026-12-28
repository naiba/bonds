package dav

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/emersion/go-ical"
	"github.com/google/uuid"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
)

func TestCalDAVBirthdayViewerSnapshot(t *testing.T) {
	for _, order := range []string{"date_then_preference", "preference_then_date", "date_only", "preference_only"} {
		t.Run(order, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVSnapshotTest(t)
			c := createTestContact(t, db, vault, user, "Jane", "Doe")
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			uid := uuid.NewString()
			d := models.ContactImportantDate{ContactID: c.ID, UUID: &uid, Label: "Birthday", Day: new(14), Month: new(2), Year: new(2000), DatePrecision: "full", CalendarType: "gregorian"}
			check(db.Create(&d).Error)
			root := "/dav/calendars/" + user + "/" + vault + "/"
			path := root + uid + ".ics"
			type event struct{ day, name, tag string }
			read := func() event {
				rec := calendarRequest(t, b, ctx, "GET", path, "", 200)
				tag := rec.Header().Get("ETag")
				if tag != fmt.Sprintf(`"%x"`, sha256.Sum256(rec.Body.Bytes())) {
					t.Fatal("ETag does not identify the response", tag)
				}
				cal, err := ical.NewDecoder(rec.Body).Decode()
				check(err)
				if len(cal.Children) != 1 || cal.Children[0].Name != ical.CompEvent {
					t.Fatal("expected one event")
				}
				p := cal.Children[0].Props
				if p.Get(ical.PropUID).Value != uid {
					t.Fatal("wrong UID")
				}
				e := event{p.Get(ical.PropDateTimeStart).Value, p.Get(ical.PropSummary).Value, tag}
				t.Logf("%s GET %s %+v", db.Dialector.Name(), uid, e)
				return e
			}
			initial := read()
			if initial.day != "20000214" || initial.name != "Jane Doe - Birthday" {
				t.Fatal(initial)
			}
			changeDate := func() {
				_, err := services.NewImportantDateService(db).Update(d.ID, c.ID, vault, dto.UpdateImportantDateRequest{Label: "Birthday", DatePrecision: "full", CalendarType: "gregorian", Year: new(2000), Month: new(2), Day: new(15)})
				check(err)
			}
			changeName := func() {
				check(services.NewPreferenceService(db).UpdateNameOrder(user, dto.UpdateNameOrderRequest{NameOrder: "%last_name% %first_name%"}))
			}
			// Pause before whichever query runs second. A mere reversal of the
			// two reads cannot guarantee a consistent view in both commit orders.
			var dates, viewer, entered atomic.Bool
			var middle event
			check(db.Callback().Query().Before("gorm:query").Register("birthday:viewer", func(tx *gorm.DB) {
				switch tx.Statement.Table {
				case "contact_important_dates":
					dates.Store(true)
				case "users":
					viewer.Store(true)
				default:
					return
				}
				if !dates.Load() || !viewer.Load() || !entered.CompareAndSwap(false, true) {
					return
				}
				switch order {
				case "preference_then_date":
					changeName()
					middle = read()
					changeDate()
				case "preference_only":
					changeName()
					middle = read()
				case "date_only":
					changeDate()
					middle = read()
				default:
					changeDate()
					middle = read()
					changeName()
				}
			}))
			observed := read()
			latest := read()
			if !entered.Load() || observed != initial {
				t.Errorf("lost snapshot: initial=%v middle=%v observed=%v final=%v", initial, middle, observed, latest)
			}
			wantDay, wantName := "20000215", "Doe Jane - Birthday"
			if order == "date_only" {
				wantName = initial.name
			}
			if order == "preference_only" {
				wantDay = initial.day
			}
			if latest.day != wantDay || latest.name != wantName || latest.tag == initial.tag {
				t.Fatal("wrong final view", latest)
			}
			objects, err := b.ListCalendarObjects(ctx, root, nil)
			check(err)
			if len(objects) != 1 || objects[0].Path != path || objects[0].ETag != strings.Trim(latest.tag, `"`) {
				t.Fatal("collection differs from GET")
			}
			calendarRequest(t, b, ctx, "DELETE", path, "", 412, http.Header{"If-Match": {initial.tag}})
			if read() != latest {
				t.Fatal("stale deletion changed event")
			}
		})
	}
}
