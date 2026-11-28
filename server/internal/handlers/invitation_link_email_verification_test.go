package handlers_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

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

// lastToken returns the token of the most recent mail with path sent to "to".
func (m *recipientMailer) lastToken(t *testing.T, to, path string) string {
	t.Helper()
	pattern := regexp.MustCompile(regexp.QuoteMeta(path) + `\?token=([0-9a-f-]+)`)
	for i := len(m.bodies[to]) - 1; i >= 0; i-- {
		if match := pattern.FindStringSubmatch(m.bodies[to][i]); match != nil {
			return match[1]
		}
	}
	t.Fatalf("no %s mail sent to %s: %v", path, to, m.bodies[to])
	return ""
}

type inviteLinkServer struct {
	*testServer
	settings   *services.SystemSettingService
	mailer     *recipientMailer
	ownerToken string
	vaultPath  string
}

type invitationJSON struct {
	ID          uint   `json:"id"`
	InviteLink  string `json:"invite_link"`
	EmailSent   *bool  `json:"email_sent"`
	CanCopyLink bool   `json:"can_copy_link"`
}

const inviteLinkPrefix = "http://localhost:8080/accept-invite?token="

// PR #308: the instance effectively requires email verification when
// auth.require_email_verification is on and SMTP is configured. The fake mailer
// stands in for SMTP, so smtp.host is always set and the setting is the switch.
func setupInviteLinkServer(t *testing.T, verificationRequired bool) *inviteLinkServer {
	t.Helper()
	db := testutil.SetupTestDB(t)
	cfg := &config.Config{
		JWT:   config.JWTConfig{Secret: "test-secret-key", ExpiryHrs: 24, RefreshHrs: 168},
		App:   config.AppConfig{Name: "Bonds Test", Env: "test", URL: "http://localhost:8080"},
		Bleve: config.BleveConfig{IndexPath: t.TempDir() + "/invite-link.bleve"},
	}
	settings := services.NewSystemSettingService(db)
	if err := services.SeedSettingsFromEnv(settings, cfg); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set("smtp.host", "smtp.example.test"); err != nil {
		t.Fatal(err)
	}
	s := &inviteLinkServer{testServer: &testServer{e: echo.New(), db: db, cfg: cfg}, settings: settings,
		mailer: &recipientMailer{bodies: map[string][]string{}, undelivered: map[string]bool{}}}
	s.setVerificationRequired(t, verificationRequired)
	handlers.RegisterRoutes(s.e, db, cfg, "test", nil, s.mailer)

	s.ownerToken, _ = s.registerTestUser(t, "owner@example.test")
	rec := s.doRequest(http.MethodPost, "/api/vaults", `{"name":"Family"}`, s.ownerToken)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create vault: %d %s", rec.Code, rec.Body.String())
	}
	var vault struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &vault); err != nil {
		t.Fatal(err)
	}
	s.vaultPath = "/api/vaults/" + vault.ID + "/settings/invitations"
	return s
}

func (s *inviteLinkServer) setVerificationRequired(t *testing.T, required bool) {
	t.Helper()
	value := "false"
	if required {
		value = "true"
	}
	if err := s.settings.Set("auth.require_email_verification", value); err != nil {
		t.Fatal(err)
	}
}

func (s *inviteLinkServer) invitation(t *testing.T, method, path, body string, wantStatus int) invitationJSON {
	t.Helper()
	rec := s.doRequest(method, path, body, s.ownerToken)
	if rec.Code != wantStatus {
		t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
	}
	var item invitationJSON
	if err := json.Unmarshal(parseResponse(t, rec).Data, &item); err != nil {
		t.Fatal(err)
	}
	return item
}

func (s *inviteLinkServer) invite(t *testing.T, path, email string) invitationJSON {
	t.Helper()
	item := s.invitation(t, http.MethodPost, path, `{"email":"`+email+`","permission":200}`, http.StatusCreated)
	if item.EmailSent == nil {
		t.Fatalf("email_sent missing for %s", email)
	}
	return item
}

func (s *inviteLinkServer) listed(t *testing.T, path, email string) invitationJSON {
	t.Helper()
	rec := s.doRequest(http.MethodGet, path, "", s.ownerToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("list %s: %d %s", path, rec.Code, rec.Body.String())
	}
	var items []struct {
		invitationJSON
		Email string `json:"email"`
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &items); err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Email == email {
			return item.invitationJSON
		}
	}
	t.Fatalf("%s not listed: %s", email, rec.Body.String())
	return invitationJSON{}
}

