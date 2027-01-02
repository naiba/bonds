package dav

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"
	"github.com/emersion/go-webdav/caldav"
	"github.com/google/uuid"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

func setupCalDAVTest(t *testing.T) (*CalDAVBackend, *gorm.DB, context.Context, string, string) {
	t.Helper()
	db := testutil.SetupTestDB(t)
	cfg := testutil.TestJWTConfig()
	authSvc := services.NewAuthService(db, cfg)
	vaultSvc := services.NewVaultService(db)

	resp, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "Test",
		LastName:  "CalUser",
		Email:     "caldav-test@example.com",
		Password:  "password123",
	}, "en")
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	vault, err := vaultSvc.CreateVault(resp.User.AccountID, resp.User.ID, dto.CreateVaultRequest{Name: "Cal Vault"}, "en")
	if err != nil {
		t.Fatalf("CreateVault failed: %v", err)
	}

	backend := NewCalDAVBackend(db)
	ctx := WithUserID(context.Background(), resp.User.ID)
	ctx = WithAccountID(ctx, resp.User.AccountID)

	return backend, db, ctx, vault.ID, resp.User.ID
}

// Verify the CalDAVBackend implements the caldav.Backend interface at compile time.
var _ caldav.Backend = (*CalDAVBackend)(nil)

func TestListCalendars(t *testing.T) {
	backend, _, ctx, _, _ := setupCalDAVTest(t)

	cals, err := backend.ListCalendars(ctx)
	if err != nil {
		t.Fatalf("ListCalendars failed: %v", err)
	}
	if len(cals) != 1 {
		t.Fatalf("Expected 1 calendar, got %d", len(cals))
	}
	if cals[0].Name != "Cal Vault" {
		t.Errorf("Expected name 'Cal Vault', got '%s'", cals[0].Name)
	}
}

func TestCalDAVVaultWritePermissions(t *testing.T) {
	for _, role := range []struct {
		name       string
		permission int
		canWrite   bool
	}{
		{name: "viewer", permission: models.PermissionViewer},
		{name: "editor", permission: models.PermissionEditor, canWrite: true},
		{name: "manager", permission: models.PermissionManager, canWrite: true},
	} {
		t.Run(role.name, func(t *testing.T) {
			backend, db, ctx, vaultID, userID := setupCalDAVTest(t)
			contact := createTestContact(t, db, vaultID, userID, "Calendar", "Owner")

			eventUID := uuid.NewString()
			day, month, year := 15, 6, 2027
			date := models.ContactImportantDate{
				ContactID: contact.ID,
				UUID:      &eventUID,
				Label:     "Existing event",
				Day:       &day,
				Month:     &month,
				Year:      &year,
			}
			if err := db.Create(&date).Error; err != nil {
				t.Fatal(err)
			}

			taskUID := uuid.NewString()
			task := models.ContactTask{VaultID: vaultID, UUID: &taskUID, Label: "Existing task", AuthorName: "test"}
			if err := db.Create(&task).Error; err != nil {
				t.Fatal(err)
			}

			if err := db.Model(&models.UserVault{}).
				Where("user_id = ? AND vault_id = ?", userID, vaultID).
				Update("permission", role.permission).Error; err != nil {
				t.Fatal(err)
			}

			eventPath := "/dav/calendars/" + userID + "/" + vaultID + "/" + eventUID + ".ics"
			if _, err := backend.GetCalendarObject(ctx, eventPath, nil); err != nil {
				t.Fatalf("read should remain available: %v", err)
			}

			for _, kind := range []string{ical.CompEvent, ical.CompToDo} {
				uid := uuid.NewString()
				path := "/dav/calendars/" + userID + "/" + vaultID + "/" + uid + ".ics"
				_, err := backend.PutCalendarObject(ctx, path, calendarOwnershipPayload(uid, kind), nil)
				if role.canWrite && err != nil {
					t.Errorf("%s PUT should succeed: %v", kind, err)
				} else if !role.canWrite && err == nil {
					t.Errorf("%s PUT should be forbidden for viewers", kind)
				}
				var count int64
				if kind == ical.CompEvent {
					if err := db.Model(&models.ContactImportantDate{}).Where("uuid = ?", uid).Count(&count).Error; err != nil {
						t.Fatal(err)
					}
				} else if err := db.Model(&models.ContactTask{}).Where("uuid = ?", uid).Count(&count).Error; err != nil {
					t.Fatal(err)
				}
				wantCount := int64(0)
				if role.canWrite {
					wantCount = 1
				}
				if count != wantCount {
					t.Errorf("%s PUT persisted %d objects, want %d", kind, count, wantCount)
				}
			}

			for _, uid := range []string{eventUID, taskUID} {
				path := "/dav/calendars/" + userID + "/" + vaultID + "/" + uid + ".ics"
				err := backend.DeleteCalendarObject(ctx, path)
				if role.canWrite && err != nil {
					t.Errorf("DELETE should succeed: %v", err)
				} else if !role.canWrite && err == nil {
					t.Error("DELETE should be forbidden for viewers")
				}
				var count int64
				if uid == eventUID {
					if err := db.Model(&models.ContactImportantDate{}).Where("uuid = ?", uid).Count(&count).Error; err != nil {
						t.Fatal(err)
					}
				} else if err := db.Model(&models.ContactTask{}).Where("uuid = ?", uid).Count(&count).Error; err != nil {
					t.Fatal(err)
				}
				wantCount := int64(1)
				if role.canWrite {
					wantCount = 0
				}
				if count != wantCount {
					t.Errorf("DELETE left %d objects, want %d", count, wantCount)
				}
			}
		})
	}
}

