package dav

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
)

func TestCalDAVWriteValidatorLists(t *testing.T) {
	for _, kind := range []string{"VEVENT", "VTODO"} {
		t.Run(kind, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVTest(t)
			c := createTestContact(t, db, vault, user, "Alice", "Calendar")
			root := "/dav/calendars/" + user + "/" + vault + "/"
			if kind == "VEVENT" {
				_, err := services.NewImportantDateService(db).Create(c.ID, vault, dto.CreateImportantDateRequest{
					Label: "Birthday", Year: new(2001), Month: new(8), Day: new(15), DatePrecision: "full", RemindMe: new(true),
				})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				for _, condition := range []http.Header{
					{"If-Match": {"*"}}, {"If-Match": {`"missing", "another"`}}, {"If-None-Match": {`*, "other"`}},
				} {
					calendarRequest(t, b, ctx, "PUT", root+"task.ics", calendarGreeting(kind), 412, condition)
				}
				calendarRequest(t, b, ctx, "PUT", root+"task.ics", calendarGreeting(kind), 201, http.Header{"If-None-Match": {"*"}})
			}
			objects, err := b.ListCalendarObjects(ctx, root, nil)
			if err != nil || len(objects) != 1 {
				t.Fatalf("list: %d, %v", len(objects), err)
			}
			path := objects[0].Path
			get := func() (string, string) {
				res := calendarRequest(t, b, ctx, "GET", path, "", 200)
				tag := res.Header().Get("ETag")
				if tag == "" {
					t.Fatal("missing ETag")
				}
				return tag, res.Body.String()
			}
			old, body := get()
			edit := func(body, from, to string) string {
				changed := strings.NewReplacer("200108"+from, "200108"+to, "Card", "Send gift", "Send gift", "Posted").Replace(body)
				if changed == body {
					t.Fatal("edit did not change calendar")
				}
				return changed
			}
			calendarRequest(t, b, ctx, "PUT", path, edit(body, "15", "16"), 201, http.Header{"If-Match": {"*"}})
			current, body := get()
			if old == current {
				t.Fatal("version did not change")
			}
			next := edit(body, "16", "17")
			before := calendarSnapshot(t, db)
			if kind == "VEVENT" && (len(before.Dates) != 1 || *before.Dates[0].Day != 16 || len(before.Reminders) != 1 || len(before.Schedules) != 1) {
				t.Fatal("missing saved date or linked reminder")
			}
			for _, headers := range []http.Header{
				{"If-None-Match": {old, current}},
				{"If-None-Match": {old + ", W/" + current}},
				{"If-None-Match": {"*"}},
				{"If-Match": {old, "W/" + current}},
				{"If-Match": {current}, "If-None-Match": {old, current}},
				{"If-Match": {current, "*"}},
				{"If-Match": {current + ", broken"}},
				{"If-Match": {""}},
				{"If-None-Match": {`"unterminated`}},
			} {
				calendarRequest(t, b, ctx, "PUT", path, next, 412, headers)
				calendarRequest(t, b, ctx, "DELETE", path, "", 412, headers)
				if !reflect.DeepEqual(before, calendarSnapshot(t, db)) {
					t.Fatalf("rejected %v changed calendar data", headers)
				}
			}
			calendarRequest(t, b, ctx, "PUT", path, next, 201, http.Header{
				"If-Match": {old + ", " + current}, "If-None-Match": {`W/"a,b"`, old},
			})
			latest, body := get()
			if latest == current {
				t.Fatal("valid conditional update not applied")
			}
			if kind == "VEVENT" {
				after := calendarSnapshot(t, db)
				if len(after.Dates) != 1 || *after.Dates[0].Day != 17 || len(after.Reminders) != 1 || *after.Reminders[0].Day != 17 ||
					len(after.Schedules) != 1 || after.Schedules[0].ScheduledAt.Day() != 17 {
					t.Fatal("birthday and schedule diverged")
				}
			} else if !strings.Contains(body, "Posted") {
				t.Fatal("task was not edited")
			}
			calendarRequest(t, b, ctx, "DELETE", path, "", 204, http.Header{"If-Match": {old, " W/" + current + ", " + latest}})
			calendarRequest(t, b, ctx, "GET", path, "", 404)
			after := calendarSnapshot(t, db)
			if len(after.Dates)+len(after.Reminders)+len(after.Starts)+len(after.Schedules)+len(after.Tasks)+len(after.Assignments) != 0 {
				t.Fatal("valid conditional deletion did not cascade")
			}
		})
	}
}

// A conditional device edit and the three browser deletion paths all
// affect the same calendar day, including its last linked reminder.
func TestCalDAVEditBeforeRemoval(t *testing.T) {
	b, db, ctx, vault, user := setupCalDAVTest(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	c := createTestContact(t, db, vault, user, "Birch", "Garden")
	root := "/dav/calendars/" + user + "/" + vault + "/"
	dates := services.NewImportantDateService(db)
	d, err := dates.Create(c.ID, vault, dto.CreateImportantDateRequest{Label: "Festival", Year: new(2001), Month: new(8), Day: new(15), RemindMe: new(true)})
	check(err)
	var r models.ContactReminder
	check(db.First(&r, "important_date_id = ?", d.ID).Error)
	profiles := services.NewContactService(db)
	key := func(kind string, id uint) string {
		row, err := profiles.PrepareContactEdit(c.ID, vault, user, dto.PrepareProfileSubmissionRequest{Kind: kind, TargetID: id})
		check(err)
		return row.SubmissionID
	}
	profile, delDate, delReminder := key("profile", 0), key("del_date", d.ID), key("del_reminder", r.ID)
	objects, err := b.ListCalendarObjects(ctx, root, nil)
	check(err)
	if len(objects) != 1 {
		t.Fatalf("events: %d", len(objects))
	}
	path := objects[0].Path
	read := calendarRequest(t, b, ctx, "GET", path, "", 200)
	day := strings.ReplaceAll(read.Body.String(), "20010815", "20010817")
	if day == read.Body.String() {
		t.Fatal("no calendar day")
	}
	calendarRequest(t, b, ctx, "PUT", path, day, 201, http.Header{"If-Match": {read.Header().Get("ETag")}})
	_, err = profiles.UpdateContact(c.ID, vault, user, dto.UpdateContactRequest{SubmissionID: profile, ChangedFields: &[]string{}, ImportantDateChanges: &dto.ImportantDateChangesRequest{Delete: []uint{d.ID}}})
	for _, failure := range []error{err, dates.DeleteWithSubmission(d.ID, c.ID, vault, user, delDate), services.NewReminderService(db).DeleteWithSubmission(r.ID, c.ID, vault, user, delReminder)} {
		if failure != services.ErrProfileSubmissionConflict {
			t.Fatalf("stale removal: %v", failure)
		}
	}
	var pending []models.ContactReminderScheduled
	check(db.Where("triggered_at IS NULL").Find(&pending).Error)
	if len(pending) != 1 || pending[0].ScheduledAt.Day() != 17 || !strings.Contains(calendarRequest(t, b, ctx, "GET", path, "", 200).Body.String(), "20010817") {
		t.Fatalf("lost accepted day: %+v", pending)
	}
	t.Log("conditional PUT preserved August 17, all three earlier deletions conflicted")
}
