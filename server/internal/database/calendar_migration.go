package database

import (
	"strings"

	"github.com/google/uuid"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Run only after all four calendar tables have their current columns. This
// includes activities copied from the old timeline schema before AutoMigrate.
func migrateLegacyCalendarRecords(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		start := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&models.DataMigration{Name: "calendar_publication_and_reminders"})
		if start.Error != nil || start.RowsAffected == 0 {
			return start.Error
		}

		// Deleting the last reminder used to leave the switch on. A missing
		// schedule alone is different: the scheduler can repair a live link.
		linked := tx.Model(&models.ContactReminder{}).Select("1").
			Where("important_date_id = contact_important_dates.id AND contact_id = contact_important_dates.contact_id")
		if err := tx.Model(&models.ContactImportantDate{}).Where("remind_me = ? AND NOT EXISTS (?)", true, linked).
			UpdateColumn("remind_me", false).Error; err != nil {
			return err
		}

		// Only a client-supplied UID or filename can shadow a derived value.
		// Walk those claims in batches, then address the displaced row by PK.
		dates := tx.Model(&models.ContactImportantDate{}).
			Select("contact_important_dates.id, contacts.vault_id, contact_important_dates.uuid, contact_important_dates.calendar_name").
			Joins("JOIN contacts ON contacts.id = contact_important_dates.contact_id AND contacts.deleted_at IS NULL").
			Where("contact_important_dates.uuid LIKE ? OR calendar_name LIKE ?", "bonds-%", "bonds-%.ics")
		if err := resolveLegacyCalendarClaims(tx, dates, "important-date"); err != nil {
			return err
		}
		tasks := tx.Model(&models.ContactTask{}).Select("id, vault_id, uuid, calendar_name").
			Where("uuid LIKE ? OR calendar_name LIKE ?", "bonds-%", "bonds-%.ics")
		return resolveLegacyCalendarClaims(tx, tasks, "task")
	})
}

func resolveLegacyCalendarClaims(tx, claims *gorm.DB, ownerKind string) error {
	var batch []struct {
		ID                          uint
		VaultID, UUID, CalendarName string
	}
	return claims.FindInBatches(&batch, 256, func(_ *gorm.DB, _ int) error {
		for _, claim := range batch {
			if claim.UUID != models.DerivedCalendarUID(ownerKind, claim.ID) {
				if err := displaceLegacyCalendarDefault(tx, claim.VaultID, claim.UUID, false); err != nil {
					return err
				}
			}
			if uid, ok := strings.CutSuffix(claim.CalendarName, ".ics"); ok {
				if err := displaceLegacyCalendarDefault(tx, claim.VaultID, uid, true); err != nil {
					return err
				}
			}
		}
		return nil
	}).Error
}

func displaceLegacyCalendarDefault(tx *gorm.DB, vaultID, uid string, filename bool) error {
	for _, kind := range []string{"important-date", "task", "reminder", "activity"} {
		id, ok := models.DerivedCalendarID(kind, uid)
		if !ok {
			continue
		}
		owners := tx.Model(&models.Contact{}).Select("id").Where("vault_id = ?", vaultID)
		target := tx.Where("id = ? AND (uuid IS NULL OR uuid = '')", id)
		switch kind {
		case "important-date":
			target = target.Model(&models.ContactImportantDate{}).Where("contact_id IN (?)", owners)
		case "task":
			target = target.Model(&models.ContactTask{}).Where("vault_id = ?", vaultID)
		case "reminder":
			if filename {
				return nil
			}
			target = target.Model(&models.ContactReminder{}).Where("contact_id IN (?)", owners)
		case "activity":
			if filename {
				return nil
			}
			target = target.Model(&models.Activity{}).Where("vault_id = ?", vaultID)
		}
		if filename {
			// A free feed UID may already be published. Change only the path.
			return target.Where("calendar_name IS NULL").UpdateColumn("calendar_name", uuid.NewString()+".ics").Error
		}
		return target.UpdateColumn("uuid", uuid.NewString()).Error
	}
	return nil
}
