package services

import (
	"time"

	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func createContactPostAssociations(tx *gorm.DB, postID uint, contactIDs []string) error {
	if len(contactIDs) == 0 {
		return nil
	}
	rows := make([]models.ContactPost, 0, len(contactIDs))
	for _, contactID := range contactIDs {
		rows = append(rows, models.ContactPost{PostID: postID, ContactID: contactID})
	}
	return tx.Create(&rows).Error
}

// Posts and activities already hold the participant locks. Advancing
// last contact must also move the prompt and order the accepted edit.
func advanceContactsLastTalkedTo(tx *gorm.DB, vaultID string, contactIDs []string, when time.Time, markUpdated bool) error {
	if len(contactIDs) == 0 {
		return nil
	}
	var contacts []models.Contact
	if err := tx.Where("vault_id = ? AND id IN ?", vaultID, contactIDs).Find(&contacts).Error; err != nil {
		return err
	}
	for _, c := range contacts {
		// Compare instants once under the participant lock. SQLite orders
		// timestamp text by wall time, which reverses some offset changes.
		if c.LastTalkedTo != nil && !c.LastTalkedTo.Before(when) {
			continue
		}
		values := map[string]any{"last_talked_to": when, "stay_in_touch_trigger_date": calculateStayInTouchTriggerDate(&when, c.StayInTouchFrequencyDays)}
		// Preserve the historical fallback for contacts without a
		// revision, without advertising a post as a local card change.
		if markUpdated && c.LastUpdatedAt == nil {
			values["last_updated_at"] = c.CreatedAt
		}
		result := tx.Model(&models.Contact{}).Where("id = ? AND vault_id = ?", c.ID, vaultID).Updates(values)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 1 {
			if err := orderContactEdit(tx, c.ID, nil, []string{profileResource("last_talked_to")}); err != nil {
				return err
			}
		}
	}
	return nil
}
