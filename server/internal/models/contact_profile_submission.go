package models

import "time"

// A reservation is usable only by the opening that received its random ID.
// A nil digest is pending, an empty digest is cancelled. A committed digest
// and its ordered date IDs are saved in the profile transaction.
type ContactProfileSubmission struct {
	ID                      string    `gorm:"primaryKey;size:36"`
	ContactID               string    `gorm:"type:text;not null;index;index:idx_contact_edit_sequence,priority:1"`
	UserID                  string    `gorm:"type:text;not null"`
	VaultID                 string    `gorm:"type:text;not null"`
	ExpiresAt               time.Time `gorm:"not null;index"`
	Kind                    string    `gorm:"size:12;not null;default:profile"`
	TargetID                uint
	CreatedID               uint
	Sequence                int64   `gorm:"not null;default:0;index:idx_contact_edit_sequence,priority:2"`
	RequestDigest           *string `gorm:"size:64"`
	CreatedImportantDateIDs []uint  `gorm:"serializer:json"`
	Contact                 Contact `gorm:"constraint:OnDelete:CASCADE"`
}

// Only the newest accepted write to a resource matters to older reservations.
// Its lifetime ends with the reservations it protects.
type ContactEditOrder struct {
	ContactID string `gorm:"primaryKey;type:text"`
	Resource  string `gorm:"primaryKey;size:48"`
	Sequence  int64
	ExpiresAt time.Time `gorm:"not null;index"`
	Contact   Contact   `gorm:"constraint:OnDelete:CASCADE"`
}
