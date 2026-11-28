package models

import "time"

// ContactAction is an account-scoped link template shown on every contact
// page of the account (issue #307). The template is expanded per contact into
// a URL that the user's browser opens, so custom schemes such as
// myapp://compose?to={email} are handed to an application on the user's own
// device. Bonds never executes anything on the server for these actions.
type ContactAction struct {
	ID          uint      `json:"id" gorm:"primaryKey;autoIncrement"`
	AccountID   string    `json:"account_id" gorm:"type:text;not null;index"`
	Label       string    `json:"label" gorm:"type:text;not null"`
	URLTemplate string    `json:"url_template" gorm:"type:text;not null"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`

	Account Account `json:"account,omitempty" gorm:"foreignKey:AccountID"`
}
