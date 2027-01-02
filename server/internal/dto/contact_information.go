package dto

import "time"

type CreateContactInformationRequest struct {
	// Contact information type id (email, phone, social...). MCP agents get valid ids from list_contact_options.
	TypeID uint   `json:"type_id" validate:"required" example:"1"`
	Data   string `json:"data" validate:"required" example:"+1-555-0123"`
	Kind   string `json:"kind" example:"personal"`
	Pref   *bool  `json:"pref" example:"true"`
}

type ContactInformationByIdentityMatch struct {
	ContactID          string                     `json:"contact_id" example:"550e8400-e29b-41d4-a716-446655440000"`
	ContactFirstName   string                     `json:"contact_first_name" example:"John"`
	ContactMiddleName  string                     `json:"contact_middle_name,omitempty"`
	ContactPrefix      string                     `json:"contact_prefix,omitempty"`
	ContactSuffix      string                     `json:"contact_suffix,omitempty"`
	ContactNickname    string                     `json:"contact_nickname,omitempty"`
	ContactMaidenName  string                     `json:"contact_maiden_name,omitempty"`
	ContactLastName    string                     `json:"contact_last_name" example:"Doe"`
	ContactInformation ContactInformationResponse `json:"contact_information"`
}

type UpdateContactInformationRequest struct {
	// Contact information type id (email, phone, social...). MCP agents get valid ids from list_contact_options.
	TypeID uint   `json:"type_id" validate:"required" example:"1"`
	Data   string `json:"data" validate:"required" example:"+1-555-0123"`
	Kind   string `json:"kind" example:"personal"`
	Pref   *bool  `json:"pref" example:"true"`
}

type ContactInformationResponse struct {
	ID        uint      `json:"id" example:"1"`
	ContactID string    `json:"contact_id" example:"550e8400-e29b-41d4-a716-446655440000"`
	TypeID    uint      `json:"type_id" example:"1"`
	Data      string    `json:"data" example:"+1-555-0123"`
	Kind      string    `json:"kind" example:"personal"`
	Pref      bool      `json:"pref" example:"true"`
	CreatedAt time.Time `json:"created_at" example:"2026-01-15T10:30:00Z"`
	UpdatedAt time.Time `json:"updated_at" example:"2026-01-15T10:30:00Z"`
}