func (s *inviteLinkServer) stored(t *testing.T, email string) models.Invitation {
	t.Helper()
	var invitation models.Invitation
	if err := s.db.First(&invitation, "email = ?", email).Error; err != nil {
		t.Fatalf("invitation for %s not kept: %v", email, err)
	}
	return invitation
}

// accept creates the invitee through the public endpoint and checks the
// resulting account can log in and reach the app.
func (s *inviteLinkServer) accept(t *testing.T, token, email string) models.User {
	t.Helper()
	rec := s.doRequest(http.MethodPost, "/api/invitations/accept", `{"token":"`+token+`","first_name":"Invitee","password":"password123"}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("accept %s: %d %s", email, rec.Code, rec.Body.String())
	}
	rec = s.doRequest(http.MethodPost, "/api/auth/login", `{"email":"`+email+`","password":"password123"}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("login %s: %d %s", email, rec.Code, rec.Body.String())
	}
	var login authData
	if err := json.Unmarshal(parseResponse(t, rec).Data, &login); err != nil {
		t.Fatal(err)
	}
	if rec := s.doRequest(http.MethodGet, "/api/vaults", "", login.Token); rec.Code != http.StatusOK {
		t.Fatalf("invitee %s must reach the app: %d %s", email, rec.Code, rec.Body.String())
	}
	var user models.User
	if err := s.db.First(&user, "email = ?", email).Error; err != nil {
		t.Fatal(err)
	}
	if user.EmailVerifiedAt == nil {
		t.Fatalf("invitee %s must be usable (email_verified_at set)", email)
	}
	return user
}

func (s *inviteLinkServer) assertProvenWithVerifiedChannel(t *testing.T, user models.User) {
	t.Helper()
	if user.EmailOwnershipUnproven {
		t.Fatalf("%s accepted a mailed link: ownership must be proven", user.Email)
	}
	var channel models.UserNotificationChannel
	if err := s.db.Where("user_id = ? AND type = ?", user.ID, "email").First(&channel).Error; err != nil {
		t.Fatal(err)
	}
	if channel.VerifiedAt == nil || !channel.Active {
		t.Fatalf("mailed invitee keeps the verified email channel: %+v", channel)
	}
}

