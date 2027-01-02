package services

import (
	"errors"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// updateContactRecord rejects edits loaded before a merge or move. Save would
// restore stale ownership (or upsert a deleted pivot); update only editable fields
// while the record still belongs to the live contact in the requested vault.
func updateContactRecord(db *gorm.DB, record any, contactID, vaultID string, notFound error, columns ...string) error {
	liveContact := db.Session(&gorm.Session{NewDB: true}).Model(&models.Contact{}).Select("1").Where("id = ? AND vault_id = ?", contactID, vaultID)
	result := db.Model(record).Where("contact_id = ? AND EXISTS (?)", contactID, liveContact).
		Select(append(columns, "updated_at")).Omit(clause.Associations).Updates(record)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return notFound
	}
	return nil
}

// A profile edit must never recreate a source soft-deleted by a concurrent merge.
// Limit writes to the requested fields so an unrelated edit cannot undo fields
// adopted by the surviving contact either.
func updateContactProfile(db *gorm.DB, contact *models.Contact, vaultID string, columns ...string) error {
	result := db.Model(contact).Where("vault_id = ?", vaultID).
		Select(append(columns, "updated_at")).Omit(clause.Associations).Updates(contact)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrContactNotFound
	}
	return nil
}

// Mark local changes to fields projected by CardDAV under the contact lock.
// Subscription pulls must not mark their own imported data as a local edit.
func markLocalVCardChanged(tx *gorm.DB, contactID, vaultID string) error {
	now := tx.NowFunc()
	contact := models.Contact{ID: contactID, LastUpdatedAt: &now}
	return updateContactProfile(tx, &contact, vaultID, "last_updated_at")
}

func changeContactProfile(db *gorm.DB, contactID, vaultID, userID string, change func(*gorm.DB, *models.Contact) error, columns ...string) (*dto.ContactResponse, error) {
	contact, err := commitContactProfileChange(db, contactID, vaultID, change, columns...)
	if err != nil {
		return nil, err
	}
	return contactProfileResponse(db, contact, vaultID, userID)
}

// Dedicated profile actions compete with delayed mixed profile/date edits.
// Read and register the actual change while holding the same parent lock.
func commitContactProfileChange(db *gorm.DB, contactID, vaultID string, change func(*gorm.DB, *models.Contact) error, columns ...string) (*models.Contact, error) {
	var contact models.Contact
	if err := CalendarWriteTransaction(db, func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).Where("id = ? AND vault_id = ?", contactID, vaultID).First(&contact).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrContactNotFound
			}
			return err
		}
		before := contact
		if err := change(tx, &contact); err != nil {
			return err
		}
		if err := OrderContactProfileChanges(tx, &before, &contact); err != nil {
			return err
		}
		return updateContactProfile(tx, &contact, vaultID, columns...)
	}); err != nil {
		return nil, err
	}
	return &contact, nil
}

func contactProfileResponse(db *gorm.DB, contact *models.Contact, vaultID, userID string) (*dto.ContactResponse, error) {
	if err := reloadContactWithSameVaultFirstMetThrough(db, contact, vaultID); err != nil {
		return nil, err
	}
	formatter, err := newContactNameFormatter(db, userID)
	if err != nil {
		return nil, err
	}
	resp, err := toContactResponse(contact, false, formatter)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// The caller locks and rechecks the reference owners. Only rows actually
// redirected or cleared can invalidate a pending edit of their introducer.
func updateIntroducers(tx, selection *gorm.DB, target *string) error {
	var changed []models.Contact
	if err := selection.Model(&changed).Clauses(clause.Returning{Columns: []clause.Column{{Name: "id"}}}).Update("first_met_through_contact_id", target).Error; err != nil {
		return err
	}
	for _, owner := range changed {
		if err := orderContactEdit(tx, owner.ID, nil, []string{profileResource("first_met_through_contact_id")}); err != nil {
			return err
		}
	}
	return nil
}
