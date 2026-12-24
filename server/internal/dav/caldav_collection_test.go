package dav

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/emersion/go-webdav/caldav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
)

func calendarRequest(t *testing.T, backend *CalDAVBackend, ctx context.Context, method, path, body string, want int, headers ...http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
	if method == http.MethodPut {
		req.Header.Set("Content-Type", "text/calendar")
	} else if method == "REPORT" {
		req.Header.Set("Content-Type", "application/xml")
	}
	for _, fields := range headers {
		for name, values := range fields {
			for _, value := range values {
				req.Header.Add(name, value)
			}
		}
	}
	rec := httptest.NewRecorder()
	handler := newCalDAVHandler(backend)
	handler.ServeHTTP(rec, req)
	if rec.Code != want {
		t.Errorf("%s %s returned %d, want %d", method, path, rec.Code, want)
	}
	return rec
}

type calendarRecords struct {
	Dates       []models.ContactImportantDate
	Reminders   []models.ContactReminder
	Schedules   []models.ContactReminderScheduled
	Starts      []models.ContactReminderStart
	Tasks       []models.ContactTask
	Assignments []models.TaskContact
}

func calendarSnapshot(t *testing.T, db *gorm.DB) calendarRecords {
	t.Helper()
	var state calendarRecords
	for _, rows := range []any{&state.Dates, &state.Reminders, &state.Schedules, &state.Starts, &state.Tasks, &state.Assignments} {
		if err := db.Find(rows).Error; err != nil {
			t.Fatal(err)
		}
	}
	return state
}

