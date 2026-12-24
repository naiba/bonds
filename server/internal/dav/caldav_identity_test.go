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

	"github.com/emersion/go-ical"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
)

func TestCalDAVDeleteConditions(t *testing.T) {
	for _, change := range []string{"rename", "date", "rename_during_delete", "date_during_delete", "task_during_delete"} {
		t.Run(change, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVSnapshotTest(t)
			c := createTestContact(t, db, vault, user, "Alice", "Calendar")
			root := "/dav/calendars/" + user + "/" + vault + "/"
			svc := services.NewImportantDateService(db)
			task := strings.HasPrefix(change, "task")
			wantStarts := 0
			if task {
				calendarRequest(t, b, ctx, "PUT", root+"greeting.ics", calendarGreeting("VTODO"), 201)
			} else {
				req := dto.CreateImportantDateRequest{Label: "Birthday", DatePrecision: "full", Year: new(2001), Month: new(8), Day: new(15), RemindMe: new(true)}
				if strings.HasPrefix(change, "rename") {
					req.Year = nil
					req.DatePrecision = "month_day"
					wantStarts = 1
				}
				_, err := svc.Create(c.ID, vault, req)
				if err != nil {
					t.Fatal(err)
				}
			}
			objects, err := b.ListCalendarObjects(ctx, root, nil)
			if err != nil || len(objects) != 1 {
				t.Fatalf("first sync: %d %v", len(objects), err)
			}
			path := objects[0].Path
			old := calendarRequest(t, b, ctx, "GET", path, "", 200).Header().Get("ETag")
			var saved calendarRecords
			save := func() {
				t.Helper()
				state := calendarSnapshot(t, db)
				var err error
				switch {
				case task:
					err = db.Model(&state.Tasks[0]).UpdateColumn("label", "Keep task").Error
				case strings.HasPrefix(change, "rename"):
					err = db.Model(&c).Update("first_name", "Betty").Error
				default:
					_, err = svc.Update(state.Dates[0].ID, c.ID, vault, dto.UpdateImportantDateRequest{Label: "Birthday", DatePrecision: "full", Year: new(2001), Month: new(8), Day: new(16), RemindMe: new(true)})
				}
				if err != nil {
					t.Fatal(err)
				}
				saved = calendarSnapshot(t, db)
			}
			if strings.HasSuffix(change, "_during_delete") {
				const hook = "caldav:save_before_conditional_delete"
				committed := false
				if err := db.Callback().Query().After("gorm:after_query").Register(hook, func(tx *gorm.DB) {
					date, foundDate := tx.Statement.Dest.(*[]models.ContactImportantDate)
					todo, foundTask := tx.Statement.Dest.(*[]models.ContactTask)
					if !committed && ((foundDate && len(*date) == 1 && !task) || (foundTask && len(*todo) == 1 && task)) {
						committed = true
						save()
					}
				}); err != nil {
					t.Fatal(err)
				}
				defer db.Callback().Query().Remove(hook)
			} else {
				save()
			}
			calendarRequest(t, b, ctx, "DELETE", path, "", 412, http.Header{"If-Match": {old}})
			if task {
				if len(saved.Tasks) != 1 || len(saved.Assignments) != 1 || saved.Tasks[0].Label != "Keep task" {
					t.Fatal("missing concurrent task save")
				}
			} else if len(saved.Dates) != 1 || len(saved.Reminders) != 1 || len(saved.Schedules) != 1 || len(saved.Starts) != wantStarts || saved.Schedules[0].TriggeredAt != nil {
				t.Fatal("missing saved birthday or pending reminder")
			}
			current := calendarRequest(t, b, ctx, "GET", path, "", 200).Header().Get("ETag")
			if old == "" || current == "" || old == current {
				t.Fatal("missing version change")
			}
			calendarRequest(t, b, ctx, "DELETE", path, "", 412, http.Header{"If-None-Match": {current}})
			if !reflect.DeepEqual(saved, calendarSnapshot(t, db)) {
				t.Fatal("rejected DELETE changed stored records")
			}
			calendarRequest(t, b, ctx, "DELETE", path, "", 204, http.Header{"If-Match": {current}})
			calendarRequest(t, b, ctx, "GET", path, "", 404)
			after := calendarSnapshot(t, db)
			if len(after.Dates)+len(after.Tasks)+len(after.Assignments)+len(after.Reminders)+len(after.Schedules)+len(after.Starts) != 0 {
				t.Fatal("valid delete did not cascade")
			}
		})
	}
}