func TestListCalendarObjects(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCalDAVTest(t)

	// Create a contact first
	contact := createTestContact(t, db, vaultID, userID, "John", "Doe")

	// Create important dates with UUIDs
	uid1 := uuid.New().String()
	uid2 := uuid.New().String()
	day1 := 15
	month1 := 3
	year1 := 1990
	day2 := 25
	month2 := 12

	date1 := models.ContactImportantDate{
		ContactID: contact.ID,
		UUID:      &uid1,
		Label:     "Birthday",
		Day:       &day1,
		Month:     &month1,
		Year:      &year1,
	}
	if err := db.Create(&date1).Error; err != nil {
		t.Fatalf("Create date1 failed: %v", err)
	}

	date2 := models.ContactImportantDate{
		ContactID: contact.ID,
		UUID:      &uid2,
		Label:     "Christmas",
		Day:       &day2,
		Month:     &month2,
	}
	if err := db.Create(&date2).Error; err != nil {
		t.Fatalf("Create date2 failed: %v", err)
	}

	path := "/dav/calendars/" + userID + "/" + vaultID + "/"
	objects, err := backend.ListCalendarObjects(ctx, path, nil)
	if err != nil {
		t.Fatalf("ListCalendarObjects failed: %v", err)
	}

	// Should have at least 2 important dates (plus possibly seed data dates)
	dateCount := 0
	for _, obj := range objects {
		if obj.Data == nil {
			t.Error("Expected non-nil Data")
			continue
		}
		for _, child := range obj.Data.Children {
			if child.Name == ical.CompEvent {
				dateCount++
			}
		}
	}
	if dateCount < 2 {
		t.Errorf("Expected at least 2 events, got %d (total objects: %d)", dateCount, len(objects))
	}

	// Verify iCal content
	foundBirthday := false
	for _, obj := range objects {
		if obj.Data == nil {
			continue
		}
		for _, child := range obj.Data.Children {
			summary, _ := child.Props.Text(ical.PropSummary)
			if summary == "John Doe - Birthday" {
				foundBirthday = true
				// Check RRULE exists (birthday has year set)
				rrule := child.Props.Get(ical.PropRecurrenceRule)
				if rrule == nil {
					t.Error("Expected RRULE for birthday event")
				}
			}
		}
	}
	if !foundBirthday {
		t.Error("Expected to find Birthday event")
	}
}

