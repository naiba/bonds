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
	if tx.Dialector.Name() == "sqlite" {
		// Reserve the SQLite writer before reading a potentially stale WAL snapshot.
		return tx.Exec("UPDATE vaults SET updated_at = updated_at WHERE 0").Error
	}
	return nil
}

// Check after task assignments have been split. Shared tasks that stay behind
// must not block a move. Unrelated legacy duplicates are not part of the move.
func checkMovedCalendarIdentities(tx *gorm.DB, contacts []string, vaultID string) error {
	type identity struct {
		ID           uint
		UUID         *string
		CalendarName *string
		Incoming     bool
	}
	var dates, tasks []identity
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
	uids, names := make(map[string]bool), make(map[string]bool)
	for kind, rows := range map[string][]identity{"important-date": dates, "task": tasks} {
		for _, row := range rows {
			uid := CalendarUID(row.UUID, kind, row.ID)
			name := CalendarFileName(uid, row.CalendarName)
			if incoming, seen := uids[uid]; seen && (incoming || row.Incoming) {
				return ErrCalendarResourceConflict
			}
			if incoming, seen := names[name]; seen && (incoming || row.Incoming) {
				return ErrCalendarResourceConflict
			}
			uids[uid], names[name] = row.Incoming, row.Incoming
		}
	}
	return nil
}
