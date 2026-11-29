package handlers_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/naiba/bonds/internal/config"
	"github.com/naiba/bonds/internal/handlers"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/internal/testutil"
)

// Issue #306: with an empty smtp.host the runtime DynamicMailer rejects every
// send. Creating users must still work through the normal HTTP entry points and
// hand the inviter/admin the link to share manually.
func TestUsersCanBeAddedWithoutSMTP(t *testing.T) {
	db := testutil.SetupTestDB(t)
	cfg := &config.Config{
		JWT:   config.JWTConfig{Secret: "test-secret-key", ExpiryHrs: 24, RefreshHrs: 168},
		App:   config.AppConfig{Name: "Bonds Test", Env: "test", URL: "http://localhost:8080"},
		Bleve: config.BleveConfig{IndexPath: t.TempDir() + "/without-smtp.bleve"},
	}
	if err := services.SeedSettingsFromEnv(services.NewSystemSettingService(db), cfg); err != nil {
		t.Fatal(err)
	}
	ts := &testServer{e: echo.New(), db: db, cfg: cfg}
	// No mailer override: exercise the real runtime DynamicMailer with an
	// empty smtp.host. A dedicated index path avoids the Bleve file lock.
	handlers.RegisterRoutes(ts.e, db, cfg, "test", nil)

	ownerToken, _ := ts.registerTestUser(t, "owner-no-smtp@example.test")
	rec := ts.doRequest(http.MethodPost, "/api/vaults", `{"name":"Family"}`, ownerToken)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create vault: %d %s", rec.Code, rec.Body.String())
	}
	var vault struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &vault); err != nil {
		t.Fatal(err)
	}

	rec = ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/settings/invitations", `{"email":"agent@example.test","permission":200}`, ownerToken)
	if rec.Code != http.StatusCreated {
		t.Fatalf("invite without SMTP: %d %s", rec.Code, rec.Body.String())
	}
	var invitation struct {
		InviteLink string `json:"invite_link"`
		EmailSent  *bool  `json:"email_sent"`
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &invitation); err != nil {
		t.Fatal(err)
	}
	if invitation.EmailSent == nil || *invitation.EmailSent {
		t.Fatalf("email_sent must be false without SMTP: %s", rec.Body.String())
	}
	prefix := "http://localhost:8080/accept-invite?token="
	if !strings.HasPrefix(invitation.InviteLink, prefix) {
		t.Fatalf("invite_link = %q", invitation.InviteLink)
	}
	token := strings.TrimPrefix(invitation.InviteLink, prefix)

	rec = ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/settings/invitations", "", ownerToken)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), invitation.InviteLink) {
		t.Fatalf("pending list must offer the link: %d %s", rec.Code, rec.Body.String())
	}
	rec = ts.doRequest(http.MethodGet, "/api/invitations/"+token, "", "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "invite_link") {
		t.Fatalf("public preview must not echo the link: %d %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodPost, "/api/invitations/accept", `{"token":"`+token+`","first_name":"Agent","password":"password123"}`, "")
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("accept: %d %s", rec.Code, rec.Body.String())
	}
	rec = ts.doRequest(http.MethodPost, "/api/auth/login", `{"email":"agent@example.test","password":"password123"}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("invited login: %d %s", rec.Code, rec.Body.String())
	}
	var login authData
	if err := json.Unmarshal(parseResponse(t, rec).Data, &login); err != nil {
		t.Fatal(err)
	}
	rec = ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/contacts", `{"first_name":"Shared"}`, login.Token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("editor role not applied: %d %s", rec.Code, rec.Body.String())
	}
	rec = ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/settings", "", login.Token)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("editor must not reach manager settings: %d", rec.Code)
	}

	rec = ts.doRequest(http.MethodPost, "/api/admin/users", `{"email":"created-no-smtp@example.test","first_name":"Created"}`, ownerToken)
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin create user without SMTP: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		EmailSent         bool   `json:"email_sent"`
		PasswordSetupLink string `json:"password_setup_link"`
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &created); err != nil {
		t.Fatal(err)
	}
	setupPrefix := "http://localhost:8080/set-password?token="
	if created.EmailSent || !strings.HasPrefix(created.PasswordSetupLink, setupPrefix) {
		t.Fatalf("setup link missing: %s", rec.Body.String())
	}
	rec = ts.doRequest(http.MethodPost, "/api/auth/set-password", `{"token":"`+strings.TrimPrefix(created.PasswordSetupLink, setupPrefix)+`","password":"password123"}`, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("set password: %d %s", rec.Code, rec.Body.String())
	}
	rec = ts.doRequest(http.MethodPost, "/api/auth/login", `{"email":"created-no-smtp@example.test","password":"password123"}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("created user login: %d %s", rec.Code, rec.Body.String())
	}
}