func TestGetCalendarObject(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCalDAVTest(t)

	contact := createTestContact(t, db, vaultID, userID, "Jane", "Doe")

	uid := uuid.New().String()
	day := 14
	month := 2
	year := 2000
	date := models.ContactImportantDate{
		ContactID: contact.ID,
		UUID:      &uid,
		Label:     "Anniversary",
		Day:       &day,
		Month:     &month,
		Year:      &year,
	}
	if err := db.Create(&date).Error; err != nil {
		t.Fatalf("Create date failed: %v", err)
	}

	path := "/dav/calendars/" + userID + "/" + vaultID + "/" + uid + ".ics"
	obj, err := backend.GetCalendarObject(ctx, path, nil)
	if err != nil {
		t.Fatalf("GetCalendarObject failed: %v", err)
	}

	if obj.Data == nil {
		t.Fatal("Expected non-nil Data")
	}

	foundEvent := false
	for _, child := range obj.Data.Children {
		if child.Name == ical.CompEvent {
			foundEvent = true
			summary, _ := child.Props.Text(ical.PropSummary)
			if summary != "Jane Doe - Anniversary" {
				t.Errorf("Expected summary 'Jane Doe - Anniversary', got '%s'", summary)
			}
			gotUID, _ := child.Props.Text(ical.PropUID)
			if gotUID != uid {
				t.Errorf("Expected UID '%s', got '%s'", uid, gotUID)
			}
		}
	}
	if !foundEvent {
		t.Error("Expected VEVENT in calendar object")
	}
}

func TestGetCalendarObjectNotFound(t *testing.T) {
	backend, _, ctx, _, _ := setupCalDAVTest(t)

	path := "/dav/calendars/x/y/nonexistent.ics"
	_, err := backend.GetCalendarObject(ctx, path, nil)
	if err == nil {
		t.Error("Expected error for nonexistent calendar object")
	}
}

func TestListCalendarObjectsWithTasks(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCalDAVTest(t)

	contact := createTestContact(t, db, vaultID, userID, "Task", "User")

	uid := uuid.New().String()
	task := models.ContactTask{
		VaultID:    vaultID,
		AuthorID:   &userID,
		UUID:       &uid,
		AuthorName: "Test",
		Label:      "Buy groceries",
		Completed:  false,
	}
	if err := db.Create(&task).Error; err != nil {
		t.Fatalf("Create task failed: %v", err)
	}
	if err := db.Create(&models.TaskContact{ContactTaskID: task.ID, ContactID: contact.ID}).Error; err != nil {
		t.Fatalf("attach task assignee: %v", err)
	}

	path := "/dav/calendars/" + userID + "/" + vaultID + "/"
	objects, err := backend.ListCalendarObjects(ctx, path, nil)
	if err != nil {
		t.Fatalf("ListCalendarObjects failed: %v", err)
	}

	foundTodo := false
	for _, obj := range objects {
		if obj.Data == nil {
			continue
		}
		for _, child := range obj.Data.Children {
			if child.Name == ical.CompToDo {
				summary, _ := child.Props.Text(ical.PropSummary)
				if summary == "Buy groceries" {
					foundTodo = true
					status, _ := child.Props.Text(ical.PropStatus)
					if status != "NEEDS-ACTION" {
						t.Errorf("Expected status 'NEEDS-ACTION', got '%s'", status)
					}
				}
			}
		}
	}
	if !foundTodo {
		t.Error("Expected to find VTODO 'Buy groceries'")
	}
}

func TestGetCalendarObjectTask(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCalDAVTest(t)

	contact := createTestContact(t, db, vaultID, userID, "Task", "Person")

	uid := uuid.New().String()
	desc := "A detailed description"
	dueAt := time.Now().Add(24 * time.Hour)
	task := models.ContactTask{
		VaultID:     vaultID,
		AuthorID:    &userID,
		UUID:        &uid,
		AuthorName:  "Test",
		Label:       "Finish report",
		Description: &desc,
		DueAt:       &dueAt,
		Completed:   true,
		CompletedAt: func() *time.Time { t := time.Now(); return &t }(),
	}
	if err := db.Create(&task).Error; err != nil {
		t.Fatalf("Create task failed: %v", err)
	}
	if err := db.Create(&models.TaskContact{ContactTaskID: task.ID, ContactID: contact.ID}).Error; err != nil {
		t.Fatalf("attach task assignee: %v", err)
	}

	path := "/dav/calendars/" + userID + "/" + vaultID + "/" + uid + ".ics"
	obj, err := backend.GetCalendarObject(ctx, path, nil)
	if err != nil {
		t.Fatalf("GetCalendarObject failed: %v", err)
	}

	if obj.Data == nil {
		t.Fatal("Expected non-nil Data")
	}

	foundTodo := false
	for _, child := range obj.Data.Children {
		if child.Name == ical.CompToDo {
			foundTodo = true
			summary, _ := child.Props.Text(ical.PropSummary)
			if summary != "Finish report" {
				t.Errorf("Expected summary 'Finish report', got '%s'", summary)
			}
			status, _ := child.Props.Text(ical.PropStatus)
			if status != "COMPLETED" {
				t.Errorf("Expected status 'COMPLETED', got '%s'", status)
			}
			gotDesc, _ := child.Props.Text(ical.PropDescription)
			if gotDesc != desc {
				t.Errorf("Expected description '%s', got '%s'", desc, gotDesc)
			}
		}
	}
	if !foundTodo {
		t.Error("Expected VTODO in calendar object")
	}
}

