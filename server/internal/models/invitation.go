package models

import "time"

type Invitation struct {
	ID        uint   `json:"id" gorm:"primaryKey;autoIncrement"`
	AccountID string `json:"account_id" gorm:"type:text;not null;index"`
	// A nil VaultID is an account invitation. Existing invitations remain
	// account invitations after upgrading from older versions.
	VaultID    *string    `json:"vault_id" gorm:"type:text;index"`
	Email      string     `json:"email" gorm:"type:text;not null"`
	Token      string     `json:"token" gorm:"type:text;uniqueIndex;not null"`
	Permission int        `json:"permission" gorm:"not null;default:300"`
	ExpiresAt  time.Time  `json:"expires_at" gorm:"not null"`
	AcceptedAt *time.Time `json:"accepted_at"`
	// LinkDisclosedAt is set when the accept link was shown to the inviter
	// because the email could not be delivered. Accepting such a link proves
	// nothing about who owns Email. Older rows stay nil: their links were
	// never shown to anyone but the mailbox.
	LinkDisclosedAt *time.Time `json:"-"`
	CreatedBy       string     `json:"created_by" gorm:"type:text;not null"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}
