package services

import (
	"encoding/base64"
	"errors"
	"strings"

	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

var ErrCalendarResourceConflict = errors.New("calendar UID or filename already in use")

// A URI is a legal iCalendar UID but cannot be used as a single path segment.
// Escape the marker itself to keep the mapping reversible for legacy rows.
const encodedUIDPrefix = "~uid-"

func CalendarFileName(uid string, custom *string) string {
	if custom != nil {
		return *custom
	}
	if strings.ContainsAny(uid, "/\\?#%\r\n") || strings.HasPrefix(uid, encodedUIDPrefix) {
		uid = encodedUIDPrefix + base64.RawURLEncoding.EncodeToString([]byte(uid))
	}
	return uid + ".ics"
}

// CalendarFileUID only inverts generated names. Custom names are looked up
// separately and are never interpreted as an instruction to change a UID.
func CalendarFileUID(name string) string {
	uid, ok := strings.CutSuffix(name, ".ics")
	if !ok {
		return ""
	}
	if encoded, ok := strings.CutPrefix(uid, encodedUIDPrefix); ok {
		bytes, err := base64.RawURLEncoding.DecodeString(encoded)
		if err != nil || CalendarFileName(string(bytes), nil) != name {
			return ""
		}
		return string(bytes)
	}
	if CalendarFileName(uid, nil) != name {
		return ""
	}
	return uid
}

// A new filename has no row to lock, and tasks and events occupy the same
// collection. Serialize creation and moves into that collection until commit.
func LockCalendarCollection(tx *gorm.DB, vaultID string) error {
	if tx.Dialector.Name() == "postgres" {
		return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", "bonds:caldav:vault:"+vaultID).Error
	}
	return reserveCalendarWriter(tx)
}

// CalendarWriteTransaction covers writes that can publish a calendar entry.
// In WAL mode a deferred SQLite transaction cannot upgrade a stale read
// snapshot to a writer. Reserve before reading owners or reminder state,
// just as DAV does before resolving a filename, so both writers can commit.
func CalendarWriteTransaction(db *gorm.DB, write func(*gorm.DB) error) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := reserveCalendarWriter(tx); err != nil {
			return err
		}
		return write(tx)
	})
}

func reserveCalendarWriter(tx *gorm.DB) error {
	if tx.Dialector.Name() == "sqlite" {
		return tx.Exec("UPDATE vaults SET updated_at = updated_at WHERE 0").Error
	}
	return nil
}

// The subscription may already have published a UID before the first REPORT.
// Include its row by primary key without scanning or assigning every missing UID.
func CalendarUIDQuery(db *gorm.DB, kind, uid string) *gorm.DB {
	table := "contact_tasks"
	switch kind {
	case "reminder":
		table = "contact_reminders"
	case "activity":
		table = "activities"
	case "important-date":
		table = "contact_important_dates"
	}
	query := db.Session(&gorm.Session{NewDB: true}).Where(table+".uuid = ?", uid)
	if id, ok := models.DerivedCalendarID(kind, uid); ok {
		query = query.Or(table+".id = ? AND ("+table+".uuid IS NULL OR "+table+".uuid = '')", id)
	}
	return query
}

// Activities and reminders appear only in the subscription, but their UIDs
// share the same calendar as dates and tasks, including currently hidden rows.
func SubscriptionUIDInUse(tx *gorm.DB, vaultID, uid string) (bool, error) {
	reminders := tx.Model(&models.ContactReminder{}).Select("1").Where("contact_id IN (?)", calendarContactIDs(tx, vaultID)).
		Where(CalendarUIDQuery(tx, "reminder", uid))
	activities := tx.Model(&models.Activity{}).Select("1").Where("vault_id = ?", vaultID).
		Where(CalendarUIDQuery(tx, "activity", uid))
	var taken bool
	err := tx.Raw("SELECT EXISTS (?) OR EXISTS (?)", reminders, activities).Scan(&taken).Error
	return taken, err
}

// Check after task assignments have been split. Shared tasks that stay behind
// must not block a move. Unrelated legacy duplicates are not part of the move.
func checkMovedCalendarIdentities(tx *gorm.DB, contacts []string, vaultID string) error {
	if err := models.LockCalendarPublication(tx, vaultID); err != nil {
		return err
	}
	type identity struct {
		ID           uint
		UUID         *string
		CalendarName *string
		Incoming     bool
	}
	var dates, tasks, reminders, activities []identity
	if err := tx.Model(&models.ContactImportantDate{}).
		Select("id, uuid, calendar_name, contact_id IN ? AS incoming", contacts).
		Where("contact_id IN (?)", calendarContactIDs(tx, vaultID)).Find(&dates).Error; err != nil {
		return err
	}
	assigned := tx.Model(&models.TaskContact{}).Select("contact_task_id").Where("contact_id IN ?", contacts)
	if err := tx.Model(&models.ContactTask{}).
		Select("id, uuid, calendar_name, id IN (?) AS incoming", assigned).
		Where("vault_id = ?", vaultID).Find(&tasks).Error; err != nil {
		return err
	}
	if err := tx.Model(&models.ContactReminder{}).
		Select("id, uuid, contact_id IN ? AS incoming", contacts).
		Where("contact_id IN (?)", calendarContactIDs(tx, vaultID)).Find(&reminders).Error; err != nil {
		return err
	}
	if err := tx.Model(&models.Activity{}).Select("id, uuid").Where("vault_id = ?", vaultID).Find(&activities).Error; err != nil {
		return err
	}
	uids, names := make(map[string]bool), make(map[string]bool)
	for kind, rows := range map[string][]identity{"important-date": dates, "task": tasks, "reminder": reminders, "activity": activities} {
		for _, row := range rows {
			uid := CalendarUID(row.UUID, kind, row.ID)
			if incoming, seen := uids[uid]; seen && (incoming || row.Incoming) {
				return ErrCalendarResourceConflict
			}
			uids[uid] = row.Incoming
			if kind == "reminder" || kind == "activity" {
				continue
			}
			name := CalendarFileName(uid, row.CalendarName)
			if incoming, seen := names[name]; seen && (incoming || row.Incoming) {
				return ErrCalendarResourceConflict
			}
			names[name] = row.Incoming
		}
	}
	return nil
}
