package models

import "time"

type UserVault struct {
	ID         uint   `json:"id" gorm:"primaryKey;autoIncrement"`
	VaultID    string `json:"vault_id" gorm:"type:text;not null;index"`
	UserID     string `json:"user_id" gorm:"type:text;not null;index"`
	Permission int    `json:"permission" gorm:"not null"`
	// CardDAVSync narrows this member's own CardDAV address book for the vault.
	// Nil keeps the whole vault (after the vault presence filter) with all fields.
	CardDAVSync *CardDAVMemberSync `json:"carddav_sync" gorm:"serializer:json;type:text"`
	CreatedAt   time.Time          `json:"created_at"`
	UpdatedAt   time.Time          `json:"updated_at"`
}

// CardDAVMemberSync stores one member's CardDAV choices, never contact data.
type CardDAVMemberSync struct {
	// LabelID limits the member's address book to contacts carrying this vault label.
	LabelID *uint `json:"label_id"`
	// SyncFields lists the vCard field groups exposed to the member's devices;
	// empty means every field. Names (N/FN) and identifiers are always exposed.
	SyncFields []string `json:"sync_fields"`
}

func (UserVault) TableName() string {
	return "user_vault"
}

type ContactVaultUser struct {
	ID              uint       `json:"id" gorm:"primaryKey;autoIncrement"`
	ContactID       string     `json:"contact_id" gorm:"type:text;not null;index"`
	VaultID         string     `json:"vault_id" gorm:"type:text;not null;index"`
	UserID          string     `json:"user_id" gorm:"type:text;not null;index"`
	NumberOfViews   int        `json:"number_of_views" gorm:"not null"`
	IsFavorite      bool       `json:"is_favorite" gorm:"default:false"`
	LastConsultedAt *time.Time `json:"last_consulted_at"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

func (ContactVaultUser) TableName() string {
	return "contact_vault_user"
}

const (
	PermissionManager = 100
	PermissionEditor  = 200
	PermissionViewer  = 300
)