func TestPutCalendarObjectRejectsEventUIDFromDifferentVault(t *testing.T) {
	backend, db, ctx, sourceVaultID, userID := setupCalDAVTest(t)
	vaultSvc := services.NewVaultService(db)
	targetVault, err := vaultSvc.CreateVault(AccountIDFromContext(ctx), userID, dto.CreateVaultRequest{Name: "Target Cal Vault"}, "en")
	if err != nil {
		t.Fatalf("Create target vault failed: %v", err)
	}

	contact := createTestContact(t, db, sourceVaultID, userID, "Event", "Owner")
	uid := uuid.New().String()
	day := 2
	month := 1
	year := 2000
	importantDate := models.ContactImportantDate{
		ContactID: contact.ID,
		UUID:      &uid,
		Label:     "Original event",
		Day:       &day,
		Month:     &month,
		Year:      &year,
	}
	if err := db.Create(&importantDate).Error; err != nil {
		t.Fatalf("create important date: %v", err)
	}

	calendar := ical.NewCalendar()
	calendar.Props.SetText(ical.PropProductID, "-//Bonds Test//EN")
	calendar.Props.SetText(ical.PropVersion, "2.0")
	event := ical.NewComponent(ical.CompEvent)
	event.Props.SetText(ical.PropUID, uid)
	event.Props.SetText(ical.PropSummary, "Hijacked event")
	calendar.Children = append(calendar.Children, event)

	path := "/dav/calendars/" + userID + "/" + targetVault.ID + "/" + uid + ".ics"
	_, err = backend.PutCalendarObject(ctx, path, calendar, nil)
	if err == nil {
		t.Error("expected cross-vault event UID update to be rejected")
	}

	var stored models.ContactImportantDate
	if err := db.First(&stored, importantDate.ID).Error; err != nil {
		t.Fatalf("reload important date: %v", err)
	}
	if stored.Label != "Original event" {
		t.Fatalf("expected important date label to remain unchanged, got %q", stored.Label)
	}
	if stored.Day == nil || *stored.Day != day || stored.Month == nil || *stored.Month != month || stored.Year == nil || *stored.Year != year {
		t.Fatalf("expected important date date fields to remain unchanged: day=%v month=%v year=%v", stored.Day, stored.Month, stored.Year)
	}
}

