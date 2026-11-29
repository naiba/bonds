package database

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

// legacyVaultCardDAVFilter is the vault-level presence filter stored in
// vaults.card_dav_filter (GORM name of Vault.CardDAVFilter) before CardDAV filters became per member.
type legacyVaultCardDAVFilter struct {
	Match  string   `json:"match"`
	Fields []string `json:"fields"`
}

// migrateVaultCardDAVFiltersToMembers copies each vault-level CardDAV filter
// into the sync configuration of every current member so upgraded devices keep
// syncing the same contacts, then removes the vault column. Members that
// already have their own configuration keep it. Copy and clear share one
// transaction, and the column is dropped only afterwards, so an interrupted run
// can be repeated: a cleared filter is never copied again.
func migrateVaultCardDAVFiltersToMembers(db *gorm.DB) error {
	if !hasColumn(db, "vaults", "card_dav_filter") {
		return nil
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		var rows []struct {
			ID            string
			CardDAVFilter *string
		}
		if err := tx.Raw("SELECT id, card_dav_filter FROM vaults WHERE card_dav_filter IS NOT NULL").Scan(&rows).Error; err != nil {
			return fmt.Errorf("read vault CardDAV filters: %w", err)
		}
		for _, row := range rows {
			raw := strings.TrimSpace(*row.CardDAVFilter)
			if raw == "" || raw == "null" {
				continue
			}
			var filter legacyVaultCardDAVFilter
			if err := json.Unmarshal([]byte(raw), &filter); err != nil {
				return fmt.Errorf("parse CardDAV filter of vault %s: %w", row.ID, err)
			}
			if len(filter.Fields) == 0 {
				continue
			}
			// Copy the combinator unchanged: an invalid one matched nothing
			// before and still matches nothing after the upgrade.
			sync := &models.CardDAVMemberSync{Match: filter.Match}
			for _, field := range filter.Fields {
				sync.Conditions = append(sync.Conditions, models.CardDAVSyncCondition{Type: models.CardDAVConditionFieldFilled, Field: field})
			}
			if err := tx.Model(&models.UserVault{}).
				Where("vault_id = ? AND card_dav_sync IS NULL", row.ID).
				Select("CardDAVSync").
				Updates(&models.UserVault{CardDAVSync: sync}).Error; err != nil {
				return fmt.Errorf("copy CardDAV filter of vault %s to members: %w", row.ID, err)
			}
		}
		return tx.Exec("UPDATE vaults SET card_dav_filter = NULL").Error
	})
	if err != nil {
		return err
	}
	if err := db.Exec("ALTER TABLE " + quoteIdentifier("vaults") + " DROP COLUMN " + quoteIdentifier("card_dav_filter")).Error; err != nil {
		return fmt.Errorf("drop vault CardDAV filter column: %w", err)
	}
	return nil
}
