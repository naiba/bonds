package dav

import (
	"errors"
	"net/http"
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

func TestLinkedReminderDateEdits(t *testing.T) {
	for _, entry := range []string{"CalDAV", "date", "profile"} {
		for _, interrupt := range []bool{false, true} {
			name := entry
			if interrupt {
				name += "/rollback"
			}
			t.Run(name, func(t *testing.T) {
				b, db, ctx, vault, user := setupCalDAVTest(t)
				c := createTestContact(t, db, vault, user, "Alice", "Calendar")
				dates := services.NewImportantDateService(db)
				reminders := services.NewReminderService(db)
				year := time.Now().UTC().Year() + 2
				d, err := dates.Create(c.ID, vault, dto.CreateImportantDateRequest{
					Label: "Anniversary", Year: &year, Month: new(8), Day: new(15), RemindMe: new(true),
				})
				if err != nil {
					t.Fatal(err)
				}
				original := calendarSnapshot(t, db)
				if len(original.Reminders) != 1 || len(original.Schedules) != 1 {
					t.Fatal("missing annual reminder")
				}
				annual := original.Reminders[0].ID
				if _, err := reminders.Update(annual, c.ID, vault, dto.UpdateReminderRequest{Label: "Prepare gift", ChangedFields: &[]string{"label"}}); err != nil {
					t.Fatal(err)
				}
				extra, err := reminders.Create(c.ID, vault, dto.CreateReminderRequest{
					Label: d.Label, Type: "one_time", Year: &year, Month: new(8), Day: new(15),
					Audience: models.ReminderAudienceSelectedUsers, SelectedUserIDs: []string{user},
				})
				if err != nil {
					t.Fatal(err)
				}
				// Older dates can have several linked reminders with independent audiences.
				if err := db.Model(&models.ContactReminder{}).Where("id = ?", extra.ID).Update("important_date_id", d.ID).Error; err != nil {
					t.Fatal(err)
				}
				events, err := b.ListCalendarObjects(ctx, "/dav/calendars/"+user+"/"+vault+"/", nil)
				if err != nil || len(events) != 1 {
					t.Fatalf("events %d: %v", len(events), err)
				}
				event := events[0]
				next := time.Date(year, 9, 26, 9, 0, 0, 0, time.UTC)
				event.Data.Children[0].Props.Get(ical.PropDateTimeStart).Value = next.Format("20060102")
				move := func() error {
					req := dto.UpdateImportantDateRequest{Label: d.Label, Year: &year, Month: new(9), Day: new(26), DatePrecision: "full"}
					switch entry {
					case "CalDAV":
						_, err := b.PutCalendarObject(ctx, event.Path, event.Data, nil)
						return err
					case "profile":
						_, err := services.NewContactService(db).UpdateContact(c.ID, vault, user, dto.UpdateContactRequest{
							FirstName: "Alice", ImportantDateChanges: &dto.ImportantDateChangesRequest{Update: []dto.UpdateImportantDateWithIDRequest{{ID: d.ID, ImportantDate: req}}},
						})
						return err
					default:
						_, err := dates.Update(d.ID, c.ID, vault, req)
						return err
					}
				}
				before := calendarSnapshot(t, db)
				if len(before.Schedules) != 2 {
					t.Fatal("missing initial schedules")
				}
				if interrupt {
					const hook = "calendar:interrupt_second_reschedule"
					writes := 0
					if err := db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
						if tx.Statement.Table == "contact_reminder_scheduled" {
							writes++
							if writes == 2 {
								tx.AddError(errors.New("second schedule interrupted"))
							}
						}
					}); err != nil {
						t.Fatal(err)
					}
					err := move()
					if removeErr := db.Callback().Create().Remove(hook); removeErr != nil {
						t.Fatal(removeErr)
					}
					if err == nil || writes != 2 || !reflect.DeepEqual(before, calendarSnapshot(t, db)) {
						t.Fatalf("second schedule rollback: writes=%d err=%v", writes, err)
					}
				}
				check := func(label string) {
					t.Helper()
					state := calendarSnapshot(t, db)
					if len(state.Dates) != 1 || state.Dates[0].ID != d.ID || state.Dates[0].Label != label || *state.Dates[0].Day != 26 || *state.Dates[0].Month != 9 || *state.Dates[0].Year != year {
						t.Fatal("important date was not saved")
					}
					rows, err := reminders.List(c.ID, vault)
					if err != nil || len(rows) != 2 || len(state.Schedules) != 2 {
						t.Fatalf("reminders=%d schedules=%d err=%v", len(rows), len(state.Schedules), err)
					}
					for _, r := range rows {
						if r.ID == annual {
							if r.Label != "Prepare gift" || r.Type != "recurring_year" {
								t.Errorf("independent title or recurrence overwritten: %q %s", r.Label, r.Type)
							}
						} else if r.ID != extra.ID || r.Label != label || r.Type != "one_time" || r.Audience != extra.Audience || !reflect.DeepEqual(r.SelectedUserIDs, []string{user}) {
							t.Errorf("linked title, type or audience changed: %q %s", r.Label, r.Type)
						}
						if r.Year == nil || *r.Year != year || r.Month == nil || *r.Month != 9 || r.Day == nil || *r.Day != 26 {
							t.Errorf("reminder %d did not follow the new date", r.ID)
						}
						count := 0
						for _, s := range state.Schedules {
							if s.ContactReminderID == r.ID && s.TriggeredAt == nil {
								count++
								if !s.ScheduledAt.Equal(next) {
									t.Errorf("reminder %d due %v, want %v", r.ID, s.ScheduledAt, next)
								}
							}
						}
						if count != 1 {
							t.Errorf("reminder %d has %d pending schedules", r.ID, count)
						}
					}
				}
				for range 2 {
					if err := move(); err != nil {
						t.Fatal(err)
					}
					check(d.Label)
				}
				if _, err := dates.Update(d.ID, c.ID, vault, dto.UpdateImportantDateRequest{Label: "Celebration", ChangedFields: &[]string{"label"}}); err != nil {
					t.Fatal(err)
				}
				check("Celebration")
			})
		}
	}
}
