package dav

import (
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"gorm.io/gorm"
)

func TestCalendarReminderRemoval(t *testing.T) {
	b, db, ctx, vault, user := setupCalDAVTest(t)
	c := createTestContact(t, db, vault, user, "Alice", "Calendar")
	dates := services.NewImportantDateService(db)
	reminders := services.NewReminderService(db)
	date, err := dates.Create(c.ID, vault, dto.CreateImportantDateRequest{
		Label: "Birthday", DatePrecision: "month_day", Month: new(8), Day: new(15), RemindMe: new(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	list, err := b.ListCalendarObjects(ctx, "/dav/calendars/"+user+"/"+vault+"/", nil)
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %v, %v", list, err)
	}
	path := list[0].Path
	initial := calendarSnapshot(t, db)
	if len(initial.Reminders) != 1 || len(initial.Schedules) != 1 || len(initial.Starts) != 1 {
		t.Fatal("missing yearless reminder")
	}
	id := initial.Reminders[0].ID
	sent := models.UserNotificationSent{UserNotificationChannelID: initial.Schedules[0].UserNotificationChannelID, SubjectLine: "Past birthday", SentAt: time.Now()}
	if err := db.Create(&sent).Error; err != nil {
		t.Fatal(err)
	}
	for _, link := range []*uint{nil, &date.ID} {
		extra := models.ContactReminder{ContactID: c.ID, Label: "Other", Type: "one_time", ImportantDateID: link}
		if err := db.Create(&extra).Error; err != nil {
			t.Fatal(err)
		}
		if err := reminders.Delete(extra.ID, c.ID, vault); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(initial, calendarSnapshot(t, db)) {
			t.Fatal("deleting another reminder disabled the birthday")
		}
	}

	const hook = "calendar:fail_reminder_switch_update"
	failure := errors.New("switch write interrupted")
	if err := db.Callback().Update().Before("gorm:update").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "contact_important_dates" {
			tx.AddError(failure)
		}
	}); err != nil {
		t.Fatal(err)
	}
	err = reminders.Delete(id, c.ID, vault)
	if removeErr := db.Callback().Update().Remove(hook); removeErr != nil {
		t.Fatal(removeErr)
	}
	if !errors.Is(err, failure) || !reflect.DeepEqual(initial, calendarSnapshot(t, db)) {
		t.Fatalf("deletion not rolled back: %v", err)
	}

	if err := reminders.Delete(id, c.ID, vault); err != nil {
		t.Fatal(err)
	}
	check := func(label string, on bool) {
		t.Helper()
		got, err := dates.List(c.ID, vault)
		if err != nil || len(got) != 1 || got[0].Label != label || got[0].RemindMe != on || got[0].ID != date.ID {
			t.Fatalf("date: %+v, %v", got, err)
		}
		state := calendarSnapshot(t, db)
		if on {
			if len(state.Reminders) != 1 || state.Reminders[0].ID == id || state.Reminders[0].ImportantDateID == nil ||
				*state.Reminders[0].ImportantDateID != date.ID || len(state.Schedules) != 1 || len(state.Starts) != 1 ||
				state.Schedules[0].ContactReminderID != state.Reminders[0].ID {
				t.Fatal("expected one new linked reminder with a schedule")
			}
		} else if len(state.Reminders)+len(state.Schedules)+len(state.Starts) != 0 {
			t.Fatal("deleted reminder was recreated")
		}
		var history models.UserNotificationSent
		if err := db.First(&history, sent.ID).Error; err != nil || history.SubjectLine != sent.SubjectLine {
			t.Fatal("lost sent notification")
		}
	}
	check("Birthday", false)
	obj := calendarRequest(t, b, ctx, "GET", path, "", 200)
	body := strings.Replace(obj.Body.String(), "Birthday", "Anniversary", 1)
	calendarRequest(t, b, ctx, "PUT", path, body, 201, http.Header{"If-Match": {obj.Header().Get("ETag")}})
	check("Anniversary", false)
	req := dto.UpdateImportantDateRequest{Label: "Celebration", DatePrecision: "month_day", Month: new(8), Day: new(15)}
	for _, enabled := range []*bool{nil, new(true), new(true)} {
		req.RemindMe = enabled
		if _, err := dates.Update(date.ID, c.ID, vault, req); err != nil {
			t.Fatal(err)
		}
		check(req.Label, enabled != nil)
	}
}

func TestCalendarReminderDeleteDuringDateSave(t *testing.T) {
	_, db, _, vault, user := setupCalDAVTest(t)
	c := createTestContact(t, db, vault, user, "Alice", "Calendar")
	db = calendarWriterDB(t, db)
	dates := services.NewImportantDateService(db)
	date, err := dates.Create(c.ID, vault, dto.CreateImportantDateRequest{
		Label: "Birthday", DatePrecision: "full", Year: new(2001), Month: new(8), Day: new(15), RemindMe: new(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	before := calendarSnapshot(t, db)
	if len(before.Reminders) != 1 || len(before.Schedules) != 1 {
		t.Fatal("missing birthday reminder")
	}
	start, deleted := make(chan struct{}), make(chan error)
	go func() {
		<-start
		deleted <- services.NewReminderService(db).Delete(before.Reminders[0].ID, c.ID, vault)
	}()
	close(start)
	_, saved := dates.Update(date.ID, c.ID, vault, dto.UpdateImportantDateRequest{
		Label: "Anniversary", DatePrecision: "full", Year: new(2001), Month: new(8), Day: new(15),
	})
	if removed := <-deleted; removed != nil || saved != nil {
		t.Fatalf("delete: %v, save: %v", removed, saved)
	}
	after := calendarSnapshot(t, db)
	if len(after.Dates) != 1 || after.Dates[0].Label != "Anniversary" || after.Dates[0].RemindMe ||
		len(after.Reminders)+len(after.Starts)+len(after.Schedules) != 0 {
		t.Fatal("concurrent rename and deletion diverged")
	}
}