func TestCalDAVRequestAddress(t *testing.T) {
	for _, kind := range []string{"VEVENT", "VTODO"} {
		t.Run(kind, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVTest(t)
			createTestContact(t, db, vault, user, "Calendar", "Reader")
			root := "/dav/calendars/" + user + "/" + vault + "/"
			create := http.Header{"If-None-Match": {"*"}}
			first, second := root+"greeting.ics", root+"my-calendar-file"
			occupied := calendarRequest(t, b, ctx, "PUT", first, calendarGreeting("VEVENT"), 201, create)
			firstTag := occupied.Header().Get("ETag")
			uid := "https://example.org/anniversary/annual"
			body := strings.Replace(calendarGreeting(kind), "UID:greeting", "UID:"+uid, 1)
			before := calendarSnapshot(t, db)
			calendarRequest(t, b, ctx, "PUT", first, body, 412, create)
			calendarRequest(t, b, ctx, "PUT", first, body, 412, http.Header{"If-None-Match": {firstTag}})
			calendarRequest(t, b, ctx, "PUT", first, body, 409, http.Header{"If-Match": {firstTag}})
			calendarRequest(t, b, ctx, "PUT", first, body, 409)
			if !reflect.DeepEqual(before, calendarSnapshot(t, db)) {
				t.Fatal("occupied address created another object")
			}
			put := calendarRequest(t, b, ctx, "PUT", second, body, 201, create)
			if put.Header().Get("Location") != second {
				t.Fatalf("lost custom name: %v", put.Header())
			}
			get := calendarRequest(t, b, ctx, "GET", second, "", 200)
			tag := get.Header().Get("ETag")
			if tag == "" || tag != put.Header().Get("ETag") || !strings.Contains(get.Body.String(), "UID:"+uid) {
				t.Fatal("wrong resource at Location")
			}
			objects, err := b.ListCalendarObjects(ctx, root, nil)
			if err != nil || len(objects) != 2 {
				t.Fatalf("after PUT: %d %v", len(objects), err)
			}
			for _, o := range objects {
				if o.Path != first && o.Path != second {
					t.Fatalf("unexpected href %q", o.Path)
				}
				read := calendarRequest(t, b, ctx, "GET", o.Path, "", 200)
				if read.Header().Get("ETag") != fmt.Sprintf("%q", o.ETag) {
					t.Fatal("listed version differs from GET")
				}
			}
			before = calendarSnapshot(t, db)
			edit := strings.Replace(get.Body.String(), "Card", "Gift", 1)
			match := http.Header{"If-Match": {tag}}
			calendarRequest(t, b, ctx, "PUT", first, edit, 412, match)
			calendarRequest(t, b, ctx, "PUT", first, edit, 409)
			if !reflect.DeepEqual(before, calendarSnapshot(t, db)) {
				t.Fatal("request to another href changed the source")
			}
			alias := calendarRequest(t, b, ctx, "PUT", root+"client.ics", edit, 201, match)
			if alias.Header().Get("Location") != second {
				t.Fatal("alias edit should advertise the canonical href")
			}
			updated := calendarRequest(t, b, ctx, "GET", second, "", 200)
			if !strings.Contains(updated.Body.String(), "Gift") || updated.Header().Get("ETag") != alias.Header().Get("ETag") {
				t.Fatal("missing alias update")
			}
			calendarRequest(t, b, ctx, "DELETE", second, "", 204)
			calendarRequest(t, b, ctx, "GET", second, "", 404)
			calendarRequest(t, b, ctx, "GET", first, "", 200)
		})
	}
}

// Moves on older installations could place two objects of the same type at
// one address. Neither the first database row nor the request body can
// disambiguate a cached edit or deletion.
func TestCalDAVLegacyAddressConflict(t *testing.T) {
	for _, kind := range []string{"VEVENT", "VTODO", "mixed"} {
		t.Run(kind, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVTest(t)
			c := createTestContact(t, db, vault, user, "Calendar", "Reader")
			root := "/dav/calendars/" + user + "/" + vault + "/"
			for i := range 2 {
				var row any
				if kind == "VEVENT" || kind == "mixed" && i == 0 {
					row = &models.ContactImportantDate{ContactID: c.ID, UUID: new("greeting"), Label: "Birthday", Day: new(15 + i), Month: new(8), Year: new(2001)}
				} else {
					row = &models.ContactTask{VaultID: vault, UUID: new("greeting"), Label: "Send card"}
				}
				if err := db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			before := calendarSnapshot(t, db)
			path := root + "greeting.ics"
			component := kind
			if kind == "mixed" {
				component = "VEVENT"
			}
			edit := strings.Replace(calendarGreeting(component), "Card", "Gift", 1)
			calendarRequest(t, b, ctx, "GET", path, "", 409)
			calendarRequest(t, b, ctx, "PUT", path, edit, 409)
			calendarRequest(t, b, ctx, "PUT", root+"alias.ics", edit, 409)
			calendarRequest(t, b, ctx, "DELETE", path, "", 409)
			if !reflect.DeepEqual(before, calendarSnapshot(t, db)) {
				t.Fatal("ambiguous resource was modified")
			}
		})
	}
}

