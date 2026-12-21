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

func (b *CalDAVBackend) GetCalendarObject(ctx context.Context, path string, _ *caldav.CalendarCompRequest) (*caldav.CalendarObject, error) {
	userID := UserIDFromContext(ctx)
	if userID == "" {
		return nil, fmt.Errorf("no user in context")
	}

	objectID := extractObjectIDFromPath(path, ".ics")
	if objectID == "" {
		return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("calendar object not found"))
	}

	// Try important dates first
	var importantDate models.ContactImportantDate
	if err := b.db.Preload("Contact").First(&importantDate, "uuid = ?", objectID).Error; err == nil {
		if err := b.verifyVaultAccess(userID, importantDate.Contact.VaultID); err != nil {
			return nil, err
		}
		if !services.ImportantDateHasCalendarDay(&importantDate) {
			return nil, calendarObjectError(services.ErrImportantDateNotFound)
		}
		viewer, err := services.GetCalendarViewer(b.db, userID)
		if err != nil {
			return nil, err
		}
		return importantDateToCalendarObject(&importantDate, viewer)
	}

	// Try tasks
	var task models.ContactTask
	if err := b.db.First(&task, "uuid = ?", objectID).Error; err == nil {
		if err := b.verifyVaultAccess(userID, task.VaultID); err != nil {
			return nil, err
		}
		return taskToCalendarObject(&task, userID), nil
	}

	return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("calendar object not found"))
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

	// Get contacts in this vault
	var contacts []models.Contact
	if err := b.db.Where("vault_id = ?", vaultID).
		Select("id, first_name, middle_name, last_name, nickname, maiden_name, prefix, suffix").
		Find(&contacts).Error; err != nil {
		return nil, err
	}

	contactIDs := make([]string, len(contacts))
	for i, c := range contacts {
		contactIDs[i] = c.ID
	}

	var objects []caldav.CalendarObject

	if len(contactIDs) > 0 {
		var dates []models.ContactImportantDate
		if err := b.db.Preload("Contact").Where("contact_id IN ?", contactIDs).Find(&dates).Error; err != nil {
			return nil, err
		}

		for i := range dates {
			if !services.ImportantDateHasCalendarDay(&dates[i]) {
				continue
			}
			if dates[i].UUID == nil || *dates[i].UUID == "" {
				uid := uuid.New().String()
				dates[i].UUID = &uid
				b.db.Model(&dates[i]).Update("uuid", uid)
			}
			object, err := importantDateToCalendarObject(&dates[i], viewer)
			if err != nil {
				return nil, err
			}
			objects = append(objects, *object)
		}
	}

	// Tasks are vault-scoped and may have zero assignees (standalone), so
	// list them independently of whether the vault has any contacts.
	tasks, err := b.listVaultTasksForCalendar(vaultID, contactIDs)
	if err != nil {
		return nil, err
	}
	for i := range tasks {
		if tasks[i].UUID == nil || *tasks[i].UUID == "" {
			uid := uuid.New().String()
			tasks[i].UUID = &uid
			b.db.Model(&tasks[i]).Update("uuid", uid)
		}
		objects = append(objects, *taskToCalendarObject(&tasks[i], userID))
	}

	return objects, nil
}