func TestPutCalendarObjectRejectsTodoUIDFromDifferentVault(t *testing.T) {
	backend, db, ctx, sourceVaultID, userID := setupCalDAVTest(t)
	vaultSvc := services.NewVaultService(db)
	targetVault, err := vaultSvc.CreateVault(AccountIDFromContext(ctx), userID, dto.CreateVaultRequest{Name: "Target Task Vault"}, "en")
	if err != nil {
		t.Fatalf("Create target vault failed: %v", err)
	}

	uid := uuid.New().String()
	description := "Original description"
	task := models.ContactTask{
		VaultID:     sourceVaultID,
		AuthorID:    &userID,
		UUID:        &uid,
		AuthorName:  "Test",
		Label:       "Original task",
		Description: &description,
	}
	if err := db.Create(&task).Error; err != nil {
		t.Fatalf("create task: %v", err)
	}

	calendar := ical.NewCalendar()
	calendar.Props.SetText(ical.PropProductID, "-//Bonds Test//EN")
	calendar.Props.SetText(ical.PropVersion, "2.0")
	todo := ical.NewComponent(ical.CompToDo)
	todo.Props.SetText(ical.PropUID, uid)
	todo.Props.SetText(ical.PropSummary, "Hijacked task")
	todo.Props.SetText(ical.PropDescription, "Hijacked description")
	calendar.Children = append(calendar.Children, todo)

	path := "/dav/calendars/" + userID + "/" + targetVault.ID + "/" + uid + ".ics"
	_, err = backend.PutCalendarObject(ctx, path, calendar, nil)
	if err == nil {
		t.Error("expected cross-vault todo UID update to be rejected")
	}

	var stored models.ContactTask
	if err := db.First(&stored, task.ID).Error; err != nil {
		t.Fatalf("reload task: %v", err)
	}
	if stored.Label != "Original task" {
		t.Fatalf("expected task label to remain unchanged, got %q", stored.Label)
	}
	if stored.Description == nil || *stored.Description != description {
		t.Fatalf("expected task description to remain unchanged, got %v", stored.Description)
	}

	var targetTaskCount int64
	if err := db.Model(&models.ContactTask{}).
		Where("vault_id = ? AND uuid = ?", targetVault.ID, uid).
		Count(&targetTaskCount).Error; err != nil {
		t.Fatalf("count target tasks: %v", err)
	}
	if targetTaskCount != 0 {
		t.Fatalf("expected no task with reused UID in target vault, got %d", targetTaskCount)
	}
}

func TestCalendarHomeSetPath(t *testing.T) {
	backend, _, ctx, _, userID := setupCalDAVTest(t)

	path, err := backend.CalendarHomeSetPath(ctx)
	if err != nil {
		t.Fatalf("CalendarHomeSetPath failed: %v", err)
	}
	expected := "/dav/calendars/" + userID + "/"
	if path != expected {
		t.Errorf("Expected '%s', got '%s'", expected, path)
	}
}

func TestListCalendarObjectsLunarDate(t *testing.T) {
	backend, db, ctx, vaultID, userID := setupCalDAVTest(t)

	contact := createTestContact(t, db, vaultID, userID, "Lunar", "Person")

	uid := uuid.New().String()
	day := 12
	month := 2
	year := 2025
	origDay := 15
	origMonth := 1
	origYear := 2025
	calType := "lunar"

	date := models.ContactImportantDate{
		ContactID:     contact.ID,
		UUID:          &uid,
		Label:         "Lunar Birthday",
		Day:           &day,
		Month:         &month,
		Year:          &year,
		CalendarType:  calType,
		OriginalDay:   &origDay,
		OriginalMonth: &origMonth,
		OriginalYear:  &origYear,
	}
	if err := db.Create(&date).Error; err != nil {
		t.Fatalf("Create lunar date failed: %v", err)
	}

	path := "/dav/calendars/" + userID + "/" + vaultID + "/"
	objects, err := backend.ListCalendarObjects(ctx, path, nil)
	if err != nil {
		t.Fatalf("ListCalendarObjects failed: %v", err)
	}

	foundLunar := false
	for _, obj := range objects {
		if obj.Data == nil {
			continue
		}
		for _, child := range obj.Data.Children {
			summary, _ := child.Props.Text(ical.PropSummary)
			if summary == "Lunar Person - Lunar Birthday" {
				foundLunar = true
				desc, _ := child.Props.Text(ical.PropDescription)
				if desc == "" {
					t.Error("Expected DESCRIPTION for lunar calendar date")
				}
				if len(desc) > 0 && !(strings.Contains(desc, "lunar") || strings.Contains(desc, "Calendar")) {
					t.Errorf("Expected description to mention 'lunar' or 'Calendar', got '%s'", desc)
				}
			}
		}
	}
	if !foundLunar {
		t.Error("Expected to find 'Lunar Person - Lunar Birthday' event")
	}
}

func TestCreateCalendarNotSupported(t *testing.T) {
	backend, _, ctx, _, _ := setupCalDAVTest(t)

	err := backend.CreateCalendar(ctx, &caldav.Calendar{})
	if err == nil {
		t.Error("Expected error for CreateCalendar")
	}
}

