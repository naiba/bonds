package dav

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/emersion/go-ical"
	"github.com/emersion/go-webdav"
	"github.com/emersion/go-webdav/caldav"
	"github.com/google/uuid"

	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/internal/utils"
	"gorm.io/gorm"
)

// CalDAVBackend implements the caldav.Backend interface.
type CalDAVBackend struct {
	db *gorm.DB
}

// NewCalDAVBackend creates a new CalDAV backend.
func NewCalDAVBackend(db *gorm.DB) *CalDAVBackend {
	return &CalDAVBackend{db: db}
}

func (b *CalDAVBackend) CurrentUserPrincipal(ctx context.Context) (string, error) {
	userID := UserIDFromContext(ctx)
	if userID == "" {
		return "", fmt.Errorf("no user in context")
	}
	return "/dav/principals/" + userID + "/", nil
}

func (b *CalDAVBackend) CalendarHomeSetPath(ctx context.Context) (string, error) {
	userID := UserIDFromContext(ctx)
	if userID == "" {
		return "", fmt.Errorf("no user in context")
	}
	return "/dav/calendars/" + userID + "/", nil
}

func (b *CalDAVBackend) ListCalendars(ctx context.Context) ([]caldav.Calendar, error) {
	userID := UserIDFromContext(ctx)
	if userID == "" {
		return nil, fmt.Errorf("no user in context")
	}

	var userVaults []models.UserVault
	if err := b.db.Where("user_id = ?", userID).Find(&userVaults).Error; err != nil {
		return nil, err
	}

	var calendars []caldav.Calendar
	for _, uv := range userVaults {
		var vault models.Vault
		if err := b.db.First(&vault, "id = ?", uv.VaultID).Error; err != nil {
			continue
		}
		calendars = append(calendars, caldav.Calendar{
			Path:                  "/dav/calendars/" + userID + "/" + vault.ID + "/",
			Name:                  vault.Name,
			Description:           ptrToStr(vault.Description),
			SupportedComponentSet: []string{ical.CompEvent, ical.CompToDo},
		})
	}
	return calendars, nil
}

func (b *CalDAVBackend) GetCalendar(ctx context.Context, path string) (*caldav.Calendar, error) {
	userID := UserIDFromContext(ctx)
	if userID == "" {
		return nil, fmt.Errorf("no user in context")
	}

	vaultID := extractVaultIDFromPath(path, "calendars", userID)
	if vaultID == "" {
		return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("calendar not found"))
	}

	if err := b.verifyVaultAccess(userID, vaultID); err != nil {
		return nil, err
	}

	var vault models.Vault
	if err := b.db.First(&vault, "id = ?", vaultID).Error; err != nil {
		return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("calendar not found"))
	}

	return &caldav.Calendar{
		Path:                  "/dav/calendars/" + userID + "/" + vault.ID + "/",
		Name:                  vault.Name,
		Description:           ptrToStr(vault.Description),
		SupportedComponentSet: []string{ical.CompEvent, ical.CompToDo},
	}, nil
}

func (b *CalDAVBackend) CreateCalendar(_ context.Context, _ *caldav.Calendar) error {
	return webdav.NewHTTPError(http.StatusForbidden, fmt.Errorf("creating calendars is not supported"))
}

// A move preserves the UID. Resolve both the owner and its date in the
// requested collection in one query so a stale href cannot follow a move.
func (b *CalDAVBackend) calendarDates(vaultID string) *gorm.DB {
	owner := b.db.Where(&models.Contact{VaultID: vaultID}).
		Select("id", "vault_id", "first_name", "middle_name", "last_name", "nickname", "maiden_name", "prefix", "suffix")
	return b.db.InnerJoins("Contact", owner)
}

func (b *CalDAVBackend) calendarObject(vaultID, uid string) (*models.ContactImportantDate, *models.ContactTask, error) {
	var date models.ContactImportantDate
	err := b.calendarDates(vaultID).First(&date, "contact_important_dates.uuid = ?", uid).Error
	if err == nil {
		return &date, nil, nil
	}
	// Only fall through to VTODO on a genuine miss, never on a failed lookup.
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, err
	}
	var task models.ContactTask
	if err := services.CalendarTasks(b.db, vaultID).First(&task, "contact_tasks.uuid = ?", uid).Error; err != nil {
		return nil, nil, calendarObjectError(err)
	}
	return nil, &task, nil
}

