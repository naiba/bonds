package dto

import "time"

type AdminUserResponse struct {
	ID                      string    `json:"id" example:"550e8400-e29b-41d4-a716-446655440000"`
	AccountID               string    `json:"account_id" example:"550e8400-e29b-41d4-a716-446655440000"`
	FirstName               string    `json:"first_name" example:"John"`
	LastName                string    `json:"last_name" example:"Doe"`
	Email                   string    `json:"email" example:"user@example.com"`
	IsAccountAdministrator  bool      `json:"is_account_administrator" example:"true"`
	IsInstanceAdministrator bool      `json:"is_instance_administrator" example:"false"`
	Disabled                bool      `json:"disabled" example:"false"`
	StorageLimitInMB        int       `json:"storage_limit_in_mb" example:"0"`
	CreatedAt               time.Time `json:"created_at" example:"2026-01-15T10:30:00Z"`
}

type AdminCreateUserResponse struct {
	AdminUserResponse
	EmailSent bool `json:"email_sent" example:"false"`
	// PasswordSetupLink is returned once, only when the email could not be sent.
	PasswordSetupLink string `json:"password_setup_link,omitempty" example:"https://bonds.example.com/set-password?token=abc"`
}

type AdminToggleUserRequest struct {
	Disabled *bool `json:"disabled" example:"true"`
}

type AdminCreateUserRequest struct {
	Email     string `json:"email" validate:"required,email"`
	FirstName string `json:"first_name" validate:"required"`
	LastName  string `json:"last_name"`
}

type AdminUpdateIdentityRequest struct {
	FirstName string `json:"first_name" validate:"required"`
	LastName  string `json:"last_name"`
}

type AdminRequestEmailChange struct {
	Email string `json:"email" validate:"required,email"`
}

type AuditEventResponse struct {
	ID          uint      `json:"id"`
	ActorUserID *string   `json:"actor_user_id,omitempty"`
	AccountID   *string   `json:"account_id,omitempty"`
	VaultID     *string   `json:"vault_id,omitempty"`
	Method      string    `json:"method"`
	Route       string    `json:"route"`
	Status      int       `json:"status"`
	RequestID   string    `json:"request_id"`
	CreatedAt   time.Time `json:"created_at"`
}

type AdminSetAdminRequest struct {
	IsInstanceAdministrator bool `json:"is_instance_administrator" example:"true"`
}

type AdminSetStorageLimitRequest struct {
	StorageLimitInMB int `json:"storage_limit_in_mb" example:"1024"`
}

type SystemSettingItem struct {
	Key   string `json:"key" example:"oauth.github.key"`
	Value string `json:"value" example:"my-client-id"`
}

type SystemSettingsResponse struct {
	Settings []SystemSettingItem `json:"settings"`
}

type UpdateSystemSettingsRequest struct {
	Settings []SystemSettingItem `json:"settings" validate:"required"`
}

// OAuthProviderInfo pairs an OAuth provider's URL slug with its display label.
type OAuthProviderInfo struct {
	Name        string `json:"name" example:"nextcloud-sso"`
	DisplayName string `json:"display_name" example:"Nextcloud SSO"`
}

type InstanceInfoResponse struct {
	Version                  string              `json:"version" example:"v0.1.5"`
	UpdateAvailable          bool                `json:"update_available" example:"true"`
	LatestVersion            string              `json:"latest_version,omitempty" example:"v0.2.0"`
	LatestVersionURL         string              `json:"latest_version_url,omitempty" example:"https://github.com/naiba/bonds/releases/tag/v0.2.0"`
	RegistrationEnabled      bool                `json:"registration_enabled" example:"true"`
	PasswordAuthEnabled      bool                `json:"password_auth_enabled" example:"true"`
	RequireEmailVerification bool                `json:"require_email_verification" example:"false"`
	OAuthProviders           []string            `json:"oauth_providers" example:"github,google"`
	OAuthProviderDetails     []OAuthProviderInfo `json:"oauth_provider_details"`
	WebAuthnEnabled          bool                `json:"webauthn_enabled" example:"true"`
	AppName                  string              `json:"app_name" example:"Bonds"`
}

type RebuildSearchIndexResponse struct {
	ContactsIndexed int `json:"contacts_indexed" example:"150"`
	NotesIndexed    int `json:"notes_indexed" example:"320"`
}
