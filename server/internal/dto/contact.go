package dto

import "time"

type CreateContactRequest struct {
	FirstName                string     `json:"first_name" validate:"max=255" example:"John"`
	LastName                 string     `json:"last_name" validate:"max=255" example:"Doe"`
	MiddleName               string     `json:"middle_name" validate:"max=255" example:"Michael"`
	Nickname                 string     `json:"nickname" validate:"max=255" example:"Johnny"`
	MaidenName               string     `json:"maiden_name" validate:"max=255" example:"Smith"`
	Prefix                   string     `json:"prefix" validate:"max=255" example:"Mr."`
	Suffix                   string     `json:"suffix" validate:"max=255" example:"Jr."`
	GenderID                 *uint      `json:"gender_id" example:"1"`
	PronounID                *uint      `json:"pronoun_id" example:"1"`
	TemplateID               *uint      `json:"template_id" example:"1"`
	Listed                   *bool      `json:"listed" example:"true"`
	LastTalkedTo             *time.Time `json:"last_talked_to" example:"2026-01-15T10:30:00Z"`
	FirstMetAt               *time.Time `json:"first_met_at" example:"2026-01-15T10:30:00Z"`
	FirstMetDatePrecision    *string    `json:"first_met_date_precision" example:"year"`
	FirstMetYear             *int       `json:"first_met_year" example:"2026"`
	FirstMetMonth            *int       `json:"first_met_month" example:"5"`
	FirstMetDay              *int       `json:"first_met_day" example:"15"`
	FirstMetThroughContactID *string    `json:"first_met_through_contact_id" example:"550e8400-e29b-41d4-a716-446655440000"`
	StayInTouchFrequencyDays *int       `json:"stay_in_touch_frequency_days" example:"30"`
	// NeedsVerification flags a contact as needing later review (e.g. captured quickly
	// or created by an automated agent). When nil, defaults to false.
	NeedsVerification *bool                        `json:"needs_verification" example:"false"`
	ImportantDates    []CreateImportantDateRequest `json:"important_dates"`
}

type PrepareProfileSubmissionRequest struct {
	Kind                 string `json:"kind,omitempty" validate:"omitempty,oneof=profile date reminder del_date del_reminder label"`
	TargetID             uint   `json:"target_id,omitempty"`
	PreviousSubmissionID string `json:"previous_submission_id,omitempty" validate:"omitempty,uuid"`
}

type ProfileSubmissionResponse struct {
	TargetID                uint   `json:"target_id,omitempty"`
	SubmissionID            string `json:"submission_id"`
	PreviousCommitted       bool   `json:"previous_committed"`
	CreatedImportantDateIDs []uint `json:"created_important_date_ids,omitempty"`
}

type UpdateContactRequest struct {
	// Omitted by older clients that replace the whole profile. first_met_at
	// selects the date and its precision together. Reject unknown keys before
	// a partial write can commit the submission and publish a profile update.
	ChangedFields            *[]string                    `json:"changed_fields,omitempty" validate:"omitempty,dive,oneof=first_name last_name middle_name nickname maiden_name prefix suffix gender_id pronoun_id template_id listed last_talked_to first_met_at first_met_through_contact_id stay_in_touch_frequency_days needs_verification"`
	SubmissionID             string                       `json:"submission_id,omitempty" validate:"omitempty,uuid"`
	FirstName                string                       `json:"first_name" validate:"max=255" example:"John"`
	LastName                 string                       `json:"last_name" validate:"max=255" example:"Doe"`
	MiddleName               string                       `json:"middle_name" validate:"max=255" example:"Michael"`
	Nickname                 string                       `json:"nickname" validate:"max=255" example:"Johnny"`
	MaidenName               string                       `json:"maiden_name" validate:"max=255" example:"Smith"`
	Prefix                   string                       `json:"prefix" validate:"max=255" example:"Mr."`
	Suffix                   string                       `json:"suffix" validate:"max=255" example:"Jr."`
	GenderID                 *uint                        `json:"gender_id" example:"1"`
	PronounID                *uint                        `json:"pronoun_id" example:"1"`
	TemplateID               *uint                        `json:"template_id" example:"1"`
	Listed                   *bool                        `json:"listed" example:"true"`
	LastTalkedTo             *time.Time                   `json:"last_talked_to" example:"2026-01-15T10:30:00Z"`
	FirstMetAt               *time.Time                   `json:"first_met_at" example:"2026-01-15T10:30:00Z"`
	FirstMetDatePrecision    *string                      `json:"first_met_date_precision" example:"year"`
	FirstMetYear             *int                         `json:"first_met_year" example:"2026"`
	FirstMetMonth            *int                         `json:"first_met_month" example:"5"`
	FirstMetDay              *int                         `json:"first_met_day" example:"15"`
	FirstMetThroughContactID *string                      `json:"first_met_through_contact_id" example:"550e8400-e29b-41d4-a716-446655440000"`
	StayInTouchFrequencyDays *int                         `json:"stay_in_touch_frequency_days" example:"30"`
	NeedsVerification        *bool                        `json:"needs_verification" example:"false"`
	ImportantDateChanges     *ImportantDateChangesRequest `json:"important_date_changes,omitempty"`
}