func (b *CalDAVBackend) GetCalendarObject(ctx context.Context, path string, _ *caldav.CalendarCompRequest) (*caldav.CalendarObject, error) {
	userID := UserIDFromContext(ctx)
	if userID == "" {
		return nil, fmt.Errorf("no user in context")
	}
	vaultID, uid := calendarObjectPath(path, userID, ".ics")
	if vaultID == "" {
		return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("calendar object not found"))
	}
	if err := b.verifyVaultAccess(userID, vaultID); err != nil {
		return nil, err
	}
	date, task, err := b.calendarObject(vaultID, uid)
	if err != nil {
		return nil, err
	}
	if task != nil {
		return taskToCalendarObject(task, userID), nil
	}
	viewer, err := services.GetCalendarViewer(b.db, userID)
	if err != nil {
		return nil, err
	}
	obj, err := importantDateToCalendarObject(date, viewer)
	return obj, calendarObjectError(err)
}

func (b *CalDAVBackend) ListCalendarObjects(ctx context.Context, path string, _ *caldav.CalendarCompRequest) ([]caldav.CalendarObject, error) {
	userID := UserIDFromContext(ctx)
	if userID == "" {
		return nil, fmt.Errorf("no user in context")
	}

	vaultID := extractVaultIDFromPath(path, "calendars", userID)
	if vaultID == "" {
		return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("calendar not found"))
	}

	if err := b.verifyVaultAccess(userID, vaultID); err != nil {
		return nil, err
	}
	viewer, err := services.GetCalendarViewer(b.db, userID)
	if err != nil {
		return nil, err
	}

	var objects []caldav.CalendarObject
	var dates []models.ContactImportantDate
	if err := b.calendarDates(vaultID).Find(&dates).Error; err != nil {
		return nil, err
	}
	for i := range dates {
		needsUID := dates[i].UUID == nil || *dates[i].UUID == ""
		if needsUID {
			dates[i].UUID = new(uuid.NewString())
		}
		object, err := importantDateToCalendarObject(&dates[i], viewer)
		if errors.Is(err, services.ErrImportantDateNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if needsUID {
			// Persist only exported UIDs, without changing the DTSTAMP just hashed.
			// A move may have committed since the list query.
			owners := b.db.Model(&models.Contact{}).Select("id").Where("vault_id = ?", vaultID)
			result := b.db.Model(&dates[i]).Where("contact_id IN (?)", owners).UpdateColumn("uuid", *dates[i].UUID)
			if result.Error != nil {
				return nil, result.Error
			}
			if result.RowsAffected == 0 {
				continue
			}
		}
		objects = append(objects, *object)
	}

	var tasks []models.ContactTask
	if err := services.CalendarTasks(b.db, vaultID).Find(&tasks).Error; err != nil {
		return nil, err
	}
	for i := range tasks {
		if tasks[i].UUID == nil || *tasks[i].UUID == "" {
			uid := uuid.New().String()
			tasks[i].UUID = &uid
			result := b.db.Model(&tasks[i]).Where("vault_id = ?", vaultID).Update("uuid", uid)
			if result.Error != nil {
				return nil, result.Error
			}
			if result.RowsAffected == 0 {
				continue
			}
		}
		objects = append(objects, *taskToCalendarObject(&tasks[i], userID))
	}

	return objects, nil
}

func (b *CalDAVBackend) QueryCalendarObjects(ctx context.Context, path string, _ *caldav.CalendarQuery) ([]caldav.CalendarObject, error) {
	// Return all objects — filtering by query is optional
	return b.ListCalendarObjects(ctx, path, nil)
}

func (b *CalDAVBackend) PutCalendarObject(ctx context.Context, path string, calendar *ical.Calendar, _ *caldav.PutCalendarObjectOptions) (*caldav.CalendarObject, error) {
	userID := UserIDFromContext(ctx)
	if userID == "" {
		return nil, fmt.Errorf("no user in context")
	}

	// PUT may use a client-chosen filename, independent of the component UID.
	vaultID, _ := calendarObjectPath(path, userID, "")
	if vaultID == "" {
		return nil, webdav.NewHTTPError(http.StatusBadRequest, fmt.Errorf("invalid path"))
	}

	if err := b.verifyVaultWriteAccess(userID, vaultID); err != nil {
		return nil, err
	}

	// Parse the calendar to determine event type
	for _, child := range calendar.Children {
		switch child.Name {
		case ical.CompEvent:
			return b.putEvent(ctx, path, child, vaultID, userID)
		case ical.CompToDo:
			return b.putTodo(ctx, path, child, vaultID, userID)
		}
	}

	return nil, webdav.NewHTTPError(http.StatusBadRequest, fmt.Errorf("no VEVENT or VTODO component found"))
}