func TestCalDAVMovedCalendarObjects(t *testing.T) {
	for _, scenario := range []string{"cached_path", "move_before_event_delete", "move_before_task_delete"} {
		t.Run(scenario, func(t *testing.T) {
			b, db, ctx, source, user := setupCalDAVSnapshotTest(t)
			target, err := services.NewVaultService(db).CreateVault(AccountIDFromContext(ctx), user, dto.CreateVaultRequest{Name: "Destination"}, "en")
			if err != nil {
				t.Fatal(err)
			}
			contact := createTestContact(t, db, source, user, "Calendar", "Traveler")
			date, err := services.NewImportantDateService(db).Create(contact.ID, source, dto.CreateImportantDateRequest{
				Label: "Birthday", DatePrecision: "month_day", Month: new(1), Day: new(1), RemindMe: new(true),
			})
			if err != nil {
				t.Fatal(err)
			}
			task := models.ContactTask{VaultID: source, Label: "Send card", AuthorName: "Calendar"}
			if err := db.Create(&task).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&models.TaskContact{ContactTaskID: task.ID, ContactID: contact.ID}).Error; err != nil {
				t.Fatal(err)
			}
			root := "/dav/calendars/" + user + "/"
			list := func(vault string, want int) []caldav.CalendarObject {
				t.Helper()
				objects, err := b.QueryCalendarObjects(ctx, root+vault+"/", nil)
				if err != nil || len(objects) != want {
					t.Fatalf("calendar %s has %d objects, want %d: %v", vault, len(objects), want, err)
				}
				return objects
			}
			old := list(source, 2)
			move := func() error {
				_, err := services.NewContactMoveService(db).Move(contact.ID, source, target.ID, user)
				return err
			}
			if scenario == "cached_path" {
				if err := move(); err != nil {
					t.Fatal(err)
				}
			} else {
				// Commit the move after the initial lookup but before DELETE writes.
				moved := false
				const hook = "caldav:move_after_lookup"
				if err := db.Callback().Query().After("gorm:after_query").Register(hook, func(tx *gorm.DB) {
					if moved || tx.Error != nil {
						return
					}
					switch row := tx.Statement.Dest.(type) {
					case *[]models.ContactImportantDate:
						moved = scenario == "move_before_event_delete" && len(*row) == 1 && (*row)[0].ID == date.ID
					case *[]models.ContactTask:
						moved = scenario == "move_before_task_delete" && len(*row) == 1 && (*row)[0].ID == task.ID
					}
					if moved {
						tx.AddError(move())
					}
				}); err != nil {
					t.Fatal(err)
				}
				for _, object := range old {
					if (object.Data.Children[0].Name == "VEVENT") == (scenario == "move_before_event_delete") {
						calendarRequest(t, b, ctx, http.MethodDelete, object.Path, "", http.StatusNotFound)
					}
				}
				if err := db.Callback().Query().Remove(hook); err != nil || !moved {
					t.Fatalf("move during delete: moved=%v, err=%v", moved, err)
				}
			}

			list(source, 0)
			current := list(target.ID, 2)
			before := calendarSnapshot(t, db)
			if len(before.Dates) != 1 || len(before.Reminders) != 1 || len(before.Schedules) != 1 || len(before.Starts) != 1 ||
				len(before.Tasks) != 1 || len(before.Assignments) != 1 || before.Tasks[0].VaultID != target.ID {
				t.Fatal("move must preserve date, reminder, pending delivery, personal start and assigned task")
			}
			for _, object := range current {
				previous := strings.Replace(object.Path, "/"+target.ID+"/", "/"+source+"/", 1)
				if previous != old[0].Path && previous != old[1].Path {
					t.Fatalf("move changed the UID: %s", object.Path)
				}
				get := calendarRequest(t, b, ctx, http.MethodGet, object.Path, "", 200)
				if get.Body.Len() == 0 || get.Header().Get("ETag") == "" {
					t.Fatal("missing representation or ETag")
				}
				report := `<c:calendar-multiget xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:d="DAV:"><d:prop><d:getetag/></d:prop><d:href>` + previous + `</d:href></c:calendar-multiget>`
				response := calendarRequest(t, b, ctx, "REPORT", root+source+"/", report, 207)
				if !strings.Contains(response.Body.String(), "404 Not Found") {
					t.Errorf("multiget exposed a moved object: %s", response.Body.String())
				}
				calendarRequest(t, b, ctx, http.MethodPut, previous, get.Body.String(), 404)
				for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodDelete} {
					calendarRequest(t, b, ctx, method, previous, "", 404)
				}
				again := calendarRequest(t, b, ctx, http.MethodGet, object.Path, "", 200)
				if again.Header().Get("ETag") != get.Header().Get("ETag") || again.Body.String() != get.Body.String() {
					t.Error("stale request changed the destination object")
				}
			}
			if !reflect.DeepEqual(before, calendarSnapshot(t, db)) {
				t.Fatal("stale calendar requests changed stored data or dependencies")
			}
			for _, object := range current {
				calendarRequest(t, b, ctx, http.MethodDelete, object.Path, "", 204)
				calendarRequest(t, b, ctx, http.MethodGet, object.Path, "", 404)
			}
			list(target.ID, 0)
			after := calendarSnapshot(t, db)
			if len(after.Dates)+len(after.Reminders)+len(after.Schedules)+len(after.Starts)+len(after.Tasks)+len(after.Assignments) != 0 {
				t.Fatal("destination deletion left calendar records or dependents")
			}
		})
	}
}