func TestCalDAVMoveConflict(t *testing.T) {
	for _, mode := range []string{"same_uid", "same_name", "both", "different", "moving_task"} {
		t.Run(mode, func(t *testing.T) {
			b, db, ctx, source, user := setupCalDAVTest(t)
			c := createTestContact(t, db, source, user, "Calendar", "Traveler")
			dst, err := services.NewVaultService(db).CreateVault(AccountIDFromContext(ctx), user, dto.CreateVaultRequest{Name: "Destination"}, "en")
			if err != nil {
				t.Fatal(err)
			}
			createTestContact(t, db, dst.ID, user, "Calendar", "Resident")
			base := "/dav/calendars/" + user + "/"
			eventVault, taskVault := source, dst.ID
			if mode == "moving_task" {
				eventVault, taskVault = taskVault, eventVault
			}
			event := base + eventVault + "/greeting.ics"
			calendarRequest(t, b, ctx, "PUT", event, calendarGreeting("VEVENT"), 201)
			todo := calendarGreeting("VTODO")
			task := base + taskVault + "/greeting.ics"
			if mode == "different" || mode == "same_name" {
				todo = strings.Replace(todo, "UID:greeting", "UID:errand", 1)
			}
			if mode == "different" || mode == "same_uid" {
				task = base + taskVault + "/errand.ics"
			}
			calendarRequest(t, b, ctx, "PUT", task, todo, 201)
			cached := calendarRequest(t, b, ctx, "GET", task, "", 200)
			before := calendarSnapshot(t, db)
			_, err = services.NewContactMoveService(db).Move(c.ID, source, dst.ID, user)
			if mode == "different" {
				if err != nil {
					t.Fatal(err)
				}
				calendarRequest(t, b, ctx, "GET", event, "", 404)
				event = base + dst.ID + "/greeting.ics"
			} else {
				if !errors.Is(err, services.ErrCalendarResourceConflict) || !reflect.DeepEqual(before, calendarSnapshot(t, db)) {
					t.Fatal("ambiguous move did not roll back")
				}
				var owner models.Contact
				if err := db.First(&owner, "id = ?", c.ID).Error; err != nil || owner.VaultID != source {
					t.Fatal("owner moved on conflict")
				}
			}
			calendarRequest(t, b, ctx, "DELETE", task, "", 204, http.Header{"If-Match": {cached.Header().Get("ETag")}})
			current := calendarRequest(t, b, ctx, "GET", event, "", 200)
			after := calendarSnapshot(t, db)
			if !strings.Contains(current.Body.String(), "BEGIN:VEVENT") || len(after.Dates) != 1 || len(after.Tasks) != 0 {
				t.Fatal("cached task deletion touched the birthday")
			}
		})
	}
}

