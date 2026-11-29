package dav

import (
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

// presenceSync builds a configuration made only of "field is filled" conditions.
func presenceSync(match string, fields ...string) *models.CardDAVMemberSync {
	sync := &models.CardDAVMemberSync{Match: match}
	for _, field := range fields {
		sync.Conditions = append(sync.Conditions, models.CardDAVSyncCondition{Type: models.CardDAVConditionFieldFilled, Field: field})
	}
	return sync
}

// setMembersPresenceFilter gives every member of the vault the same presence
// filter, which is what an upgraded vault-level filter becomes. No fields
// clears the configuration.
func setMembersPresenceFilter(db *gorm.DB, vaultID, match string, fields []string) error {
	var sync *models.CardDAVMemberSync
	if len(fields) > 0 {
		sync = presenceSync(match, fields...)
	}
	return db.Model(&models.UserVault{}).Where("vault_id = ?", vaultID).Select("CardDAVSync").Updates(&models.UserVault{CardDAVSync: sync}).Error
}

func hasLabelConditions(labelID uint) []models.CardDAVSyncCondition {
	return []models.CardDAVSyncCondition{{Type: models.CardDAVConditionHasLabel, LabelID: &labelID}}
}
