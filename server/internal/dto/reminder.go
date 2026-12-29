package dto

import "time"

type CreateReminderRequest struct {
	SubmissionID     string   `json:"submission_id,omitempty" validate:"omitempty,uuid"`
	SubmissionUserID string   `json:"-"`
	Label            string   `json:"label" validate:"required" example:"Call Mom"`
	Day              *int     `json:"day" example:"15"`
	Month            *int     `json:"month" example:"6"`
	Year             *int     `json:"year" example:"1990"`
	CalendarType     string   `json:"calendar_type" example:"gregorian"`
	OriginalDay      *int     `json:"original_day" example:"15"`
	OriginalMonth    *int     `json:"original_month" example:"6"`
	OriginalYear     *int     `json:"original_year" example:"1990"`
	Type             string   `json:"type" validate:"required" example:"one_time"`
	FrequencyNumber  *int     `json:"frequency_number" example:"1"`
	Audience         string   `json:"audience" example:"all_vault_users"`
	SelectedUserIDs  []string `json:"selected_user_ids"`
}

type UpdateReminderRequest struct {
	// audience selects both the audience mode and selected_user_ids.
	ChangedFields    *[]string `json:"changed_fields,omitempty" validate:"omitempty,dive,oneof=date label type audience"`
	SubmissionID     string    `json:"submission_id,omitempty" validate:"omitempty,uuid"`
	SubmissionUserID string    `json:"-"`
	Label            string    `json:"label" validate:"required" example:"Call Mom"`
	Day              *int      `json:"day" example:"15"`
	Month            *int      `json:"month" example:"6"`
	Year             *int      `json:"year" example:"1990"`
	CalendarType     string    `json:"calendar_type" example:"gregorian"`
	OriginalDay      *int      `json:"original_day" example:"15"`
	OriginalMonth    *int      `json:"original_month" example:"6"`
	OriginalYear     *int      `json:"original_year" example:"1990"`
	Type             string    `json:"type" validate:"required" example:"one_time"`
	FrequencyNumber  *int      `json:"frequency_number" example:"1"`
	Audience         *string   `json:"audience" example:"all_vault_users"`
	SelectedUserIDs  *[]string `json:"selected_user_ids"`
}

type ReminderResponse struct {
	ID                   uint       `json:"id" example:"1"`
	ContactID            string     `json:"contact_id" example:"550e8400-e29b-41d4-a716-446655440000"`
	Label                string     `json:"label" example:"Call Mom"`
	Day                  *int       `json:"day" example:"15"`
	Month                *int       `json:"month" example:"6"`
	Year                 *int       `json:"year" example:"1990"`
	CalendarType         string     `json:"calendar_type" example:"gregorian"`
	OriginalDay          *int       `json:"original_day" example:"15"`
	OriginalMonth        *int       `json:"original_month" example:"6"`
	OriginalYear         *int       `json:"original_year" example:"1990"`
	Type                 string     `json:"type" example:"one_time"`
	FrequencyNumber      *int       `json:"frequency_number" example:"1"`
	LastTriggeredAt      *time.Time `json:"last_triggered_at" example:"2026-01-15T10:30:00Z"`
	NumberTimesTriggered int        `json:"number_times_triggered" example:"3"`
	Audience             string     `json:"audience" example:"all_vault_users"`
	SelectedUserIDs      []string   `json:"selected_user_ids"`
	CreatedAt            time.Time  `json:"created_at" example:"2026-01-15T10:30:00Z"`
	UpdatedAt            time.Time  `json:"updated_at" example:"2026-01-15T10:30:00Z"`
}
