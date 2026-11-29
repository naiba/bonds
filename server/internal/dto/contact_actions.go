package dto

import "time"

type ContactActionRequest struct {
	Label       string `json:"label" validate:"required,max=255" example:"Compose email"`
	URLTemplate string `json:"url_template" validate:"required,max=2048" example:"mailto:{email}?subject=Hello%20{first_name}"`
}

type ContactActionResponse struct {
	ID          uint      `json:"id" example:"1"`
	Label       string    `json:"label" example:"Compose email"`
	URLTemplate string    `json:"url_template" example:"mailto:{email}"`
	CreatedAt   time.Time `json:"created_at" example:"2026-01-15T10:30:00Z"`
	UpdatedAt   time.Time `json:"updated_at" example:"2026-01-15T10:30:00Z"`
}

// ContactActionLinkResponse is a contact action expanded for one contact.
type ContactActionLinkResponse struct {
	ID    uint   `json:"id" example:"1"`
	Label string `json:"label" example:"Compose email"`
	URL   string `json:"url" example:"mailto:jane%40example.com"`
}
