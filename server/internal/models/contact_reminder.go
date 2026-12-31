package models

import "time"

const (
	ReminderAudienceAllVaultUsers = "all_vault_users"
	ReminderAudienceSelectedUsers = "selected_users"
)

type ContactReminder struct {
	ID                   uint       `json:"id" gorm:"primaryKey;autoIncrement"`
	UUID                 *string    `json:"-" gorm:"type:text;index"` // Only set when the default subscription UID was already taken.
	ContactID            string     `json:"contact_id" gorm:"type:text;not null;index"`
	Label                string     `json:"label" gorm:"not null"`
	Day                  *int       `json:"day"`
	Month                *int       `json:"month"`
	Year                 *int       `json:"year"`
	CalendarType         string     `json:"calendar_type" gorm:"default:'gregorian'"`
	OriginalDay          *int       `json:"original_day"`
	OriginalMonth        *int       `json:"original_month"`
	OriginalYear         *int       `json:"original_year"`
	Type                 string     `json:"type" gorm:"not null"`
	FrequencyNumber      *int       `json:"frequency_number"`
	LastTriggeredAt      *time.Time `json:"last_triggered_at"`
	NumberTimesTriggered int        `json:"number_times_triggered" gorm:"default:0"`
	ImportantDateID      *uint      `json:"important_date_id" gorm:"index"`
	Audience             string     `json:"audience" gorm:"not null;default:'all_vault_users'"`
	CreatedAt            time.Time  `json:"created_at"`
	UpdatedAt            time.Time  `json:"updated_at"`

	// The current yearless date may have been chosen long after creation.
	// Label edits and deliveries must not move the start of a series.
	DateChangedAt *time.Time `json:"-"`

	Contact       Contact                       `json:"contact,omitempty" gorm:"foreignKey:ContactID"`
	SelectedUsers []ContactReminderSelectedUser `json:"selected_users,omitempty" gorm:"foreignKey:ContactReminderID"`
}

type ContactReminderSelectedUser struct {
	ID                uint      `json:"id" gorm:"primaryKey;autoIncrement"`
	ContactReminderID uint      `json:"contact_reminder_id" gorm:"not null;index;uniqueIndex:idx_contact_reminder_selected_user_unique"`
	UserID            string    `json:"user_id" gorm:"type:text;not null;index;uniqueIndex:idx_contact_reminder_selected_user_unique"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

func (ContactReminderSelectedUser) TableName() string {
	return "contact_reminder_selected_users"
}

// ContactReminderStart keeps the personal series start for yearless dates
// and the last consumed day that would otherwise be lost on channel deletion.
type ContactReminderStart struct {
	ID                uint    `gorm:"primaryKey;autoIncrement"`
	ContactReminderID uint    `gorm:"not null;uniqueIndex:idx_reminder_recipient_start"`
	UserID            string  `gorm:"type:text;not null;index;uniqueIndex:idx_reminder_recipient_start"`
	StartDate         string  `gorm:"size:10;not null"`
	LastDeliveredDate *string `gorm:"size:10"`
}

// Only in-flight sends compete for the lease. A late confirmation can
// coexist with a replacement sender without taking over its claim.
// A provider confirmation is consumed atomically with local history.
// It must survive even if the original schedule or reminder disappears.
type ContactReminderDeliveryClaim struct {
	ID                        uint       `gorm:"primaryKey;autoIncrement"`
	ContactReminderID         uint       `gorm:"not null;uniqueIndex:idx_reminder_delivery_claim,where:receipt IS NULL"`
	UserNotificationChannelID uint       `gorm:"not null;uniqueIndex:idx_reminder_delivery_claim,where:receipt IS NULL"`
	HeartbeatAt               time.Time  `gorm:"not null;default:CURRENT_TIMESTAMP;index"`
	UnresponsiveSince         *time.Time `json:"-"`
	Receipt                   *string    `json:"-" gorm:"type:text"`
}

// A delivery can outlive its channel and its notification history. Only
// the claim ID and its parent's lifetime are needed to prevent re-accounting.
type ContactReminderAcceptance struct {
	DeliveryID        uint `gorm:"primaryKey;autoIncrement:false"`
	ContactReminderID uint `gorm:"not null;index"`
}

type ContactReminderScheduled struct {
	ID                        uint      `json:"id" gorm:"primaryKey;autoIncrement"`
	UserNotificationChannelID uint      `json:"user_notification_channel_id" gorm:"not null;index"`
	ContactReminderID         uint      `json:"contact_reminder_id" gorm:"not null;index"`
	ScheduledAt               time.Time `json:"scheduled_at" gorm:"not null"`
	// Local day of this occurrence, retained on delivery. Legacy schedules
	// have no local day until their UTC instant has been reconciled.
	StartDate *string `json:"-" gorm:"size:10"`
	// First due time observed by the scheduler or a preference edit.
	// A later scheduled_at does not cancel an already due occurrence.
	DueSince    *time.Time `json:"-"`
	TriggeredAt *time.Time `json:"triggered_at"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`

	ContactReminder         ContactReminder         `json:"contact_reminder,omitempty" gorm:"foreignKey:ContactReminderID"`
	UserNotificationChannel UserNotificationChannel `json:"user_notification_channel,omitempty" gorm:"foreignKey:UserNotificationChannelID"`
}

func (ContactReminderScheduled) TableName() string {
	return "contact_reminder_scheduled"
}
