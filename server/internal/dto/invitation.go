package dto

import "time"

type CreateInvitationRequest struct {
	Email string `json:"email" validate:"required" example:"user@example.com"`
	// Deprecated: accepted for older clients, but account invitations do not
	// grant vault permissions. Only Vault invitations apply this field.
	Permission int `json:"permission" validate:"omitempty,oneof=100 200 300" example:"300"`
}

type CreateVaultInvitationRequest struct {
	Email      string `json:"email" validate:"required,email" example:"user@example.com"`
	Permission int    `json:"permission" validate:"required,oneof=100 200 300" example:"300"`
}

type AcceptExistingInvitationRequest struct {
	Token string `json:"token" validate:"required"`
}

type AcceptInvitationRequest struct {
	Token     string `json:"token" validate:"required" example:"550e8400-e29b-41d4-a716-446655440000"`
	FirstName string `json:"first_name" validate:"required" example:"John"`
	LastName  string `json:"last_name" example:"Doe"`
	Password  string `json:"password" validate:"required" example:"secureP@ss123"`
}

type InvitationResponse struct {
	ID         uint       `json:"id" example:"1"`
	Email      string     `json:"email" example:"user@example.com"`
	VaultID    *string    `json:"vault_id,omitempty"`
	Permission int        `json:"permission" example:"100"`
	ExpiresAt  time.Time  `json:"expires_at" example:"2026-01-15T10:30:00Z"`
	AcceptedAt *time.Time `json:"accepted_at" example:"2026-01-15T10:30:00Z"`
	CreatedAt  time.Time  `json:"created_at" example:"2026-01-15T10:30:00Z"`
	// InviteLink is only returned to the inviting manager/administrator when the
	// email was not delivered or after an explicit copy, and never while the
	// instance requires email verification.
	InviteLink string `json:"invite_link,omitempty" example:"https://bonds.example.com/accept-invite?token=550e8400-e29b-41d4-a716-446655440000"`
	// EmailSent is only set on creation and reports whether delivery succeeded.
	EmailSent *bool `json:"email_sent,omitempty" example:"false"`
	// CanCopyLink reports whether the inviter may copy the link of this pending
	// invitation (false while email verification is required).
	CanCopyLink bool `json:"can_copy_link" example:"true"`
}