func TestCalDAVCollectionPathAndPermissions(t *testing.T) {
	b, db, ctx, source, user := setupCalDAVTest(t)
	other, err := services.NewVaultService(db).CreateVault(AccountIDFromContext(ctx), user, dto.CreateVaultRequest{Name: "Other"}, "en")
	if err != nil {
		t.Fatal(err)
	}
	root := "/dav/calendars/" + user + "/"
	uid := "shared-resource"
	// UUIDs are indexed independently. An event in one vault cannot hide a
	// task in a different vault with the same file name.
	c := createTestContact(t, db, source, user, "Private", "Anniversary")
	date := models.ContactImportantDate{UUID: &uid, ContactID: c.ID, Day: new(7), Month: new(3), Year: new(2020), Label: "Anniversary"}
	if err := db.Create(&date).Error; err != nil {
		t.Fatal(err)
	}
	task := models.ContactTask{UUID: &uid, VaultID: other.ID, Label: "Meeting"}
	if err := db.Create(&task).Error; err != nil {
		t.Fatal(err)
	}
	file := uid + ".ics"
	path := root + other.ID + "/" + file
	taskGet := calendarRequest(t, b, ctx, http.MethodGet, path, "", 200)
	if !strings.Contains(taskGet.Body.String(), "BEGIN:VTODO") {
		t.Fatal("same UID in a different collection hid the requested task")
	}
	for _, invalid := range []string{"/dav/calendars/another/" + other.ID + "/" + file, root + other.ID + "/extra/" + file, "/" + file} {
		calendarRequest(t, b, ctx, http.MethodGet, invalid, "", 404)
		calendarRequest(t, b, ctx, http.MethodDelete, invalid, "", 404)
		calendarRequest(t, b, ctx, http.MethodPut, invalid, taskGet.Body.String(), 400)
	}
	if err := db.Model(&models.UserVault{}).Where("user_id = ? AND vault_id = ?", user, other.ID).Update("permission", models.PermissionViewer).Error; err != nil {
		t.Fatal(err)
	}
	calendarRequest(t, b, ctx, http.MethodGet, path, "", 200)
	calendarRequest(t, b, ctx, http.MethodDelete, path, "", 403)
	if err := db.Where("user_id = ? AND vault_id = ?", user, other.ID).Delete(&models.UserVault{}).Error; err != nil {
		t.Fatal(err)
	}
	calendarRequest(t, b, ctx, http.MethodGet, path, "", 403)
	calendarRequest(t, b, ctx, http.MethodDelete, path, "", 403)
	calendarRequest(t, b, ctx, http.MethodGet, root+source+"/"+file, "", 200)
	if err := db.First(&models.ContactTask{}, task.ID).Error; err != nil {
		t.Fatal(err)
	}
}

// Listing assigns UIDs to unexported rows. A contact can move between
// selecting those rows and writing their first UID.
func TestCalDAVCollectionMoveBeforeUIDAssignment(t *testing.T) {
	for _, kind := range []string{"event", "task"} {
		t.Run(kind, func(t *testing.T) {
			b, db, ctx, source, user := setupCalDAVSnapshotTest(t)
			target, err := services.NewVaultService(db).CreateVault(AccountIDFromContext(ctx), user, dto.CreateVaultRequest{Name: "Destination"}, "en")
			if err != nil {
				t.Fatal(err)
			}
			c := createTestContact(t, db, source, user, "Birthday", "Guest")
			var row any
			if kind == "event" {
				row = &models.ContactImportantDate{ContactID: c.ID, Label: "Anniversary", Day: new(9), Month: new(6), Year: new(2020)}
				if err := db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			} else {
				task := &models.ContactTask{VaultID: source, Label: "Send card"}
				if err := db.Create(task).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Create(&models.TaskContact{ContactTaskID: task.ID, ContactID: c.ID}).Error; err != nil {
					t.Fatal(err)
				}
				row = task
			}
			const hook = "caldav:move_before_uid"
			moved := false
			if err := db.Callback().Query().After("gorm:after_query").Register(hook, func(tx *gorm.DB) {
				if moved || tx.Error != nil {
					return
				}
				switch found := tx.Statement.Dest.(type) {
				case *[]models.ContactImportantDate:
					moved = kind == "event" && len(*found) == 1
				case *[]models.ContactTask:
					moved = kind == "task" && len(*found) == 1
				}
				if moved {
					_, err := services.NewContactMoveService(db).Move(c.ID, source, target.ID, user)
					tx.AddError(err)
				}
			}); err != nil {
				t.Fatal(err)
			}
			defer db.Callback().Query().Remove(hook)
			root := "/dav/calendars/" + user + "/"
			old, err := b.ListCalendarObjects(ctx, root+source+"/", nil)
			if !moved || err != nil || len(old) != 0 {
				t.Errorf("source list after move: moved=%v, objects=%d, err=%v", moved, len(old), err)
			}
			var assigned int64
			if err := db.Model(row).Where("uuid IS NOT NULL").Count(&assigned).Error; err != nil || assigned != 0 {
				t.Errorf("stale listing assigned %d UIDs: %v", assigned, err)
			}
			current, err := b.ListCalendarObjects(ctx, root+target.ID+"/", nil)
			if err != nil || len(current) != 1 || !strings.HasPrefix(current[0].Path, root+target.ID+"/") {
				t.Fatalf("destination listing: %v, %v", current, err)
			}
			calendarRequest(t, b, ctx, http.MethodGet, current[0].Path, "", 200)
		})
	}
}