// listVaultTasksForCalendar returns every task in the vault that the
// requesting user can see in their calendar feed: any task assigned to one
// of the vault's contacts, plus every standalone (zero-assignee) task. The
// LEFT JOIN with NOT EXISTS keeps standalone tasks regardless of whether
// the contactIDs slice is empty.
func (b *CalDAVBackend) listVaultTasksForCalendar(vaultID string, contactIDs []string) ([]models.ContactTask, error) {
	var tasks []models.ContactTask
	q := b.db.Model(&models.ContactTask{}).
		Distinct().
		Where("contact_tasks.vault_id = ?", vaultID)

	standalone := `NOT EXISTS (
		SELECT 1 FROM task_contacts tc WHERE tc.contact_task_id = contact_tasks.id
	)`
	if len(contactIDs) == 0 {
		q = q.Where(standalone)
	} else {
		assigned := `EXISTS (
			SELECT 1 FROM task_contacts tc
			WHERE tc.contact_task_id = contact_tasks.id AND tc.contact_id IN ?
		)`
		q = q.Where("("+assigned+") OR ("+standalone+")", contactIDs)
	}
	if err := q.Find(&tasks).Error; err != nil {
		return nil, err
	}
	return tasks, nil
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

	vaultID := extractVaultIDFromCalendarObjectPath(path, userID)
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

	// Try to find existing
	var existing models.ContactImportantDate
	err = b.db.Preload("Contact").Where("uuid = ?", uid).First(&existing).Error
	if err == nil {
		// A globally unique event UID still has to belong to the requested DAV collection vault.
		if existing.Contact.VaultID != vaultID {
			return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("calendar object not found"))
		}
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

	// Try to find existing
	var existing models.ContactTask
	err := b.db.Where("uuid = ?", uid).First(&existing).Error
	if err == nil {
		// A globally unique todo UID still has to belong to the requested DAV collection vault.
		if existing.VaultID != vaultID {
			return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("calendar object not found"))
		}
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

	objectID := extractObjectIDFromPath(path, ".ics")
	if objectID == "" {
		return webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("calendar object not found"))
	}

	// Try important date
	var importantDate models.ContactImportantDate
	if err := b.db.Preload("Contact").First(&importantDate, "uuid = ?", objectID).Error; err == nil {
		if err := b.verifyVaultWriteAccess(userID, importantDate.Contact.VaultID); err != nil {
			return err
		}
		err := services.NewImportantDateService(b.db).DeleteCalendarEvent(importantDate.ID, importantDate.ContactID, importantDate.Contact.VaultID)
		return calendarObjectError(err)
	}

	var task models.ContactTask
	if err := b.db.First(&task, "uuid = ?", objectID).Error; err == nil {
		if err := b.verifyVaultWriteAccess(userID, task.VaultID); err != nil {
			return err
		}
		return b.db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Where("contact_task_id = ?", task.ID).Delete(&models.TaskContact{}).Error; err != nil {
				return err
			}
			return tx.Delete(&task).Error
		})
	}

	return webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("calendar object not found"))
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
		return nil, err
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

	summary := importantDateSummaryPrefix(&d.Contact, viewer.User.NameOrder) + d.Label

	cal := buildCalendarFromImportantDate(d, summary, viewer.Now.Year())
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

// buildCalendarFromImportantDate creates an iCal VEVENT from a ContactImportantDate.
func buildCalendarFromImportantDate(d *models.ContactImportantDate, summary string, localYear int) *ical.Calendar {
	cal := ical.NewCalendar()
	cal.Props.SetText(ical.PropProductID, "-//Bonds//EN")
	cal.Props.SetText(ical.PropVersion, "2.0")

	event := ical.NewComponent(ical.CompEvent)

	uid := ""
	if d.UUID != nil {
		uid = *d.UUID
	}
	if summary == "" {
		summary = d.Label
	}
	event.Props.SetText(ical.PropUID, uid)
	event.Props.SetText(ical.PropSummary, summary)
	event.Props.SetDateTime(ical.PropDateTimeStamp, d.UpdatedAt.UTC())

	services.SetImportantDateRecurrence(event, d, localYear, 10)

	cal.Children = append(cal.Children, event)
	return cal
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

// extractVaultIDFromCalendarObjectPath extracts vault ID from a full object path
// like /dav/calendars/{userID}/{vaultID}/{objectID}.ics
func extractVaultIDFromCalendarObjectPath(path, userID string) string {
	return extractVaultIDFromAddressObjectPath(
		// Reuse the same logic but swap "addressbooks" for "calendars"
		replacePathSegment(path, "calendars", "addressbooks"),
		userID,
	)
}

func replacePathSegment(path, old, replacement string) string {
	// Replace /dav/calendars/ with /dav/addressbooks/ for path parsing reuse
	return "/dav/" + replacement + "/" + path[len("/dav/"+old+"/"):]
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