// A collection-local miss may be a cached PUT after a move. Keep the
// existing cross-vault UID guard before treating that request as a create.
func (b *CalDAVBackend) checkNewCalendarUID(model any, uid string) error {
	var count int64
	if err := b.db.Model(model).Where("uuid = ?", uid).Count(&count).Error; err != nil {
		return err
	}
	if count != 0 {
		return webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("calendar object not found"))
	}
	return nil
}

func (b *CalDAVBackend) putEvent(_ context.Context, path string, comp *ical.Component, vaultID, userID string) (*caldav.CalendarObject, error) {
	uid, _ := comp.Props.Text(ical.PropUID)
	summary, _ := comp.Props.Text(ical.PropSummary)

	if uid == "" {
		uid = uuid.New().String()
	}

	now := time.Now()

	// Without a usable DTSTART we cannot create an event or replace
	// an existing date. Reject the PUT before changing either record.
	start := comp.Props.Get(ical.PropDateTimeStart)
	if start == nil {
		return nil, webdav.NewHTTPError(http.StatusBadRequest, fmt.Errorf("missing DTSTART"))
	}
	dt, err := start.DateTime(time.UTC)
	// Go accepts year 0000, but calendar reads cannot represent it.
	// Validate before either the insert or the linked reminder update.
	if err != nil || !services.ValidCalendarYear(dt.Year()) {
		return nil, webdav.NewHTTPError(http.StatusBadRequest, fmt.Errorf("invalid DTSTART"))
	}
	day, month, year := new(dt.Day()), new(int(dt.Month())), new(dt.Year())

	var existing models.ContactImportantDate
	err = b.calendarDates(vaultID).First(&existing, "contact_important_dates.uuid = ?", uid).Error
	if err == nil {
		viewer, err := services.GetCalendarViewer(b.db, userID)
		if err != nil {
			return nil, err
		}
		// Clients can edit just the label in the displayed SUMMARY.
		// Remove exactly one contact prefix, even when the suffix changed.
		summary = strings.TrimPrefix(summary, importantDateSummaryPrefix(&existing.Contact, viewer.User.NameOrder))
		updated, err := services.NewImportantDateService(b.db).UpdateCalendarFields(existing.ID, existing.ContactID, vaultID, summary, day, month, year)
		if err != nil {
			return nil, calendarObjectError(err)
		}
		updated.Contact = existing.Contact
		return calendarObjectForWrite(updated, path, viewer)
	}

	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if err := b.checkNewCalendarUID(&existing, uid); err != nil {
		return nil, err
	}

	// Need a contact - find first in vault
	var contact models.Contact
	if err := b.db.Where("vault_id = ?", vaultID).First(&contact).Error; err != nil {
		return nil, webdav.NewHTTPError(http.StatusBadRequest, fmt.Errorf("no contacts in vault"))
	}

	viewer, err := services.GetCalendarViewer(b.db, userID)
	if err != nil {
		return nil, err
	}
	importantDate := models.ContactImportantDate{
		ContactID: contact.ID,
		UUID:      &uid,
		Label:     summary,
		Day:       day,
		Month:     month,
		Year:      year,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := b.db.Transaction(func(tx *gorm.DB) error {
		// Lock the owner before inserting its date; merge may have deleted the
		// discovered contact while this request was parsing the calendar.
		if err := services.LockContactForWrite(tx, contact.ID, vaultID); err != nil {
			return err
		}
		return tx.Create(&importantDate).Error
	}); err != nil {
		return nil, calendarObjectError(err)
	}

	importantDate.Contact = contact
	return calendarObjectForWrite(&importantDate, path, viewer)
}

func (b *CalDAVBackend) putTodo(_ context.Context, path string, comp *ical.Component, vaultID, userID string) (*caldav.CalendarObject, error) {
	uid, _ := comp.Props.Text(ical.PropUID)
	summary, _ := comp.Props.Text(ical.PropSummary)
	description, _ := comp.Props.Text(ical.PropDescription)

	if uid == "" {
		uid = uuid.New().String()
	}

	now := time.Now()

	var existing models.ContactTask
	err := services.CalendarTasks(b.db, vaultID).First(&existing, "contact_tasks.uuid = ?", uid).Error
	if err == nil {
		// Update
		existing.Label = summary
		if description != "" {
			existing.Description = &description
		}
		// A task belongs to its vault, independently of its current assignees.
		// Never restore stale vault/parent/status fields or upsert a deleted task.
		result := b.db.Model(&existing).Where("vault_id = ?", vaultID).
			Select("label", "description", "updated_at").Updates(&existing)
		if result.Error != nil {
			return nil, result.Error
		}
		if result.RowsAffected != 1 {
			return nil, webdav.NewHTTPError(http.StatusNotFound, services.ErrTaskNotFound)
		}
		return &caldav.CalendarObject{
			Path:    path,
			ModTime: existing.UpdatedAt,
			ETag:    fmt.Sprintf("%d", existing.UpdatedAt.Unix()),
			Data:    buildCalendarFromTask(&existing),
		}, nil
	}

	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if err := b.checkNewCalendarUID(&existing, uid); err != nil {
		return nil, err
	}
	var contact models.Contact
	contactErr := b.db.Where("vault_id = ?", vaultID).First(&contact).Error
	if contactErr != nil && !errors.Is(contactErr, gorm.ErrRecordNotFound) {
		return nil, contactErr
	}
	hasContact := contactErr == nil

	task := models.ContactTask{
		VaultID:    vaultID,
		AuthorID:   &userID,
		UUID:       &uid,
		Label:      summary,
		AuthorName: "DAV Client",
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if description != "" {
		task.Description = &description
	}
	if err := b.db.Transaction(func(tx *gorm.DB) error {
		// Keep both the task and its assignment behind the contact lock. A
		// rejected stale owner must not leave an accidental standalone task.
		if hasContact {
			if err := services.LockContactForWrite(tx, contact.ID, vaultID); err != nil {
				return err
			}
		}
		if err := tx.Create(&task).Error; err != nil {
			return err
		}
		if hasContact {
			return tx.Create(&models.TaskContact{ContactTaskID: task.ID, ContactID: contact.ID}).Error
		}
		return nil
	}); err != nil {
		return nil, calendarObjectError(err)
	}

	return &caldav.CalendarObject{
		Path:    path,
		ModTime: task.UpdatedAt,
		ETag:    fmt.Sprintf("%d", task.UpdatedAt.Unix()),
		Data:    buildCalendarFromTask(&task),
	}, nil
}

func (b *CalDAVBackend) DeleteCalendarObject(ctx context.Context, path string) error {
	userID := UserIDFromContext(ctx)
	if userID == "" {
		return fmt.Errorf("no user in context")
	}

	vaultID, uid := calendarObjectPath(path, userID, ".ics")
	if vaultID == "" {
		return webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("calendar object not found"))
	}
	if err := b.verifyVaultWriteAccess(userID, vaultID); err != nil {
		return err
	}
	date, task, err := b.calendarObject(vaultID, uid)
	if err != nil {
		return err
	}
	if date != nil {
		// Recheck the requested vault under the contact lock before cascading.
		err := services.NewImportantDateService(b.db).DeleteCalendarEvent(date.ID, date.ContactID, vaultID)
		return calendarObjectError(err)
	}

	return b.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("contact_task_id = ?", task.ID).Delete(&models.TaskContact{}).Error; err != nil {
			return err
		}
		// A fully assigned task can move after lookup. Roll back the pivot
		// deletion too if the task no longer belongs to this calendar.
		result := tx.Where("vault_id = ?", vaultID).Delete(task)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return webdav.NewHTTPError(http.StatusNotFound, services.ErrTaskNotFound)
		}
		return nil
	})
}

