package dav

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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
	"gorm.io/gorm/clause"
)

// CalDAVBackend implements the caldav.Backend interface.
type CalDAVBackend struct {
	push *services.DavPushService
	db   *gorm.DB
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

func calendarNameQuery(db *gorm.DB, kind, name string) *gorm.DB {
	query := db.Session(&gorm.Session{NewDB: true}).Where("calendar_name = ?", name)
	if uid := services.CalendarFileUID(name); uid != "" {
		query = query.Or(db.Session(&gorm.Session{NewDB: true}).Where("calendar_name IS NULL").Where(services.CalendarUIDQuery(db, kind, uid)))
	}
	return query
}

// Older moves could leave multiple resources with the same name, including
// two events or two tasks. Never resolve an ambiguous address by row order.
func (b *CalDAVBackend) calendarObject(vaultID, key string, match func(*gorm.DB, string, string) *gorm.DB) (*models.ContactImportantDate, *models.ContactTask, error) {
	var dates []models.ContactImportantDate
	if err := b.calendarDates(vaultID).Where(match(b.db, "important-date", key)).Limit(2).Find(&dates).Error; err != nil {
		return nil, nil, err
	}
	var tasks []models.ContactTask
	if err := services.CalendarTasks(b.db, vaultID).Where(match(b.db, "task", key)).Limit(2).Find(&tasks).Error; err != nil {
		return nil, nil, err
	}
	switch len(dates) + len(tasks) {
	case 0:
		return nil, nil, gorm.ErrRecordNotFound
	case 1:
		if len(dates) == 1 {
			return &dates[0], nil, nil
		}
		return nil, &tasks[0], nil
	default:
		return nil, nil, webdav.NewHTTPError(http.StatusConflict, services.ErrCalendarResourceConflict)
	}
}

// Events and tasks share one href namespace. A replacement between the
// two queries must not appear as a second object or a spurious conflict.
// PUT already resolves both rows inside its locked write transaction.
func (b *CalDAVBackend) readCalendarObject(vaultID, name string) (*models.ContactImportantDate, *models.ContactTask, error) {
	var date *models.ContactImportantDate
	var task *models.ContactTask
	err := services.ReadCalendarSnapshot(b.db, func(tx *gorm.DB) error {
		var err error
		date, task, err = NewCalDAVBackend(tx).calendarObject(vaultID, name, calendarNameQuery)
		return err
	})
	return date, task, err
}

func (b *CalDAVBackend) GetCalendarObject(ctx context.Context, path string, _ *caldav.CalendarCompRequest) (*caldav.CalendarObject, error) {
	userID := UserIDFromContext(ctx)
	if userID == "" {
		return nil, fmt.Errorf("no user in context")
	}
	vaultID, name := calendarObjectPath(path, userID)
	if vaultID == "" {
		return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("calendar object not found"))
	}
	// The viewer's name order contributes to SUMMARY and the ETag. Reading
	// it after the event snapshot can manufacture a revision that never existed.
	var object *caldav.CalendarObject
	err := services.ReadCalendarSnapshot(b.db, func(tx *gorm.DB) error {
		snapshot := NewCalDAVBackend(tx)
		if err := snapshot.verifyVaultAccess(userID, vaultID); err != nil {
			return err
		}
		date, task, err := snapshot.calendarObject(vaultID, name, calendarNameQuery)
		if err != nil {
			return calendarObjectError(err)
		}
		object, err = snapshot.calendarRepresentation(date, task, userID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return object, nil
}

func (b *CalDAVBackend) calendarRepresentation(date *models.ContactImportantDate, task *models.ContactTask, userID string) (*caldav.CalendarObject, error) {
	if task != nil {
		return taskToCalendarObject(task, userID)
	}
	viewer, err := services.GetCalendarViewer(b.db, userID)
	if err != nil {
		return nil, err
	}
	obj, err := importantDateToCalendarObject(date, viewer)
	return obj, calendarObjectError(err)
}

// Two first syncs can see the same unassigned row. Only the winner can
// publish its proposed UID. Preserve DTSTAMP during this bookkeeping write.
func assignCalendarUID(scope *gorm.DB, uid string) *gorm.DB {
	return scope.Where("uuid IS NULL OR uuid = ''").UpdateColumn("uuid", uid)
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

	// UID assignment is bookkeeping outside the snapshot. A move can
	// commit between assignments, so their individual results cannot
	// determine membership. Read the entire collection again at most once.
	objects, assigned, err := b.calendarCollection(userID, vaultID, true)
	if err == nil && assigned {
		objects, _, err = b.calendarCollection(userID, vaultID, false)
	}
	return objects, err
}

func (b *CalDAVBackend) calendarCollection(userID, vaultID string, persistUIDs bool) ([]caldav.CalendarObject, bool, error) {
	var viewer *services.CalendarViewer
	var dates []models.ContactImportantDate
	var tasks []models.ContactTask
	err := services.ReadCalendarSnapshot(b.db, func(tx *gorm.DB) error {
		snapshot := NewCalDAVBackend(tx)
		if err := snapshot.verifyVaultAccess(userID, vaultID); err != nil {
			return err
		}
		var err error
		viewer, err = services.GetCalendarViewer(tx, userID)
		if err != nil {
			return err
		}
		if err := snapshot.calendarDates(vaultID).Find(&dates).Error; err != nil {
			return err
		}
		return services.CalendarTasks(tx, vaultID).Find(&tasks).Error
	})
	if err != nil {
		return nil, false, err
	}

	// GET resolves a filename against both tables, even when a date
	// cannot be projected. Never advertise an ambiguous href or choose
	// between two resources with the same UID by database row order.
	names, uids := make(map[string]int), make(map[string]int)
	count := func(uid string, custom *string) {
		names[services.CalendarFileName(uid, custom)]++
		uids[uid]++
	}
	unique := func(uid string, custom *string) bool {
		return uids[uid] == 1 && names[services.CalendarFileName(uid, custom)] == 1
	}
	for i := range dates {
		date := &dates[i]
		count(services.CalendarUID(date.UUID, "important-date", date.ID), date.CalendarName)
	}
	for i := range tasks {
		task := &tasks[i]
		count(services.CalendarUID(task.UUID, "task", task.ID), task.CalendarName)
	}

	var assigned bool
	var objects []caldav.CalendarObject
	for i := range dates {
		date := &dates[i]
		if !unique(services.CalendarUID(date.UUID, "important-date", date.ID), date.CalendarName) {
			continue
		}
		object, err := importantDateToCalendarObject(date, viewer)
		if errors.Is(err, services.ErrImportantDateNotFound) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		if persistUIDs && (date.UUID == nil || *date.UUID == "") {
			assigned = true
			owners := b.db.Model(&models.Contact{}).Select("id").Where("vault_id = ?", vaultID)
			scope := b.db.Model(date).Where("contact_id IN (?)", owners)
			if err := assignCalendarUID(scope, services.CalendarUID(nil, "important-date", date.ID)).Error; err != nil {
				return nil, false, err
			}
		}
		objects = append(objects, *object)
	}
	for i := range tasks {
		task := &tasks[i]
		if !unique(services.CalendarUID(task.UUID, "task", task.ID), task.CalendarName) {
			continue
		}
		if persistUIDs && (task.UUID == nil || *task.UUID == "") {
			assigned = true
			scope := services.CalendarTasks(b.db, vaultID).Where("id = ?", task.ID)
			if err := assignCalendarUID(scope, services.CalendarUID(nil, "task", task.ID)).Error; err != nil {
				return nil, false, err
			}
		}
		object, err := taskToCalendarObject(task, userID)
		if err != nil {
			return nil, false, err
		}
		objects = append(objects, *object)
	}
	return objects, assigned, nil
}

func (b *CalDAVBackend) QueryCalendarObjects(ctx context.Context, path string, _ *caldav.CalendarQuery) ([]caldav.CalendarObject, error) {
	// Return all objects — filtering by query is optional
	return b.ListCalendarObjects(ctx, path, nil)
}

func (b *CalDAVBackend) PutCalendarObject(ctx context.Context, path string, calendar *ical.Calendar, options *caldav.PutCalendarObjectOptions) (*caldav.CalendarObject, error) {
	userID := UserIDFromContext(ctx)
	if userID == "" {
		return nil, fmt.Errorf("no user in context")
	}

	if conditions, ok := ctx.Value(calendarWriteConditions{}).(*caldav.PutCalendarObjectOptions); ok {
		options = conditions
	}

	// PUT may use a client-chosen filename, independent of the component UID.
	vaultID, name := calendarObjectPath(path, userID)
	if vaultID == "" {
		return nil, webdav.NewHTTPError(http.StatusBadRequest, fmt.Errorf("invalid path"))
	}

	if err := b.verifyVaultWriteAccess(userID, vaultID); err != nil {
		return nil, err
	}

	var obj *caldav.CalendarObject
	var err error
	for _, child := range calendar.Children {
		switch child.Name {
		case ical.CompEvent:
			obj, err = b.putEvent(name, child, vaultID, userID, options)
		case ical.CompToDo:
			obj, err = b.putTodo(name, child, vaultID, userID, options)
		default:
			continue
		}
		if err != nil {
			return nil, err
		}
		// REPORT escapes its own href. PUT passes Path straight to Location.
		obj.Path = (&url.URL{Path: obj.Path}).EscapedPath()
		return obj, nil
	}
	return nil, webdav.NewHTTPError(http.StatusBadRequest, fmt.Errorf("no VEVENT or VTODO component found"))
}

// RFC 9110 section 13.1: If-Match needs a strong tag, If-None-Match
// also matches weak tags. A comma inside an opaque tag is ordinary data.
// Validate the entire list even after a match so malformed conditions fail closed.
func davTagMatch(field, current string, strong bool) (matched, valid bool) {
	field = strings.Trim(field, " \t")
	if field == "*" {
		return current != "", true
	}
	for field != "" {
		field = strings.TrimLeft(field, " \t,")
		if field == "" {
			break
		}
		tag, weak := strings.CutPrefix(field, "W/")
		tag, ok := strings.CutPrefix(tag, `"`)
		if !ok {
			return false, false
		}
		tag, rest, ok := strings.Cut(tag, `"`)
		if !ok {
			return false, false
		}
		for i := range len(tag) {
			if tag[i] < 0x21 || tag[i] == 0x7f {
				return false, false
			}
		}
		valid = true
		if current != "" && current == tag && (!strong || !weak) {
			matched = true
		}
		field = strings.TrimLeft(rest, " \t")
		if field != "" && field[0] != ',' {
			return false, false
		}
	}
	return matched, valid
}

// Evaluate the same representation that GET serves. An empty ETag means
// the resource does not exist, so even If-Match: * must prevent creation.
func checkCalendarPreconditions(options *caldav.PutCalendarObjectOptions, etag string) error {
	if options == nil {
		return nil
	}
	return checkDavPreconditions(options.IfMatch, options.IfNoneMatch, etag)
}

func checkDavPreconditions(ifMatch, ifNoneMatch webdav.ConditionalMatch, etag string) error {
	if ifMatch.IsSet() {
		match, valid := davTagMatch(string(ifMatch), etag, true)
		if !valid || !match {
			return webdav.NewHTTPError(http.StatusPreconditionFailed, fmt.Errorf("DAV object changed"))
		}
	}
	if ifNoneMatch.IsSet() {
		match, valid := davTagMatch(string(ifNoneMatch), etag, false)
		if !valid || match {
			return webdav.NewHTTPError(http.StatusPreconditionFailed, fmt.Errorf("DAV object exists"))
		}
	}
	return nil
}

// Only a client-selected creation name needs storage. Edits through a
// free alias still return the existing canonical, retrievable Location.
func customCalendarName(uid, name string) *string {
	if services.CalendarFileName(uid, nil) == name {
		return nil
	}
	return &name
}

// A UID in the body can identify an edit through a free alias, but must
// never redirect a request away from an occupied address.
func (b *CalDAVBackend) calendarPutTransaction(vaultID, userID, name, kind, uid string, existingID uint, owner *models.Contact, publication *services.DavPublication, options *caldav.PutCalendarObjectOptions, write func(*gorm.DB) error) error {
	return b.db.Transaction(func(tx *gorm.DB) error {
		if err := services.LockCalendarCollection(tx, vaultID); err != nil {
			return err
		}
		// New events lock their owner here, before the callback. Acquire
		// the destination books first just as for an existing contact edit.
		if publication != nil {
			if err := publication.LockBooks(tx, b.push, vaultID); err != nil {
				return err
			}
		}
		if existingID == 0 {
			// Lock the owner before the publication lock, in the same order
			// as non-DAV inserts. Re-read the name after a concurrent rename.
			if owner != nil && owner.ID != "" {
				if err := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
					First(owner, "id = ? AND vault_id = ?", owner.ID, vaultID).Error; err != nil {
					if errors.Is(err, gorm.ErrRecordNotFound) {
						return services.ErrContactNotFound
					}
					return err
				}
			}
			if err := models.LockCalendarPublication(tx, vaultID); err != nil {
				return err
			}
		}
		writer := NewCalDAVBackend(tx)
		date, task, err := writer.calendarObject(vaultID, name, calendarNameQuery)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if existingID != 0 && errors.Is(err, gorm.ErrRecordNotFound) {
			// An unused alias is safe only when the UID has exactly one owner.
			date, task, err = writer.calendarObject(vaultID, uid, services.CalendarUIDQuery)
			if err != nil {
				return err
			}
		}
		if date != nil && (kind != ical.CompEvent || date.ID != existingID) ||
			task != nil && (kind != ical.CompToDo || task.ID != existingID) {
			// Conditions apply to the destination, even if the supplied UID
			// refers to another object. A matching ETag cannot rebind a UID.
			if options != nil && (options.IfMatch.IsSet() || options.IfNoneMatch.IsSet()) {
				// This request cannot write. Taking a second owner's lock
				// under exclusive publication would deadlock an ordinary
				// insert that already owns that contact. Use the GET view.
				object, err := writer.calendarRepresentation(date, task, userID)
				if err != nil {
					return err
				}
				if err := checkCalendarPreconditions(options, object.ETag); err != nil {
					return err
				}
			}
			return webdav.NewHTTPError(http.StatusConflict, services.ErrCalendarResourceConflict)
		}
		return write(tx)
	})
}

// A competing creation may have committed after discovery. Check the UID
// independently of the requested name in both component types.
func (b *CalDAVBackend) checkNewCalendarUID(kind, vaultID, uid string, options *caldav.PutCalendarObjectOptions) error {
	var dates, tasks int64
	if err := b.calendarDates(vaultID).Model(&models.ContactImportantDate{}).Where(services.CalendarUIDQuery(b.db, "important-date", uid)).Count(&dates).Error; err != nil {
		return err
	}
	if err := services.CalendarTasks(b.db, vaultID).Where(services.CalendarUIDQuery(b.db, "task", uid)).Count(&tasks).Error; err != nil {
		return err
	}
	subscribed, err := services.SubscriptionUIDInUse(b.db, vaultID, uid)
	if err != nil {
		return err
	}
	if dates+tasks > 0 || subscribed {
		if options != nil && options.IfNoneMatch.IsWildcard() {
			return webdav.NewHTTPError(http.StatusPreconditionFailed, services.ErrCalendarResourceConflict)
		}
		return webdav.NewHTTPError(http.StatusConflict, services.ErrCalendarResourceConflict)
	}
	// A cached PUT after a move must not recreate the object in its old vault.
	// Concurrent creations in different vaults take different collection
	// locks. Keep the existing cross-vault UID check atomic as well.
	if b.db.Dialector.Name() == "postgres" {
		if err := b.db.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", "bonds:caldav:uid:"+uid).Error; err != nil {
			return err
		}
	}
	model := b.db.Model(&models.ContactTask{})
	if kind == "important-date" {
		model = b.db.Model(&models.ContactImportantDate{})
	}
	var count int64
	if err := model.Where(services.CalendarUIDQuery(b.db, kind, uid)).Count(&count).Error; err != nil {
		return err
	}
	if count != 0 {
		return webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("calendar object not found"))
	}
	return checkCalendarPreconditions(options, "")
}

// Both PUT and DELETE must recompute the projection after the owner and
// child are locked. A concurrent rename alone changes the served ETag.
func (b *CalDAVBackend) lockedEvent(existing *models.ContactImportantDate, vaultID, userID string, options *caldav.PutCalendarObjectOptions) (*models.ContactImportantDate, *services.CalendarViewer, error) {
	if err := services.LockContactForWrite(b.db, existing.ContactID, vaultID); err != nil {
		return nil, nil, err
	}
	var current models.ContactImportantDate
	err := b.calendarDates(vaultID).Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
		Where("contact_important_dates.id = ? AND contact_id = ?", existing.ID, existing.ContactID).
		Where(services.CalendarUIDQuery(b.db, "important-date", services.CalendarUID(existing.UUID, "important-date", existing.ID))).First(&current).Error
	if err != nil {
		return nil, nil, err
	}
	viewer, err := services.GetCalendarViewer(b.db, userID)
	if err != nil {
		return nil, nil, err
	}
	object, err := importantDateToCalendarObject(&current, viewer)
	if err != nil {
		return nil, nil, err
	}
	return &current, viewer, checkCalendarPreconditions(options, object.ETag)
}

func (b *CalDAVBackend) lockedTask(existing *models.ContactTask, vaultID, userID string, options *caldav.PutCalendarObjectOptions) (*models.ContactTask, *caldav.CalendarObject, error) {
	var current models.ContactTask
	err := services.CalendarTasks(b.db, vaultID).Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
		Where(services.CalendarUIDQuery(b.db, "task", services.CalendarUID(existing.UUID, "task", existing.ID))).First(&current, existing.ID).Error
	if err != nil {
		return nil, nil, err
	}
	object, err := taskToCalendarObject(&current, userID)
	if err != nil {
		return nil, nil, err
	}
	return &current, object, checkCalendarPreconditions(options, object.ETag)
}

func (b *CalDAVBackend) putEvent(name string, comp *ical.Component, vaultID, userID string, options *caldav.PutCalendarObjectOptions) (*caldav.CalendarObject, error) {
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
	err = b.calendarDates(vaultID).Where(services.CalendarUIDQuery(b.db, "important-date", uid)).First(&existing).Error
	if err == nil {
		var object *caldav.CalendarObject
		var publication services.DavPublication
		err := b.calendarPutTransaction(vaultID, userID, name, comp.Name, uid, existing.ID, nil, &publication, options, func(tx *gorm.DB) error {
			current, viewer, err := NewCalDAVBackend(tx).lockedEvent(&existing, vaultID, userID, options)
			if err != nil {
				return err
			}
			label := importantDateLabel(summary, &current.Contact, viewer.User.NameOrder)
			return publication.WriteCalendarDate(tx, current.ContactID, func() error {
				if _, err := services.NewImportantDateService(tx).UpdateCalendarFields(current, vaultID, label, dt); err != nil {
					return err
				}
				object, err = importantDateToCalendarObject(current, viewer)
				return err
			})
		})
		if err != nil {
			return nil, calendarObjectError(err)
		}
		publication.PublishAsync()
		return object, nil
	}

	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}

	var contact models.Contact
	contactErr := b.db.Where("vault_id = ?", vaultID).First(&contact).Error
	if contactErr != nil && !errors.Is(contactErr, gorm.ErrRecordNotFound) {
		return nil, contactErr
	}
	importantDate := models.ContactImportantDate{
		ContactID:    contact.ID,
		UUID:         &uid,
		CalendarName: customCalendarName(uid, name),
		Day:          day,
		Month:        month,
		Year:         year,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	var object *caldav.CalendarObject
	var publication services.DavPublication
	err = b.calendarPutTransaction(vaultID, userID, name, comp.Name, uid, existing.ID, &contact, &publication, options, func(tx *gorm.DB) error {
		if err := NewCalDAVBackend(tx).checkNewCalendarUID("important-date", vaultID, uid, options); err != nil {
			return err
		}
		if contactErr != nil {
			return webdav.NewHTTPError(http.StatusBadRequest, fmt.Errorf("no contacts in vault"))
		}
		viewer, err := services.GetCalendarViewer(tx, userID)
		if err != nil {
			return err
		}
		importantDate.Contact = contact
		importantDate.Label = importantDateLabel(summary, &contact, viewer.User.NameOrder)
		if err := publication.WriteCalendarDate(tx, contact.ID, func() error { return tx.Omit(clause.Associations).Create(&importantDate).Error }); err != nil {
			return err
		}
		object, err = importantDateToCalendarObject(&importantDate, viewer)
		return err
	})
	if err != nil {
		return nil, calendarObjectError(err)
	}
	publication.PublishAsync()
	return object, nil
}

func (b *CalDAVBackend) putTodo(name string, comp *ical.Component, vaultID, userID string, options *caldav.PutCalendarObjectOptions) (*caldav.CalendarObject, error) {
	uid, _ := comp.Props.Text(ical.PropUID)
	summary, _ := comp.Props.Text(ical.PropSummary)
	description, _ := comp.Props.Text(ical.PropDescription)

	if uid == "" {
		uid = uuid.New().String()
	}

	now := time.Now()

	var existing models.ContactTask
	err := services.CalendarTasks(b.db, vaultID).Where(services.CalendarUIDQuery(b.db, "task", uid)).First(&existing).Error
	if err == nil {
		var object *caldav.CalendarObject
		err := b.calendarPutTransaction(vaultID, userID, name, comp.Name, uid, existing.ID, nil, nil, options, func(tx *gorm.DB) error {
			current, representation, err := NewCalDAVBackend(tx).lockedTask(&existing, vaultID, userID, options)
			if err != nil {
				return err
			}
			object = representation
			if current.Label == summary && (description == "" || description == ptrToStr(current.Description)) {
				return nil
			}
			// Write only the requested fields, never restore stale status or ownership.
			current.Label = summary
			if description != "" {
				current.Description = &description
			}
			result := tx.Model(current).Where("vault_id = ?", vaultID).
				Select("label", "description", "updated_at").Updates(current)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return gorm.ErrRecordNotFound
			}
			object, err = taskToCalendarObject(current, userID)
			return err
		})
		if err != nil {
			return nil, calendarObjectError(err)
		}
		return object, nil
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
		VaultID:      vaultID,
		AuthorID:     &userID,
		UUID:         &uid,
		CalendarName: customCalendarName(uid, name),
		Label:        summary,
		AuthorName:   "DAV Client",
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if description != "" {
		task.Description = &description
	}
	if err := b.calendarPutTransaction(vaultID, userID, name, comp.Name, uid, existing.ID, &contact, nil, options, func(tx *gorm.DB) error {
		if err := NewCalDAVBackend(tx).checkNewCalendarUID("task", vaultID, uid, options); err != nil {
			return err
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

	object, err := taskToCalendarObject(&task, userID)
	if err != nil {
		return nil, err
	}
	return object, nil
}

func (b *CalDAVBackend) DeleteCalendarObject(ctx context.Context, path string) error {
	userID := UserIDFromContext(ctx)
	if userID == "" {
		return fmt.Errorf("no user in context")
	}

	vaultID, name := calendarObjectPath(path, userID)
	if vaultID == "" {
		return webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("calendar object not found"))
	}
	if err := b.verifyVaultWriteAccess(userID, vaultID); err != nil {
		return err
	}
	date, task, err := b.readCalendarObject(vaultID, name)
	if err != nil {
		return calendarObjectError(err)
	}
	options, _ := ctx.Value(calendarWriteConditions{}).(*caldav.PutCalendarObjectOptions)
	var publication services.DavPublication
	err = b.db.Transaction(func(tx *gorm.DB) error {
		if err := services.LockCalendarCollection(tx, vaultID); err != nil {
			return err
		}
		writer := NewCalDAVBackend(tx)
		if date != nil {
			if err := publication.LockBooks(tx, b.push, vaultID); err != nil {
				return err
			}
			current, _, err := writer.lockedEvent(date, vaultID, userID, options)
			if err != nil {
				return err
			}
			return publication.WriteCalendarDate(tx, current.ContactID, func() error {
				_, err := services.NewImportantDateService(tx).DeleteCalendarEvent(current, vaultID)
				return err
			})
		}
		current, _, err := writer.lockedTask(task, vaultID, userID, options)
		if err != nil {
			return err
		}
		if err := tx.Where("contact_task_id = ?", current.ID).Delete(&models.TaskContact{}).Error; err != nil {
			return err
		}
		result := tx.Where("vault_id = ?", vaultID).Delete(current)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
	if err == nil {
		publication.PublishAsync()
	}
	return calendarObjectError(err)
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

// A retry of a creation takes the update path. Strip the viewer's display
// prefix exactly once on both paths, preserving any literal prefix in the label.
func importantDateLabel(summary string, contact *models.Contact, nameOrder string) string {
	if name := utils.FormatContactName(nameOrder, contact, ""); name != "" {
		return strings.TrimPrefix(summary, name+" - ")
	}
	return summary
}

func importantDateToCalendarObject(d *models.ContactImportantDate, viewer *services.CalendarViewer) (*caldav.CalendarObject, error) {
	uid := services.CalendarUID(d.UUID, "important-date", d.ID)

	name := utils.FormatContactName(viewer.User.NameOrder, &d.Contact, "")
	event := services.ImportantDateEvent(d, name, viewer.Now.Year(), 10)
	if event == nil {
		return nil, services.ErrImportantDateNotFound
	}
	cal := ical.NewCalendar()
	cal.Props.SetText(ical.PropProductID, "-//Bonds//EN")
	cal.Props.SetText(ical.PropVersion, "2.0")
	cal.Children = append(cal.Children, event)
	path := "/dav/calendars/" + viewer.User.ID + "/" + d.Contact.VaultID + "/" + services.CalendarFileName(uid, d.CalendarName)
	return encodedCalendarObject(path, d.UpdatedAt, cal)
}

func taskToCalendarObject(t *models.ContactTask, userID string) (*caldav.CalendarObject, error) {
	path := "/dav/calendars/" + userID + "/" + t.VaultID + "/" + services.CalendarFileName(services.CalendarUID(t.UUID, "task", t.ID), t.CalendarName)
	return encodedCalendarObject(path, t.UpdatedAt, buildCalendarFromTask(t))
}

// A projection can change without a row update, and two updates can
// share a second-level DTSTAMP. Hash the same bytes DAV serves.
func encodedCalendarObject(path string, modified time.Time, cal *ical.Calendar) (*caldav.CalendarObject, error) {
	hash := sha256.New()
	if err := ical.NewEncoder(hash).Encode(cal); err != nil {
		return nil, fmt.Errorf("encode CalDAV object: %w", err)
	}
	return &caldav.CalendarObject{
		Path:    path,
		ModTime: modified,
		ETag:    hex.EncodeToString(hash.Sum(nil)),
		Data:    cal,
	}, nil
}

// buildCalendarFromTask creates an iCal VTODO from a ContactTask.
func buildCalendarFromTask(t *models.ContactTask) *ical.Calendar {
	cal := ical.NewCalendar()
	cal.Props.SetText(ical.PropProductID, "-//Bonds//EN")
	cal.Props.SetText(ical.PropVersion, "2.0")

	todo := ical.NewComponent(ical.CompToDo)

	uid := services.CalendarUID(t.UUID, "task", t.ID)
	todo.Props.SetText(ical.PropUID, uid)
	todo.Props.SetText(ical.PropSummary, t.Label)
	// DTSTAMP is UTC. A database round trip can change the Go Location
	// without changing the instant, which must not invalidate the PUT ETag.
	todo.Props.SetDateTime(ical.PropDateTimeStamp, t.UpdatedAt.UTC())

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
func calendarObjectPath(path, userID string) (string, string) {
	rest, ok := strings.CutPrefix(path, "/dav/calendars/"+userID+"/")
	if !ok {
		return "", ""
	}
	vaultID, name, ok := strings.Cut(rest, "/")
	if !ok || vaultID == "" || strings.Contains(name, "/") {
		return "", ""
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "\\\r\n\x00") {
		return "", ""
	}
	return vaultID, name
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