func TestCalDAVImportantDateRequiresCalendarDay(t *testing.T) {
	b, db, ctx, vault, user := setupCalDAVTest(t)
	c := createTestContact(t, db, vault, user, "Sam", "Bell")
	collection := "/dav/calendars/" + user + "/" + vault + "/"
	for _, req := range []dto.CreateImportantDateRequest{
		{Label: "Year", Year: new(2001)},
		{Label: "Month", Year: new(2001), Month: new(4)},
		{Label: "Day", Year: new(2001), Month: new(4), Day: new(5), RemindMe: new(true)},
	} {
		d, err := services.NewImportantDateService(db).Create(c.ID, vault, req)
		if err != nil {
			t.Fatal(err)
		}
		// Even a previously exported partial date can have a known UID.
		uid := uuid.NewString()
		if err := db.Model(&models.ContactImportantDate{}).Where("id = ?", d.ID).Update("uuid", uid).Error; err != nil {
			t.Fatal(err)
		}
		path := collection + uid + ".ics"
		if req.Day == nil {
			if list, err := b.ListCalendarObjects(ctx, collection, nil); err != nil || len(list) != 0 {
				t.Errorf("list after %s: %d objects, %v", req.Label, len(list), err)
			}
			if obj, err := b.GetCalendarObject(ctx, path, nil); obj != nil || err == nil || !strings.HasPrefix(err.Error(), "404 ") {
				t.Errorf("GET %s = %v, %v", req.Label, obj, err)
			}
			if _, err := b.PutCalendarObject(ctx, path, calendarOwnershipPayload(uid, ical.CompEvent), nil); err == nil || !strings.HasPrefix(err.Error(), "404 ") {
				t.Errorf("PUT %s = %v", req.Label, err)
			}
			if err := b.DeleteCalendarObject(ctx, path); err == nil || !strings.HasPrefix(err.Error(), "404 ") {
				t.Errorf("DELETE %s = %v", req.Label, err)
			}
		} else {
			payload := calendarOwnershipPayload(uid, ical.CompEvent)
			delete(payload.Children[0].Props, ical.PropDateTimeStart)
			if _, err := b.PutCalendarObject(ctx, path, payload, nil); err == nil {
				t.Error("accepted missing DTSTART")
			}
		}
		var saved models.ContactImportantDate
		if err := db.First(&saved, d.ID).Error; err != nil || saved.Label != req.Label || saved.DatePrecision != d.DatePrecision {
			t.Errorf("DAV changed %s: %+v, %v", req.Label, saved, err)
		}
	}
	objects, err := b.QueryCalendarObjects(ctx, collection, nil)
	if err != nil || len(objects) != 1 {
		t.Fatalf("query returned %d events, %v", len(objects), err)
	}
	read, err := b.GetCalendarObject(ctx, objects[0].Path, nil)
	if err != nil {
		t.Fatal(err)
	}
	start := read.Data.Children[0].Props.Get(ical.PropDateTimeStart)
	if start == nil || start.Value != "20010405" {
		t.Fatalf("wrong anniversary: %v", start)
	}

	if err := b.DeleteCalendarObject(ctx, read.Path); err != nil {
		t.Fatal(err)
	}
	var dates []models.ContactImportantDate
	if err := db.Where("contact_id = ?", c.ID).Find(&dates).Error; err != nil || len(dates) != 2 || dates[0].Day != nil || dates[1].Day != nil {
		t.Fatalf("expected only the two partial dates after deletion: %v, %v", dates, err)
	}
	var count int64
	if err := db.Model(&models.ContactReminder{}).Where("contact_id = ?", c.ID).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("remaining linked reminders: %d, %v", count, err)
	}
}

func TestCalDAVRejectsEventWithoutValidStart(t *testing.T) {
	b, db, ctx, vault, user := setupCalDAVTest(t)
	c := createTestContact(t, db, vault, user, "Sam", "Bell")
	for _, value := range []string{"", "200104", "00000101", "00000229", "20250229", "100000101"} {
		uid := uuid.NewString()
		payload := calendarOwnershipPayload(uid, ical.CompEvent)
		start := payload.Children[0].Props.Get(ical.PropDateTimeStart)
		start.SetValueType(ical.ValueDate)
		start.Value = value
		path := "/dav/calendars/" + user + "/" + vault + "/" + uid + ".ics"
		if _, err := b.PutCalendarObject(ctx, path, payload, nil); err == nil || !strings.HasPrefix(err.Error(), "400 ") {
			t.Errorf("PUT with DTSTART %q: %v", value, err)
		}
	}
	var count int64
	if err := db.Model(&models.ContactImportantDate{}).Where("contact_id = ?", c.ID).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("invalid events saved: %d, %v", count, err)
	}
}