func TestInviteLinkDisclosureWhenVerificationNotRequired(t *testing.T) {
	s := setupInviteLinkServer(t, false)

	// Delivered: the link is not shown, and accepting the mailed link proves ownership.
	delivered := s.invite(t, s.vaultPath, "mailbox@example.test")
	if !*delivered.EmailSent || delivered.InviteLink != "" || !delivered.CanCopyLink {
		t.Fatalf("delivered invitation: %+v", delivered)
	}
	if listed := s.listed(t, s.vaultPath, "mailbox@example.test"); listed.InviteLink != "" || !listed.CanCopyLink {
		t.Fatalf("pending list must not reveal a delivered link: %+v", listed)
	}
	if s.stored(t, "mailbox@example.test").LinkDisclosedAt != nil {
		t.Fatal("delivered invitation must not be recorded as disclosed")
	}
	mailboxUser := s.accept(t, s.mailer.lastToken(t, "mailbox@example.test", "/accept-invite"), "mailbox@example.test")
	s.assertProvenWithVerifiedChannel(t, mailboxUser)

	// Delivered, then the inviter explicitly copies the link: recorded as disclosed.
	s.invite(t, s.vaultPath, "copied@example.test")
	copiedID := s.listed(t, s.vaultPath, "copied@example.test").ID
	copied := s.invitation(t, http.MethodPost, s.vaultPath+"/"+strconv.FormatUint(uint64(copiedID), 10)+"/link", "", http.StatusOK)
	mailedToken := s.mailer.lastToken(t, "copied@example.test", "/accept-invite")
	if copied.InviteLink != inviteLinkPrefix+mailedToken {
		t.Fatalf("explicit copy must return the pending link: %+v", copied)
	}
	if s.stored(t, "copied@example.test").LinkDisclosedAt == nil {
		t.Fatal("explicit copy must record the disclosure")
	}
	if listed := s.listed(t, s.vaultPath, "copied@example.test"); listed.InviteLink != copied.InviteLink {
		t.Fatalf("pending list keeps showing a disclosed link: %+v", listed)
	}
	if copiedUser := s.accept(t, mailedToken, "copied@example.test"); !copiedUser.EmailOwnershipUnproven {
		t.Fatal("a copied link was seen by the inviter: ownership must stay unproven")
	}

	// Undelivered: the link is shown and recorded as disclosed.
	s.mailer.undelivered["shared@example.test"] = true
	failed := s.invite(t, s.vaultPath, "shared@example.test")
	if *failed.EmailSent || !strings.HasPrefix(failed.InviteLink, inviteLinkPrefix) {
		t.Fatalf("undelivered invitation must reveal its link: %+v", failed)
	}
	if s.stored(t, "shared@example.test").LinkDisclosedAt == nil {
		t.Fatal("undelivered link disclosure must be recorded")
	}
	if listed := s.listed(t, s.vaultPath, "shared@example.test"); listed.InviteLink != failed.InviteLink {
		t.Fatalf("pending list must offer the undelivered link: %+v", listed)
	}
	sharedUser := s.accept(t, strings.TrimPrefix(failed.InviteLink, inviteLinkPrefix), "shared@example.test")
	if !sharedUser.EmailOwnershipUnproven {
		t.Fatal("an undelivered link was seen by the inviter: ownership must stay unproven")
	}
	var membership models.UserVault
	if err := s.db.Where("user_id = ?", sharedUser.ID).First(&membership).Error; err != nil || membership.Permission != models.PermissionEditor {
		t.Fatalf("vault grant must be applied: %+v %v", membership, err)
	}

	// Account invitations share the rule through their own routes.
	s.invite(t, "/api/settings/invitations", "account@example.test")
	accountID := s.listed(t, "/api/settings/invitations", "account@example.test").ID
	accountCopy := s.invitation(t, http.MethodPost, "/api/settings/invitations/"+strconv.FormatUint(uint64(accountID), 10)+"/link", "", http.StatusOK)
	if accountCopy.InviteLink != inviteLinkPrefix+s.mailer.lastToken(t, "account@example.test", "/accept-invite") {
		t.Fatalf("account invitation copy: %+v", accountCopy)
	}
}

