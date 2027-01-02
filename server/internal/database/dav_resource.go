package database

import (
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

// Fill both ownership sources in bounded transactions. Compare the original
// URI so that a concurrent move wins, and leave revision timestamps alone.
func backfillDavFilenames(db *gorm.DB) error {
	if err := indexDavFilenames[uint](db, "contact_subscription_states"); err != nil {
		return err
	}
	return indexDavFilenames[string](db, "contacts")
}

func indexDavFilenames[ID uint | string](db *gorm.DB, table string) error {
	var paths []struct {
		ID         ID
		DistantURI string
	}
	return db.Table(table).Select("id", "distant_uri").Where("dav_filename_key = 0 AND distant_uri IS NOT NULL").
		FindInBatches(&paths, 200, func(batch *gorm.DB, _ int) error {
			return batch.Transaction(func(tx *gorm.DB) error {
				for _, row := range paths {
					if err := tx.Table(table).Where("id = ? AND dav_filename_key = 0 AND distant_uri = ?", row.ID, row.DistantURI).UpdateColumn("dav_filename_key", models.DavFilenameKey(row.DistantURI)).Error; err != nil {
						return err
					}
				}
				return nil
			})
		}).Error
}
