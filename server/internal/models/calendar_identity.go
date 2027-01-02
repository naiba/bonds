package models

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func DerivedCalendarUID(kind string, id uint) string {
	return fmt.Sprintf("bonds-%s-%d", kind, id)
}

// DerivedCalendarID accepts only the canonical form published by the feed.
// Similar user-supplied UIDs (including leading zeroes) are independent.
func DerivedCalendarID(kind, uid string) (uint, bool) {
	suffix, ok := strings.CutPrefix(uid, "bonds-"+kind+"-")
	if !ok {
		return 0, false
	}
	id, err := strconv.ParseUint(suffix, 10, 63)
	return uint(id), err == nil && id > 0 && DerivedCalendarUID(kind, uint(id)) == uid
}

// Ordinary inserts have disjoint auto-increment IDs and may run together.
// DAV clients can choose a future ID or its filename. Serialize those choices
// and moves with inserts after locking owners, before checking the namespace.
// SQLite already holds its writer lock at this point.
func LockCalendarPublication(tx *gorm.DB, vaultID string) error {
	if tx.Dialector.Name() != "postgres" {
		return nil
	}
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", "bonds:calendar:publication:"+vaultID).Error
}

// LockCalendarPublicationShared lets a batch reserve publication before
// it reschedules an earlier item. PostgreSQL keeps the lock until commit.
func LockCalendarPublicationShared(tx *gorm.DB, vaultID string) error {
	if tx.Dialector.Name() != "postgres" {
		return nil
	}
	return tx.Exec("SELECT pg_advisory_xact_lock_shared(hashtextextended(?, 0))", "bonds:calendar:publication:"+vaultID).Error
}

// CreateCalendarRecord runs inside the caller's transaction. An ordinary
// identity cannot collide with another derived identity. Only a previously
// assigned UID or custom DAV path can displace it. Never rename the incumbent.
func CreateCalendarRecord(tx *gorm.DB, vaultID string, row any) error {
	if err := tx.Create(row).Error; err != nil {
		return err
	}
	var kind string
	var id uint
	switch r := row.(type) {
	case *ContactImportantDate:
		kind, id = "important-date", r.ID
	case *ContactTask:
		kind, id = "task", r.ID
	case *ContactReminder:
		kind, id = "reminder", r.ID
	case *Activity:
		kind, id = "activity", r.ID
	default:
		return errors.New("unsupported calendar record")
	}
	if err := LockCalendarPublicationShared(tx, vaultID); err != nil {
		return err
	}
	uid := DerivedCalendarUID(kind, id)
	conflict := tx.Where("uuid = ?", uid)
	if kind == "important-date" || kind == "task" {
		conflict = conflict.Or("calendar_name = ?", uid+".ics")
	}
	dates := tx.Model(&ContactImportantDate{}).Select("1").Where("contact_id IN (?)", tx.Model(&Contact{}).Select("id").Where("vault_id = ?", vaultID)).Where(conflict)
	tasks := tx.Model(&ContactTask{}).Select("1").Where("vault_id = ?", vaultID).Where(conflict)
	var taken bool
	if err := tx.Raw("SELECT EXISTS (?) OR EXISTS (?)", dates, tasks).Scan(&taken).Error; err != nil || !taken {
		return err
	}
	return tx.Model(row).UpdateColumn("uuid", uuid.NewString()).Error
}