func TestInviteLinkNeverShownWhenVerificationRequired(t *testing.T) {
	s := setupInviteLinkServer(t, true)

	// Delivered: no link and no copy action.
	delivered := s.invite(t, s.vaultPath, "mailbox@example.test")
	if !*delivered.EmailSent || delivered.InviteLink != "" || delivered.CanCopyLink {
		t.Fatalf("delivered invitation: %+v", delivered)
	}
	rec := s.doRequest(http.MethodPost, s.vaultPath+"/"+strconv.FormatUint(uint64(delivered.ID), 10)+"/link", "", s.ownerToken)
	if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "accept-invite") {
		t.Fatalf("copy must be refused while verification is required: %d %s", rec.Code, rec.Body.String())
	}
	if s.stored(t, "mailbox@example.test").LinkDisclosedAt != nil {
		t.Fatal("refused copy must not record a disclosure")
	}
	rec = s.doRequest(http.MethodPost, "/api/settings/invitations/"+strconv.FormatUint(uint64(delivered.ID), 10)+"/link", "", s.ownerToken)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("account copy route must be refused too: %d %s", rec.Code, rec.Body.String())
	}
	s.assertProvenWithVerifiedChannel(t, s.accept(t, s.mailer.lastToken(t, "mailbox@example.test", "/accept-invite"), "mailbox@example.test"))

	// Failed: invitation kept, link still hidden, then resent once mail works.
	s.mailer.undelivered["later@example.test"] = true
	failed := s.invite(t, s.vaultPath, "later@example.test")
	if *failed.EmailSent || failed.InviteLink != "" || failed.CanCopyLink {
		t.Fatalf("failed delivery must not reveal the link: %+v", failed)
	}
	if listed := s.listed(t, s.vaultPath, "later@example.test"); listed.InviteLink != "" || listed.CanCopyLink {
		t.Fatalf("pending list must not reveal the link: %+v", listed)
	}
	firstToken := s.mailer.lastToken(t, "later@example.test", "/accept-invite")
	if s.stored(t, "later@example.test").LinkDisclosedAt != nil {
		t.Fatal("hidden link must not be recorded as disclosed")
	}
	delete(s.mailer.undelivered, "later@example.test")
	// SMTP may be fixed only after the 7 days ran out: an expired invitation can still be resent.
	if err := s.db.Model(&models.Invitation{}).Where("id = ?", failed.ID).Update("expires_at", time.Now().Add(-time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	resent := s.invitation(t, http.MethodPost, s.vaultPath+"/"+strconv.FormatUint(uint64(failed.ID), 10)+"/resend", "", http.StatusOK)
	if resent.EmailSent == nil || !*resent.EmailSent || resent.InviteLink != "" {
		t.Fatalf("resend result: %+v", resent)
	}
	newToken := s.mailer.lastToken(t, "later@example.test", "/accept-invite")
	if newToken == firstToken {
		t.Fatal("resend must issue a fresh token")
	}
	if rec := s.doRequest(http.MethodGet, "/api/invitations/"+firstToken, "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("the earlier token must be retired: %d", rec.Code)
	}
	s.assertProvenWithVerifiedChannel(t, s.accept(t, newToken, "later@example.test"))

	// Account invitations resend through their own route.
	s.mailer.undelivered["account@example.test"] = true
	accountInvite := s.invite(t, "/api/settings/invitations", "account@example.test")
	if accountInvite.InviteLink != "" {
		t.Fatalf("account invitation must hide the link: %+v", accountInvite)
	}
	delete(s.mailer.undelivered, "account@example.test")
	if resent := s.invitation(t, http.MethodPost, "/api/settings/invitations/"+strconv.FormatUint(uint64(accountInvite.ID), 10)+"/resend", "", http.StatusOK); !*resent.EmailSent {
		t.Fatalf("account resend: %+v", resent)
	}
}

func TestDisclosedInviteLinkRetiredOnceVerificationRequired(t *testing.T) {
	s := setupInviteLinkServer(t, false)
	s.mailer.undelivered["shared@example.test"] = true
	failed := s.invite(t, s.vaultPath, "shared@example.test")
	if failed.InviteLink == "" {
		t.Fatalf("link expected while verification is not required: %+v", failed)
	}
	token := strings.TrimPrefix(failed.InviteLink, inviteLinkPrefix)

	s.setVerificationRequired(t, true)
	if listed := s.listed(t, s.vaultPath, "shared@example.test"); listed.InviteLink != "" || listed.CanCopyLink {
		t.Fatalf("pending list must stop showing disclosed links: %+v", listed)
	}
	rec := s.doRequest(http.MethodGet, "/api/invitations/"+token, "", "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "resend") {
		t.Fatalf("preview of a retired link: %d %s", rec.Code, rec.Body.String())
	}
	rec = s.doRequest(http.MethodPost, "/api/invitations/accept", `{"token":"`+token+`","first_name":"Squatter","password":"password123"}`, "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "resend") {
		t.Fatalf("accepting a retired link must ask for a resend: %d %s", rec.Code, rec.Body.String())
	}
	var users int64
	if err := s.db.Model(&models.User{}).Where("email = ?", "shared@example.test").Count(&users).Error; err != nil || users != 0 {
		t.Fatalf("refused accept must not create the user: %d %v", users, err)
	}
	if s.stored(t, "shared@example.test").AcceptedAt != nil {
		t.Fatal("refused accept must leave the invitation pending")
	}

	delete(s.mailer.undelivered, "shared@example.test")
	s.invitation(t, http.MethodPost, s.vaultPath+"/"+strconv.FormatUint(uint64(failed.ID), 10)+"/resend", "", http.StatusOK)
	if s.stored(t, "shared@example.test").LinkDisclosedAt != nil {
		t.Fatal("resend must clear the disclosure of the retired link")
	}
	s.assertProvenWithVerifiedChannel(t, s.accept(t, s.mailer.lastToken(t, "shared@example.test", "/accept-invite"), "shared@example.test"))
}

type adminCreatedJSON struct {
	ID                string `json:"id"`
	EmailSent         bool   `json:"email_sent"`
	PasswordSetupLink string `json:"password_setup_link"`
}

const setupLinkPrefix = "http://localhost:8080/set-password?token="

func (s *inviteLinkServer) adminCreate(t *testing.T, email string) adminCreatedJSON {
	t.Helper()
	rec := s.doRequest(http.MethodPost, "/api/admin/users", `{"email":"`+email+`","first_name":"Created"}`, s.ownerToken)
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin create %s: %d %s", email, rec.Code, rec.Body.String())
	}
	var created adminCreatedJSON
	if err := json.Unmarshal(parseResponse(t, rec).Data, &created); err != nil {
		t.Fatal(err)
	}
	return created
}

