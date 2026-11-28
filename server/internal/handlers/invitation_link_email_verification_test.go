package handlers_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/naiba/bonds/internal/config"
	"github.com/naiba/bonds/internal/handlers"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/internal/testutil"
)

// recipientMailer records every message and fails delivery to chosen recipients.
type recipientMailer struct {
	bodies      map[string][]string
	undelivered map[string]bool
}

func (m *recipientMailer) Send(to, _, body string) error {
	m.bodies[to] = append(m.bodies[to], body)
	if m.undelivered[to] {
		return errors.New("mailbox unreachable")
	}
	return nil
}

func (m *recipientMailer) Close() {}

func (m *recipientMailer) token(t *testing.T, to, path string) string {
	t.Helper()
	pattern := regexp.MustCompile(regexp.QuoteMeta(path) + `\?token=([0-9a-f-]+)`)
	for _, body := range m.bodies[to] {
		if match := pattern.FindStringSubmatch(body); match != nil {
			return match[1]
		}
	}
	t.Fatalf("no %s mail sent to %s: %v", path, to, m.bodies[to])
	return ""
}

// PR #308 review: the invite link used to be returned to the inviter even when
// it was mailed, while accepting it still marked the email verified and seeded a
// verified, active email channel. Anyone could then mint a verified account for
// a stranger's address and make this instance mail them. The link is now shown
// only when delivery failed, and accepting a shown link follows the
// self-registration verification rule.
func TestInviterVisibleLinkDoesNotVerifyEmail(t *testing.T) {
	db := testutil.SetupTestDB(t)
	cfg := &config.Config{
		JWT:   config.JWTConfig{Secret: "test-secret-key", ExpiryHrs: 24, RefreshHrs: 168},
		App:   config.AppConfig{Name: "Bonds Test", Env: "test", URL: "http://localhost:8080"},
		Bleve: config.BleveConfig{IndexPath: t.TempDir() + "/invite-verification.bleve"},
	}
	settings := services.NewSystemSettingService(db)
	if err := services.SeedSettingsFromEnv(settings, cfg); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set("smtp.host", "smtp.example.test"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set("auth.require_email_verification", "true"); err != nil {
		t.Fatal(err)
	}
	mailer := &recipientMailer{bodies: map[string][]string{}, undelivered: map[string]bool{"shared@example.test": true}}
	ts := &testServer{e: echo.New(), db: db, cfg: cfg}
	handlers.RegisterRoutes(ts.e, db, cfg, "test", nil, mailer)

	ownerToken, _ := ts.registerTestUser(t, "owner@example.test")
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
	invitationsPath := "/api/vaults/" + vault.ID + "/settings/invitations"
	invite := func(email string) (string, bool) {
		t.Helper()
		rec := ts.doRequest(http.MethodPost, invitationsPath, `{"email":"`+email+`","permission":200}`, ownerToken)
		if rec.Code != http.StatusCreated {
			t.Fatalf("invite %s: %d %s", email, rec.Code, rec.Body.String())
		}
		var created struct {
			InviteLink string `json:"invite_link"`
			EmailSent  *bool  `json:"email_sent"`
		}
		if err := json.Unmarshal(parseResponse(t, rec).Data, &created); err != nil {
			t.Fatal(err)
		}
		if created.EmailSent == nil {
			t.Fatalf("email_sent missing: %s", rec.Body.String())
		}
		return created.InviteLink, *created.EmailSent
	}
	accept := func(token, email string) (models.User, string) {
		t.Helper()
		rec := ts.doRequest(http.MethodPost, "/api/invitations/accept", `{"token":"`+token+`","first_name":"Invitee","password":"password123"}`, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("accept %s: %d %s", email, rec.Code, rec.Body.String())
		}
		rec = ts.doRequest(http.MethodPost, "/api/auth/login", `{"email":"`+email+`","password":"password123"}`, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("login %s: %d %s", email, rec.Code, rec.Body.String())
		}
		var login authData
		if err := json.Unmarshal(parseResponse(t, rec).Data, &login); err != nil {
			t.Fatal(err)
		}
		var user models.User
		if err := db.First(&user, "email = ?", email).Error; err != nil {
			t.Fatal(err)
		}
		return user, login.Token
	}
	emailChannel := func(userID string) models.UserNotificationChannel {
		t.Helper()
		var channels []models.UserNotificationChannel
		if err := db.Where("user_id = ? AND type = ?", userID, "email").Find(&channels).Error; err != nil || len(channels) != 1 {
			t.Fatalf("expected one seeded email channel, got %d (%v)", len(channels), err)
		}
		return channels[0]
	}

	// Delivered: only the mailbox holds the link, so accepting it proves ownership.
	link, sent := invite("mailbox@example.test")
	if !sent || link != "" {
		t.Fatalf("a delivered invitation must not reveal its link: sent=%v link=%q", sent, link)
	}
	rec = ts.doRequest(http.MethodGet, invitationsPath, "", ownerToken)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "invite_link") {
		t.Fatalf("pending list must not reveal a delivered link: %d %s", rec.Code, rec.Body.String())
	}
	mailboxUser, mailboxToken := accept(mailer.token(t, "mailbox@example.test", "/accept-invite"), "mailbox@example.test")
	if mailboxUser.EmailVerifiedAt == nil || mailboxUser.EmailOwnershipUnproven {
		t.Fatalf("mailed link must prove ownership: verified=%v unproven=%v", mailboxUser.EmailVerifiedAt, mailboxUser.EmailOwnershipUnproven)
	}
	if ch := emailChannel(mailboxUser.ID); ch.VerifiedAt == nil || !ch.Active {
		t.Fatalf("mailed invitee keeps the verified channel: %+v", ch)
	}
	if rec := ts.doRequest(http.MethodGet, "/api/vaults", "", mailboxToken); rec.Code != http.StatusOK {
		t.Fatalf("mailed invitee must reach features: %d %s", rec.Code, rec.Body.String())
	}

	// Undelivered: the inviter sees the link, so accepting it proves nothing.
	link, sent = invite("shared@example.test")
	prefix := "http://localhost:8080/accept-invite?token="
	if sent || !strings.HasPrefix(link, prefix) {
		t.Fatalf("an undelivered invitation must reveal its link: sent=%v link=%q", sent, link)
	}
	rec = ts.doRequest(http.MethodGet, invitationsPath, "", ownerToken)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), link) {
		t.Fatalf("pending list must offer the undelivered link: %d %s", rec.Code, rec.Body.String())
	}
	var stored models.Invitation
	if err := db.First(&stored, "email = ?", "shared@example.test").Error; err != nil || stored.LinkDisclosedAt == nil {
		t.Fatalf("disclosure must be recorded: %+v %v", stored, err)
	}
	sharedUser, sharedToken := accept(strings.TrimPrefix(link, prefix), "shared@example.test")
	if sharedUser.EmailVerifiedAt != nil || !sharedUser.EmailOwnershipUnproven {
		t.Fatalf("inviter-visible link must leave the email unverified: verified=%v unproven=%v", sharedUser.EmailVerifiedAt, sharedUser.EmailOwnershipUnproven)
	}
	channel := emailChannel(sharedUser.ID)
	if channel.VerifiedAt != nil || channel.Active {
		t.Fatalf("email channel must not be seeded verified/active: %+v", channel)
	}
	if rec := ts.doRequest(http.MethodGet, "/api/vaults", "", sharedToken); rec.Code != http.StatusForbidden {
		t.Fatalf("unverified invitee must be blocked by email verification: %d %s", rec.Code, rec.Body.String())
	}
	var membership models.UserVault
	if err := db.Where("vault_id = ? AND user_id = ?", vault.ID, sharedUser.ID).First(&membership).Error; err != nil || membership.Permission != models.PermissionEditor {
		t.Fatalf("vault grant must still be applied: %+v %v", membership, err)
	}

	// Proving the mailbox restores the normal state, and then the own address
	// may enable its channel.
	verifyToken := mailer.token(t, "shared@example.test", "/verify-email")
	if rec := ts.doRequest(http.MethodPost, "/api/auth/verify-email", `{"token":"`+verifyToken+`"}`, ""); rec.Code != http.StatusOK {
		t.Fatalf("verify email: %d %s", rec.Code, rec.Body.String())
	}
	rec = ts.doRequest(http.MethodPut, fmt.Sprintf("/api/settings/notifications/%d/toggle", channel.ID), "", sharedToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("verified owner must enable own channel: %d %s", rec.Code, rec.Body.String())
	}
	if ch := emailChannel(sharedUser.ID); ch.VerifiedAt == nil || !ch.Active {
		t.Fatalf("channel not enabled after verification: %+v", ch)
	}
}
