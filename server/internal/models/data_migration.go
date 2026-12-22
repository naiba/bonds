package models

import "time"

// DataMigration records a migration milestone. CreatedAt lets a resumed
// conversion use the same time boundary across restarts and replicas.
type DataMigration struct {
	Name      string `gorm:"primaryKey;type:text"`
	CreatedAt time.Time
}