func TestCalDAVCollectionLookupFailurePreservesTask(t *testing.T) {
	b, db, ctx, vault, user := setupCalDAVTest(t)
	task := models.ContactTask{VaultID: vault, UUID: new("errand"), Label: "Collect package"}
	if err := db.Create(&task).Error; err != nil {
		t.Fatal(err)
	}
	const hook = "caldav:fail_event_query"
	failure := errors.New("event lookup unavailable")
	if err := db.Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*[]models.ContactImportantDate); ok {
			tx.AddError(failure)
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer db.Callback().Query().Remove(hook)
	path := "/dav/calendars/" + user + "/" + vault + "/errand.ics"
	if object, err := b.GetCalendarObject(ctx, path, nil); object != nil || !errors.Is(err, failure) {
		t.Errorf("GET after failed lookup: %v, %v", object, err)
	}
	if err := b.DeleteCalendarObject(ctx, path); !errors.Is(err, failure) {
		t.Errorf("DELETE after failed lookup: %v", err)
	}
	if err := db.First(&models.ContactTask{}, task.ID).Error; err != nil {
		t.Fatal(err)
	}
}

func TestCalDAVCollectionPutUsesLocalUID(t *testing.T) {
	b, db, ctx, source, user := setupCalDAVTest(t)
	target, err := services.NewVaultService(db).CreateVault(AccountIDFromContext(ctx), user, dto.CreateVaultRequest{Name: "Destination"}, "en")
	if err != nil {
		t.Fatal(err)
	}
	for _, vault := range []string{source, target.ID} {
		c := createTestContact(t, db, vault, user, "Calendar", "Writer")
		if err := db.Create(&models.ContactImportantDate{
			UUID: new("anniversary"), ContactID: c.ID, Label: "Original event", Day: new(7), Month: new(3), Year: new(2020),
		}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&models.ContactTask{UUID: new("errand"), VaultID: vault, Label: "Original task"}).Error; err != nil {
			t.Fatal(err)
		}
	}
	root := "/dav/calendars/" + user + "/"
	for _, file := range []string{"anniversary.ics", "errand.ics"} {
		sourcePath, destPath := root+source+"/"+file, root+target.ID+"/"+file
		before := calendarRequest(t, b, ctx, http.MethodGet, sourcePath, "", 200).Body.String()
		body := calendarRequest(t, b, ctx, http.MethodGet, destPath, "", 200).Body.String()
		edit := strings.Replace(body, "Original", "Changed", 1)
		calendarRequest(t, b, ctx, http.MethodPut, destPath, edit, 201)
		if current := calendarRequest(t, b, ctx, http.MethodGet, destPath, "", 200); !strings.Contains(current.Body.String(), "Changed") {
			t.Errorf("local edit not applied to %s", file)
		}
		calendarRequest(t, b, ctx, http.MethodDelete, destPath, "", 204)
		calendarRequest(t, b, ctx, http.MethodGet, destPath, "", 404)
		if got := calendarRequest(t, b, ctx, http.MethodGet, sourcePath, "", 200).Body.String(); got != before {
			t.Errorf("changed another collection's %s", file)
		}
	}
}