type UpdateContactResponse struct {
	ContactResponse
	// IDs follow important_date_changes.create order. Contact detail can
	// include other writers' dates and is sorted independently.
	CreatedImportantDateIDs []uint `json:"created_important_date_ids,omitempty"`
}

type ContactResponse struct {
	ID                       string                  `json:"id" example:"550e8400-e29b-41d4-a716-446655440000"`
	VaultID                  string                  `json:"vault_id" example:"550e8400-e29b-41d4-a716-446655440000"`
	FirstName                string                  `json:"first_name" example:"John"`
	LastName                 string                  `json:"last_name" example:"Doe"`
	MiddleName               string                  `json:"middle_name" example:"Michael"`
	Nickname                 string                  `json:"nickname" example:"Johnny"`
	MaidenName               string                  `json:"maiden_name" example:"Smith"`
	Prefix                   string                  `json:"prefix" example:"Mr."`
	Suffix                   string                  `json:"suffix" example:"Jr."`
	GenderID                 *uint                   `json:"gender_id" example:"1"`
	PronounID                *uint                   `json:"pronoun_id" example:"1"`
	TemplateID               *uint                   `json:"template_id" example:"1"`
	CompanyID                *uint                   `json:"company_id" example:"1"`
	ReligionID               *uint                   `json:"religion_id" example:"1"`
	FileID                   *uint                   `json:"file_id" example:"1"`
	JobPosition              string                  `json:"job_position" example:"Software Engineer"`
	LastTalkedTo             *time.Time              `json:"last_talked_to" example:"2026-01-15T10:30:00Z"`
	FirstMetIsInstant        *bool                   `json:"first_met_is_instant,omitempty"`
	FirstMetAt               *time.Time              `json:"first_met_at" example:"2026-01-15T10:30:00Z"`
	FirstMetDatePrecision    string                  `json:"first_met_date_precision,omitempty" example:"year"`
	FirstMetYear             *int                    `json:"first_met_year,omitempty" example:"2026"`
	FirstMetMonth            *int                    `json:"first_met_month,omitempty" example:"5"`
	FirstMetDay              *int                    `json:"first_met_day,omitempty" example:"15"`
	FirstMetThroughContactID *string                 `json:"first_met_through_contact_id" example:"550e8400-e29b-41d4-a716-446655440000"`
	FirstMetThroughContact   *ContactSearchItem      `json:"first_met_through_contact,omitempty"`
	StayInTouchFrequencyDays *int                    `json:"stay_in_touch_frequency_days" example:"30"`
	StayInTouchTriggerDate   *time.Time              `json:"stay_in_touch_trigger_date" example:"2026-02-14T10:30:00Z"`
	Listed                   bool                    `json:"listed" example:"true"`
	ShowQuickFacts           bool                    `json:"show_quick_facts" example:"false"`
	IsArchived               bool                    `json:"is_archived" example:"false"`
	IsFavorite               bool                    `json:"is_favorite" example:"true"`
	NeedsVerification        bool                    `json:"needs_verification" example:"false"`
	CreatedAt                time.Time               `json:"created_at" example:"2026-01-15T10:30:00Z"`
	UpdatedAt                time.Time               `json:"updated_at" example:"2026-01-15T10:30:00Z"`
	Birthdate                *ImportantDateResponse  `json:"birthdate,omitempty"`
	Age                      *int                    `json:"age,omitempty" example:"35"`
	ImportantDates           []ImportantDateResponse `json:"important_dates,omitempty"`
	Groups                   []ContactGroupBrief     `json:"groups,omitempty"`
}

type ContactListResponse struct {
	Contacts []ContactResponse `json:"contacts"`
}

type AddContactLabelRequest struct {
	LabelID uint `json:"label_id" validate:"required" example:"1"`
}

// AssignContactLabelByNameRequest assigns the vault label with this name,
// creating it with default colors when the vault does not have it yet.
type AssignContactLabelByNameRequest struct {
	Name string `json:"name" validate:"required" example:"Climbing buddies"`
}

// AssignContactLabelByNameResponse reports what the server actually did, so
// the client never has to re-implement slug matching to describe the result.
type AssignContactLabelByNameResponse struct {
	ContactLabelResponse
	// LabelCreated is false when the name resolved to an existing vault label
	// (labels are unique per vault by slug).
	LabelCreated bool `json:"label_created" example:"true"`
	// AlreadyAssigned is true when the contact already had that label.
	AlreadyAssigned bool `json:"already_assigned" example:"false"`
}

type ContactLabelResponse struct {
	ID        uint      `json:"id" example:"1"`
	LabelID   uint      `json:"label_id" example:"1"`
	Name      string    `json:"name" example:"Friend"`
	BgColor   string    `json:"bg_color" example:"#3B82F6"`
	TextColor string    `json:"text_color" example:"#FFFFFF"`
	CreatedAt time.Time `json:"created_at" example:"2026-01-15T10:30:00Z"`
}

