package models

import "time"

const ReminderLocalDaysStarted = "reminder_local_days_started"

// DataMigration records a migration milestone. CreatedAt lets a resumed
// conversion use the same time boundary across restarts and replicas.
type DataMigration struct {
	Name      string `gorm:"primaryKey;type:text"`
	CreatedAt time.Time
}
