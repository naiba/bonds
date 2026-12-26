package models

import "time"

// A reservation is usable only by the opening that received its random ID.
// A nil digest is pending, an empty digest is cancelled. A committed digest
// and its ordered date IDs are saved in the profile transaction.
type ContactProfileSubmission struct {
	ID                      string    `gorm:"primaryKey;size:36"`
	ContactID               string    `gorm:"type:text;not null;index"`
	UserID                  string    `gorm:"type:text;not null"`
	VaultID                 string    `gorm:"type:text;not null"`
	ExpiresAt               time.Time `gorm:"not null;index"`
	RequestDigest           *string   `gorm:"size:64"`
	CreatedImportantDateIDs []uint    `gorm:"serializer:json"`
	Contact                 Contact   `gorm:"constraint:OnDelete:CASCADE"`
}