func TestCalDAVSubscriptionIdentity(t *testing.T) {
	for _, order := range []string{"feed_first", "dav_first", "interleaved", "stored"} {
		t.Run(order, func(t *testing.T) {
			b, db, ctx, vault, user := setupCalDAVTest(t)
			c := createTestContact(t, db, vault, user, "Calendar", "Reader")
			date := models.ContactImportantDate{ContactID: c.ID, Label: "Birthday", Day: new(15), Month: new(8), Year: new(2001)}
			task := models.ContactTask{VaultID: vault, Label: "Send card", UUID: new("")}
			if order == "stored" {
				date.UUID = new("existing-event")
				task.UUID = new("https://example.org/task/plan")
			}
			if err := db.Create(&date).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&task).Error; err != nil {
				t.Fatal(err)
			}
			root := "/dav/calendars/" + user + "/" + vault + "/"
			expected := map[string]string{"VEVENT": fmt.Sprintf("bonds-important-date-%d", date.ID), "VTODO": fmt.Sprintf("bonds-task-%d", task.ID)}
			if order == "stored" {
				expected["VEVENT"] = *date.UUID
				expected["VTODO"] = *task.UUID
			}
			check := func(item *ical.Component) {
				t.Helper()
				uid, err := item.Props.Text(ical.PropUID)
				if err != nil || uid == "" || uid != expected[item.Name] {
					t.Fatalf("%s UID %s expected %s", item.Name, uid, expected[item.Name])
				}
			}
			feed := func() {
				t.Helper()
				data, err := services.NewCalendarICSService(db).ExportVault(vault, user)
				if err != nil {
					t.Fatal(err)
				}
				cal, err := ical.NewDecoder(bytes.NewReader(data)).Decode()
				if err != nil || len(cal.Children) != 2 {
					t.Fatalf("incomplete subscription: %v", err)
				}
				if cal.Children[0].Name == cal.Children[1].Name {
					t.Fatal("subscription must include one task and one date")
				}
				for _, item := range cal.Children {
					check(item)
				}
			}
			if order != "dav_first" {
				feed()
			}
			if order == "interleaved" {
				const hook = "calendar:read_subscription_before_assignment"
				reads := 0
				if err := db.Callback().Update().Before("gorm:begin_transaction").Register(hook, func(tx *gorm.DB) {
					if tx.Statement.Table == "contact_tasks" || tx.Statement.Table == "contact_important_dates" {
						reads++
						feed()
					}
				}); err != nil {
					t.Fatal(err)
				}
				defer db.Callback().Update().Remove(hook)
				defer func() {
					if reads != 2 {
						t.Errorf("only %d overlapping subscription reads", reads)
					}
				}()
			}
			listed, err := b.ListCalendarObjects(ctx, root, nil)
			if err != nil || len(listed) != 2 {
				t.Fatalf("incomplete listing: %v", err)
			}
			feed()
			if listed[0].Path == listed[1].Path || listed[0].Data.Children[0].Name == listed[1].Data.Children[0].Name {
				t.Fatal("expected distinct task and date resources")
			}
			for _, o := range listed {
				check(o.Data.Children[0])
				get := calendarRequest(t, b, ctx, "GET", o.Path, "", 200)
				if get.Header().Get("ETag") != fmt.Sprintf("%q", o.ETag) {
					t.Fatal("unstable listed object")
				}
			}
		})
	}
}

func TestCalDAVConcurrentAddressCreation(t *testing.T) {
	for _, kinds := range [][2]string{{"VEVENT", "VTODO"}, {"VTODO", "VTODO"}, {"VEVENT", "VEVENT"}} {
		t.Run(strings.Join(kinds[:], "_"), func(t *testing.T) {
			_, db, ctx, vault, user := setupCalDAVTest(t)
			createTestContact(t, db, vault, user, "Calendar", "Reader")
			db = calendarWriterDB(t, db)
			b := NewCalDAVBackend(db)
			root := "/dav/calendars/" + user + "/" + vault + "/"
			path := root + "a%20shared%20name.ics"
			start := make(chan struct{})
			type result struct {
				uid string
				rec *httptest.ResponseRecorder
			}
			responses := make(chan result, 2)
			for i, kind := range kinds {
				uid := []string{"anniversary", "errand"}[i]
				body := strings.Replace(calendarGreeting(kind), "UID:greeting", "UID:"+uid, 1)
				req := httptest.NewRequest("PUT", path, strings.NewReader(body)).WithContext(ctx)
				req.Header.Set("Content-Type", "text/calendar")
				req.Header.Set("If-None-Match", "*")
				go func() {
					rec := httptest.NewRecorder()
					<-start
					newCalDAVHandler(b).ServeHTTP(rec, req)
					responses <- result{uid, rec}
				}()
			}
			close(start)
			first, second := <-responses, <-responses
			if first.rec.Code != 201 {
				first, second = second, first
			}
			if first.rec.Code != 201 || second.rec.Code != 412 || first.rec.Header().Get("Location") != path {
				t.Fatalf("expected one creator and one rejected writer, got %d and %d at %q", first.rec.Code, second.rec.Code, first.rec.Header().Get("Location"))
			}
			get := calendarRequest(t, b, ctx, "GET", path, "", 200)
			state := calendarSnapshot(t, db)
			if len(state.Dates)+len(state.Tasks) != 1 || len(state.Assignments) != len(state.Tasks) ||
				!strings.Contains(get.Body.String(), "UID:"+first.uid) || get.Header().Get("ETag") != first.rec.Header().Get("ETag") {
				t.Fatal("address does not identify the sole committed resource")
			}
			listed, err := b.ListCalendarObjects(ctx, root, nil)
			if err != nil || len(listed) != 1 || listed[0].Path != root+"a shared name.ics" || fmt.Sprintf("%q", listed[0].ETag) != get.Header().Get("ETag") {
				t.Fatalf("listing after concurrent creation: %v %v", listed, err)
			}
		})
	}
}
