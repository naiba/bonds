package models

import "time"

type UserNotificationChannel struct {
	ID            uint    `json:"id" gorm:"primaryKey;autoIncrement"`
	UserID        *string `json:"user_id" gorm:"type:text;index"`
	Type          string  `json:"type" gorm:"not null"`
	Label         *string `json:"label"`
	Content       string  `json:"content" gorm:"type:text;not null"`
	PreferredTime *string `json:"preferred_time" gorm:"type:varchar(5)"`
	Active        bool    `json:"active" gorm:"default:false"`
	Fails         int     `json:"fails" gorm:"default:0"`
	// Identifies the failure period started by a manual reset or redirect.
	FailureResetAt *time.Time `json:"-"`
	// A delayed confirmation can correct an automatic pause, never a user pause.
	DisabledByFailures bool       `json:"-" gorm:"default:false"`
	VerifiedAt         *time.Time `json:"verified_at"`
	VerificationToken  *string    `json:"verification_token"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`

	User                 *User                  `json:"user,omitempty" gorm:"foreignKey:UserID"`
	UserNotificationSent []UserNotificationSent `json:"user_notification_sent,omitempty" gorm:"foreignKey:UserNotificationChannelID"`
}

type UserNotificationSent struct {
	ID                        uint `json:"id" gorm:"primaryKey;autoIncrement"`
	UserNotificationChannelID uint `json:"user_notification_channel_id" gorm:"not null;index"`
	// Internal attempt identity survives consumption of the transient claim.
	// Test messages and legacy history have no delivery ID.
	ReminderDeliveryID *uint `json:"-" gorm:"uniqueIndex"`
	// A rejection can be logged after its target changed or a newer send
	// succeeded. Delayed confirmations must exclude it when replaying failures.
	ExcludedFromStreak bool      `json:"-" gorm:"not null;default:false"`
	SentAt             time.Time `json:"sent_at" gorm:"not null"`
	SubjectLine        string    `json:"subject_line" gorm:"not null"`
	Payload            *string   `json:"payload" gorm:"type:text"`
	Error              *string   `json:"error" gorm:"type:text"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`

	NotificationChannel UserNotificationChannel `json:"notification_channel,omitempty" gorm:"foreignKey:UserNotificationChannelID"`
}