func (b *CalDAVBackend) verifyVaultAccess(userID, vaultID string) error {
	var uv models.UserVault
	if err := b.db.Where("user_id = ? AND vault_id = ?", userID, vaultID).First(&uv).Error; err != nil {
		return webdav.NewHTTPError(http.StatusForbidden, fmt.Errorf("access denied"))
	}
	return nil
}

func (b *CalDAVBackend) verifyVaultWriteAccess(userID, vaultID string) error {
	var uv models.UserVault
	if err := b.db.Where("user_id = ? AND vault_id = ?", userID, vaultID).First(&uv).Error; err != nil || uv.Permission > models.PermissionEditor {
		return webdav.NewHTTPError(http.StatusForbidden, fmt.Errorf("write access denied"))
	}
	return nil
}

// A PUT can supply its own path. Its representation and validator must
// still agree with a subsequent GET or REPORT.
func calendarObjectForWrite(d *models.ContactImportantDate, path string, viewer *services.CalendarViewer) (*caldav.CalendarObject, error) {
	obj, err := importantDateToCalendarObject(d, viewer)
	if err != nil {
		return nil, calendarObjectError(err)
	}
	obj.Path = path
	return obj, nil
}

func importantDateSummaryPrefix(contact *models.Contact, nameOrder string) string {
	if name := utils.FormatContactName(nameOrder, contact, ""); name != "" {
		return name + " - "
	}
	return ""
}

