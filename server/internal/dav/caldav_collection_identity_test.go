package dav

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
)

func TestCalDAVCollectionIdentity(t *testing.T) {
	for _, collision := range []string{"events", "tasks", "mixed", "filename", "uid", "derived", "encoded", "hidden"} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reverse_%t", collision, reverse), func(t *testing.T) {
				app, db := setupDAVHTTPTestWithDB(t)
				user, email, password := createDAVHTTPTestUser(t, db)
				vault, id := createDAVHTTPTestContact(t, db, user, "April", "Meeting")
				root := "/dav/calendars/" + user + "/" + vault + "/"
				check := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				call := func(method, path, body, tag string, want int) *httptest.ResponseRecorder {
					t.Helper()
					req := httptest.NewRequest(method, root+path, strings.NewReader(body))
					req.SetBasicAuth(email, password)
					req.Header.Set("Depth", "1")
					req.Header.Set("Content-Type", "application/xml")
					if tag != "" {
						req.Header.Set("If-Match", tag)
					}
					w := httptest.NewRecorder()
					app.ServeHTTP(w, req)
					if w.Code != want {
						t.Errorf("%s %s got %d want %d", method, path, w.Code, want)
					}
					return w
				}
				event := func(uid string, day int) *models.ContactImportantDate {
					return &models.ContactImportantDate{ContactID: id, UUID: &uid, Label: "Birthday", Year: new(2001), Month: new(8), Day: &day}
				}
				date := event("orchid", 15)
				task := &models.ContactTask{VaultID: vault, UUID: new("orchid"), Label: "Send card"}
				var left, right any = date, task
				name, other := "orchid.ics", "orchid.ics"
				switch collision {
				case "events":
					right = event("orchid", 16)
				case "tasks":
					left = &models.ContactTask{VaultID: vault, UUID: new("orchid"), Label: "Water"}
				case "filename":
					date.CalendarName = new(name)
					task.UUID = new("tulip")
					task.CalendarName = new(name)
				case "uid":
					other = "second.ics"
					task.CalendarName = &other
				case "derived":
					date.UUID = nil
					task.CalendarName = new("orchid.ics")
				case "encoded":
					date.UUID = new("https://example.org/flower")
					name = services.CalendarFileName(*date.UUID, nil)
					other = name
					task.CalendarName = &name
				case "hidden":
					date.Day = nil
					date.Month = nil
					date.DatePrecision = "year"
					date.UUID = new("tulip")
					date.CalendarName = &name
				}
				if reverse {
					check(db.Create(right).Error)
					check(db.Create(left).Error)
				} else {
					check(db.Create(left).Error)
					check(db.Create(right).Error)
				}
				if collision == "derived" {
					uid := fmt.Sprintf("bonds-important-date-%d", date.ID)
					check(db.Model(task).UpdateColumn("uuid", uid).Error)
					name = uid + ".ics"
				}
				check(db.Create(event("iris", 17)).Error)
				const report = `<c:calendar-query xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:d="DAV:"><d:prop><d:getetag/><c:calendar-data/></d:prop><c:filter><c:comp-filter name="VCALENDAR"/></c:filter></c:calendar-query>`
				const props = `<d:propfind xmlns:d="DAV:"><d:prop><d:getetag/></d:prop></d:propfind>`
				list := func(names ...string) {
					t.Helper()
					for _, w := range []*httptest.ResponseRecorder{call("REPORT", "", report, "", 207), call("PROPFIND", "", props, "", 207)} {
						body := w.Body.String()
						t.Logf("%s HTTP %d expected %v got %s", db.Dialector.Name(), w.Code, names, body)
						if strings.Count(body, ".ics</") != len(names) {
							t.Error("unexpected collection membership")
						}
						for _, filename := range names {
							if strings.Count(body, "/"+filename+"</") != 1 {
								t.Error("missing unique resource", filename)
							}
						}
					}
				}
				list("iris.ics")
				if name == other {
					call("GET", name, "", "", 409)
					call("HEAD", name, "", "", 409)
				}
				single := call("GET", "iris.ics", "", "", 200)
				tag := single.Header().Get("ETag")
				if tag == "" || !strings.Contains(single.Body.String(), "20010817") || call("HEAD", "iris.ics", "", "", 200).Header().Get("ETag") != tag {
					t.Fatal("independent resource changed")
				}
				check(db.Model(right).UpdateColumns(map[string]any{"uuid": "violet", "calendar_name": nil}).Error)
				names := []string{"iris.ics", "violet.ics"}
				if collision != "hidden" {
					names = append(names, name)
				}
				list(names...)
				call("DELETE", "violet.ics", "", tag, 412)
				call("GET", "violet.ics", "", "", 200)
				if call("GET", "iris.ics", "", "", 200).Header().Get("ETag") != tag {
					t.Fatal("independent version changed")
				}
			})
		}
	}
}