func (s *inviteLinkServer) setPassword(t *testing.T, token string) *httpResult {
	t.Helper()
	rec := s.doRequest(http.MethodPost, "/api/auth/set-password", `{"token":"`+token+`","password":"password123"}`, "")
	return &httpResult{code: rec.Code, body: rec.Body.String()}
}

type httpResult struct {
	code int
	body string
}

func (s *inviteLinkServer) userByEmail(t *testing.T, email string) models.User {
	t.Helper()
	var user models.User
	if err := s.db.First(&user, "email = ?", email).Error; err != nil {
		t.Fatal(err)
	}
	return user
}

func TestAdminSetupLinkFollowsEmailVerificationRule(t *testing.T) {
	t.Run("not required", func(t *testing.T) {
		s := setupInviteLinkServer(t, false)
		s.mailer.undelivered["created@example.test"] = true
		created := s.adminCreate(t, "created@example.test")
		if created.EmailSent || !strings.HasPrefix(created.PasswordSetupLink, setupLinkPrefix) {
			t.Fatalf("failed setup email must show the link: %+v", created)
		}
		if res := s.setPassword(t, strings.TrimPrefix(created.PasswordSetupLink, setupLinkPrefix)); res.code != http.StatusNoContent {
			t.Fatalf("set password: %d %s", res.code, res.body)
		}
		if user := s.userByEmail(t, "created@example.test"); user.EmailVerifiedAt == nil || !user.EmailOwnershipUnproven {
			t.Fatalf("shown setup link: verified=%v unproven=%v", user.EmailVerifiedAt, user.EmailOwnershipUnproven)
		}
	})

	t.Run("required", func(t *testing.T) {
		s := setupInviteLinkServer(t, true)
		s.mailer.undelivered["created@example.test"] = true
		created := s.adminCreate(t, "created@example.test")
		if created.EmailSent || created.PasswordSetupLink != "" {
			t.Fatalf("setup link must never be shown while verification is required: %+v", created)
		}
		delete(s.mailer.undelivered, "created@example.test")
		if rec := s.doRequest(http.MethodPost, "/api/admin/users/"+created.ID+"/reset-password", "", s.ownerToken); rec.Code != http.StatusNoContent {
			t.Fatalf("resend setup email: %d %s", rec.Code, rec.Body.String())
		}
		if res := s.setPassword(t, s.mailer.lastToken(t, "created@example.test", "/set-password")); res.code != http.StatusNoContent {
			t.Fatalf("set password from mail: %d %s", res.code, res.body)
		}
		if user := s.userByEmail(t, "created@example.test"); user.EmailVerifiedAt == nil || user.EmailOwnershipUnproven {
			t.Fatalf("mailed setup link proves ownership: verified=%v unproven=%v", user.EmailVerifiedAt, user.EmailOwnershipUnproven)
		}
	})

	t.Run("toggle after disclosure", func(t *testing.T) {
		s := setupInviteLinkServer(t, false)
		s.mailer.undelivered["created@example.test"] = true
		created := s.adminCreate(t, "created@example.test")
		if created.PasswordSetupLink == "" {
			t.Fatalf("link expected while verification is not required: %+v", created)
		}
		s.setVerificationRequired(t, true)
		res := s.setPassword(t, strings.TrimPrefix(created.PasswordSetupLink, setupLinkPrefix))
		if res.code != http.StatusConflict || !strings.Contains(res.body, "resend") {
			t.Fatalf("disclosed setup link must be retired: %d %s", res.code, res.body)
		}
		if user := s.userByEmail(t, "created@example.test"); user.Password != nil {
			t.Fatal("refused setup must not set a password")
		}
	})
}