func importantDateToCalendarObject(d *models.ContactImportantDate, viewer *services.CalendarViewer) (*caldav.CalendarObject, error) {
	uid := ""
	if d.UUID != nil {
		uid = *d.UUID
	}

	name := utils.FormatContactName(viewer.User.NameOrder, &d.Contact, "")
	event := services.ImportantDateEvent(d, name, viewer.Now.Year(), 10)
	if event == nil {
		return nil, services.ErrImportantDateNotFound
	}
	cal := ical.NewCalendar()
	cal.Props.SetText(ical.PropProductID, "-//Bonds//EN")
	cal.Props.SetText(ical.PropVersion, "2.0")
	cal.Children = append(cal.Children, event)
	// Both the rolling lunar RDATE window and a yearless DTSTART can
	// change without a database write. Hash the same bytes DAV serves.
	hash := sha256.New()
	if err := ical.NewEncoder(hash).Encode(cal); err != nil {
		return nil, fmt.Errorf("encode CalDAV important date: %w", err)
	}

	return &caldav.CalendarObject{
		Path:    "/dav/calendars/" + viewer.User.ID + "/" + d.Contact.VaultID + "/" + uid + ".ics",
		ModTime: d.UpdatedAt,
		ETag:    hex.EncodeToString(hash.Sum(nil)),
		Data:    cal,
	}, nil
}

// taskToCalendarObject converts a ContactTask to a CalDAV CalendarObject.
func taskToCalendarObject(t *models.ContactTask, userID string) *caldav.CalendarObject {
	uid := ""
	if t.UUID != nil {
		uid = *t.UUID
	}

	cal := buildCalendarFromTask(t)

	return &caldav.CalendarObject{
		Path:    "/dav/calendars/" + userID + "/" + t.VaultID + "/" + uid + ".ics",
		ModTime: t.UpdatedAt,
		ETag:    fmt.Sprintf("%d", t.UpdatedAt.Unix()),
		Data:    cal,
	}
}

// buildCalendarFromTask creates an iCal VTODO from a ContactTask.
func buildCalendarFromTask(t *models.ContactTask) *ical.Calendar {
	cal := ical.NewCalendar()
	cal.Props.SetText(ical.PropProductID, "-//Bonds//EN")
	cal.Props.SetText(ical.PropVersion, "2.0")

	todo := ical.NewComponent(ical.CompToDo)

	uid := ""
	if t.UUID != nil {
		uid = *t.UUID
	}
	todo.Props.SetText(ical.PropUID, uid)
	todo.Props.SetText(ical.PropSummary, t.Label)
	todo.Props.SetDateTime(ical.PropDateTimeStamp, t.UpdatedAt)

	if t.Description != nil && *t.Description != "" {
		todo.Props.SetText(ical.PropDescription, *t.Description)
	}

	if t.Completed {
		todo.Props.SetText(ical.PropStatus, "COMPLETED")
		if t.CompletedAt != nil {
			todo.Props.SetDateTime(ical.PropCompleted, *t.CompletedAt)
		}
	} else {
		todo.Props.SetText(ical.PropStatus, "NEEDS-ACTION")
	}

	if t.DueAt != nil {
		todo.Props.SetDateTime(ical.PropDue, *t.DueAt)
	}

	todo.Props.SetText(ical.PropPercentComplete, func() string {
		if t.Completed {
			return "100"
		}
		return "0"
	}())

	cal.Children = append(cal.Children, todo)
	return cal
}

// Only a direct child of the authenticated user's calendar is an object.
func calendarObjectPath(path, userID, suffix string) (string, string) {
	rest, ok := strings.CutPrefix(strings.TrimSuffix(path, "/"), "/dav/calendars/"+userID+"/")
	if !ok {
		return "", ""
	}
	vaultID, name, ok := strings.Cut(rest, "/")
	if !ok || vaultID == "" || strings.Contains(name, "/") {
		return "", ""
	}
	uid, ok := strings.CutSuffix(name, suffix)
	if !ok || uid == "" {
		return "", ""
	}
	return vaultID, uid
}

func calendarObjectError(err error) error {
	if errors.Is(err, services.ErrCalendarProjectionEdit) {
		return webdav.NewHTTPError(http.StatusConflict, err)
	}
	if errors.Is(err, services.ErrContactNotFound) || errors.Is(err, services.ErrImportantDateNotFound) || errors.Is(err, gorm.ErrRecordNotFound) {
		return webdav.NewHTTPError(http.StatusNotFound, err)
	}
	return err
}