func TestCalDAVRejectsYearZeroWithoutChangingReminder(t *testing.T) {
	b, db, ctx, vault, user := setupCalDAVTest(t)
	c := createTestContact(t, db, vault, user, "Sam", "Bell")
	date, err := services.NewImportantDateService(db).Create(c.ID, vault, dto.CreateImportantDateRequest{
		Label: "Birthday", Year: new(2025), Month: new(6), Day: new(30), RemindMe: new(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	collection := "/dav/calendars/" + user + "/" + vault + "/"
	list, err := b.ListCalendarObjects(ctx, collection, nil)
	if err != nil || len(list) != 1 {
		t.Fatalf("original event: %v, %v", list, err)
	}
	original := list[0]
	type records struct {
		date     models.ContactImportantDate
		reminder models.ContactReminder
		pending  []models.ContactReminderScheduled
	}
	read := func() records {
		t.Helper()
		var rows records
		if err := db.First(&rows.date, date.ID).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.First(&rows.reminder, "important_date_id = ?", date.ID).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("contact_reminder_id = ? AND triggered_at IS NULL", rows.reminder.ID).Find(&rows.pending).Error; err != nil || len(rows.pending) != 1 {
			t.Fatalf("pending reminders: %v, %v", rows.pending, err)
		}
		return rows
	}
	before := read()
	for _, value := range []string{"00000101", "00000101T090000Z"} {
		payload := calendarOwnershipPayload(*before.date.UUID, ical.CompEvent)
		start := payload.Children[0].Props.Get(ical.PropDateTimeStart)
		if len(value) == 8 {
			start.SetValueType(ical.ValueDate)
		}
		start.Value = value
		if _, err := b.PutCalendarObject(ctx, original.Path, payload, nil); err == nil || !strings.HasPrefix(err.Error(), "400 ") {
			t.Errorf("replacement DTSTART %q: %v", value, err)
		}
		if after := read(); !reflect.DeepEqual(before, after) {
			t.Errorf("invalid PUT changed date, reminder or delivery: %+v -> %+v", before, after)
		}
		got, err := b.GetCalendarObject(ctx, original.Path, nil)
		if err != nil || got.ETag != original.ETag || got.Data.Children[0].Props.Get(ical.PropDateTimeStart).Value != "20250630" {
			t.Fatalf("GET lost the original date: %v, %v", got, err)
		}
		list, err = b.ListCalendarObjects(ctx, collection, nil)
		if err != nil || len(list) != 1 || list[0].Path != original.Path || list[0].ETag != original.ETag {
			t.Fatalf("list changed after rejected PUT: %v, %v", list, err)
		}
	}
}

func TestCalDAVCalendarYearEndpoints(t *testing.T) {
	b, db, ctx, vault, user := setupCalDAVTest(t)
	createTestContact(t, db, vault, user, "Sam", "Bell")
	uid := uuid.NewString()
	path := "/dav/calendars/" + user + "/" + vault + "/" + uid + ".ics"
	payload := calendarOwnershipPayload(uid, ical.CompEvent)
	start := payload.Children[0].Props.Get(ical.PropDateTimeStart)
	start.SetValueType(ical.ValueDate)
	for _, value := range []string{"00010101", "99991231", "20240229"} {
		start.Value = value
		saved, err := b.PutCalendarObject(ctx, path, payload, nil)
		if err != nil {
			t.Fatalf("PUT %s: %v", value, err)
		}
		got, err := b.GetCalendarObject(ctx, path, nil)
		if err != nil || got.ETag != saved.ETag || got.Data.Children[0].Props.Get(ical.PropDateTimeStart).Value != value {
			t.Fatalf("round trip for %s: %v, %v", value, got, err)
		}
	}
}
