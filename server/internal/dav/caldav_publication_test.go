package dav

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
)

func calendarFeedIdentities(t *testing.T, db *gorm.DB, vault, user string, want int) map[string]string {
	t.Helper()
	data, err := services.NewCalendarICSService(db).ExportVault(vault, user)
	if err != nil {
		t.Fatal(err)
	}
	cal, err := ical.NewDecoder(bytes.NewReader(data)).Decode()
	if err != nil || len(cal.Children) != want {
		t.Fatalf("expected %d subscription entries: %s, %v", want, data, err)
	}
	entries := make(map[string]string)
	for _, component := range cal.Children {
		uid, err := component.Props.Text(ical.PropUID)
		if _, seen := entries[uid]; seen || err != nil || uid == "" {
			t.Fatalf("missing or repeated UID %q: %v", uid, err)
		}
		entries[uid], err = component.Props.Text(ical.PropSummary)
		if err != nil || entries[uid] == "" {
			t.Fatalf("missing summary for %q", uid)
		}
	}
	return entries
}

func TestCalDAVPublishedIdentities(t *testing.T) {
	for _, tc := range []struct{ name, uid, filename, create string }{
		{"reserved_address", "invitation", "bonds-important-date-1.ics", "date"},
		{"date_uid", "bonds-important-date-1", "invitation.ics", "date"},
		{"task_uid", "bonds-task-2", "bonds-task-2.ics", "task"},
		{"linked_reminder", "bonds-reminder-1", "invitation.ics", "date"},
		{"activity", "bonds-activity-1", "invitation.ics", "activity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVTest(t)
			c := createTestContact(t, db, vault, user, "Alice", "Calendar")
			root := "/dav/calendars/" + user + "/" + vault + "/"
			body := strings.Replace(calendarGreeting("VTODO"), "UID:greeting", "UID:"+tc.uid, 1)
			path := root + tc.filename
			put := calendarRequest(t, b, ctx, "PUT", path, body, 201, http.Header{"If-None-Match": {"*"}})
			tag := put.Header().Get("ETag")
			if tag == "" || put.Header().Get("Location") != path {
				t.Fatal("creation did not publish its address and version")
			}
			wantDAV, wantFeed := 2, 2
			var err error
			switch tc.create {
			case "date":
				wantFeed = 3
				_, err = services.NewImportantDateService(db).Create(c.ID, vault, dto.CreateImportantDateRequest{
					Label: "Birthday", DatePrecision: "month_day", Month: new(8), Day: new(15), RemindMe: new(true),
				})
			case "task":
				_, err = services.NewVaultTaskService(db).Create(vault, user, dto.CreateVaultTaskRequest{Label: "Deliver"})
			case "activity":
				wantDAV = 1
				category := models.ActivityCategory{VaultID: vault}
				if err := db.Create(&category).Error; err != nil {
					t.Fatal(err)
				}
				kind := models.ActivityType{ActivityCategoryID: category.ID}
				if err := db.Create(&kind).Error; err != nil {
					t.Fatal(err)
				}
				activity := services.NewActivityService(db)
				req := dto.ActivityUpsertRequest{PrimaryContactID: c.ID, ActivityTypeID: kind.ID, Title: "Lunch", StartDate: new(time.Now().UTC())}
				created, createErr := activity.Create(vault, req)
				if createErr != nil {
					t.Fatal(createErr)
				}
				original := calendarFeedIdentities(t, db, vault, user, wantFeed)
				req.Title = "Dinner"
				if _, err := activity.Update(vault, created.ID, req); err != nil {
					t.Fatal(err)
				}
				for uid, title := range calendarFeedIdentities(t, db, vault, user, wantFeed) {
					if uid != tc.uid && (original[uid] != "Lunch" || title != "Dinner") {
						t.Fatalf("lost activity UID %q", uid)
					}
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			before := calendarFeedIdentities(t, db, vault, user, wantFeed)
			if before[tc.uid] != "Card" {
				t.Fatalf("original UID changed owner: %v", before)
			}
			report := calendarRequest(t, b, ctx, "REPORT", root, `<c:calendar-query xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:d="DAV:"><d:prop><d:getetag/></d:prop><c:filter><c:comp-filter name="VCALENDAR"/></c:filter></c:calendar-query>`, 207)
			objects, err := b.ListCalendarObjects(ctx, root, nil)
			if err != nil || len(objects) != wantDAV {
				t.Fatalf("unexpected listing %d: %v", len(objects), err)
			}
			for _, obj := range objects {
				get := calendarRequest(t, b, ctx, "GET", obj.Path, "", 200)
				uid, _ := obj.Data.Children[0].Props.Text(ical.PropUID)
				if strings.Count(report.Body.String(), obj.Path) != 1 || before[uid] == "" ||
					get.Header().Get("ETag") != fmt.Sprintf("%q", obj.ETag) || !strings.Contains(get.Body.String(), "UID:"+uid+"\r\n") {
					t.Fatalf("ambiguous resource %q (%q)", obj.Path, uid)
				}
			}
			if got := calendarRequest(t, b, ctx, "GET", path, "", 200); got.Header().Get("ETag") != tag {
				t.Fatal("previous address changed")
			}
			if !reflect.DeepEqual(before, calendarFeedIdentities(t, db, vault, user, wantFeed)) {
				t.Fatal("first sync changed subscription")
			}
			if tc.create == "date" {
				state := calendarSnapshot(t, db)
				if len(state.Dates) != 1 || state.Dates[0].Year != nil || len(state.Reminders) != 1 || len(state.Schedules) != 1 ||
					state.Reminders[0].ImportantDateID == nil || *state.Reminders[0].ImportantDateID != state.Dates[0].ID {
					t.Fatal("birthday or reminder changed")
				}
			}
			// Deleting the original must not rename a surviving entry.
			calendarRequest(t, b, ctx, "DELETE", path, "", 204, http.Header{"If-Match": {tag}})
			delete(before, tc.uid)
			if !reflect.DeepEqual(before, calendarFeedIdentities(t, db, vault, user, wantFeed-1)) {
				t.Fatal("identity depended on another object's lifetime")
			}
		})
	}
}

func TestCalDAVSubscriptionConflictOnMove(t *testing.T) {
	b, db, ctx, vault, user := setupCalDAVTest(t)
	c := createTestContact(t, db, vault, user, "Alice", "Calendar")
	_, err := services.NewImportantDateService(db).Create(c.ID, vault, dto.CreateImportantDateRequest{
		Label: "Birthday", Month: new(8), Day: new(15), DatePrecision: "month_day", RemindMe: new(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	before := calendarSnapshot(t, db)
	if len(before.Reminders) != 1 {
		t.Fatal("missing birthday reminder")
	}
	uid := services.CalendarUID(nil, "reminder", before.Reminders[0].ID)
	body := strings.Replace(calendarGreeting("VTODO"), "UID:greeting", "UID:"+uid, 1)
	root := "/dav/calendars/" + user + "/"
	calendarRequest(t, b, ctx, "PUT", root+vault+"/alias.ics", body, 412, http.Header{"If-None-Match": {"*"}})
	calendarRequest(t, b, ctx, "PUT", root+vault+"/alias.ics", body, 409)
	if !reflect.DeepEqual(before, calendarSnapshot(t, db)) {
		t.Fatal("conflict modified source")
	}
	dst, err := services.NewVaultService(db).CreateVault(AccountIDFromContext(ctx), user, dto.CreateVaultRequest{Name: "Destination"}, "en")
	if err != nil {
		t.Fatal(err)
	}
	target := root + dst.ID + "/alias.ics"
	calendarRequest(t, b, ctx, "PUT", target, body, 201)
	saved := calendarSnapshot(t, db)
	move := services.NewContactMoveService(db)
	if _, err := move.Move(c.ID, vault, dst.ID, user); !errors.Is(err, services.ErrCalendarResourceConflict) {
		t.Fatalf("conflicting move: %v", err)
	}
	if !reflect.DeepEqual(saved, calendarSnapshot(t, db)) {
		t.Fatal("failed move changed the original schedule")
	}
	original := calendarFeedIdentities(t, db, vault, user, 2)
	calendarRequest(t, b, ctx, "DELETE", target, "", 204)
	if _, err := move.Move(c.ID, vault, dst.ID, user); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(original, calendarFeedIdentities(t, db, dst.ID, user, 2)) {
		t.Fatal("move changed subscription identity")
	}
}

func TestCalDAVConcurrentDerivedAddress(t *testing.T) {
	for _, tc := range []struct{ filename, uid string }{
		{"bonds-important-date-1.ics", "greeting"},
		{"client.ics", "bonds-important-date-1"},
		{"client.ics", "bonds-reminder-1"},
	} {
		t.Run(tc.uid, func(t *testing.T) {
			_, db, ctx, vault, user := setupCalDAVTest(t)
			// DAV assigns a task to the first contact. Creating the birthday for
			// the other owner also exercises publication without a shared row lock.
			first := createTestContact(t, db, vault, user, "Alice", "Calendar")
			c := createTestContact(t, db, vault, user, "Sam", "Calendar")
			if first.ID > c.ID {
				c = first
			}
			db = calendarWriterDB(t, db)
			b := NewCalDAVBackend(db)
			root := "/dav/calendars/" + user + "/" + vault + "/"
			path := root + tc.filename
			body := strings.Replace(calendarGreeting("VTODO"), "UID:greeting", "UID:"+tc.uid, 1)
			req := httptest.NewRequest("PUT", path, strings.NewReader(body)).WithContext(ctx)
			req.Header.Set("Content-Type", "text/calendar")
			req.Header.Set("If-None-Match", "*")
			rec := httptest.NewRecorder()
			start, done := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				<-start
				newCalDAVHandler(b).ServeHTTP(rec, req)
			}()
			close(start)
			_, err := services.NewImportantDateService(db).Create(c.ID, vault, dto.CreateImportantDateRequest{
				Label: "Birthday", DatePrecision: "month_day", Month: new(8), Day: new(15), RemindMe: new(true),
			})
			<-done
			if err != nil || (rec.Code != 201 && rec.Code != 412) {
				t.Fatalf("ordinary creation: %v, DAV status %d", err, rec.Code)
			}
			count := 1
			if rec.Code == 201 {
				count++
			}
			feed := calendarFeedIdentities(t, db, vault, user, count+1)
			listed, err := b.ListCalendarObjects(ctx, root, nil)
			if err != nil || len(listed) != count {
				t.Fatalf("listing %d: %v", len(listed), err)
			}
			seen := map[string]bool{}
			for _, obj := range listed {
				got := calendarRequest(t, b, ctx, "GET", obj.Path, "", 200)
				uid, _ := obj.Data.Children[0].Props.Text(ical.PropUID)
				if seen[obj.Path] || feed[uid] == "" || got.Header().Get("ETag") != fmt.Sprintf("%q", obj.ETag) {
					t.Fatal("published unreadable or repeated address")
				}
				seen[obj.Path] = true
			}
			if rec.Code == 201 {
				if !seen[path] || feed[tc.uid] != "Card" {
					t.Fatal("created task lost its address or UID")
				}
			} else if !seen[root+"bonds-important-date-1.ics"] || (tc.uid != "greeting" && feed[tc.uid] == "") {
				t.Fatal("DAV creation refused without a published conflict")
			}
			state := calendarSnapshot(t, db)
			if len(state.Dates) != 1 || state.Dates[0].ContactID != c.ID || len(state.Schedules) != 1 || len(state.Reminders) != 1 {
				t.Fatal("ordinary creation lost its calendar data")
			}
		})
	}
}
