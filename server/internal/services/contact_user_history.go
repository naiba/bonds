package services

import (
	"errors"

	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func lockContactHistoryOwner(tx *gorm.DB, contactID, vaultID string) error {
	var contact models.Contact
	err := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).Select("id").Where("id = ? AND vault_id = ?", contactID, vaultID).First(&contact).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrContactNotFound
	}
	return err
}

func recordContactView(db *gorm.DB, contactID, userID, vaultID string) (bool, error) {
	favorite := false
	err := db.Transaction(func(tx *gorm.DB) error {
		// PostgreSQL needs the same parent lock order as a merge. SQLite
		// ignores FOR UPDATE and a read snapshot cannot be upgraded after
		// another view commits. Make the increment its first statement.
		if tx.Dialector.Name() != "sqlite" {
			if err := lockContactHistoryOwner(tx, contactID, vaultID); err != nil {
				return err
			}
		}
		// Match First below even for legacy duplicate histories.
		first := tx.Model(&models.ContactVaultUser{}).Select("id").
			Where("contact_id = ? AND user_id = ?", contactID, userID).Order("id").Limit(1)
		liveOwner := tx.Model(&models.Contact{}).Select("1").Where("id = ? AND vault_id = ?", contactID, vaultID)
		view := tx.Model(&models.ContactVaultUser{}).Where("id = (?) AND EXISTS (?)", first, liveOwner).
			Update("number_of_views", gorm.Expr("number_of_views + 1"))
		if view.Error != nil {
			return view.Error
		}
		if view.RowsAffected == 0 {
			// A missing history is allowed, a moved or merged owner is not.
			return lockContactHistoryOwner(tx, contactID, vaultID)
		}
		var history models.ContactVaultUser
		err := tx.Where("contact_id = ? AND user_id = ?", contactID, userID).First(&history).Error
		favorite = history.IsFavorite
		return err
	})
	return favorite, err
}