type UpdateContactLabelRequest struct {
	ExpectedLabelID *uint `json:"expected_label_id,omitempty" example:"2"`
	LabelID         uint  `json:"label_id" validate:"required" example:"1"`
}

type UpdateContactReligionRequest struct {
	ReligionID *uint `json:"religion_id" example:"1"`
}

type UpdateJobInfoRequest struct {
	CompanyID   *uint  `json:"company_id" example:"1"`
	JobPosition string `json:"job_position" example:"Software Engineer"`
}

type MoveContactRequest struct {
	TargetVaultID string `json:"target_vault_id" validate:"required" example:"550e8400-e29b-41d4-a716-446655440000"`
}

type BulkMoveContactsRequest struct {
	ContactIDs    []string `json:"contact_ids" validate:"required,min=1" example:"[\"550e8400-e29b-41d4-a716-446655440000\"]"`
	TargetVaultID string   `json:"target_vault_id" validate:"required" example:"550e8400-e29b-41d4-a716-446655440000"`
}

type BulkMoveContactsResponse struct {
	MovedCount int               `json:"moved_count" example:"2"`
	Contacts   []ContactResponse `json:"contacts"`
}

type BulkDeleteContactsRequest struct {
	ContactIDs []string `json:"contact_ids" validate:"required,min=1,max=500" example:"[\"550e8400-e29b-41d4-a716-446655440000\"]"`
}

type BulkDeleteContactsResponse struct {
	DeletedCount int `json:"deleted_count" example:"2"`
}

type UpdateContactTemplateRequest struct {
	TemplateID *uint `json:"template_id" example:"1"`
}

type ContactSearchRequest struct {
	SearchTerm string `json:"search_term" validate:"required,min=1" example:"John"`
}

type ContactSearchItem struct {
	ID   string `json:"id" example:"550e8400-e29b-41d4-a716-446655440000"`
	Name string `json:"name" example:"John Doe"`
}

type CatchUpPromptResponse struct {
	ContactID                string    `json:"contact_id" example:"550e8400-e29b-41d4-a716-446655440000"`
	Name                     string    `json:"name" example:"John Doe"`
	FirstName                string    `json:"first_name" example:"John"`
	LastName                 string    `json:"last_name" example:"Doe"`
	LastTalkedTo             time.Time `json:"last_talked_to" example:"2026-01-15T10:30:00Z"`
	StayInTouchFrequencyDays int       `json:"stay_in_touch_frequency_days" example:"30"`
	StayInTouchTriggerDate   time.Time `json:"stay_in_touch_trigger_date" example:"2026-02-14T10:30:00Z"`
	DaysSinceLastContact     int       `json:"days_since_last_contact" example:"45"`
	DaysOverdue              int       `json:"days_overdue" example:"15"`
	PriorityScore            float64   `json:"priority_score" example:"0.5"`
}

type ContactGroupBrief struct {
	ID   uint   `json:"id" example:"1"`
	Name string `json:"name" example:"Family"`
}

type CreateContactJobRequest struct {
	CompanyID   uint   `json:"company_id" validate:"required" example:"1"`
	JobPosition string `json:"job_position" example:"Software Engineer"`
}

type UpdateContactJobRequest struct {
	CompanyID   uint   `json:"company_id" validate:"required" example:"1"`
	JobPosition string `json:"job_position" example:"Software Engineer"`
}

type ContactJobResponse struct {
	ID          uint      `json:"id" example:"1"`
	ContactID   string    `json:"contact_id" example:"550e8400-e29b-41d4-a716-446655440000"`
	CompanyID   uint      `json:"company_id" example:"1"`
	CompanyName string    `json:"company_name" example:"Acme Corporation"`
	JobPosition string    `json:"job_position" example:"Software Engineer"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// MergeContactsRequest keeps the target identity and applies reviewed field choices.
// All contacts must belong to the route vault; confirmation requires a current token.
type MergeContactsRequest struct {
	TargetContactID  string            `json:"target_contact_id" validate:"required,uuid"`
	SourceContactIDs []string          `json:"source_contact_ids" validate:"required,min=1,max=49,dive,required,uuid"`
	ReviewToken      string            `json:"review_token"`
	FieldChoices     map[string]string `json:"field_choices"`
}

// ContactMergePreview is transient; no review data or profile copies are stored.
type ContactMergePreview struct {
	ReviewToken string                  `json:"review_token"`
	Contacts    []ContactMergeCandidate `json:"contacts"`
	Fields      []ContactMergeField     `json:"fields"`
	Effects     map[string]int64        `json:"effects"`
	Blockers    []string                `json:"blockers"`
	Dates       []ImportantDateResponse `json:"dates"`
}
type ContactMergeCandidate struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Listed   bool   `json:"listed"`
	Template string `json:"template"`
}
type ContactMergeField struct {
	Key      string               `json:"key"`
	Options  []ContactMergeOption `json:"options"`
	Conflict bool                 `json:"conflict"`
}
type ContactMergeOption struct {
	ContactID string `json:"contact_id"`
	Value     string `json:"value"`
}
