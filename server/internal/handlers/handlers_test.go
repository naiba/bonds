package handlers_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-vcard"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/gorilla/sessions"
	"github.com/labstack/echo/v5"
	"github.com/markbates/goth"
	"github.com/markbates/goth/gothic"
	"github.com/naiba/bonds/internal/config"
	"github.com/naiba/bonds/internal/database"
	"github.com/naiba/bonds/internal/dav"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/handlers"
	"github.com/naiba/bonds/internal/middleware"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/internal/testutil"
	"github.com/naiba/bonds/internal/utils"
	"github.com/naiba/bonds/pkg/avatar"
	"github.com/pquerna/otp/totp"
	"gorm.io/gorm"
)

func TestOIDCLoginWithPKCECookieStateAndUserInfo(t *testing.T) {
	previousProviders, previousStore := goth.GetProviders(), gothic.Store
	ts := setupTestServer(t)
	defer func() {
		goth.ClearProviders()
		for _, provider := range previousProviders {
			goth.UseProviders(provider)
		}
		gothic.Store = previousStore
	}()
	var issuer, challenge string
	var exchanged bool
	tokenCalls := 0
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/discovery":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": issuer, "authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token", "userinfo_endpoint": issuer + "/userinfo"})
		case "/token":
			tokenCalls++
			_ = r.ParseForm()
			sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
			id, secret, ok := r.BasicAuth()
			if exchanged || !ok || id != "blog-client" || secret != "blog-secret" || base64.RawURLEncoding.EncodeToString(sum[:]) != challenge {
				http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
				return
			}
			exchanged = true
			token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"iss": issuer, "aud": "blog-client", "sub": "blog-reader", "exp": time.Now().Add(time.Hour).Unix()}).SignedString([]byte("test-idp-signing-key"))
			if err != nil {
				t.Error(err)
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"access_token": "blog-access", "token_type": "Bearer", "expires_in": 3600, "id_token": token})
		case "/userinfo":
			if r.Header.Get("Authorization") != "Bearer blog-access" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"sub":"blog-reader","email":"pkce-reader@example.test","email_verified":true,"name":"Blog Reader"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer idp.Close()
	issuer = idp.URL
	providers := services.NewOAuthProviderService(ts.db)
	if _, err := providers.Create(dto.CreateOAuthProviderRequest{Type: "oidc", Name: "blog", ClientID: "blog-client", ClientSecret: "blog-secret", DiscoveryURL: issuer + "/discovery"}); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"missing-cookie", "tampered-cookie", "wrong-state", "success"} {
		t.Run(mode, func(t *testing.T) {
			begin := httptest.NewRecorder()
			ts.e.ServeHTTP(begin, httptest.NewRequest(http.MethodGet, "/api/auth/blog", nil))
			authorize, err := url.Parse(begin.Header().Get("Location"))
			if err != nil || authorize.Query().Get("code_challenge_method") != "S256" {
				t.Fatal("missing S256 authorization redirect")
			}
			challenge = authorize.Query().Get("code_challenge")
			params := url.Values{"code": {"code"}, "state": {authorize.Query().Get("state")}, "code_verifier": {"attacker-supplied-verifier"}}
			if mode == "wrong-state" {
				params.Set("state", "wrong")
			}
			req := httptest.NewRequest(http.MethodGet, "/api/auth/blog/callback?"+params.Encode(), nil)
			if mode != "missing-cookie" {
				for _, cookie := range begin.Result().Cookies() {
					if mode == "tampered-cookie" {
						cookie.Value += "tampered"
					}
					req.AddCookie(cookie)
				}
			}
			if mode == "success" {
				// A signing-only reader must not be able to decode the verifier.
				if _, err := sessions.NewCookieStore([]byte(ts.cfg.JWT.Secret)).Get(req.Clone(req.Context()), gothic.SessionName); err == nil {
					t.Fatal("OIDC cookie is not encrypted")
				}
			}
			callback := httptest.NewRecorder()
			ts.e.ServeHTTP(callback, req)
			location, err := url.Parse(callback.Header().Get("Location"))
			if err != nil {
				t.Fatal(err)
			}
			if mode != "success" {
				if location.Query().Get("error") != "oauth_failed" || tokenCalls != 0 {
					t.Fatal("invalid session/state reached token exchange")
				}
				return
			}
			if location.Path != "/auth/oauth-link" || tokenCalls != 1 {
				t.Fatalf("login did not reach account binding: %s", location.Path)
			}
			info, err := services.NewOAuthService(ts.db, &ts.cfg.JWT).ParseLinkToken(location.Query().Get("link_token"))
			if err != nil || info.ProviderUserID != "blog-reader" || info.Email != "pkce-reader@example.test" || info.Name != "Blog Reader" {
				t.Fatalf("wrong OIDC identity: %v", err)
			}
		})
	}
}

type testServer struct {
	e   *echo.Echo
	db  *gorm.DB
	cfg *config.Config
}

type apiResponse struct {
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data,omitempty"`
	Error   *apiError       `json:"error,omitempty"`
	Meta    *apiMeta        `json:"meta,omitempty"`
}

type apiError struct {
	Code    string            `json:"code"`
	Message string            `json:"message"`
	Details map[string]string `json:"details,omitempty"`
}

type apiMeta struct {
	Page       int   `json:"page"`
	PerPage    int   `json:"per_page"`
	Total      int64 `json:"total"`
	TotalPages int   `json:"total_pages"`
}

type authData struct {
	Token             string   `json:"token"`
	ExpiresAt         string   `json:"expires_at"`
	User              userData `json:"user"`
	RequiresTwoFactor bool     `json:"requires_two_factor"`
	TempToken         string   `json:"temp_token"`
}

type userData struct {
	ID                      string `json:"id"`
	AccountID               string `json:"account_id"`
	FirstName               string `json:"first_name"`
	LastName                string `json:"last_name"`
	Email                   string `json:"email"`
	IsAdmin                 bool   `json:"is_admin"`
	IsInstanceAdministrator bool   `json:"is_instance_administrator"`
}

type vaultData struct {
	ID          string `json:"id"`
	AccountID   string `json:"account_id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

type contactData struct {
	ID                       string     `json:"id"`
	VaultID                  string     `json:"vault_id"`
	FirstName                string     `json:"first_name"`
	LastName                 string     `json:"last_name"`
	MiddleName               string     `json:"middle_name"`
	Nickname                 string     `json:"nickname"`
	MaidenName               string     `json:"maiden_name"`
	Prefix                   string     `json:"prefix"`
	Suffix                   string     `json:"suffix"`
	GenderID                 *uint      `json:"gender_id"`
	PronounID                *uint      `json:"pronoun_id"`
	TemplateID               *uint      `json:"template_id"`
	CompanyID                *uint      `json:"company_id"`
	ReligionID               *uint      `json:"religion_id"`
	FileID                   *uint      `json:"file_id"`
	JobPosition              string     `json:"job_position"`
	LastTalkedTo             *time.Time `json:"last_talked_to"`
	StayInTouchFrequencyDays *int       `json:"stay_in_touch_frequency_days"`
	StayInTouchTriggerDate   *time.Time `json:"stay_in_touch_trigger_date"`
	Listed                   bool       `json:"listed"`
	ShowQuickFacts           bool       `json:"show_quick_facts"`
	IsArchived               bool       `json:"is_archived"`
	IsFavorite               bool       `json:"is_favorite"`
}

type catchUpPromptData struct {
	ContactID                string    `json:"contact_id"`
	FirstName                string    `json:"first_name"`
	LastName                 string    `json:"last_name"`
	LastTalkedTo             time.Time `json:"last_talked_to"`
	StayInTouchFrequencyDays int       `json:"stay_in_touch_frequency_days"`
	StayInTouchTriggerDate   time.Time `json:"stay_in_touch_trigger_date"`
	DaysSinceLastContact     int       `json:"days_since_last_contact"`
	DaysOverdue              int       `json:"days_overdue"`
	PriorityScore            float64   `json:"priority_score"`
}

func setupTestServer(t *testing.T) *testServer {
	return setupTestServerWithConfig(t, nil)
}

func setupTestServerWithWebAuthn(t *testing.T) *testServer {
	return setupTestServerWithConfig(t, func(cfg *config.Config) {
		cfg.WebAuthn = config.WebAuthnConfig{
			RPID:          "localhost",
			RPDisplayName: "Bonds Test",
			RPOrigins:     []string{"http://localhost:8080"},
		}
	})
}

func setupTestServerWithConfig(t *testing.T, configure func(*config.Config)) *testServer {
	t.Helper()
	db := testutil.SetupTestDB(t)
	blevePath, err := os.MkdirTemp("", "test-bleve-*")
	if err != nil {
		t.Fatalf("failed to create temp dir for bleve: %v", err)
	}
	cfg := &config.Config{
		Server:   config.ServerConfig{Port: "8080", Host: "localhost"},
		Database: config.DatabaseConfig{Driver: "sqlite", DSN: ":memory:"},
		JWT: config.JWTConfig{
			Secret:     "test-secret-key",
			ExpiryHrs:  24,
			RefreshHrs: 168,
		},
		App:   config.AppConfig{Name: "Monica Test", Env: "test", URL: "http://localhost:8080"},
		Bleve: config.BleveConfig{IndexPath: blevePath + "/test.bleve"},
	}
	if configure != nil {
		configure(cfg)
	}
	settingSvc := services.NewSystemSettingService(db)
	if err := services.SeedSettingsFromEnv(settingSvc, cfg); err != nil {
		t.Fatalf("failed to seed settings: %v", err)
	}
	e := echo.New()
	handlers.RegisterRoutes(e, db, cfg, "test", nil, &services.NoopMailer{})
	return &testServer{e: e, db: db, cfg: cfg}
}

func (ts *testServer) doRequest(method, path, body string, token string) *httptest.ResponseRecorder {
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	ts.e.ServeHTTP(rec, req)
	return rec
}

func TestSwaggerRoutesWithEchoV5(t *testing.T) {
	ts := setupTestServerWithConfig(t, func(cfg *config.Config) {
		cfg.Debug = true
	})

	for _, testCase := range []struct {
		path        string
		contentType string
		body        string
	}{
		{path: "/swagger/doc.json", contentType: "application/json", body: `"swagger"`},
		{path: "/swagger/", contentType: "text/html", body: "Swagger UI"},
		{path: "/swagger/swagger-initializer.js", contentType: "application/javascript", body: "/swagger/doc.json"},
	} {
		rec := ts.doRequest(http.MethodGet, testCase.path, "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: expected 200, got %d: %s", testCase.path, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Header().Get("Content-Type"), testCase.contentType) {
			t.Errorf("GET %s: expected Content-Type containing %q, got %q", testCase.path, testCase.contentType, rec.Header().Get("Content-Type"))
		}
		if !strings.Contains(rec.Body.String(), testCase.body) {
			t.Errorf("GET %s: expected body containing %q", testCase.path, testCase.body)
		}
	}
}

func (ts *testServer) doMultipartUpload(t *testing.T, path, token, fieldName, fileName, mimeType string, fileData []byte) *httptest.ResponseRecorder {
	return ts.doMultipartUploadWithMethod(t, http.MethodPost, path, token, fieldName, fileName, mimeType, fileData)
}

func (ts *testServer) doMultipartUploadWithMethod(t *testing.T, method, path, token, fieldName, fileName, mimeType string, fileData []byte) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, fieldName, fileName))
	h.Set("Content-Type", mimeType)
	part, err := writer.CreatePart(h)
	if err != nil {
		t.Fatalf("failed to create form part: %v", err)
	}
	if _, err := part.Write(fileData); err != nil {
		t.Fatalf("failed to write file data: %v", err)
	}
	writer.Close()

	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	ts.e.ServeHTTP(rec, req)
	return rec
}

func parseResponse(t *testing.T, rec *httptest.ResponseRecorder) apiResponse {
	t.Helper()
	var resp apiResponse
	if rec.Body.Len() == 0 {
		return resp
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to parse response body: %v\nbody: %s", err, rec.Body.String())
	}
	return resp
}

func (ts *testServer) registerTestUser(t *testing.T, email string) (string, authData) {
	t.Helper()
	body := `{"first_name":"Test","last_name":"User","email":"` + email + `","password":"password123"}`
	rec := ts.doRequest(http.MethodPost, "/api/auth/register", body, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("register failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var data authData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse auth data: %v", err)
	}
	return data.Token, data
}

func (ts *testServer) createTestVault(t *testing.T, token, name string) vaultData {
	t.Helper()
	body := `{"name":"` + name + `","description":"test vault"}`
	rec := ts.doRequest(http.MethodPost, "/api/vaults", body, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create vault failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var data vaultData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse vault data: %v", err)
	}
	return data
}

func (ts *testServer) createTestContact(t *testing.T, token, vaultID, firstName string) contactData {
	t.Helper()
	body := `{"first_name":"` + firstName + `","last_name":"Doe"}`
	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vaultID+"/contacts", body, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create contact failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var data contactData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse contact data: %v", err)
	}
	return data
}

func TestRegister_Success(t *testing.T) {
	ts := setupTestServer(t)
	rec := ts.doRequest(http.MethodPost, "/api/auth/register",
		`{"first_name":"John","last_name":"Doe","email":"john@example.com","password":"password123"}`, "")

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var data authData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse auth data: %v", err)
	}
	if data.Token == "" {
		t.Error("expected non-empty token")
	}
	if data.User.Email != "john@example.com" {
		t.Errorf("expected email=john@example.com, got %s", data.User.Email)
	}
	if data.User.FirstName != "John" {
		t.Errorf("expected first_name=John, got %s", data.User.FirstName)
	}
	if data.User.ID == "" {
		t.Error("expected non-empty user ID")
	}
}

func TestRegister_DuplicateEmail(t *testing.T) {
	ts := setupTestServer(t)
	ts.registerTestUser(t, "dup@example.com")

	rec := ts.doRequest(http.MethodPost, "/api/auth/register",
		`{"first_name":"Jane","last_name":"Doe","email":"dup@example.com","password":"password123"}`, "")

	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
	if resp.Error == nil || resp.Error.Code != "CONFLICT" {
		t.Errorf("expected error code CONFLICT, got %+v", resp.Error)
	}
}

func TestRegister_ValidationError(t *testing.T) {
	ts := setupTestServer(t)

	rec := ts.doRequest(http.MethodPost, "/api/auth/register",
		`{"email":"","password":""}`, "")

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
	if resp.Error == nil || resp.Error.Code != "VALIDATION_ERROR" {
		t.Errorf("expected error code VALIDATION_ERROR, got %+v", resp.Error)
	}
}

func TestLogin_Success(t *testing.T) {
	ts := setupTestServer(t)
	ts.registerTestUser(t, "login@example.com")

	rec := ts.doRequest(http.MethodPost, "/api/auth/login",
		`{"email":"login@example.com","password":"password123"}`, "")

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var data authData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse auth data: %v", err)
	}
	if data.Token == "" {
		t.Error("expected non-empty token")
	}
	if data.User.Email != "login@example.com" {
		t.Errorf("expected email=login@example.com, got %s", data.User.Email)
	}
}

func TestLogin_WrongPassword(t *testing.T) {
	ts := setupTestServer(t)
	ts.registerTestUser(t, "wrongpw@example.com")

	rec := ts.doRequest(http.MethodPost, "/api/auth/login",
		`{"email":"wrongpw@example.com","password":"wrongpassword"}`, "")

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
	if resp.Error == nil || resp.Error.Code != "UNAUTHORIZED" {
		t.Errorf("expected error code UNAUTHORIZED, got %+v", resp.Error)
	}
}

func TestLogin_NonexistentUser(t *testing.T) {
	ts := setupTestServer(t)

	rec := ts.doRequest(http.MethodPost, "/api/auth/login",
		`{"email":"nobody@example.com","password":"password123"}`, "")

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Error == nil || resp.Error.Code != "UNAUTHORIZED" {
		t.Errorf("expected error code UNAUTHORIZED, got %+v", resp.Error)
	}
}

func TestWebAuthnFinishLoginMalformedAssertionReturnsBadRequest(t *testing.T) {
	ts := setupTestServerWithWebAuthn(t)
	_, auth := ts.registerTestUser(t, "webauthn-malformed@example.com")
	cred := models.WebAuthnCredential{
		UserID:       auth.User.ID,
		CredentialID: []byte("malformed-assertion-credential"),
		PublicKey:    []byte("invalid-public-key"),
		Name:         "Malformed Assertion Key",
	}
	if err := ts.db.Create(&cred).Error; err != nil {
		t.Fatalf("create webauthn credential: %v", err)
	}

	rec := ts.doRequest(http.MethodPost, "/api/auth/webauthn/login/begin",
		`{"email":"webauthn-malformed@example.com"}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("begin webauthn login: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodPost, "/api/auth/webauthn/login/finish?email=webauthn-malformed@example.com", `{}`, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("finish malformed webauthn assertion: expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
	if resp.Error == nil || resp.Error.Code != "BAD_REQUEST" {
		t.Errorf("expected error code BAD_REQUEST, got %+v", resp.Error)
	}
}

func TestMe_WithValidToken(t *testing.T) {
	ts := setupTestServer(t)
	token, regData := ts.registerTestUser(t, "me@example.com")

	rec := ts.doRequest(http.MethodGet, "/api/auth/me", "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var data userData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse user data: %v", err)
	}
	if data.Email != "me@example.com" {
		t.Errorf("expected email=me@example.com, got %s", data.Email)
	}
	if data.ID != regData.User.ID {
		t.Errorf("expected id=%s, got %s", regData.User.ID, data.ID)
	}
}

func TestMe_FirstUserIncludesInstanceAdministrator(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "me-instance-admin@example.com")

	rec := ts.doRequest(http.MethodGet, "/api/auth/me", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var data userData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse user data: %v", err)
	}
	if !data.IsInstanceAdministrator {
		t.Fatal("expected first user to include is_instance_administrator=true in /auth/me response")
	}
}

func TestMe_WithoutToken(t *testing.T) {
	ts := setupTestServer(t)

	rec := ts.doRequest(http.MethodGet, "/api/auth/me", "", "")

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestMe_InvalidToken(t *testing.T) {
	ts := setupTestServer(t)

	rec := ts.doRequest(http.MethodGet, "/api/auth/me", "", "invalid-token-value")

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRefresh_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "refresh@example.com")

	rec := ts.doRequest(http.MethodPost, "/api/auth/refresh", "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var data authData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse auth data: %v", err)
	}
	if data.Token == "" {
		t.Error("expected non-empty refreshed token")
	}
	if data.User.Email != "refresh@example.com" {
		t.Errorf("expected email=refresh@example.com, got %s", data.User.Email)
	}
}

func TestRefresh_WithoutToken(t *testing.T) {
	ts := setupTestServer(t)

	rec := ts.doRequest(http.MethodPost, "/api/auth/refresh", "", "")

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestVaultList_Empty(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "vlist@example.com")

	rec := ts.doRequest(http.MethodGet, "/api/vaults", "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var vaults []vaultData
	if err := json.Unmarshal(resp.Data, &vaults); err != nil {
		t.Fatalf("failed to parse vault list: %v", err)
	}
	if len(vaults) != 0 {
		t.Errorf("expected 0 vaults, got %d", len(vaults))
	}
}

func TestVaultList_WithVaults(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "vlist2@example.com")
	ts.createTestVault(t, token, "Vault A")
	ts.createTestVault(t, token, "Vault B")

	rec := ts.doRequest(http.MethodGet, "/api/vaults", "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var vaults []vaultData
	if err := json.Unmarshal(resp.Data, &vaults); err != nil {
		t.Fatalf("failed to parse vault list: %v", err)
	}
	if len(vaults) != 2 {
		t.Errorf("expected 2 vaults, got %d", len(vaults))
	}
}

func TestVaultCreate_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "vcreate@example.com")

	rec := ts.doRequest(http.MethodPost, "/api/vaults",
		`{"name":"My Vault","description":"A test vault"}`, token)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var data vaultData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse vault data: %v", err)
	}
	if data.Name != "My Vault" {
		t.Errorf("expected name=My Vault, got %s", data.Name)
	}
	if data.Description != "A test vault" {
		t.Errorf("expected description=A test vault, got %s", data.Description)
	}
	if data.ID == "" {
		t.Error("expected non-empty vault ID")
	}
}

func TestVaultCreate_ValidationError(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "vval@example.com")

	rec := ts.doRequest(http.MethodPost, "/api/vaults",
		`{"name":"","description":"no name"}`, token)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
	if resp.Error == nil || resp.Error.Code != "VALIDATION_ERROR" {
		t.Errorf("expected VALIDATION_ERROR, got %+v", resp.Error)
	}
}

func TestVaultCreate_Unauthorized(t *testing.T) {
	ts := setupTestServer(t)

	rec := ts.doRequest(http.MethodPost, "/api/vaults",
		`{"name":"Fail","description":"no auth"}`, "")

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestVaultGet_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "vget@example.com")
	vault := ts.createTestVault(t, token, "Get Me")

	rec := ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID, "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var data vaultData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse vault data: %v", err)
	}
	if data.Name != "Get Me" {
		t.Errorf("expected name=Get Me, got %s", data.Name)
	}
}

func TestVaultGet_NotFound(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "vnotfound@example.com")
	ts.createTestVault(t, token, "Exists")

	rec := ts.doRequest(http.MethodGet, "/api/vaults/nonexistent-id", "", token)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestVaultUpdate_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "vupdate@example.com")
	vault := ts.createTestVault(t, token, "Old Name")

	rec := ts.doRequest(http.MethodPut, "/api/vaults/"+vault.ID,
		`{"name":"New Name","description":"updated"}`, token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var data vaultData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse vault data: %v", err)
	}
	if data.Name != "New Name" {
		t.Errorf("expected name=New Name, got %s", data.Name)
	}
	if data.Description != "updated" {
		t.Errorf("expected description=updated, got %s", data.Description)
	}
}

func TestVaultDelete_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "vdelete@example.com")
	vault := ts.createTestVault(t, token, "Delete Me")

	rec := ts.doRequest(http.MethodDelete, "/api/vaults/"+vault.ID, "", token)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	rec2 := ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID, "", token)
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("expected 403 after delete, got %d: %s", rec2.Code, rec2.Body.String())
	}
}

func TestContactList_Empty(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "clist@example.com")
	vault := ts.createTestVault(t, token, "Contact Vault")

	rec := ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/contacts", "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var contacts []contactData
	if err := json.Unmarshal(resp.Data, &contacts); err != nil {
		t.Fatalf("failed to parse contacts: %v", err)
	}
	if len(contacts) != 0 {
		t.Errorf("expected 0 contacts, got %d", len(contacts))
	}
	if resp.Meta == nil {
		t.Fatal("expected meta in paginated response")
	}
	if resp.Meta.Total != 0 {
		t.Errorf("expected total=0, got %d", resp.Meta.Total)
	}
}

func TestContactList_WithContacts(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "clist2@example.com")
	vault := ts.createTestVault(t, token, "Contact Vault")
	ts.createTestContact(t, token, vault.ID, "Alice")
	ts.createTestContact(t, token, vault.ID, "Bob")

	rec := ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/contacts", "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var contacts []contactData
	if err := json.Unmarshal(resp.Data, &contacts); err != nil {
		t.Fatalf("failed to parse contacts: %v", err)
	}
	if len(contacts) != 2 {
		t.Errorf("expected 2 contacts, got %d", len(contacts))
	}
	if resp.Meta == nil {
		t.Fatal("expected meta in paginated response")
	}
	if resp.Meta.Total != 2 {
		t.Errorf("expected total=2, got %d", resp.Meta.Total)
	}
}

func TestContactCreate_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "ccreate@example.com")
	vault := ts.createTestVault(t, token, "Create Contact Vault")

	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/contacts",
		`{"first_name":"Jane","last_name":"Smith","middle_name":"Marie","nickname":"Janey","maiden_name":"Jones","prefix":"Ms.","suffix":"PhD"}`, token)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var data contactData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse contact data: %v", err)
	}
	if data.FirstName != "Jane" {
		t.Errorf("expected first_name=Jane, got %s", data.FirstName)
	}
	if data.LastName != "Smith" {
		t.Errorf("expected last_name=Smith, got %s", data.LastName)
	}
	if data.MiddleName != "Marie" {
		t.Errorf("expected middle_name=Marie, got %s", data.MiddleName)
	}
	if data.Nickname != "Janey" {
		t.Errorf("expected nickname=Janey, got %s", data.Nickname)
	}
	if data.MaidenName != "Jones" {
		t.Errorf("expected maiden_name=Jones, got %s", data.MaidenName)
	}
	if data.Prefix != "Ms." {
		t.Errorf("expected prefix=Ms., got %s", data.Prefix)
	}
	if data.Suffix != "PhD" {
		t.Errorf("expected suffix=PhD, got %s", data.Suffix)
	}
	if data.VaultID != vault.ID {
		t.Errorf("expected vault_id=%s, got %s", vault.ID, data.VaultID)
	}
	if data.ID == "" {
		t.Error("expected non-empty contact ID")
	}
	if !data.Listed {
		t.Error("expected listed=true by default")
	}
	if data.IsArchived {
		t.Error("expected is_archived=false by default")
	}
}

func TestContactCreate_NicknameOnlySuccess(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "ccreate-nickname-only@example.com")
	vault := ts.createTestVault(t, token, "Nickname Contact Vault")

	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/contacts",
		`{"first_name":"","nickname":"Handle"}`, token)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var data contactData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse contact data: %v", err)
	}
	if data.FirstName != "" {
		t.Fatalf("expected empty first_name, got %q", data.FirstName)
	}
	if data.Nickname != "Handle" {
		t.Fatalf("expected nickname Handle, got %q", data.Nickname)
	}
}

func TestContactCreate_BlankFirstNameAndNicknameValidationError(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "ccreate-blank-name@example.com")
	vault := ts.createTestVault(t, token, "Blank Contact Vault")

	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/contacts",
		`{"first_name":"   ","nickname":"\t"}`, token)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Error == nil || resp.Error.Code != "VALIDATION_ERROR" {
		t.Fatalf("expected VALIDATION_ERROR, got %+v", resp.Error)
	}
}

func TestContactCreate_FirstMetThroughMissingReturnsNotFound(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "ccreate-missing-first-met@example.com")
	vault := ts.createTestVault(t, token, "Create Contact Vault")

	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/contacts",
		`{"first_name":"Alice","first_met_through_contact_id":"00000000-0000-0000-0000-000000000000"}`, token)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
	if resp.Error == nil || resp.Error.Code != "NOT_FOUND" {
		t.Fatalf("expected NOT_FOUND error, got %+v", resp.Error)
	}
}

func TestContactStayInTouchFields_CreateUpdateAndCatchUp(t *testing.T) {
	ts := setupTestServer(t)
	token, auth := ts.registerTestUser(t, "contact-stay-in-touch@example.com")
	vault := ts.createTestVault(t, token, "Stay In Touch Vault")

	createLastTalkedTo := "2026-01-15T10:30:00Z"
	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/contacts",
		`{"first_name":"Stay","last_talked_to":"`+createLastTalkedTo+`","stay_in_touch_frequency_days":30}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create contact: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var created contactData
	if err := json.Unmarshal(resp.Data, &created); err != nil {
		t.Fatalf("failed to parse created contact: %v", err)
	}
	if created.LastTalkedTo == nil || created.LastTalkedTo.Format(time.RFC3339) != createLastTalkedTo {
		t.Fatalf("expected last_talked_to %s, got %v", createLastTalkedTo, created.LastTalkedTo)
	}
	if created.StayInTouchFrequencyDays == nil || *created.StayInTouchFrequencyDays != 30 {
		t.Fatalf("expected stay_in_touch_frequency_days 30, got %v", created.StayInTouchFrequencyDays)
	}
	if created.StayInTouchTriggerDate == nil || created.StayInTouchTriggerDate.Format(time.RFC3339) != "2026-02-14T10:30:00Z" {
		t.Fatalf("expected trigger date 2026-02-14T10:30:00Z, got %v", created.StayInTouchTriggerDate)
	}

	updateLastTalkedTo := "2026-02-01T08:00:00Z"
	rec = ts.doRequest(http.MethodPut, "/api/vaults/"+vault.ID+"/contacts/"+created.ID,
		`{"first_name":"StayUpdated","last_talked_to":"`+updateLastTalkedTo+`","stay_in_touch_frequency_days":7}`, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("update contact: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var updated contactData
	if err := json.Unmarshal(resp.Data, &updated); err != nil {
		t.Fatalf("failed to parse updated contact: %v", err)
	}
	if updated.StayInTouchTriggerDate == nil || updated.StayInTouchTriggerDate.Format(time.RFC3339) != "2026-02-08T08:00:00Z" {
		t.Fatalf("expected updated trigger date 2026-02-08T08:00:00Z, got %v", updated.StayInTouchTriggerDate)
	}

	viewer := createSecondUser(t, ts, auth.User.AccountID, "contact-stay-in-touch-viewer@example.com", false)
	addUserToVault(t, ts, viewer.ID, vault.ID, models.PermissionViewer)
	viewerToken := generateJWT(viewer.ID, viewer.AccountID, viewer.Email, false, false)
	rec = ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/contacts/"+created.ID+"/catchUp", "", viewerToken)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer mark caught up: expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	editor := createSecondUser(t, ts, auth.User.AccountID, "contact-stay-in-touch-editor@example.com", false)
	addUserToVault(t, ts, editor.ID, vault.ID, models.PermissionEditor)
	editorToken := generateJWT(editor.ID, editor.AccountID, editor.Email, false, false)
	rec = ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/contacts/"+created.ID+"/catchUp", "", editorToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("mark caught up: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var caughtUp contactData
	if err := json.Unmarshal(resp.Data, &caughtUp); err != nil {
		t.Fatalf("failed to parse caught-up contact: %v", err)
	}
	if caughtUp.LastTalkedTo == nil || time.Since(*caughtUp.LastTalkedTo) > time.Minute {
		t.Fatalf("expected last_talked_to near now, got %v", caughtUp.LastTalkedTo)
	}
	wantTriggerDate := caughtUp.LastTalkedTo.AddDate(0, 0, 7)
	if caughtUp.StayInTouchTriggerDate == nil || !caughtUp.StayInTouchTriggerDate.Equal(wantTriggerDate) {
		t.Fatalf("expected caught-up trigger date %v, got %v", wantTriggerDate, caughtUp.StayInTouchTriggerDate)
	}
}

func TestContactCreate_ValidationError(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "cval@example.com")
	vault := ts.createTestVault(t, token, "Validation Vault")

	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/contacts",
		`{"first_name":"","last_name":"NoFirst"}`, token)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Error == nil || resp.Error.Code != "VALIDATION_ERROR" {
		t.Errorf("expected VALIDATION_ERROR, got %+v", resp.Error)
	}
}

func TestContactCreate_InvalidFirstMetPrecisionReturnsValidationError(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "cval-first-met@example.com")
	vault := ts.createTestVault(t, token, "Validation First Met Vault")

	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/contacts",
		`{"first_name":"John","first_met_date_precision":"month_day","first_met_month":5,"first_met_day":15}`, token)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Error == nil || resp.Error.Code != "VALIDATION_ERROR" {
		t.Errorf("expected VALIDATION_ERROR, got %+v", resp.Error)
	}
}

func TestContactCreate_Unauthorized(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "cunauth@example.com")
	vault := ts.createTestVault(t, token, "Unauth Vault")

	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/contacts",
		`{"first_name":"No","last_name":"Auth"}`, "")

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestContactGet_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "cget@example.com")
	vault := ts.createTestVault(t, token, "Get Contact Vault")
	contact := ts.createTestContact(t, token, vault.ID, "GetMe")

	rec := ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/contacts/"+contact.ID, "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var data contactData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse contact data: %v", err)
	}
	if data.FirstName != "GetMe" {
		t.Errorf("expected first_name=GetMe, got %s", data.FirstName)
	}
	if data.ID != contact.ID {
		t.Errorf("expected id=%s, got %s", contact.ID, data.ID)
	}
}

func TestContactGet_NotFound(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "cnotfound@example.com")
	vault := ts.createTestVault(t, token, "NotFound Vault")

	rec := ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/contacts/nonexistent-id", "", token)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Error == nil || resp.Error.Code != "NOT_FOUND" {
		t.Errorf("expected NOT_FOUND, got %+v", resp.Error)
	}
}

func TestContactUpdate_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "cupdate@example.com")
	vault := ts.createTestVault(t, token, "Update Contact Vault")
	contact := ts.createTestContact(t, token, vault.ID, "OldName")

	rec := ts.doRequest(http.MethodPut, "/api/vaults/"+vault.ID+"/contacts/"+contact.ID,
		`{"first_name":"NewName","last_name":"Updated","middle_name":"Mid","maiden_name":"OldFamily","prefix":"Dr.","suffix":"Sr."}`, token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var data contactData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse contact data: %v", err)
	}
	if data.FirstName != "NewName" {
		t.Errorf("expected first_name=NewName, got %s", data.FirstName)
	}
	if data.LastName != "Updated" {
		t.Errorf("expected last_name=Updated, got %s", data.LastName)
	}
	if data.MiddleName != "Mid" {
		t.Errorf("expected middle_name=Mid, got %s", data.MiddleName)
	}
	if data.MaidenName != "OldFamily" {
		t.Errorf("expected maiden_name=OldFamily, got %s", data.MaidenName)
	}
	if data.Prefix != "Dr." {
		t.Errorf("expected prefix=Dr., got %s", data.Prefix)
	}
	if data.Suffix != "Sr." {
		t.Errorf("expected suffix=Sr., got %s", data.Suffix)
	}
}

func TestContactCreateAndUpdateImportantDates(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "contact-profile-dates@example.com")
	vault := ts.createTestVault(t, token, "Contact Profile Dates")
	var birthdateType models.ContactImportantDateType
	if err := ts.db.Where("vault_id = ? AND internal_type = ?", vault.ID, "birthdate").First(&birthdateType).Error; err != nil {
		t.Fatalf("find birthdate type: %v", err)
	}
	var anniversaryType models.ContactImportantDateType
	if err := ts.db.Where("vault_id = ? AND label = ?", vault.ID, "Anniversary").First(&anniversaryType).Error; err != nil {
		t.Fatalf("find anniversary type: %v", err)
	}

	createBody := fmt.Sprintf(`{"first_name":"Profile","important_dates":[{"label":"Birthdate","date_precision":"full","year":1990,"month":6,"day":15,"contact_important_date_type_id":%d,"remind_me":true}]}`, birthdateType.ID)
	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/contacts", createBody, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create contact with dates: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var created dto.ContactResponse
	if err := json.Unmarshal(parseResponse(t, rec).Data, &created); err != nil {
		t.Fatalf("parse created contact: %v", err)
	}
	if created.Birthdate == nil || created.Birthdate.Year == nil || *created.Birthdate.Year != 1990 {
		t.Fatalf("expected structured birthdate, got %+v", created.Birthdate)
	}
	if len(created.ImportantDates) != 1 {
		t.Fatalf("expected one important date, got %d", len(created.ImportantDates))
	}

	updateBody := fmt.Sprintf(`{"first_name":"Profile","important_date_changes":{"create":[{"label":"Wedding anniversary","date_precision":"month_day","month":9,"day":6,"contact_important_date_type_id":%d}],"update":[{"id":%d,"important_date":{"label":"Birthdate","date_precision":"full","year":1991,"month":6,"day":15,"contact_important_date_type_id":%d,"remind_me":true}}],"delete":[]}}`, anniversaryType.ID, created.ImportantDates[0].ID, birthdateType.ID)
	rec = ts.doRequest(http.MethodPut, "/api/vaults/"+vault.ID+"/contacts/"+created.ID, updateBody, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("update contact dates: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var updated dto.ContactResponse
	if err := json.Unmarshal(parseResponse(t, rec).Data, &updated); err != nil {
		t.Fatalf("parse updated contact: %v", err)
	}
	if updated.Birthdate == nil || updated.Birthdate.Year == nil || *updated.Birthdate.Year != 1991 {
		t.Fatalf("expected updated birthdate, got %+v", updated.Birthdate)
	}
	if len(updated.ImportantDates) != 2 {
		t.Fatalf("expected two important dates, got %d", len(updated.ImportantDates))
	}
}

func TestContactUpdate_NicknameOnlySuccess(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "cupdate-nickname-only@example.com")
	vault := ts.createTestVault(t, token, "Update Nickname Vault")
	contact := ts.createTestContact(t, token, vault.ID, "OldName")

	rec := ts.doRequest(http.MethodPut, "/api/vaults/"+vault.ID+"/contacts/"+contact.ID,
		`{"first_name":"","nickname":"Updated Handle"}`, token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var data contactData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse contact data: %v", err)
	}
	if data.FirstName != "" {
		t.Fatalf("expected empty first_name, got %q", data.FirstName)
	}
	if data.Nickname != "Updated Handle" {
		t.Fatalf("expected nickname Updated Handle, got %q", data.Nickname)
	}
}

func TestContactUpdate_BlankFirstNameAndNicknameValidationError(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "cupdate-blank-name@example.com")
	vault := ts.createTestVault(t, token, "Update Blank Vault")
	contact := ts.createTestContact(t, token, vault.ID, "OldName")

	rec := ts.doRequest(http.MethodPut, "/api/vaults/"+vault.ID+"/contacts/"+contact.ID,
		`{"first_name":"   ","nickname":"\n"}`, token)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Error == nil || resp.Error.Code != "VALIDATION_ERROR" {
		t.Fatalf("expected VALIDATION_ERROR, got %+v", resp.Error)
	}
}

func TestContactUpdate_InvalidFirstMetPrecisionReturnsValidationError(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "cupdate-invalid-first-met@example.com")
	vault := ts.createTestVault(t, token, "Update Invalid First Met Vault")
	contact := ts.createTestContact(t, token, vault.ID, "OldName")

	rec := ts.doRequest(http.MethodPut, "/api/vaults/"+vault.ID+"/contacts/"+contact.ID,
		`{"first_name":"OldName","first_met_date_precision":"month_day","first_met_month":5,"first_met_day":15}`, token)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Error == nil || resp.Error.Code != "VALIDATION_ERROR" {
		t.Fatalf("expected VALIDATION_ERROR, got %+v", resp.Error)
	}

	protected := ts.createTestContact(t, token, vault.ID, "Protected")
	if err := ts.db.Model(&models.Contact{}).Where("id = ?", protected.ID).Updates(map[string]interface{}{"listed": false, "can_be_deleted": false}).Error; err != nil {
		t.Fatalf("protect contact: %v", err)
	}

	rec = ts.doRequest(http.MethodPut, "/api/vaults/"+vault.ID+"/contacts/"+protected.ID,
		`{"first_name":"Protected","listed":true,"needs_verification":false}`, token)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for forbidden promotion, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	if resp.Error == nil || resp.Error.Code != "VALIDATION_ERROR" {
		t.Fatalf("expected VALIDATION_ERROR for forbidden promotion, got %+v", resp.Error)
	}
}

func TestContactDelete_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "cdelete@example.com")
	vault := ts.createTestVault(t, token, "Delete Contact Vault")
	contact := ts.createTestContact(t, token, vault.ID, "DeleteMe")

	rec := ts.doRequest(http.MethodDelete, "/api/vaults/"+vault.ID+"/contacts/"+contact.ID, "", token)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	rec2 := ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/contacts/"+contact.ID, "", token)
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d: %s", rec2.Code, rec2.Body.String())
	}
}

func TestContactList_WithSearch(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "csearch@example.com")
	vault := ts.createTestVault(t, token, "Search Vault")
	ts.createTestContact(t, token, vault.ID, "Alice")
	ts.createTestContact(t, token, vault.ID, "Bob")

	rec := ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/contacts?search=Alice", "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var contacts []contactData
	if err := json.Unmarshal(resp.Data, &contacts); err != nil {
		t.Fatalf("failed to parse contacts: %v", err)
	}
	if len(contacts) != 1 {
		t.Errorf("expected 1 contact matching 'Alice', got %d", len(contacts))
	}
	if len(contacts) > 0 && contacts[0].FirstName != "Alice" {
		t.Errorf("expected first_name=Alice, got %s", contacts[0].FirstName)
	}
}

func TestContactList_VaultAccessForbidden(t *testing.T) {
	ts := setupTestServer(t)
	token1, _ := ts.registerTestUser(t, "owner@example.com")
	vault := ts.createTestVault(t, token1, "Private Vault")

	token2, _ := ts.registerTestUser(t, "intruder@example.com")

	rec := ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/contacts", "", token2)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestContactList_Pagination(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "cpage@example.com")
	vault := ts.createTestVault(t, token, "Pagination Vault")

	ts.createTestContact(t, token, vault.ID, "Contact1")
	ts.createTestContact(t, token, vault.ID, "Contact2")
	ts.createTestContact(t, token, vault.ID, "Contact3")

	rec := ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/contacts?page=1&per_page=2", "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var contacts []contactData
	if err := json.Unmarshal(resp.Data, &contacts); err != nil {
		t.Fatalf("failed to parse contacts: %v", err)
	}
	if len(contacts) != 2 {
		t.Errorf("expected 2 contacts on page 1, got %d", len(contacts))
	}
	if resp.Meta == nil {
		t.Fatal("expected meta")
	}
	if resp.Meta.Total != 3 {
		t.Errorf("expected total=3, got %d", resp.Meta.Total)
	}
	if resp.Meta.TotalPages != 2 {
		t.Errorf("expected total_pages=2, got %d", resp.Meta.TotalPages)
	}

	rec2 := ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/contacts?page=2&per_page=2", "", token)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec2.Code, rec2.Body.String())
	}
	resp2 := parseResponse(t, rec2)
	var contacts2 []contactData
	if err := json.Unmarshal(resp2.Data, &contacts2); err != nil {
		t.Fatalf("failed to parse contacts: %v", err)
	}
	if len(contacts2) != 1 {
		t.Errorf("expected 1 contact on page 2, got %d", len(contacts2))
	}
}

func TestContactList_FilterArchived(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "cfilter@example.com")
	vault := ts.createTestVault(t, token, "Filter Vault")

	// Create 2 active contacts
	ts.createTestContact(t, token, vault.ID, "Alice")
	ts.createTestContact(t, token, vault.ID, "Bob")

	// Create 1 contact and archive it
	charlie := ts.createTestContact(t, token, vault.ID, "Charlie")
	rec := ts.doRequest(http.MethodPut, "/api/vaults/"+vault.ID+"/contacts/"+charlie.ID+"/archive", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("archive failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Default (no filter) should return only active
	rec = ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/contacts", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var contacts []contactData
	if err := json.Unmarshal(resp.Data, &contacts); err != nil {
		t.Fatalf("failed to parse contacts: %v", err)
	}
	if len(contacts) != 2 {
		t.Errorf("expected 2 active contacts with default filter, got %d", len(contacts))
	}

	// filter=archived should return only archived
	rec = ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/contacts?filter=archived", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var archived []contactData
	if err := json.Unmarshal(resp.Data, &archived); err != nil {
		t.Fatalf("failed to parse contacts: %v", err)
	}
	if len(archived) != 1 {
		t.Errorf("expected 1 archived contact, got %d", len(archived))
	}
	if len(archived) > 0 && archived[0].FirstName != "Charlie" {
		t.Errorf("expected archived contact 'Charlie', got '%s'", archived[0].FirstName)
	}

	// filter=all should return all 3
	rec = ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/contacts?filter=all", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var all []contactData
	if err := json.Unmarshal(resp.Data, &all); err != nil {
		t.Fatalf("failed to parse contacts: %v", err)
	}
	if len(all) != 3 {
		t.Errorf("expected 3 contacts with filter=all, got %d", len(all))
	}
	if resp.Meta == nil {
		t.Fatal("expected meta")
	}
	if resp.Meta.Total != 3 {
		t.Errorf("expected total=3, got %d", resp.Meta.Total)
	}
}

func TestDashboardCatchUp_ReturnsDuePrompts(t *testing.T) {
	ts := setupTestServer(t)
	token, auth := ts.registerTestUser(t, "dashboard-catch-up@example.com")
	vault := ts.createTestVault(t, token, "Dashboard Catch Up Vault")
	now := time.Now().UTC()

	createCatchUpContact := func(firstName string, daysAgo int, frequencyDays int) contactData {
		lastTalkedTo := now.AddDate(0, 0, -daysAgo).Format(time.RFC3339)
		rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/contacts",
			fmt.Sprintf(`{"first_name":"%s","last_talked_to":"%s","stay_in_touch_frequency_days":%d}`, firstName, lastTalkedTo, frequencyDays), token)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %s: expected 201, got %d: %s", firstName, rec.Code, rec.Body.String())
		}
		resp := parseResponse(t, rec)
		var contact contactData
		if err := json.Unmarshal(resp.Data, &contact); err != nil {
			t.Fatalf("parse %s contact: %v", firstName, err)
		}
		return contact
	}

	veryOverdue := createCatchUpContact("VeryOverdue", 90, 30)
	lessOverdue := createCatchUpContact("LessOverdue", 40, 20)
	createCatchUpContact("NotDue", 5, 30)
	archived := createCatchUpContact("Archived", 100, 10)
	rec := ts.doRequest(http.MethodPut, "/api/vaults/"+vault.ID+"/contacts/"+archived.ID+"/archive", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("archive contact: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/contacts", `{"first_name":"NoLastTalkedTo"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create no-last-talked-to contact: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/dashboard/catchUp", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("catch-up dashboard: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var prompts []catchUpPromptData
	if err := json.Unmarshal(resp.Data, &prompts); err != nil {
		t.Fatalf("failed to parse catch-up prompts: %v", err)
	}
	if len(prompts) != 2 {
		t.Fatalf("expected 2 catch-up prompts, got %d: %+v", len(prompts), prompts)
	}
	if prompts[0].ContactID != veryOverdue.ID || prompts[1].ContactID != lessOverdue.ID {
		t.Fatalf("expected prompts sorted by priority VeryOverdue then LessOverdue, got %+v", prompts)
	}
	if prompts[0].DaysSinceLastContact < 89 || prompts[0].DaysSinceLastContact > 90 {
		t.Fatalf("expected days_since_last_contact near 90, got %d", prompts[0].DaysSinceLastContact)
	}
	if prompts[0].DaysOverdue < 59 || prompts[0].DaysOverdue > 60 {
		t.Fatalf("expected days_overdue near 60, got %d", prompts[0].DaysOverdue)
	}
	if prompts[0].PriorityScore < 1.96 || prompts[0].PriorityScore > 2.01 {
		t.Fatalf("expected priority_score near 2.0, got %f", prompts[0].PriorityScore)
	}

	viewer := createSecondUser(t, ts, auth.User.AccountID, "dashboard-catch-up-viewer@example.com", false)
	addUserToVault(t, ts, viewer.ID, vault.ID, models.PermissionViewer)
	viewerToken := generateJWT(viewer.ID, viewer.AccountID, viewer.Email, false, false)
	rec = ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/dashboard/catchUp", "", viewerToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("viewer catch-up dashboard: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

// ==================== Notes ====================

func TestNoteCreate_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "note-create@example.com")
	vault := ts.createTestVault(t, token, "Note Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")

	rec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/notes",
		`{"title":"Test Note","body":"Note body"}`, token)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var itemData map[string]interface{}
	if err := json.Unmarshal(resp.Data, &itemData); err != nil {
		t.Fatalf("failed to parse note data: %v", err)
	}
	if itemData["title"] != "Test Note" {
		t.Errorf("expected title=Test Note, got %v", itemData["title"])
	}
	if itemData["body"] != "Note body" {
		t.Errorf("expected body=Note body, got %v", itemData["body"])
	}
}

func TestNoteUntitledCreateUpdateAndBodyRequired(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "note-untitled@example.com")
	vault := ts.createTestVault(t, token, "Untitled Notes")
	contact := ts.createTestContact(t, token, vault.ID, "John")
	path := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/notes"

	created := ts.doRequest(http.MethodPost, path, `{"body":"A quick fact"}`, token)
	if created.Code != http.StatusCreated {
		t.Fatalf("untitled create: %d %s", created.Code, created.Body.String())
	}
	var note dto.NoteResponse
	if err := json.Unmarshal(parseResponse(t, created).Data, &note); err != nil {
		t.Fatal(err)
	}
	if note.Title != "" || note.Body != "A quick fact" {
		t.Fatalf("untitled create response = %+v", note)
	}
	var stored models.Note
	if err := ts.db.First(&stored, note.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Title != nil {
		t.Fatalf("stored title = %v, want NULL", stored.Title)
	}

	named := ts.doRequest(http.MethodPut, fmt.Sprintf("%s/%d", path, note.ID),
		`{"title":"Temporary title","body":"A quick fact"}`, token)
	if named.Code != http.StatusOK {
		t.Fatalf("named update: %d %s", named.Code, named.Body.String())
	}

	updated := ts.doRequest(http.MethodPut, fmt.Sprintf("%s/%d", path, note.ID),
		`{"body":"An updated fact"}`, token)
	if updated.Code != http.StatusOK {
		t.Fatalf("untitled update: %d %s", updated.Code, updated.Body.String())
	}
	if err := json.Unmarshal(parseResponse(t, updated).Data, &note); err != nil {
		t.Fatal(err)
	}
	if note.Title != "" || note.Body != "An updated fact" {
		t.Fatalf("untitled update response = %+v", note)
	}
	if err := ts.db.First(&stored, note.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Title != nil {
		t.Fatalf("stored title after removal = %v, want NULL", stored.Title)
	}
	for _, payload := range []string{`{"title":"Has title"}`, `{"body":"   \n\t"}`} {
		invalid := ts.doRequest(http.MethodPost, path, payload, token)
		if invalid.Code != http.StatusUnprocessableEntity {
			t.Errorf("create %s: got %d, want 422", payload, invalid.Code)
		}
		invalid = ts.doRequest(http.MethodPut, fmt.Sprintf("%s/%d", path, note.ID), payload, token)
		if invalid.Code != http.StatusUnprocessableEntity {
			t.Errorf("update %s: got %d, want 422", payload, invalid.Code)
		}
	}
}

func TestNoteCreate_Markdown(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "note-markdown@example.com")
	vault := ts.createTestVault(t, token, "Markdown Note Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")
	path := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/notes"

	rec := ts.doRequest(http.MethodPost, path,
		`{"title":"Markdown","body":"**bold** <script>alert(1)</script>","body_format":"markdown"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var note dto.NoteResponse
	if err := json.Unmarshal(resp.Data, &note); err != nil {
		t.Fatalf("parse Markdown note: %v", err)
	}
	if note.BodyFormat != "markdown" || !strings.Contains(note.RenderedBody, "<strong>bold</strong>") || strings.Contains(note.RenderedBody, "<script>") {
		t.Fatalf("Markdown note response = %+v", note)
	}

	badFormat := ts.doRequest(http.MethodPost, path,
		`{"title":"Bad","body":"content","body_format":"html"}`, token)
	if badFormat.Code != http.StatusBadRequest {
		t.Fatalf("invalid format: expected 400, got %d: %s", badFormat.Code, badFormat.Body.String())
	}
}

func TestNoteList_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "note-list@example.com")
	vault := ts.createTestVault(t, token, "Note List Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")
	basePath := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/notes"

	ts.doRequest(http.MethodPost, basePath, `{"title":"Note 1","body":"Body 1"}`, token)
	ts.doRequest(http.MethodPost, basePath, `{"title":"Note 2","body":"Body 2"}`, token)

	rec := ts.doRequest(http.MethodGet, basePath, "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var items []json.RawMessage
	if err := json.Unmarshal(resp.Data, &items); err != nil {
		t.Fatalf("failed to parse note list: %v", err)
	}
	if len(items) != 2 {
		t.Errorf("expected 2 notes, got %d", len(items))
	}
}

func TestNoteUpdate_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "note-update@example.com")
	vault := ts.createTestVault(t, token, "Note Update Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")
	basePath := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/notes"

	createRec := ts.doRequest(http.MethodPost, basePath, `{"title":"Old Title","body":"Old body"}`, token)
	createResp := parseResponse(t, createRec)
	var noteData map[string]interface{}
	json.Unmarshal(createResp.Data, &noteData)
	noteID := fmt.Sprintf("%v", noteData["id"])

	rec := ts.doRequest(http.MethodPut, basePath+"/"+noteID,
		`{"title":"New Title","body":"New body"}`, token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var updated map[string]interface{}
	json.Unmarshal(resp.Data, &updated)
	if updated["title"] != "New Title" {
		t.Errorf("expected title=New Title, got %v", updated["title"])
	}
	if updated["body"] != "New body" {
		t.Errorf("expected body=New body, got %v", updated["body"])
	}
}

func TestNoteDelete_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "note-delete@example.com")
	vault := ts.createTestVault(t, token, "Note Delete Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")
	basePath := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/notes"

	createRec := ts.doRequest(http.MethodPost, basePath, `{"title":"Delete Me","body":"Bye"}`, token)
	createResp := parseResponse(t, createRec)
	var noteData map[string]interface{}
	json.Unmarshal(createResp.Data, &noteData)
	noteID := fmt.Sprintf("%v", noteData["id"])

	rec := ts.doRequest(http.MethodDelete, basePath+"/"+noteID, "", token)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	listRec := ts.doRequest(http.MethodGet, basePath, "", token)
	listResp := parseResponse(t, listRec)
	var items []json.RawMessage
	json.Unmarshal(listResp.Data, &items)
	if len(items) != 0 {
		t.Errorf("expected 0 notes after delete, got %d", len(items))
	}
}

// Issue #331: notes are reordered one place at a time through the move route.
func TestNoteMove_ReordersList(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "note-move@example.com")
	vault := ts.createTestVault(t, token, "Note Move Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")
	basePath := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/notes"

	ids := map[string]string{}
	for _, title := range []string{"First", "Second"} {
		rec := ts.doRequest(http.MethodPost, basePath, `{"title":"`+title+`","body":"text"}`, token)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %s: %d %s", title, rec.Code, rec.Body.String())
		}
		var note struct {
			ID uint `json:"id"`
		}
		if err := json.Unmarshal(parseResponse(t, rec).Data, &note); err != nil {
			t.Fatalf("decode note: %v", err)
		}
		ids[title] = fmt.Sprint(note.ID)
	}
	listTitles := func() []string {
		var notes []struct {
			Title string `json:"title"`
		}
		if err := json.Unmarshal(parseResponse(t, ts.doRequest(http.MethodGet, basePath, "", token)).Data, &notes); err != nil {
			t.Fatalf("decode notes: %v", err)
		}
		titles := make([]string, len(notes))
		for i, note := range notes {
			titles[i] = note.Title
		}
		return titles
	}
	// Both notes are created within the same second; the newer id lists first.
	if got := fmt.Sprint(listTitles()); got != "[Second First]" {
		t.Fatalf("expected newest first before moving, got %s", got)
	}

	rec := ts.doRequest(http.MethodPost, basePath+"/"+ids["First"]+"/move", `{"direction":"up"}`, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var moved struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &moved); err != nil || moved.Title != "First" {
		t.Fatalf("expected the moved note in the response, got %s", rec.Body.String())
	}
	if got := fmt.Sprint(listTitles()); got != "[First Second]" {
		t.Fatalf("expected the moved note first, got %s", got)
	}

	rec = ts.doRequest(http.MethodPost, basePath+"/"+ids["First"]+"/move", `{"direction":"sideways"}`, token)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for an unknown direction, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = ts.doRequest(http.MethodPost, basePath+"/999999/move", `{"direction":"up"}`, token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for an unknown note, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := fmt.Sprint(listTitles()); got != "[First Second]" {
		t.Fatalf("rejected moves changed the order: %s", got)
	}
}

// ==================== Tasks ====================

func TestTaskCreate_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "task-create@example.com")
	vault := ts.createTestVault(t, token, "Task Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")

	rec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/tasks",
		`{"label":"Test Task","description":"Task desc"}`, token)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
}

func TestVaultTaskCreateRecordsFeedThroughRegisteredRoutes(t *testing.T) {
	// Given
	ts := setupTestServer(t)
	token, auth := ts.registerTestUser(t, "vault-task-feed@example.com")
	vault := ts.createTestVault(t, token, "Vault Task Feed Vault")
	contact := ts.createTestContact(t, token, vault.ID, "Feed Contact")

	// When
	createRec := ts.doRequest(
		http.MethodPost,
		fmt.Sprintf("/api/vaults/%s/tasks", vault.ID),
		fmt.Sprintf(`{"label":"Send birthday card","contact_ids":["%s"]}`, contact.ID),
		token,
	)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create vault task: status=%d body=%s", createRec.Code, createRec.Body.String())
	}
	createResp := parseResponse(t, createRec)
	var task struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(createResp.Data, &task); err != nil {
		t.Fatalf("unmarshal created vault task: %v", err)
	}

	// Then
	var feedItems []models.ContactFeedItem
	if err := ts.db.Where(
		"vault_id = ? AND contact_id = ? AND action = ? AND feedable_id = ? AND feedable_type = ?",
		vault.ID,
		contact.ID,
		services.ActionTaskCreated,
		task.ID,
		"ContactTask",
	).Find(&feedItems).Error; err != nil {
		t.Fatalf("load task feed item: %v", err)
	}
	if len(feedItems) != 1 {
		t.Fatalf("task feed items = %d, want 1", len(feedItems))
	}
	feedItem := feedItems[0]
	if feedItem.AuthorID == nil || *feedItem.AuthorID != auth.User.ID {
		t.Fatalf("feed author_id = %v, want %q", feedItem.AuthorID, auth.User.ID)
	}
	if feedItem.Description == nil || *feedItem.Description != "Created task: Send birthday card" {
		t.Fatalf("feed description = %v, want %q", feedItem.Description, "Created task: Send birthday card")
	}
}

func TestTaskList_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "task-list@example.com")
	vault := ts.createTestVault(t, token, "Task List Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")
	basePath := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/tasks"

	ts.doRequest(http.MethodPost, basePath, `{"label":"Task 1","description":"Desc 1"}`, token)
	ts.doRequest(http.MethodPost, basePath, `{"label":"Task 2","description":"Desc 2"}`, token)

	rec := ts.doRequest(http.MethodGet, basePath, "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var items []json.RawMessage
	if err := json.Unmarshal(resp.Data, &items); err != nil {
		t.Fatalf("failed to parse task list: %v", err)
	}
	if len(items) != 2 {
		t.Errorf("expected 2 tasks, got %d", len(items))
	}
}

func TestTaskToggle_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "task-toggle@example.com")
	vault := ts.createTestVault(t, token, "Task Toggle Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")
	basePath := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/tasks"

	createRec := ts.doRequest(http.MethodPost, basePath, `{"label":"Toggle Task","description":"Toggle desc"}`, token)
	createResp := parseResponse(t, createRec)
	var taskData map[string]interface{}
	json.Unmarshal(createResp.Data, &taskData)
	taskID := fmt.Sprintf("%v", taskData["id"])

	rec := ts.doRequest(http.MethodPut, basePath+"/"+taskID+"/toggle", "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
}

// ==================== Reminders ====================

func TestReminderCreate_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "reminder-create@example.com")
	vault := ts.createTestVault(t, token, "Reminder Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")

	rec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/reminders",
		`{"label":"Birthday","day":15,"month":6,"type":"one_time"}`, token)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
}

func TestVaultReminderOptionalNextOccurrence(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "calendar-contract@example.com")
	vault := ts.createTestVault(t, token, "Schedule")
	contact := ts.createTestContact(t, token, vault.ID, "Reader")
	base := "/api/vaults/" + vault.ID
	for _, year := range []int{2000, 2099} {
		rec := ts.doRequest(http.MethodPost, base+"/contacts/"+contact.ID+"/reminders", fmt.Sprintf(`{"label":"Visit","day":3,"month":2,"year":%d,"type":"one_time"}`, year), token)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %d: %s", rec.Code, rec.Body.String())
		}
	}
	rec := ts.doRequest(http.MethodGet, base+"/reminders", "", token)
	var rows []map[string]any
	if rec.Code != http.StatusOK || json.Unmarshal(parseResponse(t, rec).Data, &rows) != nil || len(rows) != 2 || rows[0]["next_occurrence"] != "2099-02-03" {
		t.Fatalf("unexpected reminder response %d: %s", rec.Code, rec.Body.String())
	}
	if _, ok := rows[1]["next_occurrence"]; ok {
		t.Errorf("expected absent next_occurrence on historical reminder: %v", rows[1])
	}
}

func TestReminderList_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "reminder-list@example.com")
	vault := ts.createTestVault(t, token, "Reminder List Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")
	basePath := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/reminders"

	ts.doRequest(http.MethodPost, basePath, `{"label":"Reminder 1","day":1,"month":1,"type":"one_time"}`, token)
	ts.doRequest(http.MethodPost, basePath, `{"label":"Reminder 2","day":2,"month":2,"type":"one_time"}`, token)

	rec := ts.doRequest(http.MethodGet, basePath, "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var items []json.RawMessage
	if err := json.Unmarshal(resp.Data, &items); err != nil {
		t.Fatalf("failed to parse reminder list: %v", err)
	}
	if len(items) != 2 {
		t.Errorf("expected 2 reminders, got %d", len(items))
	}
}

// ==================== Calls ====================

func TestCallCreate_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "call-create@example.com")
	vault := ts.createTestVault(t, token, "Call Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")

	rec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/calls",
		`{"called_at":"2024-01-15T10:00:00Z","description":"Quick chat","type":"audio","who_initiated":"me"}`, token)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
}

func TestCallList_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "call-list@example.com")
	vault := ts.createTestVault(t, token, "Call List Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")
	basePath := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/calls"

	ts.doRequest(http.MethodPost, basePath, `{"called_at":"2024-01-15T10:00:00Z","description":"Call 1","type":"audio","who_initiated":"me"}`, token)
	ts.doRequest(http.MethodPost, basePath, `{"called_at":"2024-01-16T10:00:00Z","description":"Call 2","type":"audio","who_initiated":"me"}`, token)

	rec := ts.doRequest(http.MethodGet, basePath, "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var items []json.RawMessage
	if err := json.Unmarshal(resp.Data, &items); err != nil {
		t.Fatalf("failed to parse call list: %v", err)
	}
	if len(items) != 2 {
		t.Errorf("expected 2 calls, got %d", len(items))
	}
}

// ==================== Goals ====================

func TestGoalCreate_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "goal-create@example.com")
	vault := ts.createTestVault(t, token, "Goal Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")

	rec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/goals",
		`{"name":"Exercise daily"}`, token)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
}

func TestGoalGet_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "goal-get@example.com")
	vault := ts.createTestVault(t, token, "Goal Get Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")
	basePath := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/goals"

	createRec := ts.doRequest(http.MethodPost, basePath, `{"name":"Exercise daily"}`, token)
	createResp := parseResponse(t, createRec)
	var goalData map[string]interface{}
	json.Unmarshal(createResp.Data, &goalData)
	goalID := fmt.Sprintf("%v", goalData["id"])

	rec := ts.doRequest(http.MethodGet, basePath+"/"+goalID, "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var fetched map[string]interface{}
	json.Unmarshal(resp.Data, &fetched)
	if fetched["name"] != "Exercise daily" {
		t.Errorf("expected name=Exercise daily, got %v", fetched["name"])
	}
}

// ==================== Loans ====================

func TestLoanCreate_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "loan-create@example.com")
	vault := ts.createTestVault(t, token, "Loan Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")

	rec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/loans",
		`{"name":"Book loan","type":"debt","amount_lent":50}`, token)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var created dto.LoanResponse
	if err := json.Unmarshal(resp.Data, &created); err != nil {
		t.Fatalf("failed to parse created loan: %v", err)
	}
	if created.Category != "money" {
		t.Fatalf("expected default category=money, got %q", created.Category)
	}
	if created.AmountLent == nil || *created.AmountLent != 50 {
		t.Fatalf("expected amount_lent=50, got %v", created.AmountLent)
	}
}

func TestLoanCreateItem_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "loan-create-item@example.com")
	vault := ts.createTestVault(t, token, "Item Loan Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")

	body := `{"name":"Board game loan","type":"lent","category":"item","item_name":"Catan","quantity":2,"due_at":"2026-03-12T09:00:00Z"}`
	rec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/loans",
		body, token)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var created dto.LoanResponse
	if err := json.Unmarshal(resp.Data, &created); err != nil {
		t.Fatalf("failed to parse created loan: %v", err)
	}
	if created.Category != "item" || created.ItemName != "Catan" {
		t.Fatalf("unexpected item loan fields: %+v", created)
	}
	if created.Quantity == nil || *created.Quantity != 2 {
		t.Fatalf("expected quantity=2, got %v", created.Quantity)
	}
	if created.DueAt == nil || created.DueAt.Format(time.RFC3339) != "2026-03-12T09:00:00Z" {
		t.Fatalf("expected due_at round trip, got %v", created.DueAt)
	}
	if created.ReturnedAt != nil {
		t.Fatalf("expected returned_at nil on create, got %v", created.ReturnedAt)
	}

	toggleRec := ts.doRequest(http.MethodPut,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/loans/"+fmt.Sprintf("%d", created.ID)+"/toggle",
		"", token)
	if toggleRec.Code != http.StatusOK {
		t.Fatalf("expected toggle 200, got %d: %s", toggleRec.Code, toggleRec.Body.String())
	}
	toggleResp := parseResponse(t, toggleRec)
	var toggled dto.LoanResponse
	if err := json.Unmarshal(toggleResp.Data, &toggled); err != nil {
		t.Fatalf("failed to parse toggled loan: %v", err)
	}
	if !toggled.Settled || toggled.SettledAt == nil || toggled.ReturnedAt == nil {
		t.Fatalf("expected toggle to set settled_at and returned_at, got %+v", toggled)
	}
}

func TestLoanUpdateItem_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "loan-update-item@example.com")
	vault := ts.createTestVault(t, token, "Item Loan Update Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")
	basePath := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/loans"

	createRec := ts.doRequest(http.MethodPost, basePath, `{"name":"Tent","type":"lent","category":"item","item_name":"Tent"}`, token)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected create 201, got %d: %s", createRec.Code, createRec.Body.String())
	}
	createResp := parseResponse(t, createRec)
	var created dto.LoanResponse
	if err := json.Unmarshal(createResp.Data, &created); err != nil {
		t.Fatalf("failed to parse created loan: %v", err)
	}

	updateBody := `{"name":"Camping tent","type":"borrowed","category":"item","item_name":"Four person tent","quantity":1,"due_at":"2026-05-01T18:00:00Z"}`
	updateRec := ts.doRequest(http.MethodPut, basePath+"/"+fmt.Sprintf("%d", created.ID), updateBody, token)
	if updateRec.Code != http.StatusOK {
		t.Fatalf("expected update 200, got %d: %s", updateRec.Code, updateRec.Body.String())
	}
	updateResp := parseResponse(t, updateRec)
	var updated dto.LoanResponse
	if err := json.Unmarshal(updateResp.Data, &updated); err != nil {
		t.Fatalf("failed to parse updated loan: %v", err)
	}
	if updated.Category != "item" || updated.ItemName != "Four person tent" {
		t.Fatalf("unexpected updated item loan fields: %+v", updated)
	}
	if updated.Quantity == nil || *updated.Quantity != 1 {
		t.Fatalf("expected quantity=1, got %v", updated.Quantity)
	}
	if updated.DueAt == nil || updated.DueAt.Format(time.RFC3339) != "2026-05-01T18:00:00Z" {
		t.Fatalf("expected updated due_at round trip, got %v", updated.DueAt)
	}
}

func TestLoanToggle_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "loan-toggle@example.com")
	vault := ts.createTestVault(t, token, "Loan Toggle Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")
	basePath := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/loans"

	createRec := ts.doRequest(http.MethodPost, basePath, `{"name":"Book loan","type":"debt","amount_lent":50}`, token)
	createResp := parseResponse(t, createRec)
	var loanData map[string]interface{}
	json.Unmarshal(createResp.Data, &loanData)
	loanID := fmt.Sprintf("%v", loanData["id"])

	rec := ts.doRequest(http.MethodPut, basePath+"/"+loanID+"/toggle", "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
}

// ==================== Gifts ====================

func TestGiftCRUDLifecycle_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, auth := ts.registerTestUser(t, "gift-crud@example.com")
	vault := ts.createTestVault(t, token, "Gift Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")
	occasionIDs, stateIDs := ts.loadGiftSeedIDs(t, auth.User.AccountID)
	basePath := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/gifts"

	createBody := fmt.Sprintf(`{"name":"Birthday book","type":"given","description":"Signed edition","estimated_price":2500,"gift_occasion_id":%d,"gift_state_id":%d}`, occasionIDs[0], stateIDs[0])
	createRec := ts.doRequest(http.MethodPost, basePath, createBody, token)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}
	createResp := parseResponse(t, createRec)
	if !createResp.Success {
		t.Fatal("expected success=true")
	}
	var created dto.GiftResponse
	if err := json.Unmarshal(createResp.Data, &created); err != nil {
		t.Fatalf("failed to parse created gift: %v", err)
	}
	if created.Name != "Birthday book" || created.Type != "given" || created.Description != "Signed edition" {
		t.Fatalf("unexpected created gift: %+v", created)
	}
	if created.GiftOccasionID == nil || *created.GiftOccasionID != occasionIDs[0] {
		t.Fatalf("expected occasion %d, got %v", occasionIDs[0], created.GiftOccasionID)
	}
	if created.GiftStateID == nil || *created.GiftStateID != stateIDs[0] {
		t.Fatalf("expected state %d, got %v", stateIDs[0], created.GiftStateID)
	}
	if created.GiftOccasionLabel == "" || created.GiftStateLabel == "" {
		t.Fatalf("expected occasion/state labels, got occasion=%q state=%q", created.GiftOccasionLabel, created.GiftStateLabel)
	}

	listRec := ts.doRequest(http.MethodGet, basePath, "", token)
	if listRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", listRec.Code, listRec.Body.String())
	}
	listResp := parseResponse(t, listRec)
	var gifts []dto.GiftResponse
	if err := json.Unmarshal(listResp.Data, &gifts); err != nil {
		t.Fatalf("failed to parse gift list: %v", err)
	}
	if len(gifts) != 1 || gifts[0].ID != created.ID || gifts[0].Name != "Birthday book" {
		t.Fatalf("expected listed created gift, got %+v", gifts)
	}

	updateBody := fmt.Sprintf(`{"name":"Anniversary dinner","type":"received","description":"Restaurant voucher","estimated_price":5000,"gift_occasion_id":%d,"gift_state_id":%d}`, occasionIDs[1], stateIDs[1])
	updateRec := ts.doRequest(http.MethodPut, fmt.Sprintf("%s/%d", basePath, created.ID), updateBody, token)
	if updateRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", updateRec.Code, updateRec.Body.String())
	}
	updateResp := parseResponse(t, updateRec)
	var updated dto.GiftResponse
	if err := json.Unmarshal(updateResp.Data, &updated); err != nil {
		t.Fatalf("failed to parse updated gift: %v", err)
	}
	if updated.Name != "Anniversary dinner" || updated.Type != "received" {
		t.Fatalf("unexpected updated gift: %+v", updated)
	}
	if updated.GiftOccasionID == nil || *updated.GiftOccasionID != occasionIDs[1] {
		t.Fatalf("expected updated occasion %d, got %v", occasionIDs[1], updated.GiftOccasionID)
	}
	if updated.GiftStateID == nil || *updated.GiftStateID != stateIDs[1] {
		t.Fatalf("expected updated state %d, got %v", stateIDs[1], updated.GiftStateID)
	}

	deleteRec := ts.doRequest(http.MethodDelete, fmt.Sprintf("%s/%d", basePath, created.ID), "", token)
	if deleteRec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", deleteRec.Code, deleteRec.Body.String())
	}

	afterDeleteRec := ts.doRequest(http.MethodGet, basePath, "", token)
	if afterDeleteRec.Code != http.StatusOK {
		t.Fatalf("expected 200 after delete, got %d: %s", afterDeleteRec.Code, afterDeleteRec.Body.String())
	}
	afterDeleteResp := parseResponse(t, afterDeleteRec)
	var remaining []dto.GiftResponse
	if err := json.Unmarshal(afterDeleteResp.Data, &remaining); err != nil {
		t.Fatalf("failed to parse post-delete gift list: %v", err)
	}
	if len(remaining) != 0 {
		t.Fatalf("expected no gifts after delete, got %+v", remaining)
	}
}

func TestGiftCreate_ValidationError(t *testing.T) {
	ts := setupTestServer(t)
	token, auth := ts.registerTestUser(t, "gift-validation@example.com")
	vault := ts.createTestVault(t, token, "Gift Validation Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")
	occasionIDs, stateIDs := ts.loadGiftSeedIDs(t, auth.User.AccountID)
	path := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/gifts"

	body := fmt.Sprintf(`{"type":"given","gift_occasion_id":%d,"gift_state_id":%d}`, occasionIDs[0], stateIDs[0])
	rec := ts.doRequest(http.MethodPost, path, body, token)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Error == nil || resp.Error.Code != "VALIDATION_ERROR" {
		t.Fatalf("expected validation error response, got %+v", resp.Error)
	}
	if resp.Error.Details["validation"] == "" {
		t.Fatalf("expected validation details, got %+v", resp.Error.Details)
	}
}

func TestGiftHandlers_NotFoundErrors(t *testing.T) {
	ts := setupTestServer(t)
	token, auth := ts.registerTestUser(t, "gift-not-found@example.com")
	vault := ts.createTestVault(t, token, "Gift Not Found Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")
	occasionIDs, stateIDs := ts.loadGiftSeedIDs(t, auth.User.AccountID)
	basePath := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/gifts"

	notFoundCases := []struct {
		name string
		body string
	}{
		{
			name: "missing occasion",
			body: fmt.Sprintf(`{"name":"Birthday book","type":"given","gift_occasion_id":999999,"gift_state_id":%d}`, stateIDs[0]),
		},
		{
			name: "missing state",
			body: fmt.Sprintf(`{"name":"Birthday book","type":"given","gift_occasion_id":%d,"gift_state_id":999999}`, occasionIDs[0]),
		},
	}
	for _, tc := range notFoundCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := ts.doRequest(http.MethodPost, basePath, tc.body, token)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
			}
			resp := parseResponse(t, rec)
			if resp.Error == nil || resp.Error.Code != "NOT_FOUND" {
				t.Fatalf("expected not found response, got %+v", resp.Error)
			}
		})
	}

	validBody := fmt.Sprintf(`{"name":"Birthday book","type":"given","gift_occasion_id":%d,"gift_state_id":%d}`, occasionIDs[0], stateIDs[0])
	createRec := ts.doRequest(http.MethodPost, basePath, validBody, token)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}

	missingGiftPath := basePath + "/999999"
	updateRec := ts.doRequest(http.MethodPut, missingGiftPath, validBody, token)
	if updateRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing gift update, got %d: %s", updateRec.Code, updateRec.Body.String())
	}
	deleteRec := ts.doRequest(http.MethodDelete, missingGiftPath, "", token)
	if deleteRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing gift delete, got %d: %s", deleteRec.Code, deleteRec.Body.String())
	}
}

func (ts *testServer) loadGiftSeedIDs(t *testing.T, accountID string) ([]uint, []uint) {
	t.Helper()
	var occasions []models.GiftOccasion
	if err := ts.db.Where("account_id = ?", accountID).Order("id ASC").Find(&occasions).Error; err != nil {
		t.Fatalf("failed to load gift occasions: %v", err)
	}
	if len(occasions) < 2 {
		t.Fatalf("expected at least 2 seeded gift occasions, got %d", len(occasions))
	}
	var states []models.GiftState
	if err := ts.db.Where("account_id = ?", accountID).Order("id ASC").Find(&states).Error; err != nil {
		t.Fatalf("failed to load gift states: %v", err)
	}
	if len(states) < 2 {
		t.Fatalf("expected at least 2 seeded gift states, got %d", len(states))
	}
	occasionIDs := make([]uint, len(occasions))
	for idx, occasion := range occasions {
		occasionIDs[idx] = occasion.ID
	}
	stateIDs := make([]uint, len(states))
	for idx, state := range states {
		stateIDs[idx] = state.ID
	}
	return occasionIDs, stateIDs
}

// ==================== Pets ====================

func TestPetCreate_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "pet-create@example.com")
	vault := ts.createTestVault(t, token, "Pet Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")

	rec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/pets",
		`{"name":"Buddy","pet_category_id":1}`, token)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var pet dto.PetResponse
	if err := json.Unmarshal(resp.Data, &pet); err != nil {
		t.Fatalf("failed to parse pet response: %v", err)
	}
	if pet.PetCategoryName != "Dog" {
		t.Errorf("expected pet_category_name Dog, got %s", pet.PetCategoryName)
	}
}

func TestPetList_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "pet-list@example.com")
	vault := ts.createTestVault(t, token, "Pet List Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")
	basePath := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/pets"

	ts.doRequest(http.MethodPost, basePath, `{"name":"Buddy","pet_category_id":1}`, token)
	ts.doRequest(http.MethodPost, basePath, `{"name":"Max","pet_category_id":1}`, token)

	rec := ts.doRequest(http.MethodGet, basePath, "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var items []json.RawMessage
	if err := json.Unmarshal(resp.Data, &items); err != nil {
		t.Fatalf("failed to parse pet list: %v", err)
	}
	if len(items) != 2 {
		t.Errorf("expected 2 pets, got %d", len(items))
	}
}

func TestPetCategoriesList_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "pet-categories@example.com")

	rec := ts.doRequest(http.MethodGet, "/api/pet-categories", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var categories []dto.PetCategoryResponse
	if err := json.Unmarshal(resp.Data, &categories); err != nil {
		t.Fatalf("failed to parse pet categories: %v", err)
	}
	if len(categories) == 0 {
		t.Fatal("expected account pet categories")
	}
	if categories[0].Name != "Dog" {
		t.Errorf("expected first category Dog, got %s", categories[0].Name)
	}
}

func TestPetCreate_CrossAccountCategoryReturnsNotFound(t *testing.T) {
	ts := setupTestServer(t)
	token1, _ := ts.registerTestUser(t, "pet-cross-owner@example.com")
	vault := ts.createTestVault(t, token1, "Pet Vault")
	contact := ts.createTestContact(t, token1, vault.ID, "John")

	_, otherAccount := ts.registerTestUser(t, "pet-cross-other-account@example.com")
	otherAccountID := otherAccount.User.AccountID
	var otherCategory struct{ ID uint }
	if err := ts.db.Table("pet_categories").Where("account_id = ?", otherAccountID).Order("id ASC").Select("id").First(&otherCategory).Error; err != nil {
		t.Fatalf("failed to load other account category: %v", err)
	}

	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/pets", fmt.Sprintf(`{"name":"Buddy","pet_category_id":%d}`, otherCategory.ID), token1)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Error == nil || resp.Error.Code != "NOT_FOUND" {
		t.Fatalf("expected not found response, got %+v", resp.Error)
	}
}

// ==================== Addresses ====================

func TestAddressCreate_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "address-create@example.com")
	vault := ts.createTestVault(t, token, "Address Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")

	rec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/addresses",
		`{"street":"123 Main St","city":"Portland","country":"US","address_type_id":1}`, token)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
}

// Issue #332: every address part is optional, but an address without any
// text is rejected with a readable 400 instead of being stored empty.
func TestAddressCreate_PartialAndEmpty(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "address-partial@example.com")
	vault := ts.createTestVault(t, token, "Address Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")
	path := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/addresses"

	rec := ts.doRequest(http.MethodPost, path, `{"country":"Austria"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for a country-only address, got %d: %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID      uint   `json:"id"`
		Country string `json:"country"`
		City    string `json:"city"`
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &created); err != nil {
		t.Fatalf("decode address: %v", err)
	}
	if created.Country != "Austria" || created.City != "" {
		t.Fatalf("expected only the country to be stored, got %+v", created)
	}

	rec = ts.doRequest(http.MethodPost, path, `{"line_1":" ","city":""}`, token)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for an empty address, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success || resp.Error == nil || resp.Error.Message != "Enter at least one address field." {
		t.Fatalf("expected the localized empty-address error, got %s", rec.Body.String())
	}

	rec = ts.doRequest(http.MethodPut, fmt.Sprintf("%s/%d", path, created.ID), `{"country":""}`, token)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when an update clears every field, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodGet, path, "", token)
	var addresses []struct {
		Country string `json:"country"`
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &addresses); err != nil {
		t.Fatalf("decode addresses: %v", err)
	}
	if len(addresses) != 1 || addresses[0].Country != "Austria" {
		t.Fatalf("expected the single country-only address to remain unchanged, got %+v", addresses)
	}
}

// ==================== Important Dates ====================

func TestImportantDateCreate_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "date-create@example.com")
	vault := ts.createTestVault(t, token, "Date Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")

	rec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/dates",
		`{"label":"Birthday","day":15,"month":6}`, token)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
}

func TestImportantDateCreateLunar_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "date-lunar@example.com")
	vault := ts.createTestVault(t, token, "Lunar Date Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")

	rec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/dates",
		`{"label":"Lunar Birthday","calendar_type":"lunar","original_day":15,"original_month":1,"original_year":2025}`, token)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	var data map[string]interface{}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse date data: %v", err)
	}
	if data["calendar_type"] != "lunar" {
		t.Errorf("expected calendar_type='lunar', got %v", data["calendar_type"])
	}
	if data["original_day"] == nil {
		t.Error("expected original_day to be set")
	}
	if data["original_month"] == nil {
		t.Error("expected original_month to be set")
	}
}

func TestReminderCreateLunar_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "reminder-lunar@example.com")
	vault := ts.createTestVault(t, token, "Lunar Reminder Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")

	rec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/reminders",
		`{"label":"Lunar Bday","type":"recurring_year","calendar_type":"lunar","original_day":15,"original_month":1,"original_year":2025}`, token)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	var data map[string]interface{}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse reminder data: %v", err)
	}
	if data["calendar_type"] != "lunar" {
		t.Errorf("expected calendar_type='lunar', got %v", data["calendar_type"])
	}
	if data["original_day"] == nil {
		t.Error("expected original_day to be set")
	}
	if data["day"] == nil {
		t.Error("expected converted gregorian day to be set")
	}
}

// ==================== Unauthorized ====================

func TestNoteCreate_Unauthorized(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "note-unauth@example.com")
	vault := ts.createTestVault(t, token, "Unauth Note Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")

	rec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/notes",
		`{"title":"Test Note","body":"Note body"}`, "")

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}

// ==================== Two-Factor Authentication ====================

func TestTwoFactor_Status(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "2fa-status@example.com")

	rec := ts.doRequest(http.MethodGet, "/api/settings/2fa/status", "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var data map[string]interface{}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse 2fa status data: %v", err)
	}
	if data["enabled"] != false {
		t.Errorf("expected enabled=false for new user, got %v", data["enabled"])
	}
}

func TestTwoFactor_EnableFlow(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "2fa-enable@example.com")

	rec := ts.doRequest(http.MethodPost, "/api/settings/2fa/enable", "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var data map[string]interface{}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse 2fa enable data: %v", err)
	}
	if data["secret"] == nil || data["secret"] == "" {
		t.Error("expected non-empty secret")
	}
	if data["recovery_codes"] == nil {
		t.Error("expected recovery_codes in response")
	}
	codes, ok := data["recovery_codes"].([]interface{})
	if !ok || len(codes) == 0 {
		t.Error("expected non-empty recovery_codes array")
	}
}

func TestTwoFactor_Disable_NotEnabled(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "2fa-disable@example.com")

	rec := ts.doRequest(http.MethodPost, "/api/settings/2fa/disable",
		`{"code":"123456"}`, token)

	// 2FA not enabled yet, should return 400 (two_factor_not_set)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
}

// ==================== Search ====================

func TestSearch_EmptyQuery(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "search-empty@example.com")
	vault := ts.createTestVault(t, token, "Search Vault")

	rec := ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/search?q=", "", token)

	// Empty query returns BadRequest
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
}

func TestSearch_WithQuery(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "search-query@example.com")
	vault := ts.createTestVault(t, token, "Search Query Vault")

	rec := ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/search?q=John", "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
}

func TestSearch_Unauthorized(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "search-unauth@example.com")
	vault := ts.createTestVault(t, token, "Search Unauth Vault")

	rec := ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/search?q=test", "", "")

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestSearch_FindsCreatedContact(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "search-find@example.com")
	vault := ts.createTestVault(t, token, "Search Find Vault")
	ts.createTestContact(t, token, vault.ID, "Findable")

	// Search should find the contact
	rec := ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/search?q=Findable", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	var searchResp struct {
		Contacts []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"contacts"`
		Notes []struct{} `json:"notes"`
		Total int        `json:"total"`
	}
	if err := json.Unmarshal(resp.Data, &searchResp); err != nil {
		t.Fatalf("failed to parse search data: %v", err)
	}
	if len(searchResp.Contacts) == 0 {
		t.Fatal("expected at least 1 contact in search results")
	}
	found := false
	for _, c := range searchResp.Contacts {
		if strings.Contains(c.Name, "Findable") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected to find 'Findable' in results, got: %+v", searchResp.Contacts)
	}
}

func TestSearch_VaultIsolation(t *testing.T) {
	ts := setupTestServer(t)
	token1, _ := ts.registerTestUser(t, "search-iso1@example.com")
	vault1 := ts.createTestVault(t, token1, "Vault1")
	ts.createTestContact(t, token1, vault1.ID, "UniqueAlpha")

	token2, _ := ts.registerTestUser(t, "search-iso2@example.com")
	vault2 := ts.createTestVault(t, token2, "Vault2")

	// Search vault2 should NOT find vault1's contact
	rec := ts.doRequest(http.MethodGet, "/api/vaults/"+vault2.ID+"/search?q=UniqueAlpha", "", token2)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var searchResp struct {
		Contacts []struct {
			ID string `json:"id"`
		} `json:"contacts"`
		Total int `json:"total"`
	}
	json.Unmarshal(resp.Data, &searchResp)
	if len(searchResp.Contacts) != 0 {
		t.Errorf("expected 0 contacts in other vault, got %d", len(searchResp.Contacts))
	}
}

// ==================== vCard ====================

func TestVCard_ExportContact(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "vcard-contact@example.com")
	vault := ts.createTestVault(t, token, "VCard Vault")
	contact := ts.createTestContact(t, token, vault.ID, "Alice")

	rec := ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/vcard", "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	contentType := rec.Header().Get("Content-Type")
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		t.Fatalf("parse Content-Type %q: %v", contentType, err)
	}
	if mediaType != "text/vcard" {
		t.Errorf("expected Content-Type text/vcard, got %s", contentType)
	}
	if params["charset"] != "utf-8" {
		t.Errorf("expected charset=utf-8, got %s", contentType)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "BEGIN:VCARD") {
		t.Error("expected vCard body to contain BEGIN:VCARD")
	}
}

func TestVCard_ExportVault(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "vcard-vault@example.com")
	vault := ts.createTestVault(t, token, "VCard Export Vault")
	ts.createTestContact(t, token, vault.ID, "Bob")

	rec := ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/contacts/export", "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	contentType := rec.Header().Get("Content-Type")
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		t.Fatalf("parse Content-Type %q: %v", contentType, err)
	}
	if mediaType != "text/vcard" {
		t.Errorf("expected Content-Type text/vcard, got %s", contentType)
	}
	if params["charset"] != "utf-8" {
		t.Errorf("expected charset=utf-8, got %s", contentType)
	}
}

// ==================== Invitations ====================

func TestInvitation_List(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "invite-list@example.com")

	rec := ts.doRequest(http.MethodGet, "/api/settings/invitations", "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	if resp.Meta == nil {
		t.Fatal("expected paginated meta")
	}
}

func TestInvitation_List_Pagination(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "invite-page@example.com")

	for i := 0; i < 3; i++ {
		body := fmt.Sprintf(`{"email":"page%d@example.com","permission":300}`, i)
		rec := ts.doRequest(http.MethodPost, "/api/settings/invitations", body, token)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %d failed: %d %s", i, rec.Code, rec.Body.String())
		}
	}

	rec := ts.doRequest(http.MethodGet, "/api/settings/invitations?page=1&per_page=2", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Meta == nil {
		t.Fatal("expected meta")
	}
	if resp.Meta.Total != 3 {
		t.Errorf("expected total=3, got %d", resp.Meta.Total)
	}
	if resp.Meta.TotalPages != 2 {
		t.Errorf("expected total_pages=2, got %d", resp.Meta.TotalPages)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(resp.Data, &items); err != nil {
		t.Fatalf("parse data: %v", err)
	}
	if len(items) != 2 {
		t.Errorf("expected 2 items on page 1, got %d", len(items))
	}
}

func TestInvitation_Create_InvalidEmail(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "invite-invalid@example.com")

	rec := ts.doRequest(http.MethodPost, "/api/settings/invitations",
		`{"email":"","permission":0}`, token)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
}

func TestInvitationAccept_PersistsAcceptLanguageLocaleWithoutSeeders(t *testing.T) {
	ts := setupTestServer(t)
	ts.e.Use(middleware.Locale())
	token, auth := ts.registerTestUser(t, "invite-locale-owner@example.com")
	vault := ts.createTestVault(t, token, "Locale Vault")

	rec := ts.doRequest(http.MethodPost, "/api/settings/invitations",
		`{"email":"invite-locale-member@example.com","permission":200}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create invitation: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var invitation models.Invitation
	if err := ts.db.Where("email = ?", "invite-locale-member@example.com").First(&invitation).Error; err != nil {
		t.Fatalf("load invitation: %v", err)
	}

	var gendersBefore int64
	if err := ts.db.Model(&models.Gender{}).Where("account_id = ?", auth.User.AccountID).Count(&gendersBefore).Error; err != nil {
		t.Fatalf("count genders before accept: %v", err)
	}
	var dateTypesBefore int64
	if err := ts.db.Model(&models.ContactImportantDateType{}).Where("vault_id = ?", vault.ID).Count(&dateTypesBefore).Error; err != nil {
		t.Fatalf("count date types before accept: %v", err)
	}

	acceptBody := fmt.Sprintf(`{"token":%q,"first_name":"Locale","last_name":"Member","password":"password123"}`, invitation.Token)
	rec = ts.doRequestWithLocale(http.MethodPost, "/api/invitations/accept", acceptBody, "", "zh-CN")
	if rec.Code != http.StatusOK {
		t.Fatalf("accept invitation: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var invitedUser models.User
	if err := ts.db.Where("email = ?", "invite-locale-member@example.com").First(&invitedUser).Error; err != nil {
		t.Fatalf("load invited user: %v", err)
	}
	if invitedUser.Locale != "zh" {
		t.Fatalf("invited user locale = %q, want zh", invitedUser.Locale)
	}

	var gendersAfter int64
	if err := ts.db.Model(&models.Gender{}).Where("account_id = ?", auth.User.AccountID).Count(&gendersAfter).Error; err != nil {
		t.Fatalf("count genders after accept: %v", err)
	}
	if gendersAfter != gendersBefore {
		t.Fatalf("gender seed count changed after invite accept: before=%d after=%d", gendersBefore, gendersAfter)
	}
	var dateTypesAfter int64
	if err := ts.db.Model(&models.ContactImportantDateType{}).Where("vault_id = ?", vault.ID).Count(&dateTypesAfter).Error; err != nil {
		t.Fatalf("count date types after accept: %v", err)
	}
	if dateTypesAfter != dateTypesBefore {
		t.Fatalf("vault date type seed count changed after invite accept: before=%d after=%d", dateTypesBefore, dateTypesAfter)
	}
}

// ==================== Avatar ====================

func TestAvatar_GetInitialsUsesUserNameOrder(t *testing.T) {
	ts := setupTestServer(t)
	token, auth := ts.registerTestUser(t, "avatar-name-order@example.com")
	vault := ts.createTestVault(t, token, "Avatar Name Order Vault")
	contact := ts.createTestContact(t, token, vault.ID, "Alice")
	override := "%last_name% %first_name%"
	if err := ts.db.Model(&models.User{}).Where("id = ?", auth.User.ID).Update("name_order", override).Error; err != nil {
		t.Fatalf("Update user name_order failed: %v", err)
	}

	var storedContact models.Contact
	if err := ts.db.First(&storedContact, "id = ?", contact.ID).Error; err != nil {
		t.Fatalf("load contact failed: %v", err)
	}
	nameOrder, err := services.GetUserNameOrder(ts.db, auth.User.ID)
	if err != nil {
		t.Fatalf("GetUserNameOrder failed: %v", err)
	}
	legacyAvatar := avatar.GenerateInitials(utils.BuildContactName(&storedContact), 128)
	userFormattedAvatar := avatar.GenerateInitials(utils.FormatContactName(nameOrder, &storedContact, ""), 128)
	if bytes.Equal(legacyAvatar, userFormattedAvatar) {
		t.Fatal("test fixture should produce different initials for legacy and user name order")
	}

	rec := ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/avatar", "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), userFormattedAvatar) {
		t.Fatal("generated avatar should use the current user's name order")
	}
}

func TestAvatar_GetInitials(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "avatar-initials@example.com")
	vault := ts.createTestVault(t, token, "Avatar Vault")
	contact := ts.createTestContact(t, token, vault.ID, "Charlie")

	rec := ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/avatar", "", token)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	contentType := rec.Header().Get("Content-Type")
	if !strings.Contains(contentType, "image/png") {
		t.Errorf("expected Content-Type containing image/png, got %s", contentType)
	}
	if rec.Body.Len() == 0 {
		t.Error("expected non-empty image body")
	}
}

// ==================== 2FA Additional ====================

func TestTwoFactor_Confirm_InvalidCode(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "2fa-confirm-invalid@example.com")

	ts.doRequest(http.MethodPost, "/api/settings/2fa/enable", "", token)

	rec := ts.doRequest(http.MethodPost, "/api/settings/2fa/confirm",
		`{"code":"000000"}`, token)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
}

func TestTwoFactor_Unauthorized(t *testing.T) {
	ts := setupTestServer(t)

	rec := ts.doRequest(http.MethodPost, "/api/settings/2fa/enable", "", "")

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}

// Bug #78: Login with 2FA enabled must return requires_two_factor=true + temp_token (no full JWT).
func TestLogin_With2FAEnabled_ReturnsRequiresTwoFactor(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "2fa-login@example.com")

	rec := ts.doRequest(http.MethodPost, "/api/settings/2fa/enable", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("enable 2fa failed: %d %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var setupData map[string]interface{}
	if err := json.Unmarshal(resp.Data, &setupData); err != nil {
		t.Fatalf("parse 2fa setup: %v", err)
	}
	secret, ok := setupData["secret"].(string)
	if !ok || secret == "" {
		t.Fatal("expected non-empty secret in 2fa setup")
	}

	code := generateTOTPCode(t, secret)
	rec = ts.doRequest(http.MethodPost, "/api/settings/2fa/confirm",
		`{"code":"`+code+`"}`, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("confirm 2fa failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodPost, "/api/auth/login",
		`{"email":"2fa-login@example.com","password":"password123"}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var data authData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("parse auth data: %v", err)
	}
	if !data.RequiresTwoFactor {
		t.Error("expected requires_two_factor=true when 2FA is enabled and no TOTP code provided")
	}
	if data.TempToken == "" {
		t.Error("expected non-empty temp_token when 2FA is required")
	}
	if data.Token != "" {
		t.Error("expected empty token when 2FA is required (should only get temp_token)")
	}
}

// Bug #78: Missing POST /auth/2fa/verify endpoint — the root cause.
func TestAuth_TwoFactorVerify(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "2fa-verify@example.com")

	rec := ts.doRequest(http.MethodPost, "/api/settings/2fa/enable", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("enable 2fa failed: %d %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var setupData map[string]interface{}
	if err := json.Unmarshal(resp.Data, &setupData); err != nil {
		t.Fatalf("parse 2fa setup: %v", err)
	}
	secret, _ := setupData["secret"].(string)

	code := generateTOTPCode(t, secret)
	rec = ts.doRequest(http.MethodPost, "/api/settings/2fa/confirm",
		`{"code":"`+code+`"}`, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("confirm 2fa failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodPost, "/api/auth/login",
		`{"email":"2fa-verify@example.com","password":"password123"}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var loginData authData
	if err := json.Unmarshal(resp.Data, &loginData); err != nil {
		t.Fatalf("parse login data: %v", err)
	}
	if loginData.TempToken == "" {
		t.Fatal("expected temp_token from login")
	}

	code = generateTOTPCode(t, secret)
	rec = ts.doRequest(http.MethodPost, "/api/auth/2fa/verify",
		`{"temp_token":"`+loginData.TempToken+`","code":"`+code+`"}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from /auth/2fa/verify, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var verifyData authData
	if err := json.Unmarshal(resp.Data, &verifyData); err != nil {
		t.Fatalf("parse verify data: %v", err)
	}
	if verifyData.Token == "" {
		t.Error("expected full JWT token after successful 2FA verification")
	}
	if verifyData.RequiresTwoFactor {
		t.Error("expected requires_two_factor=false after successful 2FA verification")
	}
	if verifyData.User.Email != "2fa-verify@example.com" {
		t.Errorf("expected user email, got %s", verifyData.User.Email)
	}

	rec = ts.doRequest(http.MethodGet, "/api/vaults", "", verifyData.Token)
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 with full JWT on protected route, got %d", rec.Code)
	}
}

func TestAuth_TwoFactorVerify_InvalidCode(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "2fa-verify-invalid@example.com")

	rec := ts.doRequest(http.MethodPost, "/api/settings/2fa/enable", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("enable 2fa failed: %d %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var setupData map[string]interface{}
	json.Unmarshal(resp.Data, &setupData)
	secret, _ := setupData["secret"].(string)
	code := generateTOTPCode(t, secret)
	ts.doRequest(http.MethodPost, "/api/settings/2fa/confirm",
		`{"code":"`+code+`"}`, token)

	rec = ts.doRequest(http.MethodPost, "/api/auth/login",
		`{"email":"2fa-verify-invalid@example.com","password":"password123"}`, "")
	resp = parseResponse(t, rec)
	var loginData authData
	json.Unmarshal(resp.Data, &loginData)

	rec = ts.doRequest(http.MethodPost, "/api/auth/2fa/verify",
		`{"temp_token":"`+loginData.TempToken+`","code":"000000"}`, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid TOTP code, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAuth_TwoFactorVerify_InvalidTempToken(t *testing.T) {
	ts := setupTestServer(t)

	rec := ts.doRequest(http.MethodPost, "/api/auth/2fa/verify",
		`{"temp_token":"invalid-token","code":"123456"}`, "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid temp_token, got %d: %s", rec.Code, rec.Body.String())
	}

	token, _ := ts.registerTestUser(t, "2fa-verify-notpending@example.com")
	rec = ts.doRequest(http.MethodPost, "/api/auth/2fa/verify",
		`{"temp_token":"`+token+`","code":"123456"}`, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-2FA-pending token, got %d: %s", rec.Code, rec.Body.String())
	}
}

// generateTOTPCode is a test helper that generates a valid TOTP code from a secret.
func generateTOTPCode(t *testing.T, secret string) string {
	t.Helper()
	code, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatalf("failed to generate TOTP code: %v", err)
	}
	return code
}

// ==================== File Upload ====================

func setupTestServerWithStorage(t *testing.T) *testServer {
	t.Helper()
	db := testutil.SetupTestDB(t)
	blevePath, err := os.MkdirTemp("", "test-bleve-storage-*")
	if err != nil {
		t.Fatalf("failed to create temp dir for bleve: %v", err)
	}
	cfg := &config.Config{
		Server:   config.ServerConfig{Port: "8080", Host: "localhost"},
		Database: config.DatabaseConfig{Driver: "sqlite", DSN: ":memory:"},
		JWT: config.JWTConfig{
			Secret:     "test-secret-key",
			ExpiryHrs:  24,
			RefreshHrs: 168,
		},
		App:     config.AppConfig{Name: "Monica Test", Env: "test", URL: "http://localhost:8080"},
		Storage: config.StorageConfig{UploadDir: t.TempDir(), MaxSizeMB: 10},
		Bleve:   config.BleveConfig{IndexPath: blevePath + "/test.bleve"},
	}
	settingSvc := services.NewSystemSettingService(db)
	if err := services.SeedSettingsFromEnv(settingSvc, cfg); err != nil {
		t.Fatalf("failed to seed settings: %v", err)
	}
	e := echo.New()
	handlers.RegisterRoutes(e, db, cfg, "test", nil, &services.NoopMailer{})
	return &testServer{e: e, db: db, cfg: cfg}
}

func TestFileUpload_Success(t *testing.T) {
	ts := setupTestServerWithStorage(t)

	token, _ := ts.registerTestUser(t, "file-upload@example.com")
	vault := ts.createTestVault(t, token, "File Upload Vault")

	pngData := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("x", 100))
	rec := ts.doMultipartUpload(t,
		"/api/vaults/"+vault.ID+"/files",
		token, "file", "test.png", "image/png", pngData)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
}

func TestFileUpload_TooLarge(t *testing.T) {
	ts := setupTestServerWithStorage(t)

	token, _ := ts.registerTestUser(t, "file-large@example.com")
	vault := ts.createTestVault(t, token, "File Large Vault")

	largeData := make([]byte, 11*1024*1024)
	rec := ts.doMultipartUpload(t,
		"/api/vaults/"+vault.ID+"/files",
		token, "file", "huge.png", "image/png", largeData)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
}

func TestFileUpload_InvalidType(t *testing.T) {
	ts := setupTestServerWithStorage(t)

	token, _ := ts.registerTestUser(t, "file-type@example.com")
	vault := ts.createTestVault(t, token, "File Type Vault")

	rec := ts.doMultipartUpload(t,
		"/api/vaults/"+vault.ID+"/files",
		token, "file", "script.exe", "application/x-executable", []byte("MZ..."))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
}

func TestQuickFactFileUploadReplaceAndDelete(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "quick-fact-file-handler@example.com")
	vault := ts.createTestVault(t, token, "Quick Fact File Vault")
	contact := ts.createTestContact(t, token, vault.ID, "QuickFactFile")

	templateBody := `{"label":"Favorite photo","field_type":"photo","position":1}`
	templateRec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/settings/quickFactTemplates", templateBody, token)
	if templateRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", templateRec.Code, templateRec.Body.String())
	}
	var templateResp dto.QuickFactTemplateResponse
	if err := json.Unmarshal(parseResponse(t, templateRec).Data, &templateResp); err != nil {
		t.Fatalf("failed to decode template response: %v", err)
	}

	uploadPath := fmt.Sprintf("/api/vaults/%s/contacts/%s/quickFacts/%d/file", vault.ID, contact.ID, templateResp.ID)
	uploadRec := ts.doMultipartUpload(t, uploadPath, token, "file", "first.png", "image/png", []byte("first image"))
	if uploadRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", uploadRec.Code, uploadRec.Body.String())
	}
	var created dto.QuickFactResponse
	if err := json.Unmarshal(parseResponse(t, uploadRec).Data, &created); err != nil {
		t.Fatalf("failed to decode upload response: %v", err)
	}
	if created.FileID == nil || created.File == nil || created.File.Name != "first.png" || created.Content != "first.png" {
		t.Fatalf("unexpected created quick fact: %+v", created)
	}
	firstFileID := *created.FileID

	replacePath := fmt.Sprintf("/api/vaults/%s/contacts/%s/quickFacts/%d/%d/file", vault.ID, contact.ID, templateResp.ID, created.ID)
	replaceRec := ts.doMultipartUploadWithMethod(t, http.MethodPut, replacePath, token, "file", "second.png", "image/png", []byte("second image"))
	if replaceRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", replaceRec.Code, replaceRec.Body.String())
	}
	var replaced dto.QuickFactResponse
	if err := json.Unmarshal(parseResponse(t, replaceRec).Data, &replaced); err != nil {
		t.Fatalf("failed to decode replace response: %v", err)
	}
	if replaced.FileID == nil || *replaced.FileID == firstFileID || replaced.File == nil || replaced.File.Name != "second.png" {
		t.Fatalf("unexpected replaced quick fact: %+v", replaced)
	}
	otherTemplateBody := `{"label":"Other photo","field_type":"photo","position":2}`
	otherTemplateRec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/settings/quickFactTemplates", otherTemplateBody, token)
	if otherTemplateRec.Code != http.StatusCreated {
		t.Fatalf("expected other template 201, got %d: %s", otherTemplateRec.Code, otherTemplateRec.Body.String())
	}
	var otherTemplate dto.QuickFactTemplateResponse
	if err := json.Unmarshal(parseResponse(t, otherTemplateRec).Data, &otherTemplate); err != nil {
		t.Fatalf("failed to decode other template response: %v", err)
	}
	mismatchReplacePath := fmt.Sprintf("/api/vaults/%s/contacts/%s/quickFacts/%d/%d/file", vault.ID, contact.ID, otherTemplate.ID, created.ID)
	mismatchReplaceRec := ts.doMultipartUploadWithMethod(t, http.MethodPut, mismatchReplacePath, token, "file", "wrong.png", "image/png", []byte("wrong image"))
	if mismatchReplaceRec.Code != http.StatusBadRequest {
		t.Fatalf("expected mismatched replace 400, got %d: %s", mismatchReplaceRec.Code, mismatchReplaceRec.Body.String())
	}
	mismatchDeletePath := fmt.Sprintf("/api/vaults/%s/contacts/%s/quickFacts/%d/%d", vault.ID, contact.ID, otherTemplate.ID, replaced.ID)
	mismatchDeleteRec := ts.doRequest(http.MethodDelete, mismatchDeletePath, "", token)
	if mismatchDeleteRec.Code != http.StatusBadRequest {
		t.Fatalf("expected mismatched delete 400, got %d: %s", mismatchDeleteRec.Code, mismatchDeleteRec.Body.String())
	}

	deleteOldRec := ts.doRequest(http.MethodDelete, fmt.Sprintf("/api/vaults/%s/files/%d", vault.ID, firstFileID), "", token)
	if deleteOldRec.Code != http.StatusNotFound {
		t.Fatalf("expected old file 404, got %d: %s", deleteOldRec.Code, deleteOldRec.Body.String())
	}
	deleteReferencedRec := ts.doRequest(http.MethodDelete, fmt.Sprintf("/api/vaults/%s/files/%d", vault.ID, *replaced.FileID), "", token)
	if deleteReferencedRec.Code != http.StatusBadRequest {
		t.Fatalf("expected referenced file 400, got %d: %s", deleteReferencedRec.Code, deleteReferencedRec.Body.String())
	}
	if resp := parseResponse(t, deleteReferencedRec); resp.Error == nil || resp.Error.Message != "This file is in use and cannot be deleted" {
		t.Fatalf("expected file-in-use error, got %+v", resp.Error)
	}
	deleteAsContactPhotoRec := ts.doRequest(http.MethodDelete, fmt.Sprintf("/api/vaults/%s/contacts/%s/photos/%d", vault.ID, contact.ID, *replaced.FileID), "", token)
	if deleteAsContactPhotoRec.Code != http.StatusBadRequest {
		t.Fatalf("expected contact photo delete protection 400, got %d: %s", deleteAsContactPhotoRec.Code, deleteAsContactPhotoRec.Body.String())
	}

	deleteFactPath := fmt.Sprintf("/api/vaults/%s/contacts/%s/quickFacts/%d/%d", vault.ID, contact.ID, templateResp.ID, replaced.ID)
	deleteFactRec := ts.doRequest(http.MethodDelete, deleteFactPath, "", token)
	if deleteFactRec.Code != http.StatusNoContent {
		t.Fatalf("expected quick fact delete 204, got %d: %s", deleteFactRec.Code, deleteFactRec.Body.String())
	}
	deleteFileAfterFactRec := ts.doRequest(http.MethodDelete, fmt.Sprintf("/api/vaults/%s/files/%d", vault.ID, *replaced.FileID), "", token)
	if deleteFileAfterFactRec.Code != http.StatusNotFound {
		t.Fatalf("expected deleted file 404, got %d: %s", deleteFileAfterFactRec.Code, deleteFileAfterFactRec.Body.String())
	}
}

func TestFileDownload_NotFound(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "file-notfound@example.com")
	vault := ts.createTestVault(t, token, "File NotFound Vault")

	rec := ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/files/9999/download", "", token)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
}

func TestContactPhotoUpload_CreatesFeedEntry(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "photo-feed@example.com")
	vault := ts.createTestVault(t, token, "Photo Feed Vault")
	contact := ts.createTestContact(t, token, vault.ID, "FeedPhoto")

	pngData := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("x", 100))
	rec := ts.doMultipartUpload(t,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/photos",
		token, "file", "trip.png", "image/png", pngData)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload photo failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/feed", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("get feed failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "file_uploaded") {
		t.Errorf("expected feed to contain 'file_uploaded' action, got: %s", body)
	}
}

// ==================== Invitations Additional ====================

func TestInvitationCreate_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "invite-create@example.com")

	rec := ts.doRequest(http.MethodPost, "/api/settings/invitations",
		`{"email":"new-member@example.com","permission":200}`, token)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var data map[string]interface{}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse invitation data: %v", err)
	}
	if data["email"] != "new-member@example.com" {
		t.Errorf("expected email=new-member@example.com, got %v", data["email"])
	}
}

func TestInvitationAccept_InvalidToken(t *testing.T) {
	ts := setupTestServer(t)

	rec := ts.doRequest(http.MethodPost, "/api/invitations/accept",
		`{"token":"invalid-uuid-token","first_name":"Test","password":"password123"}`, "")

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
}

// ==================== Contact Photo Delete ====================

func TestContactPhotoList_IncludesAvatar(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "photo-list-avatar@example.com")
	vault := ts.createTestVault(t, token, "Photo List Vault")
	contact := ts.createTestContact(t, token, vault.ID, "PhotoListAvatar")

	// 1) Upload a regular photo via POST
	pngData := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("x", 100))
	rec := ts.doMultipartUpload(t,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/photos",
		token, "file", "photo.png", "image/png", pngData)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload photo failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2) Upload avatar via PUT (multipart)
	pngHeader := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	fakeAvatar := make([]byte, 100)
	copy(fakeAvatar, pngHeader)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mh := make(textproto.MIMEHeader)
	mh.Set("Content-Disposition", `form-data; name="file"; filename="avatar.png"`)
	mh.Set("Content-Type", "image/png")
	part, err := mw.CreatePart(mh)
	if err != nil {
		t.Fatalf("create part: %v", err)
	}
	part.Write(fakeAvatar)
	mw.Close()
	avatarPath := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/avatar"
	req := httptest.NewRequest(http.MethodPut, avatarPath, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	ts.e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT avatar: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3) List photos — should include both the regular photo AND the avatar
	rec = ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/photos", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("list photos: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	var photos []map[string]interface{}
	if err := json.Unmarshal(resp.Data, &photos); err != nil {
		t.Fatalf("failed to parse photos: %v", err)
	}
	if len(photos) != 2 {
		t.Fatalf("expected 2 photos (1 photo + 1 avatar), got %d", len(photos))
	}

	// Verify we have both types
	typeSet := map[string]bool{}
	for _, p := range photos {
		if ft, ok := p["type"].(string); ok {
			typeSet[ft] = true
		}
	}
	if !typeSet["photo"] {
		t.Error("expected a photo-type file in list")
	}
	if !typeSet["avatar"] {
		t.Error("expected an avatar-type file in list")
	}

	// 4) Delete the avatar via photo delete endpoint — should also unset contact.FileID
	avatarID := ""
	for _, p := range photos {
		if ft, ok := p["type"].(string); ok && ft == "avatar" {
			avatarID = fmt.Sprintf("%.0f", p["id"].(float64))
		}
	}
	if avatarID == "" {
		t.Fatal("could not find avatar ID in photos list")
	}
	rec = ts.doRequest(http.MethodDelete,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/photos/"+avatarID, "", token)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete avatar photo: expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	// 5) List photos again — should only have the regular photo
	rec = ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/photos", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("list photos after delete: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var photosAfter []map[string]interface{}
	if err := json.Unmarshal(resp.Data, &photosAfter); err != nil {
		t.Fatalf("failed to parse photos after delete: %v", err)
	}
	if len(photosAfter) != 1 {
		t.Fatalf("expected 1 photo after avatar delete, got %d", len(photosAfter))
	}
	if ft, ok := photosAfter[0]["type"].(string); !ok || ft != "photo" {
		t.Errorf("expected remaining photo to be type 'photo', got '%v'", photosAfter[0]["type"])
	}

	// 6) Verify avatar is unset on the contact
	var contactAfter models.Contact
	if err := ts.db.First(&contactAfter, "id = ?", contact.ID).Error; err != nil {
		t.Fatalf("query contact: %v", err)
	}
	if contactAfter.FileID != nil {
		t.Error("expected contact.FileID to be nil after avatar deletion")
	}
}

func TestContactPhotoRouteAcceptsListsPreviewsAndDeletesVideoMedia(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "contact-video-media@example.com")
	vault := ts.createTestVault(t, token, "Video Media Vault")
	contact := ts.createTestContact(t, token, vault.ID, "VideoMedia")

	videoData := []byte("\x00\x00\x00\x18ftypmp42" + strings.Repeat("v", 128))
	rec := ts.doMultipartUpload(t,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/photos",
		token, "file", "family-trip.mp4", "video/mp4", videoData)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload video through /photos route: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true for video upload")
	}
	var uploaded map[string]interface{}
	if err := json.Unmarshal(resp.Data, &uploaded); err != nil {
		t.Fatalf("failed to parse uploaded video: %v", err)
	}
	if uploaded["type"] != "video" {
		t.Fatalf("expected uploaded media type 'video', got %v", uploaded["type"])
	}
	videoID := fmt.Sprintf("%.0f", uploaded["id"].(float64))

	rec = ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/photos", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("list contact media: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var media []map[string]interface{}
	if err := json.Unmarshal(resp.Data, &media); err != nil {
		t.Fatalf("failed to parse contact media list: %v", err)
	}
	foundVideo := false
	for _, item := range media {
		if fmt.Sprintf("%.0f", item["id"].(float64)) == videoID && item["type"] == "video" {
			foundVideo = true
		}
	}
	if !foundVideo {
		t.Fatalf("expected GET /photos to include uploaded video id %s, got %+v", videoID, media)
	}

	rec = ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/files/"+videoID+"/download?preview=true", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview video download: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if contentDisposition := rec.Header().Get("Content-Disposition"); !strings.Contains(contentDisposition, "inline") {
		t.Fatalf("preview=true for video should be served inline, got Content-Disposition %q", contentDisposition)
	}

	rec = ts.doRequest(http.MethodDelete,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/photos/"+videoID, "", token)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete video through /photos route: expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/photos", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("list after video delete: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	media = nil
	if err := json.Unmarshal(resp.Data, &media); err != nil {
		t.Fatalf("failed to parse contact media after delete: %v", err)
	}
	for _, item := range media {
		if fmt.Sprintf("%.0f", item["id"].(float64)) == videoID {
			t.Fatalf("deleted video id %s should not remain in GET /photos response: %+v", videoID, media)
		}
	}
}

func TestContactPhotoUploadRejectsSpoofedVideoContent(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "contact-video-spoof@example.com")
	vault := ts.createTestVault(t, token, "Spoofed Media Vault")
	contact := ts.createTestContact(t, token, vault.ID, "SpoofedMedia")

	rec := ts.doMultipartUpload(t,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/photos",
		token, "file", "spoof.mp4", "video/mp4", []byte("<script>alert('xss')</script>"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("spoofed video upload: expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
	if resp.Error == nil || resp.Error.Code != "BAD_REQUEST" {
		t.Errorf("expected BAD_REQUEST error, got %+v", resp.Error)
	}
}

func TestVaultDocumentUploadRejectsVideoMime(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "vault-video-document@example.com")
	vault := ts.createTestVault(t, token, "Video Document Vault")

	videoData := []byte("\x00\x00\x00\x18ftypmp42" + strings.Repeat("v", 128))
	rec := ts.doMultipartUpload(t,
		"/api/vaults/"+vault.ID+"/files",
		token, "file", "document-video.mp4", "video/mp4", videoData)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("vault document video upload: expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
}

func TestContactPhotoDelete_Success(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "photo-del@example.com")
	vault := ts.createTestVault(t, token, "Photo Del Vault")
	contact := ts.createTestContact(t, token, vault.ID, "PhotoDel")

	pngData := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("x", 100))
	rec := ts.doMultipartUpload(t,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/photos",
		token, "file", "test.png", "image/png", pngData)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload photo failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var fileData map[string]interface{}
	if err := json.Unmarshal(resp.Data, &fileData); err != nil {
		t.Fatalf("failed to parse file data: %v", err)
	}
	photoID := fmt.Sprintf("%.0f", fileData["id"].(float64))

	rec = ts.doRequest(http.MethodDelete,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/photos/"+photoID, "", token)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestContactPhotoDelete_NotFound(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "photo-del-nf@example.com")
	vault := ts.createTestVault(t, token, "Photo Del NF Vault")
	contact := ts.createTestContact(t, token, vault.ID, "PhotoDelNF")

	rec := ts.doRequest(http.MethodDelete,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/photos/9999", "", token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

// ==================== Contact Document List & Delete ====================

func TestContactDocumentList(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "doc-list@example.com")
	vault := ts.createTestVault(t, token, "Doc List Vault")
	contact := ts.createTestContact(t, token, vault.ID, "DocList")

	rec := ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/documents", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
}

func TestContactDocumentDelete_Success(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "doc-del@example.com")
	vault := ts.createTestVault(t, token, "Doc Del Vault")
	contact := ts.createTestContact(t, token, vault.ID, "DocDel")

	pdfData := []byte("%PDF-1.4 test content")
	rec := ts.doMultipartUpload(t,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/documents",
		token, "file", "test.pdf", "application/pdf", pdfData)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload document failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var fileData map[string]interface{}
	if err := json.Unmarshal(resp.Data, &fileData); err != nil {
		t.Fatalf("failed to parse file data: %v", err)
	}
	docID := fmt.Sprintf("%.0f", fileData["id"].(float64))

	rec = ts.doRequest(http.MethodDelete,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/documents/"+docID, "", token)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestContactDocumentDelete_NotFound(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "doc-del-nf@example.com")
	vault := ts.createTestVault(t, token, "Doc Del NF Vault")
	contact := ts.createTestContact(t, token, vault.ID, "DocDelNF")

	rec := ts.doRequest(http.MethodDelete,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/documents/9999", "", token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

// ==================== Contact Label Update ====================

func TestContactLabelConcurrentReplacement(t *testing.T) {
	for _, action := range []string{"remove", "replace", "already assigned", "invalid condition"} {
		t.Run(action, func(t *testing.T) {
			ts := setupTestServer(t)
			token, _ := ts.registerTestUser(t, "label-replace@example.com")
			vault := ts.createTestVault(t, token, "Garden")
			contact := ts.createTestContact(t, token, vault.ID, "Clover")
			base := "/api/vaults/" + vault.ID
			path := base + "/contacts/" + contact.ID + "/labels"
			request := func(method, url, body string, status int, dest any) {
				t.Helper()
				rec := ts.doRequest(method, url, body, token)
				if rec.Code != status {
					t.Errorf("%s: got %d, want %d", method, rec.Code, status)
				}
				if dest != nil {
					if err := json.Unmarshal(parseResponse(t, rec).Data, dest); err != nil {
						t.Fatal(err)
					}
				}
			}
			var first, other, next dto.LabelResponse
			for i, label := range []*dto.LabelResponse{&first, &other, &next} {
				request("POST", base+"/settings/labels", fmt.Sprintf(`{"name":"Season%d"}`, i), 201, label)
			}
			body := func(label, expected uint) string {
				return fmt.Sprintf(`{"label_id":%d,"expected_label_id":%d}`, label, expected)
			}
			var row dto.ContactLabelResponse
			request("POST", path, fmt.Sprintf(`{"label_id":%d}`, first.ID), 201, &row)
			target := fmt.Sprintf("%s/%d", path, row.ID)
			request("PUT", target, body(other.ID, first.ID), 200, &row)
			want := map[uint]uint{row.ID: other.ID}
			switch action {
			case "remove":
				request("DELETE", fmt.Sprintf("%s?expected_label_id=%d", target, first.ID), "", 204, nil)
			case "replace":
				request("PUT", target, body(next.ID, first.ID), 409, nil)
			case "already assigned":
				var independent dto.ContactLabelResponse
				request("POST", path, fmt.Sprintf(`{"label_id":%d}`, next.ID), 201, &independent)
				want[independent.ID] = next.ID
				request("PUT", target, body(next.ID, other.ID), 409, nil)
			case "invalid condition":
				for _, q := range []string{"", "0", "invalid", fmt.Sprintf("%d&expected_label_id=%d", other.ID, first.ID)} {
					request("DELETE", target+"?expected_label_id="+q, "", 400, nil)
				}
			}
			var rows []dto.ContactLabelResponse
			request("GET", path, "", 200, &rows)
			got := map[uint]uint{}
			for _, r := range rows {
				got[r.ID] = r.LabelID
			}
			if !reflect.DeepEqual(got, want) || len(rows) != len(want) {
				t.Fatalf("labels after concurrent change: got %v want %v", got, want)
			}
			for i := 0; i < 2; i++ {
				request("DELETE", fmt.Sprintf("%s?expected_label_id=%d", target, other.ID), "", 204, nil)
			}
			request("DELETE", target, "", 404, nil)
			request("GET", path, "", 200, &rows)
			if len(rows) != len(want)-1 {
				t.Fatal("unexpected rows after guarded deletion", rows)
			}
		})
	}
}

func TestContactLabelUpdate_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "label-update@example.com")
	vault := ts.createTestVault(t, token, "Label Update Vault")
	contact := ts.createTestContact(t, token, vault.ID, "LabelUpdate")

	labelRec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/settings/labels",
		`{"name":"Label1","bg_color":"bg-blue-200","text_color":"text-blue-700"}`, token)
	if labelRec.Code != http.StatusCreated {
		t.Fatalf("create label failed: status=%d body=%s", labelRec.Code, labelRec.Body.String())
	}
	labelResp := parseResponse(t, labelRec)
	var label1 map[string]interface{}
	if err := json.Unmarshal(labelResp.Data, &label1); err != nil {
		t.Fatalf("failed to parse label data: %v", err)
	}
	label1ID := fmt.Sprintf("%.0f", label1["id"].(float64))

	labelRec2 := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/settings/labels",
		`{"name":"Label2","bg_color":"bg-red-200","text_color":"text-red-700"}`, token)
	if labelRec2.Code != http.StatusCreated {
		t.Fatalf("create label2 failed: status=%d body=%s", labelRec2.Code, labelRec2.Body.String())
	}
	labelResp2 := parseResponse(t, labelRec2)
	var label2 map[string]interface{}
	if err := json.Unmarshal(labelResp2.Data, &label2); err != nil {
		t.Fatalf("failed to parse label2 data: %v", err)
	}
	label2ID := fmt.Sprintf("%.0f", label2["id"].(float64))

	addRec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/labels",
		`{"label_id":`+label1ID+`}`, token)
	if addRec.Code != http.StatusCreated {
		t.Fatalf("add label failed: status=%d body=%s", addRec.Code, addRec.Body.String())
	}
	addResp := parseResponse(t, addRec)
	var addedLabel map[string]interface{}
	if err := json.Unmarshal(addResp.Data, &addedLabel); err != nil {
		t.Fatalf("failed to parse added label data: %v", err)
	}
	pivotID := fmt.Sprintf("%.0f", addedLabel["id"].(float64))

	updateRec := ts.doRequest(http.MethodPut,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/labels/"+pivotID,
		`{"label_id":`+label2ID+`}`, token)
	if updateRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", updateRec.Code, updateRec.Body.String())
	}
	updateResp := parseResponse(t, updateRec)
	if !updateResp.Success {
		t.Fatal("expected success=true")
	}
}

func TestContactLabelUpdate_NotFound(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "label-upd-nf@example.com")
	vault := ts.createTestVault(t, token, "Label Upd NF Vault")
	contact := ts.createTestContact(t, token, vault.ID, "LabelUpdNF")

	rec := ts.doRequest(http.MethodPut,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/labels/9999",
		`{"label_id":1}`, token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

// ==================== Contact Companies List ====================

func TestContactCompaniesList(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "companies-list@example.com")
	vault := ts.createTestVault(t, token, "Companies List Vault")
	contact := ts.createTestContact(t, token, vault.ID, "CompList")

	rec := ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/companies/list", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
}

// ==================== Contact List By Label ====================

func TestContactListByLabel_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "test@example.com")
	vault := ts.createTestVault(t, token, "Test Vault")
	contact := ts.createTestContact(t, token, vault.ID, "John")

	ts.db.Exec("INSERT INTO labels (vault_id, name, slug, bg_color, text_color) VALUES (?, 'Family', 'family', 'bg-zinc-200', 'text-zinc-700')", vault.ID)
	var labelID uint
	ts.db.Raw("SELECT id FROM labels WHERE vault_id = ? AND name = 'Family'", vault.ID).Scan(&labelID)
	ts.db.Exec("INSERT INTO contact_label (label_id, contact_id) VALUES (?, ?)", labelID, contact.ID)

	rec := ts.doRequest(http.MethodGet, fmt.Sprintf("/api/vaults/%s/contacts/labels/%d", vault.ID, labelID), "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var contacts []contactData
	if err := json.Unmarshal(resp.Data, &contacts); err != nil {
		t.Fatalf("failed to parse contacts: %v", err)
	}
	if len(contacts) != 1 {
		t.Fatalf("expected 1 contact, got %d", len(contacts))
	}
	if contacts[0].ID != contact.ID {
		t.Errorf("expected contact ID %s, got %s", contact.ID, contacts[0].ID)
	}
}

func TestContactListByLabel_NoResults(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "test@example.com")
	vault := ts.createTestVault(t, token, "Test Vault")

	ts.db.Exec("INSERT INTO labels (vault_id, name, slug, bg_color, text_color) VALUES (?, 'Empty', 'empty', 'bg-zinc-200', 'text-zinc-700')", vault.ID)
	var labelID uint
	ts.db.Raw("SELECT id FROM labels WHERE vault_id = ? AND name = 'Empty'", vault.ID).Scan(&labelID)

	rec := ts.doRequest(http.MethodGet, fmt.Sprintf("/api/vaults/%s/contacts/labels/%d", vault.ID, labelID), "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var contacts []contactData
	if err := json.Unmarshal(resp.Data, &contacts); err != nil {
		t.Fatalf("failed to parse contacts: %v", err)
	}
	if len(contacts) != 0 {
		t.Fatalf("expected 0 contacts, got %d", len(contacts))
	}
}

// ==================== Relationship graph ====================

func TestRelationshipGraphReturnsLocalizedInferredRelations(t *testing.T) {
	ts := setupTestServer(t)
	token, auth := ts.registerTestUser(t, "relationship-graph-inference@example.com")
	vault := ts.createTestVault(t, token, "Family Graph")
	grandParent := ts.createTestContact(t, token, vault.ID, "GrandParent")
	parent := ts.createTestContact(t, token, vault.ID, "Parent")
	child := ts.createTestContact(t, token, vault.ID, "Child")

	var parentType models.RelationshipType
	if err := ts.db.
		Joins("JOIN relationship_group_types ON relationship_group_types.id = relationship_types.relationship_group_type_id").
		Where("relationship_group_types.account_id = ? AND relationship_types.name_translation_key = ?", auth.User.AccountID, "seed.relationship_types.parent").
		First(&parentType).Error; err != nil {
		t.Fatalf("find parent relationship type: %v", err)
	}
	relationshipService := services.NewRelationshipService(ts.db)
	for _, pair := range [][2]string{{grandParent.ID, parent.ID}, {parent.ID, child.ID}} {
		if _, err := relationshipService.Create(pair[0], vault.ID, auth.User.ID, dto.CreateRelationshipRequest{
			RelationshipTypeID: parentType.ID,
			RelatedContactID:   pair[1],
		}); err != nil {
			t.Fatalf("create parent relationship: %v", err)
		}
	}

	ts.e.Use(middleware.Locale())
	rec := ts.doRequestWithLocale(
		http.MethodGet,
		fmt.Sprintf("/api/vaults/%s/contacts/%s/relationships/graph", vault.ID, child.ID),
		"",
		token,
		"zh",
	)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var graph dto.ContactGraphResponse
	if err := json.Unmarshal(resp.Data, &graph); err != nil {
		t.Fatalf("parse graph response: %v", err)
	}
	if len(graph.Nodes) != 3 {
		t.Fatalf("nodes = %d, want full three-generation component", len(graph.Nodes))
	}
	foundLocalizedGrandParent := false
	for _, edge := range graph.Edges {
		for _, relation := range edge.Relations {
			if relation.SourceKind == "grand_parent" && relation.SourceLabel == "祖父母" && relation.Inferred {
				foundLocalizedGrandParent = true
			}
			if relation.TargetKind == "grand_parent" && relation.TargetLabel == "祖父母" && relation.Inferred {
				foundLocalizedGrandParent = true
			}
		}
	}
	if !foundLocalizedGrandParent {
		t.Fatalf("localized inferred grandparent relation missing: %#v", graph.Edges)
	}
}

// ==================== RelationshipType Sub-resource CRUD ====================

func TestRelationshipType_Create(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "test@example.com")

	var groupTypeID uint
	ts.db.Raw("SELECT id FROM relationship_group_types LIMIT 1").Scan(&groupTypeID)
	if groupTypeID == 0 {
		t.Fatal("no seeded relationship group type found")
	}

	rec := ts.doRequest(http.MethodPost,
		fmt.Sprintf("/api/settings/personalize/relationship-types/%d/types", groupTypeID),
		`{"name":"Mentor","name_reverse_relationship":"Mentee"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
}

func TestRelationshipType_Update(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "test@example.com")

	var groupTypeID uint
	ts.db.Raw("SELECT id FROM relationship_group_types LIMIT 1").Scan(&groupTypeID)

	rec := ts.doRequest(http.MethodPost,
		fmt.Sprintf("/api/settings/personalize/relationship-types/%d/types", groupTypeID),
		`{"name":"Mentor","name_reverse_relationship":"Mentee"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create failed: %d %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var created struct {
		ID uint `json:"id"`
	}
	json.Unmarshal(resp.Data, &created)

	rec = ts.doRequest(http.MethodPut,
		fmt.Sprintf("/api/settings/personalize/relationship-types/%d/types/%d", groupTypeID, created.ID),
		`{"name":"Coach","name_reverse_relationship":"Coachee"}`, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRelationshipType_Delete(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "test@example.com")

	var groupTypeID uint
	ts.db.Raw("SELECT id FROM relationship_group_types LIMIT 1").Scan(&groupTypeID)

	rec := ts.doRequest(http.MethodPost,
		fmt.Sprintf("/api/settings/personalize/relationship-types/%d/types", groupTypeID),
		`{"name":"Mentor","name_reverse_relationship":"Mentee"}`, token)
	resp := parseResponse(t, rec)
	var created struct {
		ID uint `json:"id"`
	}
	json.Unmarshal(resp.Data, &created)

	rec = ts.doRequest(http.MethodDelete,
		fmt.Sprintf("/api/settings/personalize/relationship-types/%d/types/%d", groupTypeID, created.ID),
		"", token)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRelationshipType_DeleteUndeletable(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "test@example.com")

	var groupTypeID, typeID uint
	ts.db.Raw("SELECT relationship_group_type_id, id FROM relationship_types WHERE can_be_deleted = false LIMIT 1").Row().Scan(&groupTypeID, &typeID)
	if typeID == 0 {
		t.Skip("no undeletable relationship type found in seed data")
	}

	rec := ts.doRequest(http.MethodDelete,
		fmt.Sprintf("/api/settings/personalize/relationship-types/%d/types/%d", groupTypeID, typeID),
		"", token)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestRelationshipType_GroupNotFound(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "test@example.com")

	rec := ts.doRequest(http.MethodPost,
		"/api/settings/personalize/relationship-types/99999/types",
		`{"name":"Mentor","name_reverse_relationship":"Mentee"}`, token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

// ==================== CallReason Sub-resource CRUD ====================

func TestCallReason_Create(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "test@example.com")

	var callReasonTypeID uint
	ts.db.Raw("SELECT id FROM call_reason_types LIMIT 1").Scan(&callReasonTypeID)
	if callReasonTypeID == 0 {
		t.Fatal("no seeded call reason type found")
	}

	rec := ts.doRequest(http.MethodPost,
		fmt.Sprintf("/api/settings/personalize/call-reasons/%d/reasons", callReasonTypeID),
		`{"label":"Follow-up call"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
}

func TestCallReason_Update(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "test@example.com")

	var callReasonTypeID uint
	ts.db.Raw("SELECT id FROM call_reason_types LIMIT 1").Scan(&callReasonTypeID)

	rec := ts.doRequest(http.MethodPost,
		fmt.Sprintf("/api/settings/personalize/call-reasons/%d/reasons", callReasonTypeID),
		`{"label":"Follow-up call"}`, token)
	resp := parseResponse(t, rec)
	var created struct {
		ID uint `json:"id"`
	}
	json.Unmarshal(resp.Data, &created)

	rec = ts.doRequest(http.MethodPut,
		fmt.Sprintf("/api/settings/personalize/call-reasons/%d/reasons/%d", callReasonTypeID, created.ID),
		`{"label":"Check-in call"}`, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCallReason_Delete(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "test@example.com")

	var callReasonTypeID uint
	ts.db.Raw("SELECT id FROM call_reason_types LIMIT 1").Scan(&callReasonTypeID)

	rec := ts.doRequest(http.MethodPost,
		fmt.Sprintf("/api/settings/personalize/call-reasons/%d/reasons", callReasonTypeID),
		`{"label":"Follow-up call"}`, token)
	resp := parseResponse(t, rec)
	var created struct {
		ID uint `json:"id"`
	}
	json.Unmarshal(resp.Data, &created)

	rec = ts.doRequest(http.MethodDelete,
		fmt.Sprintf("/api/settings/personalize/call-reasons/%d/reasons/%d", callReasonTypeID, created.ID),
		"", token)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCallReason_TypeNotFound(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "test@example.com")

	rec := ts.doRequest(http.MethodPost,
		"/api/settings/personalize/call-reasons/99999/reasons",
		`{"label":"Test"}`, token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestContactQuickSearch_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "search-test@example.com")
	vault := ts.createTestVault(t, token, "Search Vault")
	ts.createTestContact(t, token, vault.ID, "Alice")
	ts.createTestContact(t, token, vault.ID, "Bob")
	ts.createTestContact(t, token, vault.ID, "Charlie")

	rec := ts.doRequest(http.MethodPost,
		fmt.Sprintf("/api/vaults/%s/search/contacts", vault.ID),
		`{"search_term":"Alice"}`, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var results []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(resp.Data, &results); err != nil {
		t.Fatalf("failed to parse search results: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	if results[0].ID == "" {
		t.Error("expected non-empty ID")
	}

	rec = ts.doRequest(http.MethodPost,
		fmt.Sprintf("/api/vaults/%s/search/contacts", vault.ID),
		`{"search_term":"Doe"}`, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	json.Unmarshal(resp.Data, &results)
	if len(results) != 3 {
		t.Fatalf("expected 3 results for 'Doe' (all have last_name Doe), got %d", len(results))
	}
}

func TestContactQuickSearch_EmptyTerm(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "search-empty@example.com")
	vault := ts.createTestVault(t, token, "Search Vault 2")

	rec := ts.doRequest(http.MethodPost,
		fmt.Sprintf("/api/vaults/%s/search/contacts", vault.ID),
		`{"search_term":""}`, token)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for empty search_term, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestTaskListCompleted_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "task-completed@example.com")
	vault := ts.createTestVault(t, token, "Task Vault")
	contact := ts.createTestContact(t, token, vault.ID, "TaskContact")

	basePath := fmt.Sprintf("/api/vaults/%s/contacts/%s/tasks", vault.ID, contact.ID)

	rec := ts.doRequest(http.MethodPost, basePath, `{"label":"Task 1"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create task 1 failed: %d %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var task1 struct {
		ID uint `json:"id"`
	}
	json.Unmarshal(resp.Data, &task1)

	rec = ts.doRequest(http.MethodPost, basePath, `{"label":"Task 2"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create task 2 failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodPost, basePath, `{"label":"Task 3"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create task 3 failed: %d %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var task3 struct {
		ID uint `json:"id"`
	}
	json.Unmarshal(resp.Data, &task3)

	rec = ts.doRequest(http.MethodPut, fmt.Sprintf("%s/%d/toggle", basePath, task1.ID), "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("toggle task 1 failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = ts.doRequest(http.MethodPut, fmt.Sprintf("%s/%d/toggle", basePath, task3.ID), "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("toggle task 3 failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodGet, basePath+"/completed", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("list completed tasks failed: %d %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var completed []struct {
		ID        uint   `json:"id"`
		Label     string `json:"label"`
		Completed bool   `json:"completed"`
	}
	if err := json.Unmarshal(resp.Data, &completed); err != nil {
		t.Fatalf("failed to parse completed tasks: %v", err)
	}
	if len(completed) != 2 {
		t.Fatalf("expected 2 completed tasks, got %d", len(completed))
	}
	for _, task := range completed {
		if !task.Completed {
			t.Errorf("expected task %d to be completed", task.ID)
		}
	}

	rec = ts.doRequest(http.MethodGet, basePath, "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("list all tasks failed: %d %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var allTasks []struct {
		ID uint `json:"id"`
	}
	json.Unmarshal(resp.Data, &allTasks)
	if len(allTasks) != 3 {
		t.Fatalf("expected 3 total tasks, got %d", len(allTasks))
	}
}

func TestCurrencyToggle_Success(t *testing.T) {
	ts := setupTestServer(t)
	if err := models.SeedCurrencies(ts.db); err != nil {
		t.Fatalf("seed currencies: %v", err)
	}
	token, _ := ts.registerTestUser(t, "cur-toggle@test.com")

	rec := ts.doRequest(http.MethodGet, "/api/currencies", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var currencies []struct {
		ID   uint   `json:"id"`
		Code string `json:"code"`
	}
	json.Unmarshal(resp.Data, &currencies)
	if len(currencies) == 0 {
		t.Fatal("expected currencies to exist after seed")
	}
	currID := currencies[0].ID

	rec = ts.doRequest(http.MethodPut, fmt.Sprintf("/api/settings/personalize/currencies/%d/toggle", currID), "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on first toggle, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodPut, fmt.Sprintf("/api/settings/personalize/currencies/%d/toggle", currID), "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on second toggle, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCurrencyEnableAll_Success(t *testing.T) {
	ts := setupTestServer(t)
	if err := models.SeedCurrencies(ts.db); err != nil {
		t.Fatalf("seed currencies: %v", err)
	}
	token, _ := ts.registerTestUser(t, "cur-enable@test.com")

	rec := ts.doRequest(http.MethodPost, "/api/settings/personalize/currencies/enable-all", "", token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCurrencyDisableAll_Success(t *testing.T) {
	ts := setupTestServer(t)
	if err := models.SeedCurrencies(ts.db); err != nil {
		t.Fatalf("seed currencies: %v", err)
	}
	token, _ := ts.registerTestUser(t, "cur-disable@test.com")

	rec := ts.doRequest(http.MethodDelete, "/api/settings/personalize/currencies/disable-all", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestPostGet_ViewCount(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "post-view@test.com")
	vault := ts.createTestVault(t, token, "View Vault")
	journalID := ts.createTestJournal(t, token, vault.ID, "View Journal")
	postID := ts.createTestPost(t, token, vault.ID, journalID, "View Post")

	path := fmt.Sprintf("/api/vaults/%s/journals/%d/posts/%d", vault.ID, journalID, postID)

	rec := ts.doRequest(http.MethodGet, path, "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var post struct {
		ViewCount int `json:"view_count"`
	}
	json.Unmarshal(resp.Data, &post)
	if post.ViewCount < 1 {
		t.Fatalf("expected view_count >= 1, got %d", post.ViewCount)
	}
	firstCount := post.ViewCount

	rec = ts.doRequest(http.MethodGet, path, "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	json.Unmarshal(resp.Data, &post)
	if post.ViewCount != firstCount+1 {
		t.Fatalf("expected view_count %d, got %d", firstCount+1, post.ViewCount)
	}
}

func TestPostUpdate_WithContacts(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "post-contacts@test.com")
	vault := ts.createTestVault(t, token, "PC Vault")
	journalID := ts.createTestJournal(t, token, vault.ID, "PC Journal")
	postID := ts.createTestPost(t, token, vault.ID, journalID, "PC Post")
	contact1 := ts.createTestContact(t, token, vault.ID, "Alice")
	contact2 := ts.createTestContact(t, token, vault.ID, "Bob")

	path := fmt.Sprintf("/api/vaults/%s/journals/%d/posts/%d", vault.ID, journalID, postID)

	body := fmt.Sprintf(`{"title":"Updated","written_at":"2024-01-01T00:00:00Z","contact_ids":["%s","%s"]}`, contact1.ID, contact2.ID)
	rec := ts.doRequest(http.MethodPut, path, body, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var postResp struct {
		Contacts []struct {
			ID string `json:"id"`
		} `json:"contacts"`
	}
	json.Unmarshal(resp.Data, &postResp)
	if len(postResp.Contacts) != 2 {
		t.Fatalf("expected 2 contacts, got %d", len(postResp.Contacts))
	}

	body = fmt.Sprintf(`{"title":"Updated Again","written_at":"2024-01-01T00:00:00Z","contact_ids":["%s"]}`, contact1.ID)
	rec = ts.doRequest(http.MethodPut, path, body, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	json.Unmarshal(resp.Data, &postResp)
	if len(postResp.Contacts) != 1 {
		t.Fatalf("expected 1 contact, got %d", len(postResp.Contacts))
	}
}

func TestPostCreate_WithContactsAndLastContacted(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "post-create-contacts@test.com")
	vault := ts.createTestVault(t, token, "Post Contacts Vault")
	journalID := ts.createTestJournal(t, token, vault.ID, "Post Contacts Journal")
	contact := ts.createTestContact(t, token, vault.ID, "Alice")
	writtenAt := "2025-01-15T10:30:00Z"

	path := fmt.Sprintf("/api/vaults/%s/journals/%d/posts", vault.ID, journalID)
	body := fmt.Sprintf(`{"title":"Lunch","written_at":"%s","contact_ids":["%s","%s"],"update_last_contacted":true}`, writtenAt, contact.ID, contact.ID)
	rec := ts.doRequest(http.MethodPost, path, body, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	resp := parseResponse(t, rec)
	var post struct {
		Contacts []struct {
			ID string `json:"id"`
		} `json:"contacts"`
	}
	if err := json.Unmarshal(resp.Data, &post); err != nil {
		t.Fatalf("unmarshal created post: %v", err)
	}
	if len(post.Contacts) != 1 || post.Contacts[0].ID != contact.ID {
		t.Fatalf("post contacts = %+v, want only %q", post.Contacts, contact.ID)
	}

	var storedContact models.Contact
	if err := ts.db.First(&storedContact, "id = ?", contact.ID).Error; err != nil {
		t.Fatalf("load contact: %v", err)
	}
	wantLastTalkedTo, err := time.Parse(time.RFC3339, writtenAt)
	if err != nil {
		t.Fatalf("parse written_at: %v", err)
	}
	if storedContact.LastTalkedTo == nil || !storedContact.LastTalkedTo.Equal(wantLastTalkedTo) {
		t.Fatalf("last_talked_to = %v, want %v", storedContact.LastTalkedTo, wantLastTalkedTo)
	}
}

func TestPostCreate_RejectsCrossVaultContact(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "post-cross-vault-contact@test.com")
	vault := ts.createTestVault(t, token, "Post Vault")
	foreignVault := ts.createTestVault(t, token, "Foreign Contact Vault")
	journalID := ts.createTestJournal(t, token, vault.ID, "Post Journal")
	foreignContact := ts.createTestContact(t, token, foreignVault.ID, "Mallory")

	path := fmt.Sprintf("/api/vaults/%s/journals/%d/posts", vault.ID, journalID)
	body := fmt.Sprintf(`{"title":"Blocked","written_at":"2025-01-15T10:30:00Z","contact_ids":["%s"]}`, foreignContact.ID)
	rec := ts.doRequest(http.MethodPost, path, body, token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}

	var postCount int64
	if err := ts.db.Model(&models.Post{}).Where("journal_id = ?", journalID).Count(&postCount).Error; err != nil {
		t.Fatalf("count rejected posts: %v", err)
	}
	if postCount != 0 {
		t.Fatalf("rejected post count = %d, want 0", postCount)
	}
}

func TestGroupMembers_AddReturnsAffectedCountAndIsIdempotent(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "group-members-add@test.com")
	vault := ts.createTestVault(t, token, "Group Members Vault")
	firstContact := ts.createTestContact(t, token, vault.ID, "Alice")
	secondContact := ts.createTestContact(t, token, vault.ID, "Bob")
	group := models.Group{VaultID: vault.ID, Name: "Friends"}
	if err := ts.db.Create(&group).Error; err != nil {
		t.Fatalf("create group: %v", err)
	}

	path := fmt.Sprintf("/api/vaults/%s/groups/%d/members", vault.ID, group.ID)
	body := fmt.Sprintf(`{"contact_ids":["%s","%s","%s"]}`, firstContact.ID, secondContact.ID, firstContact.ID)
	rec := ts.doRequest(http.MethodPost, path, body, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var added struct {
		AffectedCount int64 `json:"affected_count"`
	}
	if err := json.Unmarshal(resp.Data, &added); err != nil {
		t.Fatalf("unmarshal add response: %v", err)
	}
	if added.AffectedCount != 2 {
		t.Fatalf("affected_count = %d, want 2", added.AffectedCount)
	}

	rec = ts.doRequest(http.MethodPost, path, fmt.Sprintf(`{"contact_ids":["%s","%s"]}`, firstContact.ID, secondContact.ID), token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for repeated add, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	if err := json.Unmarshal(resp.Data, &added); err != nil {
		t.Fatalf("unmarshal repeated add response: %v", err)
	}
	if added.AffectedCount != 0 {
		t.Fatalf("repeat affected_count = %d, want 0", added.AffectedCount)
	}
}

func TestGroupMembers_RemoveReturnsAffectedCount(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "group-members-remove@test.com")
	vault := ts.createTestVault(t, token, "Group Members Vault")
	firstContact := ts.createTestContact(t, token, vault.ID, "Alice")
	secondContact := ts.createTestContact(t, token, vault.ID, "Bob")
	group := models.Group{VaultID: vault.ID, Name: "Friends"}
	if err := ts.db.Create(&group).Error; err != nil {
		t.Fatalf("create group: %v", err)
	}
	if err := ts.db.Create(&[]models.ContactGroup{
		{GroupID: group.ID, ContactID: firstContact.ID},
		{GroupID: group.ID, ContactID: secondContact.ID},
	}).Error; err != nil {
		t.Fatalf("seed group members: %v", err)
	}

	path := fmt.Sprintf("/api/vaults/%s/groups/%d/members", vault.ID, group.ID)
	rec := ts.doRequest(http.MethodDelete, path, fmt.Sprintf(`{"contact_ids":["%s","%s"]}`, firstContact.ID, firstContact.ID), token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var removed struct {
		AffectedCount int64 `json:"affected_count"`
	}
	if err := json.Unmarshal(resp.Data, &removed); err != nil {
		t.Fatalf("unmarshal remove response: %v", err)
	}
	if removed.AffectedCount != 1 {
		t.Fatalf("affected_count = %d, want 1", removed.AffectedCount)
	}

	var remainingCount int64
	if err := ts.db.Model(&models.ContactGroup{}).Where("group_id = ?", group.ID).Count(&remainingCount).Error; err != nil {
		t.Fatalf("count remaining members: %v", err)
	}
	if remainingCount != 1 {
		t.Fatalf("remaining group members = %d, want 1", remainingCount)
	}
}

func TestGroupMembersRejectStructuralContactIDsWhileMissingContactsRemainNotFound(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "group-members-contact-id-validation@test.com")
	vault := ts.createTestVault(t, token, "Group Members Validation Vault")
	group := models.Group{VaultID: vault.ID, Name: "Friends"}
	if err := ts.db.Create(&group).Error; err != nil {
		t.Fatalf("create group: %v", err)
	}
	path := fmt.Sprintf("/api/vaults/%s/groups/%d/members", vault.ID, group.ID)
	missingContactID := uuid.NewString()
	overLimitContactID := uuid.NewString()
	overLimitIDs := strings.TrimSuffix(strings.Repeat(fmt.Sprintf(`"%s",`, overLimitContactID), 501), ",")

	tests := []struct {
		name       string
		method     string
		contactIDs string
		wantStatus int
	}{
		{name: "invalid UUID", method: http.MethodPost, contactIDs: `"not-a-uuid"`, wantStatus: http.StatusBadRequest},
		{name: "empty UUID", method: http.MethodDelete, contactIDs: `""`, wantStatus: http.StatusBadRequest},
		{name: "more than 500 repeated UUIDs", method: http.MethodPost, contactIDs: overLimitIDs, wantStatus: http.StatusBadRequest},
		{name: "valid missing UUID", method: http.MethodPost, contactIDs: fmt.Sprintf(`"%s"`, missingContactID), wantStatus: http.StatusNotFound},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"contact_ids":[%s]}`, test.contactIDs)
			rec := ts.doRequest(test.method, path, body, token)

			if rec.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d: %s", rec.Code, test.wantStatus, rec.Body.String())
			}
		})
	}
}

func TestPostCreateAndUpdateRejectStructuralContactIDsWhileMissingContactsRemainNotFound(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "post-contact-id-validation@test.com")
	vault := ts.createTestVault(t, token, "Post Validation Vault")
	journalID := ts.createTestJournal(t, token, vault.ID, "Post Validation Journal")
	postID := ts.createTestPost(t, token, vault.ID, journalID, "Existing Post")
	createPath := fmt.Sprintf("/api/vaults/%s/journals/%d/posts", vault.ID, journalID)
	updatePath := fmt.Sprintf("%s/%d", createPath, postID)
	missingContactID := uuid.NewString()
	overLimitContactID := uuid.NewString()
	overLimitIDs := strings.TrimSuffix(strings.Repeat(fmt.Sprintf(`"%s",`, overLimitContactID), 501), ",")

	tests := []struct {
		name       string
		path       string
		contactIDs string
		wantStatus int
	}{
		{name: "create rejects invalid UUID", path: createPath, contactIDs: `"not-a-uuid"`, wantStatus: http.StatusBadRequest},
		{name: "create rejects empty UUID", path: createPath, contactIDs: `""`, wantStatus: http.StatusBadRequest},
		{name: "create rejects more than 500 repeated UUIDs", path: createPath, contactIDs: overLimitIDs, wantStatus: http.StatusBadRequest},
		{name: "create preserves missing UUID as not found", path: createPath, contactIDs: fmt.Sprintf(`"%s"`, missingContactID), wantStatus: http.StatusNotFound},
		{name: "update rejects invalid UUID", path: updatePath, contactIDs: `"not-a-uuid"`, wantStatus: http.StatusBadRequest},
		{name: "update rejects empty UUID", path: updatePath, contactIDs: `""`, wantStatus: http.StatusBadRequest},
		{name: "update rejects more than 500 repeated UUIDs", path: updatePath, contactIDs: overLimitIDs, wantStatus: http.StatusBadRequest},
		{name: "update preserves missing UUID as not found", path: updatePath, contactIDs: fmt.Sprintf(`"%s"`, missingContactID), wantStatus: http.StatusNotFound},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"title":"Updated","written_at":"2025-01-15T10:30:00Z","contact_ids":[%s]}`, test.contactIDs)
			method := http.MethodPost
			if test.path == updatePath {
				method = http.MethodPut
			}
			rec := ts.doRequest(method, test.path, body, token)

			if rec.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d: %s", rec.Code, test.wantStatus, rec.Body.String())
			}
		})
	}
}

func TestNotificationCreate_HasToken(t *testing.T) {
	ts := setupTestServer(t)
	token, auth := ts.registerTestUser(t, "notif-create@test.com")

	rec := ts.doRequest(http.MethodPost, "/api/settings/notifications",
		`{"type":"email","label":"Test","content":"test@example.com"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var channel struct {
		ID uint `json:"id"`
	}
	json.Unmarshal(resp.Data, &channel)
	if channel.ID == 0 {
		t.Fatal("expected channel ID > 0")
	}

	var dbChannel models.UserNotificationChannel
	if err := ts.db.Where("id = ? AND user_id = ?", channel.ID, auth.User.ID).First(&dbChannel).Error; err != nil {
		t.Fatalf("failed to query channel from DB: %v", err)
	}
	if dbChannel.VerificationToken == nil || *dbChannel.VerificationToken == "" {
		t.Fatal("expected VerificationToken to be set, got nil/empty")
	}
}

func TestNotificationVerify_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, auth := ts.registerTestUser(t, "notif-verify@test.com")
	ts.createTestVault(t, token, "Notif Vault")

	rec := ts.doRequest(http.MethodPost, "/api/settings/notifications",
		`{"type":"email","label":"Verify Me","content":"verify@example.com"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var channel struct {
		ID uint `json:"id"`
	}
	json.Unmarshal(resp.Data, &channel)

	var dbChannel models.UserNotificationChannel
	if err := ts.db.Where("id = ? AND user_id = ?", channel.ID, auth.User.ID).First(&dbChannel).Error; err != nil {
		t.Fatalf("failed to query channel: %v", err)
	}
	if dbChannel.VerificationToken == nil {
		t.Fatal("expected VerificationToken to be set")
	}
	verifyToken := *dbChannel.VerificationToken

	rec = ts.doRequest(http.MethodGet, fmt.Sprintf("/api/settings/notifications/%d/verify/%s", channel.ID, verifyToken), "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	if err := ts.db.Where("id = ?", channel.ID).First(&dbChannel).Error; err != nil {
		t.Fatalf("failed to reload channel: %v", err)
	}
	if dbChannel.VerifiedAt == nil {
		t.Fatal("expected VerifiedAt to be set after verification")
	}
	if !dbChannel.Active {
		t.Fatal("expected channel to be active after verification")
	}
}

func TestNotificationUpdate_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "notif-update@test.com")

	rec := ts.doRequest(http.MethodPost, "/api/settings/notifications",
		`{"type":"shoutrrr","label":"My Bot","content":"telegram://token@telegram?channels=123"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var channel struct {
		ID uint `json:"id"`
	}
	json.Unmarshal(resp.Data, &channel)

	rec = ts.doRequest(http.MethodPut, fmt.Sprintf("/api/settings/notifications/%d", channel.ID),
		`{"label":"Updated Bot","content":"telegram://token@telegram?channels=456"}`, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var updated struct {
		Label   string `json:"label"`
		Content string `json:"content"`
	}
	json.Unmarshal(resp.Data, &updated)
	if updated.Label != "Updated Bot" {
		t.Errorf("expected label 'Updated Bot', got '%s'", updated.Label)
	}
	if updated.Content != "telegram://token@telegram?channels=456" {
		t.Errorf("expected updated content, got '%s'", updated.Content)
	}
}

func TestNotificationUpdate_NotFound(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "notif-update-nf@test.com")

	rec := ts.doRequest(http.MethodPut, "/api/settings/notifications/99999",
		`{"label":"X","content":"x@example.com"}`, token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestNotificationUpdate_EmailResetsVerification(t *testing.T) {
	ts := setupTestServer(t)
	token, auth := ts.registerTestUser(t, "notif-update-reverify@test.com")
	ts.createTestVault(t, token, "V")

	rec := ts.doRequest(http.MethodPost, "/api/settings/notifications",
		`{"type":"email","label":"Email","content":"original@example.com"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var channel struct {
		ID uint `json:"id"`
	}
	json.Unmarshal(resp.Data, &channel)

	var dbChannel models.UserNotificationChannel
	ts.db.Where("id = ? AND user_id = ?", channel.ID, auth.User.ID).First(&dbChannel)
	verifyToken := *dbChannel.VerificationToken
	ts.doRequest(http.MethodGet, fmt.Sprintf("/api/settings/notifications/%d/verify/%s", channel.ID, verifyToken), "", token)

	ts.db.First(&dbChannel, channel.ID)
	if dbChannel.VerifiedAt == nil {
		t.Fatal("expected channel to be verified before update")
	}

	rec = ts.doRequest(http.MethodPut, fmt.Sprintf("/api/settings/notifications/%d", channel.ID),
		`{"label":"Email","content":"changed@example.com"}`, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var updated struct {
		Active     bool    `json:"active"`
		VerifiedAt *string `json:"verified_at"`
	}
	json.Unmarshal(resp.Data, &updated)
	if updated.VerifiedAt != nil {
		t.Error("expected verified_at to be null after content change")
	}
	if updated.Active {
		t.Error("expected channel to be inactive after content change")
	}
}

func (ts *testServer) createTestJournal(t *testing.T, token, vaultID, name string) uint {
	t.Helper()
	body := `{"name":"` + name + `"}`
	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vaultID+"/journals", body, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create journal failed: %d %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var data struct {
		ID uint `json:"id"`
	}
	json.Unmarshal(resp.Data, &data)
	return data.ID
}

func (ts *testServer) createTestPost(t *testing.T, token, vaultID string, journalID uint, title string) uint {
	t.Helper()
	body := fmt.Sprintf(`{"title":"%s","written_at":"2024-01-01T00:00:00Z"}`, title)
	path := fmt.Sprintf("/api/vaults/%s/journals/%d/posts", vaultID, journalID)
	rec := ts.doRequest(http.MethodPost, path, body, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create post failed: %d %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var data struct {
		ID uint `json:"id"`
	}
	json.Unmarshal(resp.Data, &data)
	return data.ID
}

func TestPostTagList_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "pt-handler@test.com")
	vault := ts.createTestVault(t, token, "PT Vault")
	journalID := ts.createTestJournal(t, token, vault.ID, "Test Journal")
	postID := ts.createTestPost(t, token, vault.ID, journalID, "Test Post")

	basePath := fmt.Sprintf("/api/vaults/%s/journals/%d/posts/%d/tags", vault.ID, journalID, postID)

	ts.doRequest(http.MethodPost, basePath, `{"name":"alpha"}`, token)
	ts.doRequest(http.MethodPost, basePath, `{"name":"beta"}`, token)

	rec := ts.doRequest(http.MethodGet, basePath, "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var tags []struct {
		ID   uint   `json:"id"`
		Name string `json:"name"`
	}
	json.Unmarshal(resp.Data, &tags)
	if len(tags) != 2 {
		t.Fatalf("expected 2 tags, got %d", len(tags))
	}
}

func TestPostMetricList_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "pm-handler@test.com")
	vault := ts.createTestVault(t, token, "PM Vault")
	journalID := ts.createTestJournal(t, token, vault.ID, "Test Journal")
	postID := ts.createTestPost(t, token, vault.ID, journalID, "Test Post")

	metricPath := fmt.Sprintf("/api/vaults/%s/journals/%d/metrics", vault.ID, journalID)
	rec := ts.doRequest(http.MethodPost, metricPath, `{"label":"Mood"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create journal metric failed: %d %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var jm struct {
		ID uint `json:"id"`
	}
	json.Unmarshal(resp.Data, &jm)

	pmPath := fmt.Sprintf("/api/vaults/%s/journals/%d/posts/%d/metrics", vault.ID, journalID, postID)
	ts.doRequest(http.MethodPost, pmPath, fmt.Sprintf(`{"journal_metric_id":%d,"value":7}`, jm.ID), token)

	rec = ts.doRequest(http.MethodGet, pmPath, "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var metrics []struct {
		ID    uint `json:"id"`
		Value int  `json:"value"`
	}
	json.Unmarshal(resp.Data, &metrics)
	if len(metrics) != 1 {
		t.Fatalf("expected 1 metric, got %d", len(metrics))
	}
	if metrics[0].Value != 7 {
		t.Errorf("expected value 7, got %d", metrics[0].Value)
	}
}

func TestPostMetric_CrossVaultIsolation(t *testing.T) {
	ts := setupTestServer(t)
	owner, _ := ts.registerTestUser(t, "pm-owner@test.com")
	attacker, _ := ts.registerTestUser(t, "pm-attacker@test.com")
	ownerVault := ts.createTestVault(t, owner, "Owner Vault")
	attackerVault := ts.createTestVault(t, attacker, "Attacker Vault")
	journalID := ts.createTestJournal(t, owner, ownerVault.ID, "Journal")
	postID := ts.createTestPost(t, owner, ownerVault.ID, journalID, "Post")

	journalMetricPath := fmt.Sprintf("/api/vaults/%s/journals/%d/metrics", ownerVault.ID, journalID)
	rec := ts.doRequest(http.MethodPost, journalMetricPath, `{"label":"Mood"}`, owner)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create journal metric: %d %s", rec.Code, rec.Body.String())
	}
	var journalMetric struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &journalMetric); err != nil {
		t.Fatal(err)
	}
	ownerPath := fmt.Sprintf("/api/vaults/%s/journals/%d/posts/%d/metrics", ownerVault.ID, journalID, postID)
	body := fmt.Sprintf(`{"journal_metric_id":%d,"value":7}`, journalMetric.ID)
	rec = ts.doRequest(http.MethodPost, ownerPath, body, owner)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create post metric: %d %s", rec.Code, rec.Body.String())
	}
	var postMetric struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &postMetric); err != nil {
		t.Fatal(err)
	}

	attackerPath := fmt.Sprintf("/api/vaults/%s/journals/%d/posts/%d/metrics", attackerVault.ID, journalID, postID)
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, attackerPath, ""},
		{http.MethodPost, attackerPath, body},
		{http.MethodDelete, fmt.Sprintf("%s/%d", attackerPath, postMetric.ID), ""},
	} {
		t.Run(tc.method, func(t *testing.T) {
			rec := ts.doRequest(tc.method, tc.path, tc.body, attacker)
			if rec.Code != http.StatusNotFound {
				t.Errorf("expected 404, got %d: %s", rec.Code, rec.Body.String())
			}
		})
	}

	rec = ts.doRequest(http.MethodGet, ownerPath, "", owner)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner list: %d %s", rec.Code, rec.Body.String())
	}
	var metrics []struct {
		ID    uint `json:"id"`
		Value int  `json:"value"`
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &metrics); err != nil {
		t.Fatal(err)
	}
	if len(metrics) != 1 || metrics[0].ID != postMetric.ID || metrics[0].Value != 7 {
		t.Fatalf("owner metrics changed: %+v", metrics)
	}
	rec = ts.doRequest(http.MethodDelete, fmt.Sprintf("%s/%d", ownerPath, postMetric.ID), "", owner)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("owner delete: %d %s", rec.Code, rec.Body.String())
	}
}

func TestContactTabs_Success(t *testing.T) {
	ts := setupTestServer(t)
	_, auth := ts.registerTestUser(t, "tabs@example.com")
	vault := ts.createTestVault(t, auth.Token, "Tabs Vault")
	contact := ts.createTestContact(t, auth.Token, vault.ID, "Jane")

	rec := ts.doRequest(http.MethodGet,
		fmt.Sprintf("/api/vaults/%s/contacts/%s/tabs", vault.ID, contact.ID),
		"", auth.Token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatalf("expected success=true")
	}

	var tabs struct {
		TemplateID   uint   `json:"template_id"`
		TemplateName string `json:"template_name"`
		Pages        []struct {
			ID      uint   `json:"id"`
			Slug    string `json:"slug"`
			Modules []struct {
				ID   uint   `json:"id"`
				Type string `json:"type"`
			} `json:"modules"`
		} `json:"pages"`
	}
	if err := json.Unmarshal(resp.Data, &tabs); err != nil {
		t.Fatalf("failed to parse tabs: %v", err)
	}
	if tabs.TemplateName != "Default template" {
		t.Errorf("expected 'Default template', got '%s'", tabs.TemplateName)
	}
	if len(tabs.Pages) != 8 {
		t.Fatalf("expected 8 pages, got %d", len(tabs.Pages))
	}
	if tabs.Pages[0].Slug != "summary" {
		t.Errorf("expected first page slug 'summary', got '%s'", tabs.Pages[0].Slug)
	}
	if len(tabs.Pages[1].Modules) != 7 {
		t.Errorf("expected 7 modules on contact page, got %d", len(tabs.Pages[1].Modules))
	}
	moduleCounts := map[string]int{}
	for _, page := range tabs.Pages {
		for _, module := range page.Modules {
			moduleCounts[module.Type]++
		}
	}
	if moduleCounts["relationships"] != 1 || moduleCounts["relationship_network"] != 1 {
		t.Fatalf("relationship list and graph must each appear exactly once: %v", moduleCounts)
	}
}

func TestContactTabs_ContactNotFound(t *testing.T) {
	ts := setupTestServer(t)
	_, auth := ts.registerTestUser(t, "tabs404@example.com")
	vault := ts.createTestVault(t, auth.Token, "Tabs404 Vault")

	rec := ts.doRequest(http.MethodGet,
		fmt.Sprintf("/api/vaults/%s/contacts/%s/tabs", vault.ID, "nonexistent-id"),
		"", auth.Token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

type davSubscriptionData struct {
	ID                 string  `json:"id"`
	VaultID            string  `json:"vault_id"`
	URI                string  `json:"uri"`
	Username           string  `json:"username"`
	Active             bool    `json:"active"`
	SyncWay            uint8   `json:"sync_way"`
	Frequency          int     `json:"frequency"`
	LastSynchronizedAt *string `json:"last_synchronized_at"`
}

func (ts *testServer) createTestDavSubscription(t *testing.T, token, vaultID string) davSubscriptionData {
	t.Helper()
	body := `{"uri":"https://dav.example.com/contacts/","username":"testuser","password":"testpass","sync_way":2,"frequency":180}`
	rec := ts.doRequest(http.MethodPost,
		fmt.Sprintf("/api/vaults/%s/dav/subscriptions", vaultID),
		body, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create dav subscription failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var data davSubscriptionData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse dav subscription data: %v", err)
	}
	return data
}

func TestDavSubscription_Create_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "dav-create@test.com")
	vault := ts.createTestVault(t, token, "DAV Create Vault")

	body := `{"uri":"https://dav.example.com/contacts/","username":"testuser","password":"testpass","sync_way":2,"frequency":180}`
	rec := ts.doRequest(http.MethodPost,
		fmt.Sprintf("/api/vaults/%s/dav/subscriptions", vault.ID),
		body, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	var sub davSubscriptionData
	if err := json.Unmarshal(resp.Data, &sub); err != nil {
		t.Fatalf("failed to parse subscription: %v", err)
	}
	if sub.ID == "" {
		t.Error("expected non-empty subscription ID")
	}
	if sub.VaultID != vault.ID {
		t.Errorf("expected vault_id=%s, got %s", vault.ID, sub.VaultID)
	}
	if sub.URI != "https://dav.example.com/contacts/" {
		t.Errorf("expected uri=https://dav.example.com/contacts/, got %s", sub.URI)
	}
	if sub.Username != "testuser" {
		t.Errorf("expected username=testuser, got %s", sub.Username)
	}
	if sub.SyncWay != 2 {
		t.Errorf("expected sync_way=2, got %d", sub.SyncWay)
	}
	if sub.Frequency != 180 {
		t.Errorf("expected frequency=180, got %d", sub.Frequency)
	}
	if !sub.Active {
		t.Error("expected active=true")
	}
}

func TestDavSubscription_Create_MissingFields(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "dav-create-bad@test.com")
	vault := ts.createTestVault(t, token, "DAV Create Bad Vault")

	body := `{"uri":"https://dav.example.com/contacts/"}`
	rec := ts.doRequest(http.MethodPost,
		fmt.Sprintf("/api/vaults/%s/dav/subscriptions", vault.ID),
		body, token)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rec.Code, rec.Body.String())
	}

	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
}

func TestDavSubscription_List_Empty(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "dav-list-empty@test.com")
	vault := ts.createTestVault(t, token, "DAV List Empty Vault")

	rec := ts.doRequest(http.MethodGet,
		fmt.Sprintf("/api/vaults/%s/dav/subscriptions", vault.ID),
		"", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	var subs []davSubscriptionData
	if err := json.Unmarshal(resp.Data, &subs); err != nil {
		t.Fatalf("failed to parse subscriptions: %v", err)
	}
	if len(subs) != 0 {
		t.Errorf("expected 0 subscriptions, got %d", len(subs))
	}
}

func TestDavSubscription_List_WithData(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "dav-list-data@test.com")
	vault := ts.createTestVault(t, token, "DAV List Data Vault")

	ts.createTestDavSubscription(t, token, vault.ID)

	rec := ts.doRequest(http.MethodGet,
		fmt.Sprintf("/api/vaults/%s/dav/subscriptions", vault.ID),
		"", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	resp := parseResponse(t, rec)
	var subs []davSubscriptionData
	if err := json.Unmarshal(resp.Data, &subs); err != nil {
		t.Fatalf("failed to parse subscriptions: %v", err)
	}
	if len(subs) != 1 {
		t.Fatalf("expected 1 subscription, got %d", len(subs))
	}
	if subs[0].URI != "https://dav.example.com/contacts/" {
		t.Errorf("expected uri=https://dav.example.com/contacts/, got %s", subs[0].URI)
	}
}

func TestDavSubscription_Get_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "dav-get@test.com")
	vault := ts.createTestVault(t, token, "DAV Get Vault")

	created := ts.createTestDavSubscription(t, token, vault.ID)

	rec := ts.doRequest(http.MethodGet,
		fmt.Sprintf("/api/vaults/%s/dav/subscriptions/%s", vault.ID, created.ID),
		"", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	var sub davSubscriptionData
	if err := json.Unmarshal(resp.Data, &sub); err != nil {
		t.Fatalf("failed to parse subscription: %v", err)
	}
	if sub.ID != created.ID {
		t.Errorf("expected id=%s, got %s", created.ID, sub.ID)
	}
	if sub.Username != "testuser" {
		t.Errorf("expected username=testuser, got %s", sub.Username)
	}
}

func TestDavSubscription_Get_NotFound(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "dav-get404@test.com")
	vault := ts.createTestVault(t, token, "DAV Get404 Vault")

	rec := ts.doRequest(http.MethodGet,
		fmt.Sprintf("/api/vaults/%s/dav/subscriptions/%s", vault.ID, "nonexistent-id"),
		"", token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestDavSubscription_Update_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "dav-update@test.com")
	vault := ts.createTestVault(t, token, "DAV Update Vault")

	created := ts.createTestDavSubscription(t, token, vault.ID)

	// Pointing the subscription at another server requires its password again.
	body := `{"uri":"https://dav2.example.com/contacts/","username":"newuser","password":"new-remote-password","sync_way":3,"frequency":60}`
	rec := ts.doRequest(http.MethodPut,
		fmt.Sprintf("/api/vaults/%s/dav/subscriptions/%s", vault.ID, created.ID),
		body, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	var sub davSubscriptionData
	if err := json.Unmarshal(resp.Data, &sub); err != nil {
		t.Fatalf("failed to parse subscription: %v", err)
	}
	if sub.URI != "https://dav2.example.com/contacts/" {
		t.Errorf("expected uri=https://dav2.example.com/contacts/, got %s", sub.URI)
	}
	if sub.Username != "newuser" {
		t.Errorf("expected username=newuser, got %s", sub.Username)
	}
	if sub.SyncWay != 3 {
		t.Errorf("expected sync_way=3, got %d", sub.SyncWay)
	}
	if sub.Frequency != 60 {
		t.Errorf("expected frequency=60, got %d", sub.Frequency)
	}
}

func TestDavSubscription_Delete_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "dav-delete@test.com")
	vault := ts.createTestVault(t, token, "DAV Delete Vault")

	created := ts.createTestDavSubscription(t, token, vault.ID)

	rec := ts.doRequest(http.MethodDelete,
		fmt.Sprintf("/api/vaults/%s/dav/subscriptions/%s", vault.ID, created.ID),
		"", token)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodGet,
		fmt.Sprintf("/api/vaults/%s/dav/subscriptions/%s", vault.ID, created.ID),
		"", token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestDavSubscription_Delete_NotFound(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "dav-delete404@test.com")
	vault := ts.createTestVault(t, token, "DAV Delete404 Vault")

	rec := ts.doRequest(http.MethodDelete,
		fmt.Sprintf("/api/vaults/%s/dav/subscriptions/%s", vault.ID, "nonexistent-id"),
		"", token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestDavSubscription_GetLogs_Empty(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "dav-logs@test.com")
	vault := ts.createTestVault(t, token, "DAV Logs Vault")

	created := ts.createTestDavSubscription(t, token, vault.ID)

	rec := ts.doRequest(http.MethodGet,
		fmt.Sprintf("/api/vaults/%s/dav/subscriptions/%s/logs", vault.ID, created.ID),
		"", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	var logs []json.RawMessage
	if err := json.Unmarshal(resp.Data, &logs); err != nil {
		t.Fatalf("failed to parse logs: %v", err)
	}
	if len(logs) != 0 {
		t.Errorf("expected 0 logs, got %d", len(logs))
	}
	if resp.Meta == nil {
		t.Fatal("expected meta in response")
	}
	if resp.Meta.Total != 0 {
		t.Errorf("expected total=0, got %d", resp.Meta.Total)
	}
}

func TestDavSubscription_Unauthorized(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "dav-unauth@test.com")
	vault := ts.createTestVault(t, token, "DAV Unauth Vault")

	rec := ts.doRequest(http.MethodGet,
		fmt.Sprintf("/api/vaults/%s/dav/subscriptions", vault.ID),
		"", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodPost,
		fmt.Sprintf("/api/vaults/%s/dav/subscriptions", vault.ID),
		`{"uri":"https://dav.example.com/","username":"u","password":"p"}`, "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAvatarUploadAndGet(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "avatar-test@example.com")
	vault := ts.createTestVault(t, token, "Avatar Vault")
	contact := ts.createTestContact(t, token, vault.ID, "AvatarTest")

	// 1) GET avatar before upload -> should return generated initials PNG
	rec := ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/avatar", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET avatar before upload: expected 200, got %d", rec.Code)
	}
	contentType := rec.Header().Get("Content-Type")
	t.Logf("Before upload Content-Type: %s, body size: %d", contentType, rec.Body.Len())

	// 2) Upload avatar via PUT (multipart)
	pngHeader := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	fakeImage := make([]byte, 100)
	copy(fakeImage, pngHeader)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mh := make(textproto.MIMEHeader)
	mh.Set("Content-Disposition", `form-data; name="file"; filename="avatar.png"`)
	mh.Set("Content-Type", "image/png")
	part, err := mw.CreatePart(mh)
	if err != nil {
		t.Fatalf("create part: %v", err)
	}
	part.Write(fakeImage)
	mw.Close()
	avatarPath := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/avatar"
	req := httptest.NewRequest(http.MethodPut, avatarPath, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	ts.e.ServeHTTP(rec, req)
	t.Logf("Upload response: status=%d body=%s", rec.Code, rec.Body.String())
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT avatar: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3) GET avatar after upload -> should return the uploaded image
	rec = ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/avatar", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET avatar after upload: expected 200, got %d", rec.Code)
	}
	contentType = rec.Header().Get("Content-Type")
	t.Logf("After upload Content-Type: %s, body size: %d", contentType, rec.Body.Len())
	bodyBytes := rec.Body.Bytes()
	if len(bodyBytes) != 100 {
		t.Errorf("expected body size 100 (uploaded file), got %d — avatar not returned!", len(bodyBytes))
	}
}

func TestAvatarUploadMoveAndGetFromTargetVault(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "avatar-move@example.com")
	sourceVault := ts.createTestVault(t, token, "Avatar Move Source")
	targetVault := ts.createTestVault(t, token, "Avatar Move Target")
	contact := ts.createTestContact(t, token, sourceVault.ID, "AvatarMove")

	pngHeader := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	fakeImage := make([]byte, 100)
	copy(fakeImage, pngHeader)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mh := make(textproto.MIMEHeader)
	mh.Set("Content-Disposition", `form-data; name="file"; filename="avatar.png"`)
	mh.Set("Content-Type", "image/png")
	part, err := mw.CreatePart(mh)
	if err != nil {
		t.Fatalf("create part: %v", err)
	}
	if _, err := part.Write(fakeImage); err != nil {
		t.Fatalf("write multipart image: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}

	avatarPath := "/api/vaults/" + sourceVault.ID + "/contacts/" + contact.ID + "/avatar"
	req := httptest.NewRequest(http.MethodPut, avatarPath, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	ts.e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT avatar: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	moveBody := fmt.Sprintf(`{"target_vault_id":%q}`, targetVault.ID)
	rec = ts.doRequest(http.MethodPost, "/api/vaults/"+sourceVault.ID+"/contacts/"+contact.ID+"/move", moveBody, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("move contact: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodGet, "/api/vaults/"+sourceVault.ID+"/contacts/"+contact.ID+"/avatar", "", token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("source avatar after move: expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = ts.doRequest(http.MethodGet, "/api/vaults/"+targetVault.ID+"/contacts/"+contact.ID+"/avatar", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("target avatar after move: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), fakeImage) {
		t.Fatalf("expected target avatar body to match uploaded image, got %d bytes", rec.Body.Len())
	}

	var movedContact models.Contact
	if err := ts.db.First(&movedContact, "id = ? AND vault_id = ?", contact.ID, targetVault.ID).Error; err != nil {
		t.Fatalf("load moved contact failed: %v", err)
	}
	if movedContact.FileID == nil {
		t.Fatal("expected moved contact to keep avatar file_id")
	}
	var movedAvatar models.File
	if err := ts.db.First(&movedAvatar, *movedContact.FileID).Error; err != nil {
		t.Fatalf("load moved avatar file failed: %v", err)
	}
	if movedAvatar.VaultID != targetVault.ID || movedAvatar.Type != "avatar" {
		t.Fatalf("expected avatar file in target vault, got vault=%s type=%s", movedAvatar.VaultID, movedAvatar.Type)
	}
}

func TestReportOverviewHandler(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "report-overview@example.com")
	vault := ts.createTestVault(t, token, "Report Vault")
	c1 := ts.createTestContact(t, token, vault.ID, "Alice")
	ts.createTestContact(t, token, vault.ID, "Bob")

	// Add address
	rec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+c1.ID+"/addresses",
		`{"line_1":"123 Main St","city":"Springfield","country":"US","address_type_id":1}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create address: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	// Add important date
	rec = ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+c1.ID+"/dates",
		`{"label":"Birthday","day":15,"month":6,"year":1990}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create date: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	// Get overview
	rec = ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/reports/overview", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("overview: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	var overview struct {
		TotalContacts       int `json:"total_contacts"`
		TotalAddresses      int `json:"total_addresses"`
		TotalImportantDates int `json:"total_important_dates"`
		TotalMoodEntries    int `json:"total_mood_entries"`
	}
	if err := json.Unmarshal(resp.Data, &overview); err != nil {
		t.Fatalf("failed to parse overview: %v", err)
	}
	if overview.TotalContacts != 2 {
		t.Errorf("total_contacts: expected 2, got %d", overview.TotalContacts)
	}
	if overview.TotalAddresses != 1 {
		t.Errorf("total_addresses: expected 1, got %d", overview.TotalAddresses)
	}
	if overview.TotalImportantDates < 1 {
		t.Errorf("total_important_dates: expected >= 1, got %d", overview.TotalImportantDates)
	}
}

func TestInstanceInfo(t *testing.T) {
	ts := setupTestServer(t)

	rec := ts.doRequest(http.MethodGet, "/api/instance/info", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	var info struct {
		Version             string   `json:"version"`
		RegistrationEnabled bool     `json:"registration_enabled"`
		PasswordAuthEnabled bool     `json:"password_auth_enabled"`
		OAuthProviders      []string `json:"oauth_providers"`
		WebAuthnEnabled     bool     `json:"webauthn_enabled"`
		AppName             string   `json:"app_name"`
	}
	if err := json.Unmarshal(resp.Data, &info); err != nil {
		t.Fatalf("failed to parse info: %v", err)
	}
	if info.Version != "test" {
		t.Errorf("expected version 'test', got '%s'", info.Version)
	}
	if !info.RegistrationEnabled {
		t.Error("expected registration_enabled=true by default")
	}
	if !info.PasswordAuthEnabled {
		t.Error("expected password_auth_enabled=true by default")
	}
	if info.AppName != "Monica Test" {
		t.Errorf("expected app_name 'Monica Test', got '%s'", info.AppName)
	}
}

func TestInstanceInfoOAuthProviderUsesSlugAndDisplayName(t *testing.T) {
	ts := setupTestServer(t)
	defer goth.ClearProviders()

	providerService := services.NewOAuthProviderService(ts.db)
	if _, err := providerService.Create(dto.CreateOAuthProviderRequest{
		Type:         "github",
		Name:         "github",
		ClientID:     "client-id",
		ClientSecret: "client-secret",
		DisplayName:  "GitHub Corp",
	}); err != nil {
		t.Fatalf("failed to create OAuth provider: %v", err)
	}

	rec := ts.doRequest(http.MethodGet, "/api/instance/info", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var info struct {
		OAuthProviders       []string                `json:"oauth_providers"`
		OAuthProviderDetails []dto.OAuthProviderInfo `json:"oauth_provider_details"`
	}
	if err := json.Unmarshal(resp.Data, &info); err != nil {
		t.Fatalf("failed to parse instance info: %v", err)
	}
	if len(info.OAuthProviders) != 1 || info.OAuthProviders[0] != "github" {
		t.Fatalf("expected OAuth slug github, got %#v", info.OAuthProviders)
	}
	if len(info.OAuthProviderDetails) != 1 {
		t.Fatalf("expected one OAuth provider detail, got %#v", info.OAuthProviderDetails)
	}
	detail := info.OAuthProviderDetails[0]
	if detail.Name != "github" || detail.DisplayName != "GitHub Corp" {
		t.Errorf("unexpected OAuth provider detail: %#v", detail)
	}
}

func TestAdminListUsers_Pagination(t *testing.T) {
	ts := setupTestServer(t)

	token, _ := ts.registerTestUser(t, "admin-page1@example.com")
	for i := 0; i < 3; i++ {
		ts.registerTestUser(t, fmt.Sprintf("admin-page-%d@example.com", i))
	}

	rec := ts.doRequest(http.MethodGet, "/api/admin/users?page=1&per_page=2", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Meta == nil {
		t.Fatal("expected meta")
	}
	if resp.Meta.Total != 4 {
		t.Errorf("expected total=4, got %d", resp.Meta.Total)
	}
	if resp.Meta.TotalPages != 2 {
		t.Errorf("expected total_pages=2, got %d", resp.Meta.TotalPages)
	}
	var users []json.RawMessage
	if err := json.Unmarshal(resp.Data, &users); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(users) != 2 {
		t.Errorf("expected 2 users on page 1, got %d", len(users))
	}
}

func TestAdminListUsers_Success(t *testing.T) {
	ts := setupTestServer(t)

	token, _ := ts.registerTestUser(t, "admin-h-list@example.com")
	ts.registerTestUser(t, "admin-h-list2@example.com")

	rec := ts.doRequest(http.MethodGet, "/api/admin/users", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	var users []json.RawMessage
	if err := json.Unmarshal(resp.Data, &users); err != nil {
		t.Fatalf("failed to parse users: %v", err)
	}
	if len(users) != 2 {
		t.Errorf("expected 2 users, got %d", len(users))
	}
}

func TestAdminListUsers_NonAdminForbidden(t *testing.T) {
	ts := setupTestServer(t)

	ts.registerTestUser(t, "admin-h-first@example.com")
	token2, _ := ts.registerTestUser(t, "admin-h-nonadmin@example.com")

	rec := ts.doRequest(http.MethodGet, "/api/admin/users", "", token2)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdminListUsers_Unauthenticated(t *testing.T) {
	ts := setupTestServer(t)

	rec := ts.doRequest(http.MethodGet, "/api/admin/users", "", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdminToggleUser_Handler(t *testing.T) {
	ts := setupTestServer(t)
	adminToken, _ := ts.registerTestUser(t, "admin-h-toggle@example.com")
	_, target := ts.registerTestUser(t, "admin-h-toggle-target@example.com")

	rec := ts.doRequest(http.MethodPut,
		"/api/admin/users/"+target.User.ID+"/toggle",
		`{"disabled":true}`, adminToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var user models.User
	ts.db.First(&user, "id = ?", target.User.ID)
	if !user.Disabled {
		t.Error("expected user to be disabled")
	}
}

func TestAdminToggleUser_CannotDisableSelf(t *testing.T) {
	ts := setupTestServer(t)
	adminToken, adminData := ts.registerTestUser(t, "admin-h-self@example.com")

	rec := ts.doRequest(http.MethodPut,
		"/api/admin/users/"+adminData.User.ID+"/toggle",
		`{"disabled":true}`, adminToken)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdminSetAdmin_Handler(t *testing.T) {
	ts := setupTestServer(t)
	adminToken, _ := ts.registerTestUser(t, "admin-h-setadmin@example.com")
	_, target := ts.registerTestUser(t, "admin-h-setadmin-target@example.com")

	rec := ts.doRequest(http.MethodPut,
		"/api/admin/users/"+target.User.ID+"/admin",
		`{"is_instance_administrator":true}`, adminToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var user models.User
	ts.db.First(&user, "id = ?", target.User.ID)
	if !user.IsInstanceAdministrator {
		t.Error("expected user to be instance admin")
	}
}

func TestAdminDeleteUser_Handler(t *testing.T) {
	ts := setupTestServer(t)
	adminToken, _ := ts.registerTestUser(t, "admin-h-delete@example.com")
	_, target := ts.registerTestUser(t, "admin-h-del-target@example.com")

	rec := ts.doRequest(http.MethodDelete,
		"/api/admin/users/"+target.User.ID, "", adminToken)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	var userCount int64
	ts.db.Model(&models.User{}).Where("id = ?", target.User.ID).Count(&userCount)
	if userCount != 0 {
		t.Error("expected user to be deleted")
	}
}

func TestAdminDeleteUser_CannotDeleteSelf(t *testing.T) {
	ts := setupTestServer(t)
	adminToken, adminData := ts.registerTestUser(t, "admin-h-delself@example.com")

	rec := ts.doRequest(http.MethodDelete,
		"/api/admin/users/"+adminData.User.ID, "", adminToken)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdminDeleteUser_SoleVaultManagerConflict(t *testing.T) {
	ts := setupTestServer(t)
	adminToken, _ := ts.registerTestUser(t, "admin-delete-manager-actor@example.com")
	_, owner := ts.registerTestUser(t, "admin-delete-manager-owner@example.com")
	target := createSecondUser(t, ts, owner.User.AccountID, "admin-delete-manager-target@example.com", false)
	vault := models.Vault{AccountID: owner.User.AccountID, Name: "Admin Guard Vault", Type: "personal"}
	if err := ts.db.Create(&vault).Error; err != nil {
		t.Fatalf("create vault: %v", err)
	}
	addUserToVault(t, ts, owner.User.ID, vault.ID, models.PermissionEditor)
	addUserToVault(t, ts, target.ID, vault.ID, models.PermissionManager)

	rec := ts.doRequest(http.MethodDelete, "/api/admin/users/"+target.ID, "", adminToken)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 deleting sole manager, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdminSettings_GetAndUpdate(t *testing.T) {
	ts := setupTestServer(t)
	adminToken, _ := ts.registerTestUser(t, "admin-h-settings@example.com")

	rec := ts.doRequest(http.MethodGet, "/api/admin/settings", "", adminToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var getResp struct {
		Settings []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"settings"`
	}
	if err := json.Unmarshal(resp.Data, &getResp); err != nil {
		t.Fatalf("failed to parse settings: %v", err)
	}
	initialCount := len(getResp.Settings)
	if initialCount != 22 {
		t.Errorf("expected 22 settings initially (seeded from env), got %d", initialCount)
	}

	rec = ts.doRequest(http.MethodPut, "/api/admin/settings",
		`{"settings":[{"key":"app.name","value":"TestApp"},{"key":"test.custom.setting","value":"test"}]}`,
		adminToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("update settings: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	if err := json.Unmarshal(resp.Data, &getResp); err != nil {
		t.Fatalf("failed to parse settings: %v", err)
	}
	if len(getResp.Settings) != 23 {
		t.Errorf("expected 23 settings after update, got %d", len(getResp.Settings))
	}
}

func TestAdminSettings_NonAdminForbidden(t *testing.T) {
	ts := setupTestServer(t)
	ts.registerTestUser(t, "admin-h-settings-first@example.com")
	token2, _ := ts.registerTestUser(t, "admin-h-settings-nonadmin@example.com")

	rec := ts.doRequest(http.MethodGet, "/api/admin/settings", "", token2)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestLoginDisabledUser_Handler(t *testing.T) {
	ts := setupTestServer(t)
	_, data := ts.registerTestUser(t, "disabled-h@example.com")

	ts.db.Model(&models.User{}).Where("id = ?", data.User.ID).Update("disabled", true)

	rec := ts.doRequest(http.MethodPost, "/api/auth/login",
		`{"email":"disabled-h@example.com","password":"password123"}`, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
}

func TestRegisterFirstUserIsInstanceAdmin_Handler(t *testing.T) {
	ts := setupTestServer(t)

	rec := ts.doRequest(http.MethodPost, "/api/auth/register",
		`{"first_name":"First","last_name":"User","email":"first-h@example.com","password":"password123"}`, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var firstUser models.User
	ts.db.Where("email = ?", "first-h@example.com").First(&firstUser)
	if !firstUser.IsInstanceAdministrator {
		t.Error("expected first user to be instance administrator")
	}

	rec = ts.doRequest(http.MethodPost, "/api/auth/register",
		`{"first_name":"Second","last_name":"User","email":"second-h@example.com","password":"password123"}`, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var secondUser models.User
	ts.db.Where("email = ?", "second-h@example.com").First(&secondUser)
	if secondUser.IsInstanceAdministrator {
		t.Error("expected second user NOT to be instance administrator")
	}
}

func TestAdminOAuthProviders_CRUD(t *testing.T) {
	ts := setupTestServer(t)
	adminToken, _ := ts.registerTestUser(t, "admin-oauth-crud@example.com")

	rec := ts.doRequest(http.MethodGet, "/api/admin/oauth-providers", "", adminToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("list: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var list []json.RawMessage
	if err := json.Unmarshal(resp.Data, &list); err != nil {
		t.Fatalf("parse list: %v", err)
	}
	if len(list) != 0 {
		t.Errorf("expected 0 providers initially, got %d", len(list))
	}

	rec = ts.doRequest(http.MethodPost, "/api/admin/oauth-providers",
		`{"type":"github","name":"github","client_id":"test-key","client_secret":"test-secret","display_name":"GitHub"}`,
		adminToken)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var created struct {
		ID          uint   `json:"id"`
		Type        string `json:"type"`
		Name        string `json:"name"`
		DisplayName string `json:"display_name"`
		Enabled     bool   `json:"enabled"`
		HasSecret   bool   `json:"has_secret"`
	}
	if err := json.Unmarshal(resp.Data, &created); err != nil {
		t.Fatalf("parse created: %v", err)
	}
	if created.Type != "github" {
		t.Errorf("expected type 'github', got '%s'", created.Type)
	}
	if !created.Enabled {
		t.Error("expected enabled=true by default")
	}
	if !created.HasSecret {
		t.Error("expected has_secret=true")
	}

	rec = ts.doRequest(http.MethodGet, "/api/admin/oauth-providers", "", adminToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("list after create: expected 200, got %d", rec.Code)
	}
	resp = parseResponse(t, rec)
	if err := json.Unmarshal(resp.Data, &list); err != nil {
		t.Fatalf("parse list: %v", err)
	}
	if len(list) != 1 {
		t.Errorf("expected 1 provider, got %d", len(list))
	}

	updateURL := fmt.Sprintf("/api/admin/oauth-providers/%d", created.ID)
	rec = ts.doRequest(http.MethodPut, updateURL,
		`{"display_name":"GitHub Updated","enabled":false}`, adminToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var updated struct {
		DisplayName string `json:"display_name"`
		Enabled     bool   `json:"enabled"`
	}
	if err := json.Unmarshal(resp.Data, &updated); err != nil {
		t.Fatalf("parse updated: %v", err)
	}
	if updated.DisplayName != "GitHub Updated" {
		t.Errorf("expected display_name 'GitHub Updated', got '%s'", updated.DisplayName)
	}
	if updated.Enabled {
		t.Error("expected enabled=false after update")
	}

	rec = ts.doRequest(http.MethodDelete, updateURL, "", adminToken)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete: expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodGet, "/api/admin/oauth-providers", "", adminToken)
	resp = parseResponse(t, rec)
	if err := json.Unmarshal(resp.Data, &list); err != nil {
		t.Fatalf("parse list: %v", err)
	}
	if len(list) != 0 {
		t.Errorf("expected 0 providers after delete, got %d", len(list))
	}
}

func TestAdminOAuthProviders_NonAdminForbidden(t *testing.T) {
	ts := setupTestServer(t)
	ts.registerTestUser(t, "admin-oauth-first@example.com")
	nonAdminToken, _ := ts.registerTestUser(t, "admin-oauth-nonadmin@example.com")

	rec := ts.doRequest(http.MethodGet, "/api/admin/oauth-providers", "", nonAdminToken)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodPost, "/api/admin/oauth-providers",
		`{"type":"github","name":"github","client_id":"k","client_secret":"s"}`, nonAdminToken)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for create, got %d", rec.Code)
	}
}

func TestAdminRebuildSearchIndex_Success(t *testing.T) {
	ts := setupTestServer(t)
	adminToken, _ := ts.registerTestUser(t, "admin-rebuild-search@example.com")
	vault := ts.createTestVault(t, adminToken, "Rebuild Vault")
	ts.createTestContact(t, adminToken, vault.ID, "John")

	rec := ts.doRequest(http.MethodPost, "/api/admin/search/rebuild", "", adminToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	var result struct {
		ContactsIndexed int `json:"contacts_indexed"`
		NotesIndexed    int `json:"notes_indexed"`
	}
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		t.Fatalf("failed to parse response: %v", err)
	}
	// With NoopEngine, counts should be 0 since search index is a noop
	if result.ContactsIndexed < 0 {
		t.Errorf("expected contacts_indexed >= 0, got %d", result.ContactsIndexed)
	}
	if result.NotesIndexed < 0 {
		t.Errorf("expected notes_indexed >= 0, got %d", result.NotesIndexed)
	}
}

func TestAdminRebuildSearchIndex_NonAdminForbidden(t *testing.T) {
	ts := setupTestServer(t)
	ts.registerTestUser(t, "admin-rebuild-first@example.com")
	nonAdminToken, _ := ts.registerTestUser(t, "admin-rebuild-nonadmin@example.com")

	rec := ts.doRequest(http.MethodPost, "/api/admin/search/rebuild", "", nonAdminToken)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdminRebuildSearchIndex_Unauthenticated(t *testing.T) {
	ts := setupTestServer(t)

	rec := ts.doRequest(http.MethodPost, "/api/admin/search/rebuild", "", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestBackups_RequiresInstanceAdmin(t *testing.T) {
	ts := setupTestServer(t)
	ts.cfg.Backup.Dir = t.TempDir()
	adminToken, _ := ts.registerTestUser(t, "backup-admin@example.com")
	nonAdminToken, _ := ts.registerTestUser(t, "backup-nonadmin@example.com")

	rec := ts.doRequest(http.MethodGet, "/api/admin/backups", "", adminToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("instance admin: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodGet, "/api/admin/backups", "", nonAdminToken)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin: expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodGet, "/api/admin/backups/config", "", adminToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("backup config: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestDisabledUser_JWTRejected(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "disabled-jwt@example.com")

	rec := ts.doRequest(http.MethodGet, "/api/vaults", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("before disable: expected 200, got %d", rec.Code)
	}

	ts.db.Model(&models.User{}).Where("email = ?", "disabled-jwt@example.com").Update("disabled", true)

	rec = ts.doRequest(http.MethodGet, "/api/vaults", "", token)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("after disable: expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Error("expected success=false for disabled user")
	}
}

func enableEmailVerification(ts *testServer) {
	settings := services.NewSystemSettingService(ts.db)
	settings.Set("auth.require_email_verification", "true")
	settings.Set("smtp.host", "test-smtp")
}

func TestVerifyEmail_Handler(t *testing.T) {
	ts := setupTestServer(t)
	enableEmailVerification(ts)

	_, _ = ts.registerTestUser(t, "first@example.com")

	body := `{"first_name":"Second","last_name":"User","email":"second@example.com","password":"password123"}`
	rec := ts.doRequest(http.MethodPost, "/api/auth/register", body, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("register second user: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var user models.User
	ts.db.First(&user, "email = ?", "second@example.com")
	if user.EmailVerificationToken == nil {
		t.Fatal("expected email_verification_token to be set")
	}

	verifyBody := fmt.Sprintf(`{"token":"%s"}`, *user.EmailVerificationToken)
	rec = ts.doRequest(http.MethodPost, "/api/auth/verify-email", verifyBody, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("verify email: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Error("expected success=true")
	}
}

func TestVerifyEmailInvalidToken_Handler(t *testing.T) {
	ts := setupTestServer(t)

	body := `{"token":"invalid-token-12345"}`
	rec := ts.doRequest(http.MethodPost, "/api/auth/verify-email", body, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestResendVerification_Handler(t *testing.T) {
	ts := setupTestServer(t)
	enableEmailVerification(ts)

	_, _ = ts.registerTestUser(t, "first@example.com")

	body := `{"first_name":"Second","last_name":"User","email":"second@example.com","password":"password123"}`
	rec := ts.doRequest(http.MethodPost, "/api/auth/register", body, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("register second user: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var auth authData
	json.Unmarshal(resp.Data, &auth)

	rec = ts.doRequest(http.MethodPost, "/api/auth/resend-verification", "", auth.Token)
	if rec.Code != http.StatusOK {
		t.Fatalf("resend verification: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestUnverifiedUserBlockedFromProtectedEndpoints(t *testing.T) {
	ts := setupTestServer(t)
	enableEmailVerification(ts)

	_, _ = ts.registerTestUser(t, "first@example.com")

	body := `{"first_name":"Second","last_name":"User","email":"second@example.com","password":"password123"}`
	rec := ts.doRequest(http.MethodPost, "/api/auth/register", body, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("register second user: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var auth authData
	json.Unmarshal(resp.Data, &auth)
	secondToken := auth.Token

	rec = ts.doRequest(http.MethodGet, "/api/vaults", "", secondToken)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unverified user: expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	var user models.User
	ts.db.First(&user, "email = ?", "second@example.com")
	if user.EmailVerificationToken == nil {
		t.Fatal("expected token to be set")
	}
	verifyBody := fmt.Sprintf(`{"token":"%s"}`, *user.EmailVerificationToken)
	rec = ts.doRequest(http.MethodPost, "/api/auth/verify-email", verifyBody, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("verify email: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodGet, "/api/vaults", "", secondToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("verified user: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

// --- Personal Access Token handler integration tests ---

func TestPersonalAccessToken_Create(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "pat-create@example.com")

	rec := ts.doRequest(http.MethodPost, "/api/settings/tokens",
		`{"name":"Test Token"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	var data struct {
		ID        uint   `json:"id"`
		Name      string `json:"name"`
		Token     string `json:"token"`
		TokenHint string `json:"token_hint"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse token data: %v", err)
	}
	if data.ID == 0 {
		t.Error("expected non-zero token ID")
	}
	if data.Name != "Test Token" {
		t.Errorf("expected name=Test Token, got %s", data.Name)
	}
	if !strings.HasPrefix(data.Token, "bonds_") {
		t.Errorf("expected token to start with bonds_, got %s", data.Token)
	}
	if data.TokenHint == "" {
		t.Error("expected non-empty token_hint")
	}
}

func TestPersonalAccessToken_List(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "pat-list@example.com")

	// Create two tokens
	rec := ts.doRequest(http.MethodPost, "/api/settings/tokens",
		`{"name":"Token One"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create token 1: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = ts.doRequest(http.MethodPost, "/api/settings/tokens",
		`{"name":"Token Two"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create token 2: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	// List tokens
	rec = ts.doRequest(http.MethodGet, "/api/settings/tokens", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	var items []json.RawMessage
	if err := json.Unmarshal(resp.Data, &items); err != nil {
		t.Fatalf("failed to parse token list: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 tokens, got %d", len(items))
	}

	// Verify no raw token value is exposed in list response
	listBody := string(resp.Data)
	if strings.Contains(listBody, "bonds_") {
		t.Error("list response should not contain raw token value")
	}
}

func TestPersonalAccessToken_Delete(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "pat-delete@example.com")

	// Create a token
	rec := ts.doRequest(http.MethodPost, "/api/settings/tokens",
		`{"name":"To Delete"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create token: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var created struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(resp.Data, &created); err != nil {
		t.Fatalf("failed to parse created token: %v", err)
	}

	// Delete it
	rec = ts.doRequest(http.MethodDelete, fmt.Sprintf("/api/settings/tokens/%d", created.ID), "", token)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	// Verify list is empty
	rec = ts.doRequest(http.MethodGet, "/api/settings/tokens", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("list after delete: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var items []json.RawMessage
	if err := json.Unmarshal(resp.Data, &items); err != nil {
		t.Fatalf("failed to parse token list: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("expected 0 tokens after delete, got %d", len(items))
	}
}

func TestPersonalAccessToken_CreateDuplicateName(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "pat-dup@example.com")

	rec := ts.doRequest(http.MethodPost, "/api/settings/tokens",
		`{"name":"Dup Token"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("first create: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	// Create again with same name
	rec = ts.doRequest(http.MethodPost, "/api/settings/tokens",
		`{"name":"Dup Token"}`, token)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false for duplicate name")
	}
	if resp.Error == nil || resp.Error.Code != "CONFLICT" {
		t.Errorf("expected error code CONFLICT, got %+v", resp.Error)
	}
}

func TestPersonalAccessToken_AuthWithPAT(t *testing.T) {
	ts := setupTestServer(t)
	jwtToken, _ := ts.registerTestUser(t, "pat-auth@example.com")

	// Create a vault first (needed for GET /api/vaults to return something)
	ts.createTestVault(t, jwtToken, "PAT Vault")

	// Create a PAT
	rec := ts.doRequest(http.MethodPost, "/api/settings/tokens",
		`{"name":"Auth Token"}`, jwtToken)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create PAT: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var created struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(resp.Data, &created); err != nil {
		t.Fatalf("failed to parse created token: %v", err)
	}

	// Use PAT as Bearer token to access a protected endpoint
	rec = ts.doRequest(http.MethodGet, "/api/vaults", "", created.Token)
	if rec.Code != http.StatusOK {
		t.Fatalf("PAT auth: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true when using PAT auth")
	}
}

func TestPersonalAccessToken_AuthWithExpiredPAT(t *testing.T) {
	ts := setupTestServer(t)
	jwtToken, _ := ts.registerTestUser(t, "pat-expired@example.com")

	// Create a PAT with an already-expired time
	rec := ts.doRequest(http.MethodPost, "/api/settings/tokens",
		`{"name":"Expired Token","expires_at":"2020-01-01T00:00:00Z"}`, jwtToken)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create expired PAT: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var created struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(resp.Data, &created); err != nil {
		t.Fatalf("failed to parse created token: %v", err)
	}

	// Try to use expired PAT — should get 401
	rec = ts.doRequest(http.MethodGet, "/api/vaults", "", created.Token)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired PAT: expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}

// ==================== ListForContact ====================

func TestListForContact_ReturnsOnlyAssigned(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "listforcontact-assigned@example.com")
	vault := ts.createTestVault(t, token, "LFC Vault")
	contact := ts.createTestContact(t, token, vault.ID, "LFCAssigned")

	// Create a company
	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/companies",
		`{"name":"Assigned Corp","type":"tech"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create company: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var company struct {
		ID   uint   `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(resp.Data, &company); err != nil {
		t.Fatalf("failed to parse company: %v", err)
	}

	// Create a second company (should NOT be returned)
	rec = ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/companies",
		`{"name":"Other Corp","type":"finance"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create company2: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	// Assign the first company to the contact via jobInformation
	rec = ts.doRequest(http.MethodPut,
		fmt.Sprintf("/api/vaults/%s/contacts/%s/jobInformation", vault.ID, contact.ID),
		fmt.Sprintf(`{"company_id":%d,"job_position":"Engineer"}`, company.ID), token)
	if rec.Code != http.StatusOK {
		t.Fatalf("assign job: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// ListForContact should return only the assigned company
	rec = ts.doRequest(http.MethodGet,
		fmt.Sprintf("/api/vaults/%s/contacts/%s/companies/list", vault.ID, contact.ID),
		"", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("list for contact: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var companies []struct {
		ID   uint   `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(resp.Data, &companies); err != nil {
		t.Fatalf("failed to parse companies: %v", err)
	}
	if len(companies) != 1 {
		t.Fatalf("expected 1 company, got %d", len(companies))
	}
	if companies[0].ID != company.ID {
		t.Errorf("expected company ID %d, got %d", company.ID, companies[0].ID)
	}
	if companies[0].Name != "Assigned Corp" {
		t.Errorf("expected company name 'Assigned Corp', got '%s'", companies[0].Name)
	}
}

func TestListForContact_ReturnsEmptyWhenNoCompany(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "listforcontact-empty@example.com")
	vault := ts.createTestVault(t, token, "LFC Empty Vault")
	contact := ts.createTestContact(t, token, vault.ID, "LFCEmpty")

	// Create a company in the vault (should NOT appear since not assigned)
	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/companies",
		`{"name":"Unrelated Corp"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create company: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	// ListForContact should return empty array
	rec = ts.doRequest(http.MethodGet,
		fmt.Sprintf("/api/vaults/%s/contacts/%s/companies/list", vault.ID, contact.ID),
		"", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("list for contact: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var companies []json.RawMessage
	if err := json.Unmarshal(resp.Data, &companies); err != nil {
		t.Fatalf("failed to parse companies: %v", err)
	}
	if len(companies) != 0 {
		t.Errorf("expected 0 companies for unassigned contact, got %d", len(companies))
	}
}

func assertHandlerParticipantIDs(t *testing.T, participants []struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}, expected ...string) {
	t.Helper()
	seen := make(map[string]int, len(participants))
	for _, participant := range participants {
		seen[participant.ID]++
	}
	if len(seen) != len(expected) {
		t.Fatalf("expected participants %v, got %+v", expected, participants)
	}
	for _, id := range expected {
		if seen[id] != 1 {
			t.Fatalf("expected participant %s exactly once, got %+v", id, participants)
		}
	}
}

func TestActivity_CreateListUpdateDelete(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "activity-api@example.com")
	vault := ts.createTestVault(t, token, "Activity Vault")
	contact := ts.createTestContact(t, token, vault.ID, "Primary")
	mentioned := ts.createTestContact(t, token, vault.ID, "Mentioned")
	additional := ts.createTestContact(t, token, vault.ID, "Additional")
	var typeID uint
	ts.db.Raw("SELECT activity_types.id FROM activity_types JOIN activity_categories ON activity_categories.id = activity_types.activity_category_id WHERE activity_categories.vault_id = ? LIMIT 1", vault.ID).Scan(&typeID)
	body := fmt.Sprintf("{\"primary_contact_id\":%q,\"participant_ids\":[%q,%q],\"activity_type_id\":%d,\"title\":\"Dinner\",\"description\":\"Dinner with @[Mentioned](contact:%s)\",\"start_date\":\"2026-06-20T00:00:00Z\",\"start_precision\":\"day\",\"end_status\":\"none\",\"place\":\"Cafe\"}", contact.ID, mentioned.ID, additional.ID, typeID, mentioned.ID)
	rec := ts.doRequest(http.MethodPost, fmt.Sprintf("/api/vaults/%s/activities", vault.ID), body, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var created struct {
		ID           uint   `json:"id"`
		Title        string `json:"title"`
		Participants []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"participants"`
	}
	if err := json.Unmarshal(resp.Data, &created); err != nil {
		t.Fatal(err)
	}
	if created.Title != "Dinner" {
		t.Fatalf("title = %q", created.Title)
	}
	assertHandlerParticipantIDs(t, created.Participants, contact.ID, mentioned.ID, additional.ID)

	rec = ts.doRequest(http.MethodGet, fmt.Sprintf("/api/vaults/%s/activities/%d", vault.ID, created.ID), "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail: %d %s", rec.Code, rec.Body.String())
	}
	var detail dto.ActivityResponse
	if err := json.Unmarshal(parseResponse(t, rec).Data, &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail.Title != "Dinner" || detail.Description == "" || detail.Place != "Cafe" {
		t.Fatalf("activity detail fields = %+v", detail)
	}
	if len(detail.Participants) != 3 || len(detail.MentionedContacts) != 1 || detail.MentionedContacts[0].ID != mentioned.ID {
		t.Fatalf("activity detail associations = participants:%+v mentions:%+v", detail.Participants, detail.MentionedContacts)
	}

	rec = ts.doRequest(http.MethodGet, fmt.Sprintf("/api/vaults/%s/activities/%d", vault.ID, created.ID+999999), "", token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing detail: expected 404, got %d %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodGet, fmt.Sprintf("/api/vaults/%s/activities?contact_id=%s", vault.ID, mentioned.ID), "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	update := fmt.Sprintf("{\"primary_contact_id\":%q,\"activity_type_id\":%d,\"title\":\"Dinner updated\",\"start_date\":\"2026-06-20T00:00:00Z\",\"start_precision\":\"day\",\"end_status\":\"ongoing\"}", contact.ID, typeID)
	rec = ts.doRequest(http.MethodPut, fmt.Sprintf("/api/vaults/%s/activities/%d", vault.ID, created.ID), update, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	rec = ts.doRequest(http.MethodDelete, fmt.Sprintf("/api/vaults/%s/activities/%d", vault.ID, created.ID), "", token)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
}
func TestVaultSettingsActivityTypeCRUDViaTypesRoutes(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "activity-types-routes@example.com")
	vault := ts.createTestVault(t, token, "Activity Types Routes Vault")

	categoryBody := `{"label":"Route Category"}`
	rec := ts.doRequest(http.MethodPost, fmt.Sprintf("/api/vaults/%s/settings/activityCategories", vault.ID), categoryBody, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create activity category: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var category struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(resp.Data, &category); err != nil {
		t.Fatalf("parse created category failed: %v", err)
	}
	if category.ID == 0 {
		t.Fatal("expected created category ID")
	}

	createTypeBody := `{"label":"Route Type"}`
	rec = ts.doRequest(http.MethodPost, fmt.Sprintf("/api/vaults/%s/settings/activityCategories/%d/types", vault.ID, category.ID), createTypeBody, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create activity type via /types route: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var createdType struct {
		ID    uint   `json:"id"`
		Label string `json:"label"`
	}
	if err := json.Unmarshal(resp.Data, &createdType); err != nil {
		t.Fatalf("parse created type failed: %v", err)
	}
	if createdType.Label != "Route Type" {
		t.Fatalf("expected created type label Route Type, got %+v", createdType)
	}

	updateTypeBody := `{"label":"Route Type Updated"}`
	rec = ts.doRequest(http.MethodPut, fmt.Sprintf("/api/vaults/%s/settings/activityCategories/%d/types/%d", vault.ID, category.ID, createdType.ID), updateTypeBody, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("update activity type via /types route: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var updatedType struct {
		Label string `json:"label"`
	}
	if err := json.Unmarshal(resp.Data, &updatedType); err != nil {
		t.Fatalf("parse updated type failed: %v", err)
	}
	if updatedType.Label != "Route Type Updated" {
		t.Fatalf("expected updated type label Route Type Updated, got %+v", updatedType)
	}

	rec = ts.doRequest(http.MethodDelete, fmt.Sprintf("/api/vaults/%s/settings/activityCategories/%d/types/%d", vault.ID, category.ID, createdType.ID), "", token)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete activity type via /types route: expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	var deletedCount int64
	if err := ts.db.Model(&models.ActivityType{}).Where("id = ?", createdType.ID).Count(&deletedCount).Error; err != nil {
		t.Fatalf("count deleted activity type failed: %v", err)
	}
	if deletedCount != 0 {
		t.Fatalf("expected deleted activity type count 0, got %d", deletedCount)
	}
}

func TestVaultSettingsDeleteSeededActivityTypeViaTypesRoutes(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "seeded-activity-type-delete@example.com")
	vault := ts.createTestVault(t, token, "Seeded Activity Types Vault")

	rec := ts.doRequest(http.MethodGet, fmt.Sprintf("/api/vaults/%s/settings/activityCategories", vault.ID), "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("list activity categories: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var categories []struct {
		ID    uint `json:"id"`
		Types []struct {
			ID uint `json:"id"`
		} `json:"types"`
	}
	if err := json.Unmarshal(resp.Data, &categories); err != nil {
		t.Fatalf("parse seeded categories failed: %v", err)
	}
	if len(categories) == 0 || len(categories[0].Types) == 0 {
		t.Fatal("expected seeded activity category and type")
	}
	targetCategoryID := categories[0].ID
	targetTypeID := categories[0].Types[0].ID

	rec = ts.doRequest(http.MethodDelete, fmt.Sprintf("/api/vaults/%s/settings/activityCategories/%d/types/%d", vault.ID, targetCategoryID, targetTypeID), "", token)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete seeded activity type via /types route: expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	var deletedCount int64
	if err := ts.db.Model(&models.ActivityType{}).Where("id = ?", targetTypeID).Count(&deletedCount).Error; err != nil {
		t.Fatalf("count deleted seeded activity type failed: %v", err)
	}
	if deletedCount != 0 {
		t.Fatalf("expected deleted seeded activity type count 0, got %d", deletedCount)
	}
}

func TestVaultSettingsDeleteSeededActivityCategory(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "seeded-activity-category-delete@example.com")
	vault := ts.createTestVault(t, token, "Seeded Activity Categories Vault")

	rec := ts.doRequest(http.MethodGet, fmt.Sprintf("/api/vaults/%s/settings/activityCategories", vault.ID), "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("list activity categories: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var categories []struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(resp.Data, &categories); err != nil {
		t.Fatalf("parse seeded categories failed: %v", err)
	}
	if len(categories) == 0 {
		t.Fatal("expected seeded activity category")
	}
	targetCategoryID := categories[0].ID

	rec = ts.doRequest(http.MethodDelete, fmt.Sprintf("/api/vaults/%s/settings/activityCategories/%d", vault.ID, targetCategoryID), "", token)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete seeded activity category: expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	var deletedCategoryCount int64
	if err := ts.db.Model(&models.ActivityCategory{}).Where("id = ?", targetCategoryID).Count(&deletedCategoryCount).Error; err != nil {
		t.Fatalf("count deleted seeded activity category failed: %v", err)
	}
	if deletedCategoryCount != 0 {
		t.Fatalf("expected deleted seeded activity category count 0, got %d", deletedCategoryCount)
	}

	var orphanTypeCount int64
	if err := ts.db.Model(&models.ActivityType{}).Where("activity_category_id = ?", targetCategoryID).Count(&orphanTypeCount).Error; err != nil {
		t.Fatalf("count seeded category child types failed: %v", err)
	}
	if orphanTypeCount != 0 {
		t.Fatalf("expected seeded category child types deleted, got %d", orphanTypeCount)
	}
}

func TestContactBulkMove_MovesSelectedContacts(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "bulk-move-handler@example.com")
	sourceVault := ts.createTestVault(t, token, "Bulk Handler Source")
	targetVault := ts.createTestVault(t, token, "Bulk Handler Target")
	first := ts.createTestContact(t, token, sourceVault.ID, "BulkFirst")
	second := ts.createTestContact(t, token, sourceVault.ID, "BulkSecond")

	body := fmt.Sprintf(`{"contact_ids":[%q,%q,%q],"target_vault_id":%q}`, first.ID, second.ID, first.ID, targetVault.ID)
	rec := ts.doRequest(http.MethodPost, fmt.Sprintf("/api/vaults/%s/contacts/move", sourceVault.ID), body, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("bulk move: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var moved struct {
		MovedCount int `json:"moved_count"`
		Contacts   []struct {
			ID      string `json:"id"`
			VaultID string `json:"vault_id"`
		} `json:"contacts"`
	}
	if err := json.Unmarshal(resp.Data, &moved); err != nil {
		t.Fatalf("parse bulk move response failed: %v", err)
	}
	if moved.MovedCount != 2 || len(moved.Contacts) != 2 {
		t.Fatalf("expected two moved contacts, got %+v", moved)
	}
	for _, contact := range moved.Contacts {
		if contact.VaultID != targetVault.ID {
			t.Fatalf("expected moved contact response vault %s, got %+v", targetVault.ID, contact)
		}
		assertHandlerContactVault(t, ts, contact.ID, targetVault.ID)
	}
}

func TestContactBulkMove_EmptyListValidation(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "bulk-move-empty-handler@example.com")
	sourceVault := ts.createTestVault(t, token, "Bulk Empty Source")
	targetVault := ts.createTestVault(t, token, "Bulk Empty Target")
	rec := ts.doRequest(http.MethodPost, fmt.Sprintf("/api/vaults/%s/contacts/move", sourceVault.ID), fmt.Sprintf(`{"contact_ids":[],"target_vault_id":%q}`, targetVault.ID), token)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for empty bulk move list, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestContactBulkDelete_DeletesSelectedContacts(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "bulk-delete-handler@example.com")
	vault := ts.createTestVault(t, token, "Bulk Delete Vault")
	first := ts.createTestContact(t, token, vault.ID, "BulkDeleteFirst")
	second := ts.createTestContact(t, token, vault.ID, "BulkDeleteSecond")

	body := fmt.Sprintf(`{"contact_ids":[%q,%q,%q]}`, first.ID, second.ID, first.ID)
	rec := ts.doRequest(http.MethodDelete, fmt.Sprintf("/api/vaults/%s/contacts", vault.ID), body, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("bulk delete: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var deleted dto.BulkDeleteContactsResponse
	if err := json.Unmarshal(resp.Data, &deleted); err != nil {
		t.Fatalf("parse bulk delete response: %v", err)
	}
	if deleted.DeletedCount != 2 {
		t.Fatalf("deleted_count = %d, want 2", deleted.DeletedCount)
	}
	for _, contactID := range []string{first.ID, second.ID} {
		var count int64
		if err := ts.db.Model(&models.Contact{}).Where("id = ?", contactID).Count(&count).Error; err != nil {
			t.Fatalf("count contact %s: %v", contactID, err)
		}
		if count != 0 {
			t.Fatalf("contact %s count = %d, want 0", contactID, count)
		}
	}
}

func TestContactBulkDelete_RejectsProtectedContactWithoutPartialDelete(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "bulk-delete-protected-handler@example.com")
	vault := ts.createTestVault(t, token, "Bulk Delete Protected Vault")
	regular := ts.createTestContact(t, token, vault.ID, "BulkDeleteKeep")
	protected := ts.createTestContact(t, token, vault.ID, "Protected")
	if err := ts.db.Model(&models.Contact{}).Where("id = ?", protected.ID).Update("can_be_deleted", false).Error; err != nil {
		t.Fatalf("protect contact: %v", err)
	}

	body := fmt.Sprintf(`{"contact_ids":[%q,%q]}`, regular.ID, protected.ID)
	rec := ts.doRequest(http.MethodDelete, fmt.Sprintf("/api/vaults/%s/contacts", vault.ID), body, token)
	if rec.Code != http.StatusConflict {
		t.Fatalf("bulk delete protected: expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	for _, contactID := range []string{regular.ID, protected.ID} {
		var count int64
		if err := ts.db.Model(&models.Contact{}).Where("id = ?", contactID).Count(&count).Error; err != nil {
			t.Fatalf("count contact %s: %v", contactID, err)
		}
		if count != 1 {
			t.Fatalf("contact %s count = %d, want 1", contactID, count)
		}
	}
}

func TestMostConsulted_ReturnsAllNameFields(t *testing.T) {
	ts := setupTestServer(t)
	token, auth := ts.registerTestUser(t, "mc-names@example.com")
	vault := ts.createTestVault(t, token, "MC Names Vault")

	// Create contact with all name fields via API
	body := `{"first_name":"John","last_name":"Doe","middle_name":"Michael","nickname":"Johnny","maiden_name":"Smith","prefix":"Dr.","suffix":"Jr."}`
	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/contacts", body, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create contact failed: %d %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var contact contactData
	if err := json.Unmarshal(resp.Data, &contact); err != nil {
		t.Fatalf("parse contact: %v", err)
	}

	// Visit the contact to increment view count
	rec = ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/contacts/"+contact.ID, "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("get contact failed: %d", rec.Code)
	}

	// Fetch most consulted
	rec = ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/search/mostConsulted", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	var items []struct {
		ContactID  string `json:"contact_id"`
		FirstName  string `json:"first_name"`
		LastName   string `json:"last_name"`
		MiddleName string `json:"middle_name"`
		Nickname   string `json:"nickname"`
		MaidenName string `json:"maiden_name"`
		Prefix     string `json:"prefix"`
		Suffix     string `json:"suffix"`
	}
	if err := json.Unmarshal(resp.Data, &items); err != nil {
		t.Fatalf("parse most consulted: %v", err)
	}
	if len(items) == 0 {
		t.Fatal("expected at least 1 most consulted item")
	}

	_ = auth // suppress unused
	item := items[0]
	if item.FirstName != "John" {
		t.Errorf("expected first_name=John, got %s", item.FirstName)
	}
	if item.LastName != "Doe" {
		t.Errorf("expected last_name=Doe, got %s", item.LastName)
	}
	if item.MiddleName != "Michael" {
		t.Errorf("expected middle_name=Michael, got %s", item.MiddleName)
	}
	if item.Nickname != "Johnny" {
		t.Errorf("expected nickname=Johnny, got %s", item.Nickname)
	}
	if item.MaidenName != "Smith" {
		t.Errorf("expected maiden_name=Smith, got %s", item.MaidenName)
	}
	if item.Prefix != "Dr." {
		t.Errorf("expected prefix=Dr., got %s", item.Prefix)
	}
	if item.Suffix != "Jr." {
		t.Errorf("expected suffix=Jr., got %s", item.Suffix)
	}
}

// ==================== File Serve Preview ====================

func TestFileServePreview(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "file-preview@example.com")
	vault := ts.createTestVault(t, token, "File Preview Vault")

	// Upload an image file
	pngData := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("x", 100))
	rec := ts.doMultipartUpload(t,
		"/api/vaults/"+vault.ID+"/files",
		token, "file", "preview-test.png", "image/png", pngData)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Extract file ID from upload response
	resp := parseResponse(t, rec)
	var fileData map[string]interface{}
	if err := json.Unmarshal(resp.Data, &fileData); err != nil {
		t.Fatalf("failed to parse file data: %v", err)
	}
	fileID := fmt.Sprintf("%.0f", fileData["id"].(float64))

	// Test preview=true returns Content-Disposition: inline for image
	rec = ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/files/"+fileID+"/download?preview=true", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview download: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	cd := rec.Header().Get("Content-Disposition")
	if !strings.Contains(cd, "inline") {
		t.Errorf("preview=true: expected Content-Disposition to contain 'inline', got %q", cd)
	}

	// Test without preview param returns Content-Disposition: attachment
	rec = ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/files/"+fileID+"/download", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("attachment download: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	cd = rec.Header().Get("Content-Disposition")
	if !strings.Contains(cd, "attachment") {
		t.Errorf("no preview: expected Content-Disposition to contain 'attachment', got %q", cd)
	}
}

// ==================== Contact Job CRUD ====================

func TestContactJob_CRUD_Handler(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "job-crud@example.com")
	vault := ts.createTestVault(t, token, "Job CRUD Vault")
	contact := ts.createTestContact(t, token, vault.ID, "JobCRUD")
	assertExportedJob := func(companyName, position string) {
		t.Helper()
		for _, path := range []string{
			fmt.Sprintf("/api/vaults/%s/contacts/%s/vcard", vault.ID, contact.ID),
			fmt.Sprintf("/api/vaults/%s/contacts/export", vault.ID),
		} {
			exported := ts.doRequest(http.MethodGet, path, "", token)
			if exported.Code != http.StatusOK {
				t.Fatalf("export: %d %s", exported.Code, exported.Body.String())
			}
			card, err := vcard.NewDecoder(strings.NewReader(exported.Body.String())).Decode()
			if err != nil {
				t.Fatal(err)
			}
			if card.Value(vcard.FieldUID) != contact.ID || card.Value(vcard.FieldOrganization) != companyName || card.Value(vcard.FieldTitle) != position {
				t.Fatalf("exported wrong contact/job: %v", card)
			}
		}
	}

	// Create a company
	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/companies",
		`{"name":"Job Corp","type":"tech"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create company: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var company struct {
		ID   uint   `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(resp.Data, &company); err != nil {
		t.Fatalf("failed to parse company: %v", err)
	}

	// List jobs — should be empty initially
	rec = ts.doRequest(http.MethodGet,
		fmt.Sprintf("/api/vaults/%s/contacts/%s/jobs", vault.ID, contact.ID),
		"", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("list jobs: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var emptyJobs []json.RawMessage
	if err := json.Unmarshal(resp.Data, &emptyJobs); err != nil {
		t.Fatalf("failed to parse jobs: %v", err)
	}
	if len(emptyJobs) != 0 {
		t.Fatalf("expected 0 jobs initially, got %d", len(emptyJobs))
	}

	// Create a job
	rec = ts.doRequest(http.MethodPost,
		fmt.Sprintf("/api/vaults/%s/contacts/%s/jobs", vault.ID, contact.ID),
		fmt.Sprintf(`{"company_id":%d,"job_position":"Engineer"}`, company.ID), token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create job: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var job struct {
		ID          uint   `json:"id"`
		CompanyID   uint   `json:"company_id"`
		CompanyName string `json:"company_name"`
		JobPosition string `json:"job_position"`
		ContactID   string `json:"contact_id"`
	}
	if err := json.Unmarshal(resp.Data, &job); err != nil {
		t.Fatalf("failed to parse job: %v", err)
	}
	if job.CompanyID != company.ID {
		t.Errorf("expected company ID %d, got %d", company.ID, job.CompanyID)
	}
	if job.JobPosition != "Engineer" {
		t.Errorf("expected position 'Engineer', got '%s'", job.JobPosition)
	}
	if job.CompanyName != "Job Corp" {
		t.Errorf("expected company name 'Job Corp', got '%s'", job.CompanyName)
	}
	assertExportedJob("Job Corp", "Engineer")

	// Update the job
	rec = ts.doRequest(http.MethodPut,
		fmt.Sprintf("/api/vaults/%s/contacts/%s/jobs/%d", vault.ID, contact.ID, job.ID),
		fmt.Sprintf(`{"company_id":%d,"job_position":"Senior Engineer"}`, company.ID), token)
	if rec.Code != http.StatusOK {
		t.Fatalf("update job: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var updatedJob struct {
		JobPosition string `json:"job_position"`
	}
	if err := json.Unmarshal(resp.Data, &updatedJob); err != nil {
		t.Fatalf("failed to parse updated job: %v", err)
	}
	if updatedJob.JobPosition != "Senior Engineer" {
		t.Errorf("expected position 'Senior Engineer', got '%s'", updatedJob.JobPosition)
	}

	// List jobs — should have 1
	rec = ts.doRequest(http.MethodGet,
		fmt.Sprintf("/api/vaults/%s/contacts/%s/jobs", vault.ID, contact.ID),
		"", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("list jobs: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var jobs []json.RawMessage
	if err := json.Unmarshal(resp.Data, &jobs); err != nil {
		t.Fatalf("failed to parse jobs: %v", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("expected 1 job, got %d", len(jobs))
	}

	// Delete the job
	rec = ts.doRequest(http.MethodDelete,
		fmt.Sprintf("/api/vaults/%s/contacts/%s/jobs/%d", vault.ID, contact.ID, job.ID),
		"", token)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete job: expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	// List jobs — should be empty again
	rec = ts.doRequest(http.MethodGet,
		fmt.Sprintf("/api/vaults/%s/contacts/%s/jobs", vault.ID, contact.ID),
		"", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("list jobs after delete: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var afterDelete []json.RawMessage
	if err := json.Unmarshal(resp.Data, &afterDelete); err != nil {
		t.Fatalf("failed to parse jobs: %v", err)
	}
	if len(afterDelete) != 0 {
		t.Fatalf("expected 0 jobs after delete, got %d", len(afterDelete))
	}
	assertExportedJob("", "")
}

// ==================== Company Employee Endpoints ====================

func TestCompanyEmployee_AddAndRemove(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "employee-crud@example.com")
	vault := ts.createTestVault(t, token, "Employee Vault")
	contact := ts.createTestContact(t, token, vault.ID, "Employee")

	// Create a company
	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/companies",
		`{"name":"Emp Corp"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create company: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var company struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(resp.Data, &company); err != nil {
		t.Fatalf("failed to parse company: %v", err)
	}

	// Add employee
	rec = ts.doRequest(http.MethodPost,
		fmt.Sprintf("/api/vaults/%s/companies/%d/employees", vault.ID, company.ID),
		fmt.Sprintf(`{"contact_id":"%s","job_position":"CTO"}`, contact.ID), token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("add employee: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var empJob struct {
		ID          uint   `json:"id"`
		ContactID   string `json:"contact_id"`
		CompanyID   uint   `json:"company_id"`
		JobPosition string `json:"job_position"`
	}
	if err := json.Unmarshal(resp.Data, &empJob); err != nil {
		t.Fatalf("failed to parse employee job: %v", err)
	}
	if empJob.ContactID != contact.ID {
		t.Errorf("expected contact ID '%s', got '%s'", contact.ID, empJob.ContactID)
	}
	if empJob.CompanyID != company.ID {
		t.Errorf("expected company ID %d, got %d", company.ID, empJob.CompanyID)
	}
	if empJob.JobPosition != "CTO" {
		t.Errorf("expected position 'CTO', got '%s'", empJob.JobPosition)
	}

	// Get company — should include the employee
	rec = ts.doRequest(http.MethodGet,
		fmt.Sprintf("/api/vaults/%s/companies/%d", vault.ID, company.ID),
		"", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("get company: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var companyDetail struct {
		Contacts []struct {
			ID          string `json:"id"`
			JobPosition string `json:"job_position"`
			JobID       uint   `json:"job_id"`
		} `json:"contacts"`
	}
	if err := json.Unmarshal(resp.Data, &companyDetail); err != nil {
		t.Fatalf("failed to parse company detail: %v", err)
	}
	if len(companyDetail.Contacts) != 1 {
		t.Fatalf("expected 1 employee, got %d", len(companyDetail.Contacts))
	}
	if companyDetail.Contacts[0].JobPosition != "CTO" {
		t.Errorf("expected job position 'CTO', got '%s'", companyDetail.Contacts[0].JobPosition)
	}

	// Remove employee
	rec = ts.doRequest(http.MethodDelete,
		fmt.Sprintf("/api/vaults/%s/companies/%d/employees/%s", vault.ID, company.ID, contact.ID),
		"", token)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("remove employee: expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	// Get company — should have no employees
	rec = ts.doRequest(http.MethodGet,
		fmt.Sprintf("/api/vaults/%s/companies/%d", vault.ID, company.ID),
		"", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("get company after remove: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var companyAfter struct {
		Contacts []json.RawMessage `json:"contacts"`
	}
	if err := json.Unmarshal(resp.Data, &companyAfter); err != nil {
		t.Fatalf("failed to parse company: %v", err)
	}
	if len(companyAfter.Contacts) != 0 {
		t.Errorf("expected 0 employees after remove, got %d", len(companyAfter.Contacts))
	}
}

func TestContactsSelectable_IncludesArchived(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "contacts-selectable@example.com")
	vault := ts.createTestVault(t, token, "Selectable Contacts Vault")
	active := ts.createTestContact(t, token, vault.ID, "Active")
	archived := ts.createTestContact(t, token, vault.ID, "Archived")

	archiveRec := ts.doRequest(http.MethodPut, "/api/vaults/"+vault.ID+"/contacts/"+archived.ID+"/archive", "", token)
	if archiveRec.Code != http.StatusOK {
		t.Fatalf("archive contact: expected 200, got %d: %s", archiveRec.Code, archiveRec.Body.String())
	}

	rec := ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/contacts/selectable", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("list selectable contacts: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var selectable []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(resp.Data, &selectable); err != nil {
		t.Fatalf("failed to parse selectable contacts: %v", err)
	}
	if len(selectable) != 2 {
		t.Fatalf("expected 2 selectable contacts (active + archived), got %d", len(selectable))
	}
	selectableIDs := map[string]bool{}
	for _, item := range selectable {
		selectableIDs[item.ID] = true
	}
	if !selectableIDs[active.ID] {
		t.Fatalf("expected active contact %s in selectable list", active.ID)
	}
	if !selectableIDs[archived.ID] {
		t.Fatalf("expected archived contact %s in selectable list", archived.ID)
	}

	searchRec := ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/contacts/selectable?search=Archived", "", token)
	if searchRec.Code != http.StatusOK {
		t.Fatalf("search selectable contacts: expected 200, got %d: %s", searchRec.Code, searchRec.Body.String())
	}
	searchResp := parseResponse(t, searchRec)
	var filtered []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(searchResp.Data, &filtered); err != nil {
		t.Fatalf("failed to parse filtered selectable contacts: %v", err)
	}
	if len(filtered) != 1 || filtered[0].ID != archived.ID {
		t.Fatalf("expected archived contact search result, got %+v", filtered)
	}
}

func (ts *testServer) doRequestWithLocale(method, path, body, token, locale string) *httptest.ResponseRecorder {
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if locale != "" {
		req.Header.Set("Accept-Language", locale)
	}
	rec := httptest.NewRecorder()
	ts.e.ServeHTTP(rec, req)
	return rec
}

func TestSyncTranslations_Success(t *testing.T) {
	ts := setupTestServer(t)
	ts.e.Use(middleware.Locale())
	token, _ := ts.registerTestUser(t, "sync-handler@example.com")

	rec := ts.doRequestWithLocale(http.MethodPost, "/api/settings/personalize/sync", `{"locale":"zh"}`, token, "en")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	rec = ts.doRequestWithLocale(http.MethodGet, "/api/settings/personalize/genders", "", token, "zh")
	if rec.Code != http.StatusOK {
		t.Fatalf("list genders: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	var genders []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(resp.Data, &genders); err != nil {
		t.Fatalf("failed to parse genders: %v", err)
	}
	foundChinese := false
	for _, g := range genders {
		if g.Name == "男" {
			foundChinese = true
			break
		}
	}
	if !foundChinese {
		t.Fatalf("expected Chinese '男' after sync, got: %v", genders)
	}
}

func TestSyncTranslations_Unauthorized(t *testing.T) {
	ts := setupTestServer(t)

	rec := ts.doRequest(http.MethodPost, "/api/settings/personalize/sync", "", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
}

func TestPersonalizeUpdatePositionUnsupportedEntityReturnsBadRequest(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "personalize-position-handler@example.com")

	rec := ts.doRequest(http.MethodGet, "/api/settings/personalize/genders", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("list genders: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var genders []struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(resp.Data, &genders); err != nil {
		t.Fatalf("failed to parse genders: %v", err)
	}
	if len(genders) == 0 {
		t.Fatal("expected seeded genders")
	}

	rec = ts.doRequest(
		http.MethodPost,
		fmt.Sprintf("/api/settings/personalize/genders/%d/position", genders[0].ID),
		`{"position":0}`,
		token,
	)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-sortable entity reorder, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = parseResponse(t, rec)
	if resp.Error == nil || resp.Error.Code != "BAD_REQUEST" {
		t.Fatalf("expected BAD_REQUEST error, got %#v", resp.Error)
	}
}

func TestPersonalizeCurrencyWritesReturnLocalizedBadRequest(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "personalize-currency-writes@example.com")

	tests := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "create", method: http.MethodPost, path: "/api/settings/personalize/currencies", body: `{"name":"USD"}`},
		{name: "update", method: http.MethodPut, path: "/api/settings/personalize/currencies/1", body: `{"name":"USD"}`},
		{name: "delete", method: http.MethodDelete, path: "/api/settings/personalize/currencies/1"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := ts.doRequest(tc.method, tc.path, tc.body, token)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
			}
			resp := parseResponse(t, rec)
			if resp.Error == nil || resp.Error.Code != "BAD_REQUEST" {
				t.Fatalf("expected BAD_REQUEST error, got %#v", resp.Error)
			}
			if resp.Error.Message != "Currencies cannot be created, edited, or deleted" {
				t.Fatalf("unexpected localized message %q", resp.Error.Message)
			}
		})
	}
}

func (ts *testServer) generateOAuthLinkToken(t *testing.T) string {
	t.Helper()
	oauthSvc := services.NewOAuthService(ts.db, &ts.cfg.JWT)
	linkToken, err := oauthSvc.GenerateLinkToken(&services.OAuthLinkInfo{
		Provider:       "github",
		ProviderUserID: "gh-handler-test",
		Email:          "oauth@github.com",
		Name:           "OAuth User",
	})
	if err != nil {
		t.Fatalf("failed to generate link token: %v", err)
	}
	return linkToken
}

func TestOAuthLink_Success(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "oauth-link@example.com")

	linkToken := ts.generateOAuthLinkToken(t)

	body := fmt.Sprintf(`{"link_token":"%s"}`, linkToken)
	rec := ts.doRequest(http.MethodPost, "/api/auth/oauth/link", body, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	var data authData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse auth data: %v", err)
	}
	if data.User.Email != "oauth-link@example.com" {
		t.Errorf("expected email oauth-link@example.com, got %s", data.User.Email)
	}

	var tokenCount int64
	ts.db.Model(&models.UserToken{}).Where("driver = ? AND driver_id = ?", "github", "gh-handler-test").Count(&tokenCount)
	if tokenCount != 1 {
		t.Errorf("expected 1 UserToken, got %d", tokenCount)
	}
}

func TestOAuthLink_Unauthorized(t *testing.T) {
	ts := setupTestServer(t)

	linkToken := ts.generateOAuthLinkToken(t)
	body := fmt.Sprintf(`{"link_token":"%s"}`, linkToken)
	rec := ts.doRequest(http.MethodPost, "/api/auth/oauth/link", body, "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
}

func TestOAuthLink_InvalidToken(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "oauth-link-bad@example.com")

	body := `{"link_token":"invalid-token"}`
	rec := ts.doRequest(http.MethodPost, "/api/auth/oauth/link", body, token)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestOAuthLink_AlreadyLinkedToOtherUser(t *testing.T) {
	ts := setupTestServer(t)
	token1, _ := ts.registerTestUser(t, "oauth-link1@example.com")
	token2, _ := ts.registerTestUser(t, "oauth-link2@example.com")

	linkToken := ts.generateOAuthLinkToken(t)

	body := fmt.Sprintf(`{"link_token":"%s"}`, linkToken)
	rec := ts.doRequest(http.MethodPost, "/api/auth/oauth/link", body, token1)
	if rec.Code != http.StatusOK {
		t.Fatalf("first link expected 200, got %d", rec.Code)
	}

	linkToken2 := ts.generateOAuthLinkToken(t)
	body2 := fmt.Sprintf(`{"link_token":"%s"}`, linkToken2)
	rec2 := ts.doRequest(http.MethodPost, "/api/auth/oauth/link", body2, token2)
	if rec2.Code != http.StatusConflict {
		t.Fatalf("second link expected 409, got %d: %s", rec2.Code, rec2.Body.String())
	}
}

func TestOAuthLinkRegister_Success(t *testing.T) {
	ts := setupTestServer(t)
	ts.registerTestUser(t, "first-user@example.com")

	linkToken := ts.generateOAuthLinkToken(t)

	body := fmt.Sprintf(`{
		"link_token":"%s",
		"first_name":"New",
		"last_name":"User",
		"email":"new-oauth-user@example.com",
		"password":"password123"
	}`, linkToken)
	rec := ts.doRequest(http.MethodPost, "/api/auth/oauth/link-register", body, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	var data authData
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("failed to parse auth data: %v", err)
	}
	if data.User.Email != "new-oauth-user@example.com" {
		t.Errorf("expected email new-oauth-user@example.com, got %s", data.User.Email)
	}

	var tokenCount int64
	ts.db.Model(&models.UserToken{}).Where("driver = ? AND driver_id = ?", "github", "gh-handler-test").Count(&tokenCount)
	if tokenCount != 1 {
		t.Errorf("expected 1 UserToken, got %d", tokenCount)
	}
}

func TestOAuthLinkRegister_InvalidToken(t *testing.T) {
	ts := setupTestServer(t)

	body := `{
		"link_token":"bad-token",
		"first_name":"New",
		"last_name":"User",
		"email":"bad-token@example.com",
		"password":"password123"
	}`
	rec := ts.doRequest(http.MethodPost, "/api/auth/oauth/link-register", body, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestOAuthLinkRegister_DuplicateEmail(t *testing.T) {
	ts := setupTestServer(t)
	ts.registerTestUser(t, "taken-email@example.com")

	linkToken := ts.generateOAuthLinkToken(t)

	body := fmt.Sprintf(`{
		"link_token":"%s",
		"first_name":"Dup",
		"last_name":"User",
		"email":"taken-email@example.com",
		"password":"password123"
	}`, linkToken)
	rec := ts.doRequest(http.MethodPost, "/api/auth/oauth/link-register", body, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestMonicaImport_Success(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "monica-import@example.com")
	vault := ts.createTestVault(t, token, "Monica Import Vault")

	testData, err := os.ReadFile("../testdata/monica_export.json")
	if err != nil {
		t.Fatalf("failed to read test fixture: %v", err)
	}

	rec := ts.doMultipartUpload(t,
		"/api/vaults/"+vault.ID+"/settings/import/monica",
		token, "file", "monica_export.json", "application/json", testData)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}

	var result struct {
		ImportedContacts int      `json:"imported_contacts"`
		SkippedCount     int      `json:"skipped_count"`
		Errors           []string `json:"errors"`
	}
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		t.Fatalf("failed to parse import response: %v", err)
	}
	if result.ImportedContacts != 3 {
		t.Errorf("expected imported_contacts=3, got %d", result.ImportedContacts)
	}
}

func TestMonicaImport_InvalidJSON(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "monica-invalid@example.com")
	vault := ts.createTestVault(t, token, "Monica Invalid Vault")

	rec := ts.doMultipartUpload(t,
		"/api/vaults/"+vault.ID+"/settings/import/monica",
		token, "file", "bad.json", "application/json", []byte("not valid json"))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
}

func TestMonicaImport_NoFile(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token, _ := ts.registerTestUser(t, "monica-nofile@example.com")
	vault := ts.createTestVault(t, token, "Monica NoFile Vault")

	rec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/settings/import/monica", "", token)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if resp.Success {
		t.Fatal("expected success=false")
	}
}

func TestMonicaImport_PermissionDenied(t *testing.T) {
	ts := setupTestServerWithStorage(t)
	token1, _ := ts.registerTestUser(t, "monica-owner@example.com")
	vault := ts.createTestVault(t, token1, "Monica Permission Vault")

	token2, _ := ts.registerTestUser(t, "monica-intruder@example.com")

	testData, err := os.ReadFile("../testdata/monica_export.json")
	if err != nil {
		t.Fatalf("failed to read test fixture: %v", err)
	}

	rec := ts.doMultipartUpload(t,
		"/api/vaults/"+vault.ID+"/settings/import/monica",
		token2, "file", "monica_export.json", "application/json", testData)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestContactInformation_FindByIdentity_Match(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "find-by-identity@example.com")
	vault := ts.createTestVault(t, token, "FBI Vault")
	contact := ts.createTestContact(t, token, vault.ID, "Alice")

	create := `{"type_id":1,"data":"alice@example.com"}`
	if rec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/contactInformation",
		create, token); rec.Code != http.StatusCreated {
		t.Fatalf("seed contact info failed: %d %s", rec.Code, rec.Body.String())
	}

	rec := ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/contactInformation/by-identity?data=ALICE@EXAMPLE.COM",
		"", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	if !resp.Success {
		t.Fatal("expected success=true")
	}
	var matches []map[string]any
	if err := json.Unmarshal(resp.Data, &matches); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("expected 1 match, got %d", len(matches))
	}
	if matches[0]["contact_id"] != contact.ID {
		t.Errorf("contact_id mismatch: %v", matches[0]["contact_id"])
	}
}

func TestContactInformation_FindByIdentity_MissingDataParam(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "fbi-missing@example.com")
	vault := ts.createTestVault(t, token, "v")

	rec := ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/contactInformation/by-identity",
		"", token)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 without data param, got %d", rec.Code)
	}
}

func TestContactInformation_FindByIdentity_InvalidTypeID(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "fbi-bad-type@example.com")
	vault := ts.createTestVault(t, token, "v")

	rec := ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault.ID+"/contactInformation/by-identity?data=x&type_id=not-a-number",
		"", token)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestContactInformation_FindByIdentity_VaultIsolation(t *testing.T) {
	ts := setupTestServer(t)
	token1, _ := ts.registerTestUser(t, "fbi-owner@example.com")
	vault1 := ts.createTestVault(t, token1, "Mine")
	contact := ts.createTestContact(t, token1, vault1.ID, "Mine")
	create := `{"type_id":1,"data":"shared@example.com"}`
	if rec := ts.doRequest(http.MethodPost,
		"/api/vaults/"+vault1.ID+"/contacts/"+contact.ID+"/contactInformation",
		create, token1); rec.Code != http.StatusCreated {
		t.Fatalf("seed: %d %s", rec.Code, rec.Body.String())
	}

	token2, _ := ts.registerTestUser(t, "fbi-stranger@example.com")
	rec := ts.doRequest(http.MethodGet,
		"/api/vaults/"+vault1.ID+"/contactInformation/by-identity?data=shared@example.com",
		"", token2)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for foreign vault, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAdmin_GetSettings_RedactsSecrets(t *testing.T) {
	ts := setupTestServer(t)
	token, auth := ts.registerTestUser(t, "admin-secrets@example.com")
	if err := ts.db.Model(&models.User{}).Where("id = ?", auth.User.ID).
		Update("is_instance_administrator", true).Error; err != nil {
		t.Fatalf("promote admin failed: %v", err)
	}

	settingSvc := services.NewSystemSettingService(ts.db)
	if err := settingSvc.Set("smtp.password", "topsecret"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	rec := ts.doRequest(http.MethodGet, "/api/admin/settings", "", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp := parseResponse(t, rec)
	var payload struct {
		Settings []dto.SystemSettingItem `json:"settings"`
	}
	if err := json.Unmarshal(resp.Data, &payload); err != nil {
		t.Fatalf("parse: %v", err)
	}
	for _, item := range payload.Settings {
		if item.Key == "smtp.password" {
			if item.Value == "topsecret" {
				t.Fatal("admin GET /settings leaked plaintext smtp.password")
			}
			if item.Value != services.RedactedSecretValue {
				t.Errorf("expected redaction sentinel for smtp.password, got %q", item.Value)
			}
		}
	}
}

func TestContactMergeAuthorizationValidationAndResponse(t *testing.T) {
	ts := setupTestServer(t)
	token, auth := ts.registerTestUser(t, "merge-handler@example.test")
	vault := ts.createTestVault(t, token, "Merge Vault")
	target := ts.createTestContact(t, token, vault.ID, "Alice")
	source := ts.createTestContact(t, token, vault.ID, "Alicia")
	otherVault := ts.createTestVault(t, token, "Separate Vault")
	other := ts.createTestContact(t, token, otherVault.ID, "Other")
	route := fmt.Sprintf("/api/vaults/%s/contacts/merge", vault.ID)
	body := fmt.Sprintf(`{"target_contact_id":%q,"source_contact_ids":[%q]}`, target.ID, source.ID)
	for _, test := range []struct {
		name, token, body string
		status            int
	}{
		{"anonymous", "", body, http.StatusUnauthorized},
		{"self", token, fmt.Sprintf(`{"target_contact_id":%q,"source_contact_ids":[%q]}`, target.ID, target.ID), http.StatusBadRequest},
		// An empty list violates the DTO's min=1 rule, so it is a request validation failure (422).
		{"empty", token, fmt.Sprintf(`{"target_contact_id":%q,"source_contact_ids":[]}`, target.ID), http.StatusUnprocessableEntity},
		{"other vault", token, fmt.Sprintf(`{"target_contact_id":%q,"source_contact_ids":[%q]}`, target.ID, other.ID), http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			rec := ts.doRequest(http.MethodPost, route, test.body, test.token)
			if rec.Code != test.status {
				t.Fatalf("want %d got %d: %s", test.status, rec.Code, rec.Body.String())
			}
			if parseResponse(t, rec).Success {
				t.Fatal("failure response marked successful")
			}
		})
	}
	if err := ts.db.Model(&models.UserVault{}).Where("user_id = ? AND vault_id = ?", auth.User.ID, vault.ID).Update("permission", models.PermissionViewer).Error; err != nil {
		t.Fatal(err)
	}
	rec := ts.doRequest(http.MethodPost, route, body, token)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer merge got %d: %s", rec.Code, rec.Body.String())
	}
	var count int64
	if err := ts.db.Model(&models.Contact{}).Where("vault_id = ?", vault.ID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatal("rejected requests changed contacts")
	}
	if err := ts.db.Model(&models.UserVault{}).Where("user_id = ? AND vault_id = ?", auth.User.ID, vault.ID).Update("permission", models.PermissionEditor).Error; err != nil {
		t.Fatal(err)
	}
	previewResponse := ts.doRequest(http.MethodPost, route+"/preview", body, token)
	if previewResponse.Code != http.StatusOK {
		t.Fatalf("preview: %s", previewResponse.Body.String())
	}
	var preview dto.ContactMergePreview
	if err := json.Unmarshal(parseResponse(t, previewResponse).Data, &preview); err != nil {
		t.Fatal(err)
	}
	if len(preview.Blockers) != 0 || preview.ReviewToken == "" {
		t.Fatalf("invalid review: %+v", preview)
	}
	requestBody, err := json.Marshal(dto.MergeContactsRequest{TargetContactID: target.ID, SourceContactIDs: []string{source.ID}, ReviewToken: preview.ReviewToken, FieldChoices: map[string]string{"first_name": target.ID}})
	if err != nil {
		t.Fatal(err)
	}
	body = string(requestBody)
	rec = ts.doRequest(http.MethodPost, route, body, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("editor merge got %d: %s", rec.Code, rec.Body.String())
	}
	response := parseResponse(t, rec)
	var merged dto.ContactResponse
	if err := json.Unmarshal(response.Data, &merged); err != nil {
		t.Fatal(err)
	}
	if !response.Success || merged.ID != target.ID || merged.FirstName != "Alice" {
		t.Fatalf("wrong merge response: %+v", merged)
	}
	for _, test := range []struct {
		id     string
		status int
	}{{target.ID, http.StatusOK}, {source.ID, http.StatusNotFound}} {
		rec := ts.doRequest(http.MethodGet, fmt.Sprintf("/api/vaults/%s/contacts/%s", vault.ID, test.id), "", token)
		if rec.Code != test.status {
			t.Fatalf("contact %s: want %d got %d", test.id, test.status, rec.Code)
		}
	}
}

func TestAddressHistorySelectorPreservesSharedResidences(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "residence-history@example.test")
	vault := ts.createTestVault(t, token, "Residence histories")
	contact := ts.createTestContact(t, token, vault.ID, "Alice")
	neighbor := ts.createTestContact(t, token, vault.ID, "Bob")
	address := models.Address{VaultID: vault.ID, City: func() *string { v := "London"; return &v }()}
	if err := ts.db.Create(&address).Error; err != nil {
		t.Fatal(err)
	}
	first := models.ContactAddress{ContactID: contact.ID, AddressID: address.ID, IsPastAddress: true}
	second := models.ContactAddress{ContactID: contact.ID, AddressID: address.ID}
	shared := models.ContactAddress{ContactID: neighbor.ID, AddressID: address.ID}
	for _, p := range []*models.ContactAddress{&first, &second, &shared} {
		if err := ts.db.Create(p).Error; err != nil {
			t.Fatal(err)
		}
	}
	base := fmt.Sprintf("/api/vaults/%s/contacts/%s/addresses", vault.ID, contact.ID)
	rec := ts.doRequest(http.MethodGet, base, "", token)
	if rec.Code != 200 {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	var listed []dto.AddressResponse
	if err := json.Unmarshal(parseResponse(t, rec).Data, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 || listed[0].ID != address.ID || listed[1].ID != address.ID || listed[0].ContactAddressID == listed[1].ContactAddressID {
		t.Fatalf("histories not distinct: %+v", listed)
	}
	endpoint := fmt.Sprintf("%s/%d", base, address.ID)
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		rec = ts.doRequest(method, endpoint, `{"city":"London"}`, token)
		if rec.Code != http.StatusConflict {
			t.Fatalf("ambiguous %s: %d %s", method, rec.Code, rec.Body.String())
		}
	}
	for _, selector := range []string{"0", "invalid", fmt.Sprint(shared.ID)} {
		rec = ts.doRequest(http.MethodDelete, endpoint+"?contact_address_id="+selector, "", token)
		expected := http.StatusBadRequest
		if selector == fmt.Sprint(shared.ID) {
			expected = http.StatusNotFound
		}
		if rec.Code != expected {
			t.Fatalf("selector %s: %d %s", selector, rec.Code, rec.Body.String())
		}
	}
	selected := fmt.Sprintf("%s?contact_address_id=%d", endpoint, first.ID)
	rec = ts.doRequest(http.MethodPut, selected, `{"city":"London","date_from":"2010-01-01T00:00:00Z","is_past_address":true}`, token)
	if rec.Code != 200 {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	var updated dto.AddressResponse
	if err := json.Unmarshal(parseResponse(t, rec).Data, &updated); err != nil {
		t.Fatal(err)
	}
	wantDate := time.Date(2010, time.January, 1, 0, 0, 0, 0, time.UTC)
	if updated.ContactAddressID != first.ID || updated.DateFrom == nil || !updated.DateFrom.Equal(wantDate) || !updated.IsPastAddress {
		t.Fatalf("selected period response was not updated: %+v", updated)
	}
	var selectedHistory models.ContactAddress
	if err := ts.db.First(&selectedHistory, first.ID).Error; err != nil {
		t.Fatal(err)
	}
	if selectedHistory.ContactID != contact.ID || selectedHistory.AddressID != address.ID || selectedHistory.DateFrom == nil || !selectedHistory.DateFrom.Equal(wantDate) || !selectedHistory.IsPastAddress {
		t.Fatalf("selected period was not persisted: %+v", selectedHistory)
	}
	var saved models.ContactAddress
	if err := ts.db.First(&saved, second.ID).Error; err != nil {
		t.Fatal(err)
	}
	if saved.DateFrom != nil || saved.IsPastAddress {
		t.Fatalf("other period changed: %+v", saved)
	}
	rec = ts.doRequest(http.MethodDelete, selected, "", token)
	if rec.Code != 204 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	rec = ts.doRequest(http.MethodDelete, endpoint, "", token)
	if rec.Code != 204 {
		t.Fatalf("legacy single history delete: %d %s", rec.Code, rec.Body.String())
	}
	var stillShared models.Address
	if err := ts.db.First(&stillShared, address.ID).Error; err != nil {
		t.Fatalf("neighbor's address was deleted: %v", err)
	}
	var count int64
	if err := ts.db.Model(&models.ContactAddress{}).Where("address_id = ?", address.ID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("remaining histories=%d want=1", count)
	}
	neighborEndpoint := fmt.Sprintf("/api/vaults/%s/contacts/%s/addresses/%d", vault.ID, neighbor.ID, address.ID)
	rec = ts.doRequest(http.MethodDelete, neighborEndpoint, "", token)
	if rec.Code != 204 {
		t.Fatalf("last delete: %d %s", rec.Code, rec.Body.String())
	}
	if err := ts.db.Model(&models.Address{}).Where("id = ?", address.ID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("unused address retained")
	}
}

func TestAvatarRoutesPreserveConcurrentMerge(t *testing.T) {
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		for _, editSource := range []bool{true, false} {
			name := "survivor"
			if editSource {
				name = "source"
			}
			t.Run(method+"/"+name, func(t *testing.T) {
				ts := setupTestServerWithStorage(t)
				token, auth := ts.registerTestUser(t, "avatar-merge@example.test")
				vault := ts.createTestVault(t, token, "Avatar Merge")
				target := ts.createTestContact(t, token, vault.ID, "Survivor")
				source := ts.createTestContact(t, token, vault.ID, "Duplicate")
				if err := ts.db.Model(&models.Contact{}).Where("id = ?", source.ID).Update("nickname", "Adopted nickname").Error; err != nil {
					t.Fatal(err)
				}
				requestedID := target.ID
				if editSource {
					requestedID = source.ID
				}
				loaded, resume := make(chan struct{}), make(chan struct{})
				var paused atomic.Bool
				hook := "avatar:pause_route_contact_read"
				if err := ts.db.Callback().Query().After("gorm:after_query").Register(hook, func(tx *gorm.DB) {
					if contact, ok := tx.Statement.Dest.(*models.Contact); ok && contact.ID == requestedID && tx.Error == nil && paused.CompareAndSwap(false, true) {
						close(loaded)
						select {
						case <-resume:
						case <-time.After(10 * time.Second):
							tx.AddError(fmt.Errorf("avatar test scheduling timeout"))
						}
					}
				}); err != nil {
					t.Fatal(err)
				}
				defer ts.db.Callback().Query().Remove(hook)
				var body bytes.Buffer
				writer := multipart.NewWriter(&body)
				headers := make(textproto.MIMEHeader)
				headers.Set("Content-Disposition", `form-data; name="file"; filename="synthetic.png"`)
				headers.Set("Content-Type", "image/png")
				part, err := writer.CreatePart(headers)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := part.Write([]byte("synthetic-avatar")); err != nil {
					t.Fatal(err)
				}
				if err := writer.Close(); err != nil {
					t.Fatal(err)
				}
				request := httptest.NewRequest(method, "/api/vaults/"+vault.ID+"/contacts/"+requestedID+"/avatar", &body)
				request.Header.Set("Authorization", "Bearer "+token)
				request.Header.Set("Content-Type", writer.FormDataContentType())
				result := make(chan *httptest.ResponseRecorder, 1)
				go func() { record := httptest.NewRecorder(); ts.e.ServeHTTP(record, request); result <- record }()
				select {
				case <-loaded:
				case <-time.After(10 * time.Second):
					close(resume)
					t.Fatal("avatar route did not read contact")
				}
				svc := services.NewContactService(ts.db)
				mergeRequest := dto.MergeContactsRequest{TargetContactID: target.ID, SourceContactIDs: []string{source.ID}, FieldChoices: map[string]string{"first_name": target.ID}}
				preview, err := svc.PreviewContactMerge(vault.ID, auth.User.ID, mergeRequest)
				if err != nil {
					close(resume)
					t.Fatal(err)
				}
				mergeRequest.ReviewToken = preview.ReviewToken
				_, mergeErr := svc.MergeContacts(vault.ID, auth.User.ID, mergeRequest)
				close(resume)
				if mergeErr != nil {
					t.Fatal(mergeErr)
				}
				var response *httptest.ResponseRecorder
				select {
				case response = <-result:
				case <-time.After(10 * time.Second):
					t.Fatal("avatar request did not finish")
				}
				expected := http.StatusNoContent
				if method == http.MethodPut {
					expected = http.StatusOK
				}
				if editSource {
					expected = http.StatusNotFound
				}
				if response.Code != expected {
					t.Fatalf("expected %d got %d: %s", expected, response.Code, response.Body.String())
				}
				var tombstone, survivor models.Contact
				if err := ts.db.Unscoped().First(&tombstone, "id = ?", source.ID).Error; err != nil {
					t.Fatal(err)
				}
				if !tombstone.DeletedAt.Valid {
					t.Fatal("avatar route resurrected merged source")
				}
				if err := ts.db.First(&survivor, "id = ?", target.ID).Error; err != nil {
					t.Fatal(err)
				}
				if survivor.Nickname == nil || *survivor.Nickname != "Adopted nickname" {
					t.Fatal("avatar route overwrote merged profile")
				}
				var files []models.File
				if err := ts.db.Where("vault_id = ?", vault.ID).Find(&files).Error; err != nil {
					t.Fatal(err)
				}
				expectedFiles := 0
				if method == http.MethodPut && !editSource {
					expectedFiles = 1
				}
				if len(files) != expectedFiles {
					t.Fatalf("file rows=%d expected=%d", len(files), expectedFiles)
				}
				entries, err := os.ReadDir(ts.cfg.Storage.UploadDir)
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) != expectedFiles {
					t.Fatalf("upload cleanup left %d files expected %d", len(entries), expectedFiles)
				}
				if expectedFiles == 1 && (survivor.FileID == nil || *survivor.FileID != files[0].ID || files[0].UfileableID == nil || *files[0].UfileableID != target.ID) {
					t.Fatal("avatar was not assigned to survivor")
				}
				stalePhoto := ts.doRequest(http.MethodDelete, "/api/vaults/"+vault.ID+"/contacts/"+source.ID+"/photos/999999", "", token)
				if stalePhoto.Code != http.StatusNotFound {
					t.Fatalf("stale photo route returned %d", stalePhoto.Code)
				}
			})
		}
	}
}

func TestContactDeletionRoutesRejectNewIntroducerReferences(t *testing.T) {
	for _, bulk := range []bool{false, true} {
		name := "single"
		if bulk {
			name = "bulk"
		}
		t.Run(name, func(t *testing.T) {
			ts := setupTestServer(t)
			if ts.db.Dialector.Name() != "postgres" {
				t.Skip("PostgreSQL reference creation between discovery and parent locks")
			}
			token, auth := ts.registerTestUser(t, "delete-references@example.test")
			vault := ts.createTestVault(t, token, "Deletion references")
			source := ts.createTestContact(t, token, vault.ID, "Introducer")
			discovered, resume := make(chan struct{}), make(chan struct{})
			var paused atomic.Bool
			hook := "deletion:pause_reference_discovery"
			if err := ts.db.Callback().Query().After("gorm:after_query").Register(hook, func(tx *gorm.DB) {
				if _, ok := tx.Statement.Dest.(*[]string); !ok {
					return
				}
				if tx.Statement.Table == "contacts" && strings.Contains(tx.Statement.SQL.String(), "first_met_through_contact_id") && tx.Error == nil && paused.CompareAndSwap(false, true) {
					close(discovered)
					select {
					case <-resume:
					case <-time.After(10 * time.Second):
						tx.AddError(fmt.Errorf("reference discovery timeout"))
					}
				}
			}); err != nil {
				t.Fatal(err)
			}
			defer ts.db.Callback().Query().Remove(hook)
			path := "/api/vaults/" + vault.ID + "/contacts/" + source.ID
			body := ""
			if bulk {
				path = "/api/vaults/" + vault.ID + "/contacts"
				body = fmt.Sprintf(`{"contact_ids":[%q]}`, source.ID)
			}
			finished := make(chan *httptest.ResponseRecorder, 1)
			go func() { finished <- ts.doRequest(http.MethodDelete, path, body, token) }()
			select {
			case <-discovered:
			case <-time.After(10 * time.Second):
				close(resume)
				t.Fatal("deletion did not discover references")
			}
			late, err := services.NewContactService(ts.db).CreateContact(vault.ID, auth.User.ID, dto.CreateContactRequest{FirstName: "New referrer", FirstMetThroughContactID: &source.ID})
			close(resume)
			if err != nil {
				t.Fatal(err)
			}
			var result *httptest.ResponseRecorder
			select {
			case result = <-finished:
			case <-time.After(10 * time.Second):
				t.Fatal("deletion did not finish")
			}
			if result.Code != http.StatusConflict {
				t.Fatalf("expected conflict got %d: %s", result.Code, result.Body.String())
			}
			response := parseResponse(t, result)
			if response.Success || response.Error == nil || response.Error.Code != "CONFLICT" || response.Error.Message != "Contact references changed during deletion. Please try again." {
				t.Fatalf("unexpected conflict response: %+v", response)
			}
			var stored models.Contact
			if err := ts.db.First(&stored, "id = ?", late.ID).Error; err != nil {
				t.Fatal(err)
			}
			if stored.FirstMetThroughContactID == nil || *stored.FirstMetThroughContactID != source.ID {
				t.Fatal("rejected deletion cleared new reference")
			}
			var count int64
			if err := ts.db.Model(&models.Contact{}).Where("id = ?", source.ID).Count(&count).Error; err != nil {
				t.Fatal(err)
			}
			if count != 1 {
				t.Fatal("rejected deletion removed source")
			}
			retry := ts.doRequest(http.MethodDelete, path, body, token)
			expected := http.StatusNoContent
			if bulk {
				expected = http.StatusOK
			}
			if retry.Code != expected {
				t.Fatalf("retry failed: %d %s", retry.Code, retry.Body.String())
			}
			if err := ts.db.First(&stored, "id = ?", late.ID).Error; err != nil {
				t.Fatal(err)
			}
			if stored.FirstMetThroughContactID != nil {
				t.Fatal("retry did not clear reference")
			}
			if err := ts.db.Model(&models.Contact{}).Where("id = ?", source.ID).Count(&count).Error; err != nil {
				t.Fatal(err)
			}
			if count != 0 {
				t.Fatal("retry left source active")
			}
		})
	}
}

// Exercise RegisterRoutes wiring and the real DAV HTTP client, not a manually
// invoked push service: job/company writes must update an existing subscription.
func TestJobSubscriptionPush_Handler(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "job-subscription@example.com")
	vault := ts.createTestVault(t, token, "Job subscription")
	type receivedCard struct {
		card       vcard.Card
		path, etag string
	}
	received := make(chan receivedCard, 8)
	var revision atomic.Int64
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			t.Errorf("unexpected DAV method %s", r.Method)
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
			return
		}
		card, err := vcard.NewDecoder(r.Body).Decode()
		if err != nil {
			t.Errorf("decode remote vCard: %v", err)
			http.Error(w, "invalid card", http.StatusBadRequest)
			return
		}
		etag := fmt.Sprintf("job-%d", revision.Add(1))
		received <- receivedCard{card: card, path: r.URL.Path, etag: etag}
		w.Header().Set("ETag", fmt.Sprintf("%q", etag))
		w.WriteHeader(http.StatusCreated)
	}))
	defer remote.Close()
	base := "/api/vaults/" + vault.ID
	rec := ts.doRequest(http.MethodPost, base+"/dav/subscriptions", fmt.Sprintf(`{"uri":%q,"address_book_path":"/contacts/","username":"synthetic","password":"synthetic","sync_way":1}`, remote.URL+"/contacts/"), token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("subscription: %d %s", rec.Code, rec.Body.String())
	}
	var sub dto.DavSubscriptionResponse
	if err := json.Unmarshal(parseResponse(t, rec).Data, &sub); err != nil {
		t.Fatal(err)
	}
	contact := ts.createTestContact(t, token, vault.ID, "Subscribed employee")
	expect := func(org, title string) {
		t.Helper()
		select {
		case got := <-received:
			if got.card.Value(vcard.FieldUID) != contact.ID || got.card.Value(vcard.FieldOrganization) != org || got.card.Value(vcard.FieldTitle) != title {
				t.Fatalf("wrong remote projection: %v", got.card)
			}
			if got.path != "/contacts/"+contact.ID+".vcf" {
				t.Fatalf("remote path changed: %s", got.path)
			}
			// The HTTP write precedes state/log persistence; wait for the completed push.
			deadline := time.Now().Add(5 * time.Second)
			for {
				var log models.DavSyncLog
				err := ts.db.Where("address_book_subscription_id = ? AND contact_id = ? AND distant_etag = ? AND action = ?", sub.ID, contact.ID, got.etag, "pushed").First(&log).Error
				if err == nil {
					break
				}
				if !errors.Is(err, gorm.ErrRecordNotFound) || time.Now().After(deadline) {
					t.Fatalf("push completion log missing: %v", err)
				}
				time.Sleep(10 * time.Millisecond)
			}
			var state models.ContactSubscriptionState
			if err := ts.db.Where("address_book_subscription_id = ? AND contact_id = ?", sub.ID, contact.ID).First(&state).Error; err != nil {
				t.Fatal(err)
			}
			if state.DistantEtag != got.etag || state.DistantURI != got.path {
				t.Fatalf("subscription not updated: %+v", state)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("HTTP mutation did not trigger DAV push")
		}
	}
	expect("", "")
	rec = ts.doRequest(http.MethodPost, base+"/companies", `{"name":"HTTP company"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("company: %d %s", rec.Code, rec.Body.String())
	}
	var company dto.CompanyResponse
	if err := json.Unmarshal(parseResponse(t, rec).Data, &company); err != nil {
		t.Fatal(err)
	}
	rec = ts.doRequest(http.MethodPost, base+"/contacts/"+contact.ID+"/jobs", fmt.Sprintf(`{"company_id":%d,"job_position":"Engineer"}`, company.ID), token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("job: %d %s", rec.Code, rec.Body.String())
	}
	expect("HTTP company", "Engineer")
	companyPath := fmt.Sprintf("%s/companies/%d", base, company.ID)
	rec = ts.doRequest(http.MethodPut, companyPath, `{"name":"Renamed HTTP company"}`, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("rename company: %d %s", rec.Code, rec.Body.String())
	}
	expect("Renamed HTTP company", "Engineer")
	rec = ts.doRequest(http.MethodDelete, companyPath, "", token)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete company: %d %s", rec.Code, rec.Body.String())
	}
	expect("", "")
}

func TestLegacyJobRejectsDeletedCompanyWithoutChangingJob(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "legacy-company-boundary@example.com")
	vault := ts.createTestVault(t, token, "Legacy company boundary")
	contact := ts.createTestContact(t, token, vault.ID, "Preserved name")
	createCompany := func(name string) uint {
		rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/companies", fmt.Sprintf(`{"name":%q}`, name), token)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create company: %d %s", rec.Code, rec.Body.String())
		}
		var company dto.CompanyResponse
		if err := json.Unmarshal(parseResponse(t, rec).Data, &company); err != nil {
			t.Fatal(err)
		}
		return company.ID
	}
	original, target := createCompany("Preserved company"), createCompany("Deleted target")
	path := fmt.Sprintf("/api/vaults/%s/contacts/%s/jobInformation", vault.ID, contact.ID)
	rec := ts.doRequest(http.MethodPut, path, fmt.Sprintf(`{"company_id":%d,"job_position":"Preserved role"}`, original), token)
	if rec.Code != http.StatusOK {
		t.Fatalf("assign original job: %d %s", rec.Code, rec.Body.String())
	}
	rec = ts.doRequest(http.MethodDelete, fmt.Sprintf("/api/vaults/%s/companies/%d", vault.ID, target), "", token)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete target company: %d %s", rec.Code, rec.Body.String())
	}
	rec = ts.doRequest(http.MethodPut, path, fmt.Sprintf(`{"company_id":%d,"job_position":"Rejected role"}`, target), token)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("deleted company must return 404: %d %s", rec.Code, rec.Body.String())
	}
	if parseResponse(t, rec).Success {
		t.Fatal("rejected company returned success")
	}
	var stored models.Contact
	if err := ts.db.First(&stored, "id = ?", contact.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.CompanyID == nil || *stored.CompanyID != original || stored.JobPosition == nil || *stored.JobPosition != "Preserved role" || stored.FirstName == nil || *stored.FirstName != "Preserved name" {
		t.Fatal("rejected update changed contact fields")
	}
	var jobs []models.ContactCompany
	if err := ts.db.Where("contact_id = ?", contact.ID).Find(&jobs).Error; err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].CompanyID != original || jobs[0].JobPosition == nil || *jobs[0].JobPosition != "Preserved role" {
		t.Fatalf("rejected update changed jobs: %+v", jobs)
	}
}

// The vault-level carddav_filter was removed in favour of per-member CardDAV
// sync settings. Older clients may still send it: the field is ignored, the
// rest of the update applies, and no member's devices change.
func TestVaultSettingsIgnoresRemovedCardDAVFilter(t *testing.T) {
	ts, managerToken, _, vaultID, _ := setupViewerTest(t)
	path := fmt.Sprintf("/api/vaults/%s/settings", vaultID)
	for _, filter := range []string{`{"match":"any","fields":["phone","email"]}`, `{"match":"unknown","fields":["password"]}`} {
		saved := ts.doRequest(http.MethodPut, path, `{"name":"Renamed book","carddav_filter":`+filter+`}`, managerToken)
		if saved.Code != http.StatusOK {
			t.Fatalf("legacy filter field rejected the update: %d %s", saved.Code, saved.Body.String())
		}
	}
	read := ts.doRequest(http.MethodGet, path, "", managerToken)
	if read.Code != http.StatusOK {
		t.Fatalf("read failed: %d", read.Code)
	}
	var response struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(read.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if _, ok := response.Data["carddav_filter"]; ok {
		t.Fatalf("vault settings still expose carddav_filter: %s", read.Body.String())
	}
	if string(response.Data["name"]) != `"Renamed book"` {
		t.Fatalf("rest of the update not applied: %s", read.Body.String())
	}
	var configured int64
	if err := ts.db.Model(&models.UserVault{}).Where("vault_id = ? AND card_dav_sync IS NOT NULL", vaultID).Count(&configured).Error; err != nil {
		t.Fatal(err)
	}
	if configured != 0 {
		t.Fatalf("legacy vault filter changed %d member configurations", configured)
	}
}

func TestContactJobsDriveCardDAVProjectionAndFilters(t *testing.T) {
	ts := setupTestServer(t)
	dav.SetupDAVRoutes(ts.e, ts.db, t.TempDir())
	email := "dav-employment@example.com"
	token, auth := ts.registerTestUser(t, email)
	vault := ts.createTestVault(t, token, "Employment filters")
	contact := ts.createTestContact(t, token, vault.ID, "Synthetic")
	apiPath := fmt.Sprintf("/api/vaults/%s", vault.ID)
	rec := ts.doRequest(http.MethodPost, apiPath+"/companies", `{"name":"Acme"}`, token)
	if rec.Code != 201 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	var company struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &company); err != nil {
		t.Fatal(err)
	}
	jobsPath := apiPath + "/contacts/" + contact.ID + "/jobs"
	rec = ts.doRequest(http.MethodPost, jobsPath, fmt.Sprintf(`{"company_id":%d,"job_position":"Engineer"}`, company.ID), token)
	if rec.Code != 201 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	var job struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &job); err != nil {
		t.Fatal(err)
	}
	readDAV := func(want int, title string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/dav/addressbooks/%s/%s/%s.vcf", auth.User.ID, vault.ID, contact.ID), nil)
		req.SetBasicAuth(email, "password123")
		response := httptest.NewRecorder()
		ts.e.ServeHTTP(response, req)
		if response.Code != want {
			t.Fatalf("DAV status %d, want %d: %s", response.Code, want, response.Body.String())
		}
		if want == 200 && (!strings.Contains(response.Body.String(), "ORG:Acme") || !strings.Contains(response.Body.String(), "TITLE:"+title)) {
			t.Fatalf("employment missing from card: %s", response.Body.String())
		}
	}
	for _, field := range []string{"organization", "job_title"} {
		rec = ts.doRequest(http.MethodPut, apiPath+"/carddav-sync", fmt.Sprintf(`{"match":"all","conditions":[{"type":"field_filled","field":%q}]}`, field), token)
		if rec.Code != 200 {
			t.Fatal(rec.Code, rec.Body.String())
		}
		readDAV(200, "Engineer")
	}
	rec = ts.doRequest(http.MethodPut, fmt.Sprintf("%s/%d", jobsPath, job.ID), fmt.Sprintf(`{"company_id":%d,"job_position":"Architect"}`, company.ID), token)
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	readDAV(200, "Architect")

	// A later job with a title must still be projected when the first job has none.
	rec = ts.doRequest(http.MethodPost, jobsPath, fmt.Sprintf(`{"company_id":%d,"job_position":"Consultant"}`, company.ID), token)
	if rec.Code != 201 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	var secondJob struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &secondJob); err != nil {
		t.Fatal(err)
	}
	rec = ts.doRequest(http.MethodPut, fmt.Sprintf("%s/%d", jobsPath, job.ID), fmt.Sprintf(`{"company_id":%d,"job_position":""}`, company.ID), token)
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	readDAV(200, "Consultant")
	rec = ts.doRequest(http.MethodDelete, fmt.Sprintf("%s/%d", jobsPath, secondJob.ID), "", token)
	if rec.Code != 204 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	readDAV(404, "")
	rec = ts.doRequest(http.MethodDelete, fmt.Sprintf("%s/%d", jobsPath, job.ID), "", token)
	if rec.Code != 204 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	readDAV(404, "")
}

func TestCompanyEmployeeRemovalMissingContactHTTP(t *testing.T) {
	for _, scenario := range []string{"nonexistent", "deleted", "other_vault", "live_unassigned"} {
		t.Run(scenario, func(t *testing.T) {
			ts := setupTestServer(t)
			token, _ := ts.registerTestUser(t, "employee-removal@example.com")
			vault := ts.createTestVault(t, token, "Employee removal")
			createCompany := func(vaultID string) uint {
				t.Helper()
				rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vaultID+"/companies", `{"name":"Retained company"}`, token)
				if rec.Code != http.StatusCreated {
					t.Fatalf("create company=%d: %s", rec.Code, rec.Body.String())
				}
				var company struct {
					ID uint `json:"id"`
				}
				if err := json.Unmarshal(parseResponse(t, rec).Data, &company); err != nil {
					t.Fatal(err)
				}
				if company.ID == 0 {
					t.Fatal("company ID missing")
				}
				return company.ID
			}
			companyID := createCompany(vault.ID)
			employee := ts.createTestContact(t, token, vault.ID, "Retained employee")
			employeePath := func(vaultID string, companyID uint) string {
				return fmt.Sprintf("/api/vaults/%s/companies/%d/employees", vaultID, companyID)
			}
			addEmployee := func(vaultID string, companyID uint, contactID string) {
				t.Helper()
				rec := ts.doRequest(http.MethodPost, employeePath(vaultID, companyID), fmt.Sprintf(`{"contact_id":%q,"job_position":"Engineer"}`, contactID), token)
				if rec.Code != http.StatusCreated {
					t.Fatalf("add employee=%d: %s", rec.Code, rec.Body.String())
				}
			}
			addEmployee(vault.ID, companyID, employee.ID)
			contactID := uuid.NewString()
			if scenario != "nonexistent" {
				targetVault := vault.ID
				if scenario == "other_vault" {
					targetVault = ts.createTestVault(t, token, "Other vault").ID
				}
				target := ts.createTestContact(t, token, targetVault, "Removal target")
				contactID = target.ID
				if scenario == "other_vault" {
					addEmployee(targetVault, createCompany(targetVault), target.ID)
				}
				if scenario == "deleted" {
					rec := ts.doRequest(http.MethodDelete, "/api/vaults/"+vault.ID+"/contacts/"+contactID, "", token)
					if rec.Code != http.StatusNoContent {
						t.Fatalf("delete contact=%d: %s", rec.Code, rec.Body.String())
					}
				}
			}
			type employmentState struct {
				Jobs      []models.ContactCompany
				Companies []models.Company
				Contacts  []models.Contact
			}
			snapshot := func() employmentState {
				t.Helper()
				var state employmentState
				if err := ts.db.Order("id").Find(&state.Jobs).Error; err != nil {
					t.Fatal(err)
				}
				if err := ts.db.Order("id").Find(&state.Companies).Error; err != nil {
					t.Fatal(err)
				}
				if err := ts.db.Unscoped().Order("id").Find(&state.Contacts).Error; err != nil {
					t.Fatal(err)
				}
				return state
			}
			before := snapshot()
			if len(before.Jobs) == 0 {
				t.Fatal("missing unrelated employment fixture")
			}
			path := employeePath(vault.ID, companyID)
			rec := ts.doRequest(http.MethodDelete, path+"/"+contactID, "", token)
			if !reflect.DeepEqual(before, snapshot()) {
				t.Fatal("rejected removal changed stored companies, employment or contacts")
			}
			if rec.Code != http.StatusNotFound {
				t.Fatalf("missing employee=%d, want 404: %s", rec.Code, rec.Body.String())
			}
			response := parseResponse(t, rec)
			if response.Success || response.Error == nil || response.Error.Code != "NOT_FOUND" {
				t.Fatalf("invalid missing-resource response: %s", rec.Body.String())
			}

			// A rejected lookup must not prevent a subsequent legitimate removal or
			// mutate another vault's employment while changing this contact's marker.
			rec = ts.doRequest(http.MethodDelete, path+"/"+employee.ID, "", token)
			if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
				t.Fatalf("valid removal=%d: %s", rec.Code, rec.Body.String())
			}
			after := snapshot()
			expectedJobs := make([]models.ContactCompany, 0, len(before.Jobs)-1)
			for _, job := range before.Jobs {
				if job.CompanyID != companyID || job.ContactID != employee.ID {
					expectedJobs = append(expectedJobs, job)
				}
			}
			if len(after.Jobs) != len(before.Jobs)-1 || !reflect.DeepEqual(after.Jobs, expectedJobs) {
				t.Fatal("valid removal did not remove only the requested employment")
			}
			if !reflect.DeepEqual(before.Companies, after.Companies) || len(before.Contacts) != len(after.Contacts) {
				t.Fatal("valid removal removed a company or contact")
			}
			for i, contact := range before.Contacts {
				if contact.ID != employee.ID && !reflect.DeepEqual(contact, after.Contacts[i]) {
					t.Fatal("valid removal changed an unrelated contact")
				}
			}
			rec = ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/contacts/"+employee.ID, "", token)
			if rec.Code != http.StatusOK {
				t.Fatalf("removed employee contact no longer readable: %d", rec.Code)
			}
		})
	}
}

func TestVCardAmbiguousVCardImportReturnsClientError(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "synthetic-import@example.com")
	vault := ts.createTestVault(t, token, "Synthetic import")
	count := func(model any) int64 {
		t.Helper()
		var n int64
		if err := ts.db.Model(model).Count(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}
	existing := ts.createTestContact(t, token, vault.ID, "Preserved")
	var before models.Contact
	if err := ts.db.First(&before, "id = ?", existing.ID).Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := ts.db.Create(&models.Company{VaultID: vault.ID, Name: "Shared employer"}).Error; err != nil {
			t.Fatal(err)
		}
	}
	beforeContacts, beforeJobs, beforeCompanies := count(&models.Contact{}), count(&models.ContactCompany{}), count(&models.Company{})
	valid := "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Valid first card\r\nORG:Unique company\r\nTITLE:Engineer\r\nEND:VCARD\r\n"
	for _, fields := range []string{"ORG:Acme\r\nORG:Beta\r\nTITLE:Engineer\r\n", "ORG:Shared employer\r\nTITLE:Engineer\r\n"} {
		data := []byte(valid + "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Synthetic Ambiguous\r\n" + fields + "END:VCARD\r\n")
		rec := ts.doMultipartUpload(t, "/api/vaults/"+vault.ID+"/contacts/import", token, "file", "ambiguous-employment.vcf", "text/vcard", data)
		t.Logf("import status=%d body=%s", rec.Code, rec.Body.String())
		parsed := parseResponse(t, rec)
		if parsed.Success || parsed.Error == nil || parsed.Error.Code != "BAD_REQUEST" || !strings.Contains(parsed.Error.Message, "employment is ambiguous") {
			t.Fatalf("unexpected error response: %s", rec.Body.String())
		}
		var after models.Contact
		if err := ts.db.First(&after, "id = ?", existing.ID).Error; err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(before, after) {
			t.Fatal("rejected import changed unrelated contact")
		}
		if rec.Code != http.StatusBadRequest {
			t.Errorf("invalid employment input must produce a client error, got %d", rec.Code)
		}
		if count(&models.Contact{}) != beforeContacts || count(&models.ContactCompany{}) != beforeJobs || count(&models.Company{}) != beforeCompanies {
			t.Error("rejected import partially committed domain state")
		}
	}
	rec := ts.doMultipartUpload(t, "/api/vaults/"+vault.ID+"/contacts/import", token, "file", "unique-employment.vcf", "text/vcard", []byte(valid))
	if rec.Code != http.StatusCreated || count(&models.Contact{}) != beforeContacts+1 || count(&models.ContactCompany{}) != beforeJobs+1 || count(&models.Company{}) != beforeCompanies+1 {
		t.Fatalf("valid import failed after recoverable errors: %d %s", rec.Code, rec.Body.String())
	}
}

// A request can pass both permission checks immediately before its vault is
// deleted. The company service must recheck ownership, and the API reports404.
func TestCompanyCreateRejectsVaultDeletedAfterAuthorization(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "company-deletion-boundary@example.test")
	vault := ts.createTestVault(t, token, "Company deletion boundary")
	unrelated := ts.createTestVault(t, token, "Unrelated vault")
	var admitted atomic.Int32
	const hook = "test:delete_vault_after_company_authorization"
	if err := ts.db.Callback().Query().After("gorm:query").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "user_vault" && strings.Contains(tx.Statement.SQL.String(), "vaults.account_id") && admitted.Add(1) == 2 {
			if err := services.NewVaultService(ts.db).DeleteVault(vault.ID); err != nil {
				tx.AddError(err)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer ts.db.Callback().Query().Remove(hook)
	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/companies", `{"name":"Late company"}`, token)
	if admitted.Load() != 2 || rec.Code != http.StatusNotFound {
		t.Fatalf("boundary checks=%d status=%d body=%s", admitted.Load(), rec.Code, rec.Body.String())
	}
	result := parseResponse(t, rec)
	if result.Success || result.Error == nil {
		t.Fatal("missing API error envelope")
	}
	var count int64
	if err := ts.db.Model(&models.Company{}).Where("vault_id = ?", vault.ID).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("orphan company: %d %v", count, err)
	}
	if err := ts.db.Model(&models.Vault{}).Where("id = ?", unrelated.ID).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("unrelated vault changed: %d %v", count, err)
	}
}

func TestContactLabelAssignByName_ManagerCreatesLabelEditorRejected(t *testing.T) {
	ts := setupTestServer(t)
	token, auth := ts.registerTestUser(t, "label-by-name@example.com")
	vault := ts.createTestVault(t, token, "Label By Name Vault")
	contact := ts.createTestContact(t, token, vault.ID, "LabelByName")
	route := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/labels/by-name"

	rec := ts.doRequest(http.MethodPost, route, `{"name":"Book club"}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("manager assign by name: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var assigned dto.AssignContactLabelByNameResponse
	if err := json.Unmarshal(parseResponse(t, rec).Data, &assigned); err != nil {
		t.Fatal(err)
	}
	if !assigned.LabelCreated || assigned.AlreadyAssigned {
		t.Fatalf("first assign flags: %+v", assigned)
	}
	listRec := ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/settings/labels", "", token)
	var vaultLabels []dto.LabelResponse
	if err := json.Unmarshal(parseResponse(t, listRec).Data, &vaultLabels); err != nil {
		t.Fatal(err)
	}
	if len(vaultLabels) != 1 || vaultLabels[0].ID != assigned.LabelID || vaultLabels[0].Name != "Book club" {
		t.Fatalf("vault labels after create: %+v (assigned %+v)", vaultLabels, assigned)
	}

	// A slug-equal name resolves to the same label; the server reports that
	// nothing new was created or assigned instead of a misleading 201.
	repeatRec := ts.doRequest(http.MethodPost, route, `{"name":"BOOK-club"}`, token)
	if repeatRec.Code != http.StatusOK {
		t.Fatalf("repeat assign by name: status=%d body=%s", repeatRec.Code, repeatRec.Body.String())
	}
	var repeated dto.AssignContactLabelByNameResponse
	if err := json.Unmarshal(parseResponse(t, repeatRec).Data, &repeated); err != nil {
		t.Fatal(err)
	}
	if repeated.LabelCreated || !repeated.AlreadyAssigned || repeated.ID != assigned.ID || repeated.Name != "Book club" {
		t.Fatalf("repeat assign: %+v (first %+v)", repeated, assigned)
	}
	var assignmentCount int64
	if err := ts.db.Model(&models.ContactLabel{}).Where("contact_id = ?", contact.ID).Count(&assignmentCount).Error; err != nil {
		t.Fatal(err)
	}
	if assignmentCount != 1 {
		t.Fatalf("repeat assign changed assignments: count=%d", assignmentCount)
	}

	blankRec := ts.doRequest(http.MethodPost, route, `{"name":"  "}`, token)
	if blankRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("blank name: status=%d body=%s", blankRec.Code, blankRec.Body.String())
	}

	// Editors may assign existing labels but must not create vault labels,
	// matching the Manager-only Vault Settings label endpoints.
	if err := ts.db.Model(&models.UserVault{}).Where("user_id = ? AND vault_id = ?", auth.User.ID, vault.ID).Update("permission", models.PermissionEditor).Error; err != nil {
		t.Fatal(err)
	}
	editorRec := ts.doRequest(http.MethodPost, route, `{"name":"Editors only"}`, token)
	if editorRec.Code != http.StatusForbidden {
		t.Fatalf("editor assign by name: status=%d body=%s", editorRec.Code, editorRec.Body.String())
	}
	var labelCount int64
	if err := ts.db.Model(&models.Label{}).Where("vault_id = ?", vault.ID).Count(&labelCount).Error; err != nil {
		t.Fatal(err)
	}
	if labelCount != 1 {
		t.Fatalf("rejected requests changed labels: count=%d", labelCount)
	}
}

func TestImportantDateYearlessLunarLabelEdit(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "lunar-dates@example.com")
	vault := ts.createTestVault(t, token, "Lunar dates")
	for _, tc := range []struct {
		name       string
		month, day *int
	}{
		{"year_month", new(9), nil},
		{"year", nil, nil},
		{"year_day", nil, new(25)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contact := ts.createTestContact(t, token, vault.ID, tc.name)
			path := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID
			request := func(method, suffix, body string, status int, dst any) {
				t.Helper()
				rec := ts.doRequest(method, path+suffix, body, token)
				if rec.Code != status {
					t.Fatalf("%s %s: got %d: %s", method, suffix, rec.Code, rec.Body.String())
				}
				if err := json.Unmarshal(parseResponse(t, rec).Data, dst); err != nil {
					t.Fatal(err)
				}
			}
			var created dto.ImportantDateResponse
			request(http.MethodPost, "/dates", `{"label":"Festival","calendar_type":"lunar","original_month":8,"original_day":15,"date_precision":"month_day","remind_me":true}`, http.StatusCreated, &created)
			// Older imports can leave only a fragment of the Gregorian projection.
			if err := ts.db.Model(&models.ContactImportantDate{}).Where("id = ?", created.ID).
				Updates(map[string]any{"date_precision": "", "is_year_unknown": false, "year": 2026, "month": tc.month, "day": tc.day}).Error; err != nil {
				t.Fatal(err)
			}
			check := func(date dto.ImportantDateResponse, label string) {
				t.Helper()
				if date.ID != created.ID || date.Label != label || !date.RemindMe ||
					date.CalendarType != "lunar" || date.DatePrecision != "month_day" || date.Year != nil || date.OriginalYear != nil ||
					date.OriginalMonth == nil || *date.OriginalMonth != 8 || date.OriginalDay == nil || *date.OriginalDay != 15 {
					t.Fatalf("want yearless lunar 8/15 with reminder, got %+v", date)
				}
			}
			read := func(label string) dto.ImportantDateResponse {
				t.Helper()
				var dates []dto.ImportantDateResponse
				var detail dto.ContactResponse
				request(http.MethodGet, "/dates", "", http.StatusOK, &dates)
				request(http.MethodGet, "", "", http.StatusOK, &detail)
				if len(dates) != 1 || len(detail.ImportantDates) != 1 {
					t.Fatalf("list and detail: %+v, %+v", dates, detail.ImportantDates)
				}
				check(dates[0], label)
				check(detail.ImportantDates[0], label)
				return dates[0]
			}
			schedule := func(label string) (models.ContactReminderStart, models.ContactReminderScheduled) {
				t.Helper()
				var linked models.ContactReminder
				if err := ts.db.Where("important_date_id = ?", created.ID).First(&linked).Error; err != nil || linked.Label != label {
					t.Fatalf("linked reminder %+v: %v", linked, err)
				}
				var start models.ContactReminderStart
				if err := ts.db.Where("contact_reminder_id = ?", linked.ID).First(&start).Error; err != nil {
					t.Fatal(err)
				}
				var pending []models.ContactReminderScheduled
				if err := ts.db.Where("contact_reminder_id = ? AND triggered_at IS NULL", linked.ID).Find(&pending).Error; err != nil || len(pending) != 1 {
					t.Fatalf("pending %+v: %v", pending, err)
				}
				return start, pending[0]
			}
			before, due := schedule("Festival")
			date := read("Festival")
			body, err := json.Marshal(dto.UpdateImportantDateRequest{
				Label: "Renamed", DatePrecision: date.DatePrecision, CalendarType: date.CalendarType,
				Day: date.OriginalDay, Month: date.OriginalMonth, OriginalDay: date.OriginalDay, OriginalMonth: date.OriginalMonth, RemindMe: &date.RemindMe,
			})
			if err != nil {
				t.Fatal(err)
			}
			var result dto.ImportantDateResponse
			request(http.MethodPut, fmt.Sprintf("/dates/%d", date.ID), string(body), http.StatusOK, &result)
			check(result, "Renamed")
			read("Renamed")
			after, pending := schedule("Renamed")
			if before != after || due.ID != pending.ID || !pending.ScheduledAt.Equal(due.ScheduledAt) {
				t.Fatalf("renaming changed start or delivery: %+v / %+v -> %+v / %+v", before, due, after, pending)
			}
		})
	}
}

func TestCalendarYearBoundaries(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "calendar-years@example.com")
	vault := ts.createTestVault(t, token, "Calendar years")
	contact := ts.createTestContact(t, token, vault.ID, "Weekly and monthly")
	base := "/api/vaults/" + vault.ID
	request := ts.calendarRequest(t, token)
	create := func(year int) {
		t.Helper()
		for _, kind := range []string{"recurring_week", "recurring_month"} {
			var reminder dto.ReminderResponse
			request(http.MethodPost, base+"/contacts/"+contact.ID+"/reminders", dto.CreateReminderRequest{
				Label: kind, Type: kind, Year: &year, Month: new(1), Day: new(1),
			}, &reminder)
		}
	}
	create(2027)
	paths := func(year string) []string {
		month := "/years/" + year + "/months/1"
		return []string{"?year=" + year + "&month=1", month, month + "/days/1"}
	}
	reject := func(suffix string) {
		t.Helper()
		rec := ts.doRequest(http.MethodGet, base+"/calendar"+suffix, "", token)
		resp := parseResponse(t, rec)
		if rec.Code != http.StatusBadRequest || resp.Success || len(resp.Data) != 0 || resp.Error == nil ||
			resp.Error.Code != "BAD_REQUEST" || !strings.Contains(resp.Error.Message, "9999") {
			t.Errorf("%s: want 400 without occurrences, got %d %s", suffix, rec.Code, rec.Body)
		}
	}
	for _, year := range []string{"10000", "-1", "0", "0000", "invalid", "999999999999999999999"} {
		for _, suffix := range paths(year) {
			reject(suffix)
		}
	}
	reject("?year=10000")
	reject("?year=")

	check := func(suffix string, year int, weeklyDays []int) {
		t.Helper()
		var cal dto.CalendarResponse
		request(http.MethodGet, base+"/calendar"+suffix, nil, &cal)
		days := make(map[string][]int)
		for _, r := range cal.Reminders {
			if r.Year == nil || *r.Year != year || r.Month == nil || *r.Month != 1 || r.Day == nil {
				t.Fatalf("%s: expected January of %d, got %+v", suffix, year, r)
			}
			days[r.Type] = append(days[r.Type], *r.Day)
		}
		want := map[string][]int{"recurring_week": weeklyDays, "recurring_month": {1}}
		if !reflect.DeepEqual(days, want) {
			t.Errorf("%s: got %v, want %v", suffix, days, want)
		}
	}
	// Without a year, clients read one definition per reminder.
	check("", 2027, []int{1})
	check("?month=1", 2027, []int{1})
	for _, year := range []int{9999, 1} {
		if year == 1 {
			create(year)
		}
		// Both series begin on January 1. January 1, 9999 falls on
		// the same weekday as January 1, 2027.
		for _, suffix := range paths(fmt.Sprintf("%04d", year)) {
			days := []int{1, 8, 15, 22, 29}
			if strings.HasSuffix(suffix, "/days/1") {
				days = []int{1}
			}
			check(suffix, year, days)
		}
	}
}

func TestCalendarMonthBoundaries(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "calendar-months@example.com")
	vault := ts.createTestVault(t, token, "Calendar months")
	contact := ts.createTestContact(t, token, vault.ID, "Monthly")
	path := "/api/vaults/" + vault.ID
	rec := ts.doRequest(http.MethodPost, path+"/contacts/"+contact.ID+"/reminders", `{"label":"Monthly","type":"recurring_month","year":2027,"month":1,"day":1}`, token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create monthly reminder: %d %s", rec.Code, rec.Body.String())
	}
	get := func(suffix string, status int) dto.CalendarResponse {
		t.Helper()
		rec := ts.doRequest(http.MethodGet, path+"/calendar"+suffix, "", token)
		resp := parseResponse(t, rec)
		if rec.Code != status || resp.Success != (status == http.StatusOK) {
			t.Errorf("%s: got %d, want %d (success=%v)", suffix, rec.Code, status, resp.Success)
		}
		var result dto.CalendarResponse
		if len(resp.Data) > 0 {
			if err := json.Unmarshal(resp.Data, &result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	for _, tc := range []struct {
		suffix                  string
		year, firstMonth, count int
	}{
		{"?year=2027", 2027, 1, 12},
		{"?year=2027&month=0", 2027, 1, 12},
		{"?year=2027&month=12", 2027, 12, 1},
		{"/years/2027/months/12", 2027, 12, 1},
		{"/years/2028/months/1/days/1", 2028, 1, 1},
	} {
		items := get(tc.suffix, http.StatusOK).Reminders
		if len(items) != tc.count {
			t.Fatalf("%s: want %d reminders, got %+v", tc.suffix, tc.count, items)
		}
		for i, r := range items {
			if r.Year == nil || *r.Year != tc.year || r.Month == nil || *r.Month != tc.firstMonth+i || r.Day == nil || *r.Day != 1 {
				t.Errorf("%s: unexpected monthly occurrence %+v", tc.suffix, r)
			}
		}
	}
	get("?year=2027&month=", http.StatusBadRequest)
	for _, month := range []string{"-1", "0", "13", "invalid", "999999999999999999999"} {
		path := "/years/2027/months/" + month
		paths := []string{path, path + "/days/1"}
		if month != "0" {
			paths = append(paths, "?year=2027&month="+month)
		}
		for _, suffix := range paths {
			if items := get(suffix, http.StatusBadRequest).Reminders; len(items) != 0 {
				t.Errorf("%s returned %d reminders outside the requested month", suffix, len(items))
			}
		}
	}
}

// Older clients could save a full Gregorian conversion and the lunar month
// and day without saving the lunar year. The latter can differ by one.
func TestImportantDateLunarProjectionRoundTrip(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "festival@example.com")
	for _, tc := range []struct {
		name                           string
		lunarYear, lunarMonth          int
		month, day, nextMonth, nextDay int
		explicit                       bool
	}{
		{"mid_autumn", 2026, 8, 9, 25, 9, 15, false},
		{"cross_year", 2025, 12, 2, 2, 1, 22, false},
		{"explicit_year", 2025, 12, 2, 2, 1, 22, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vault := ts.createTestVault(t, token, tc.name)
			contact := ts.createTestContact(t, token, vault.ID, "Family")
			base := "/api/vaults/" + vault.ID
			path := base + "/contacts/" + contact.ID
			request := ts.calendarRequest(t, token)
			req := dto.CreateImportantDateRequest{
				Label: "Festival", CalendarType: "lunar", OriginalDay: new(15), OriginalMonth: &tc.lunarMonth, RemindMe: new(true),
			}
			if tc.explicit {
				req.OriginalYear = &tc.lunarYear
			}
			var created dto.ImportantDateResponse
			request(http.MethodPost, path+"/dates", req, &created)
			var linked models.ContactReminder
			if err := ts.db.First(&linked, "important_date_id = ?", created.ID).Error; err != nil {
				t.Fatal(err)
			}
			if !tc.explicit {
				projection := map[string]any{"year": 2026, "month": tc.month, "day": tc.day}
				if err := ts.db.Model(&linked).Updates(projection).Error; err != nil {
					t.Fatal(err)
				}
				projection["date_precision"], projection["is_year_unknown"] = "full", false
				if err := ts.db.Model(&models.ContactImportantDate{}).Where("id = ?", created.ID).Updates(projection).Error; err != nil {
					t.Fatal(err)
				}
			}

			var starts []models.ContactReminderStart
			var pending []models.ContactReminderScheduled
			check := func(name, label string) dto.ImportantDateResponse {
				t.Helper()
				var dates []dto.ImportantDateResponse
				var detail dto.ContactResponse
				request(http.MethodGet, path+"/dates", nil, &dates)
				request(http.MethodGet, path, nil, &detail)
				if detail.FirstName != name || len(dates) != 1 || !reflect.DeepEqual(dates, detail.ImportantDates) {
					t.Fatalf("list and contact after saving %q: %+v, %+v", name, dates, detail)
				}
				d := dates[0]
				if d.ID != created.ID || d.Label != label || d.CalendarType != "lunar" || !d.RemindMe || d.DatePrecision != "full" ||
					d.Year == nil || *d.Year != 2026 || d.Month == nil || *d.Month != tc.month || d.Day == nil || *d.Day != tc.day ||
					!reflect.DeepEqual(d.OriginalMonth, req.OriginalMonth) || !reflect.DeepEqual(d.OriginalDay, req.OriginalDay) || !reflect.DeepEqual(d.OriginalYear, req.OriginalYear) {
					t.Fatalf("lost original date or conversion: %+v", d)
				}

				var cal dto.CalendarResponse
				request(http.MethodGet, base+"/calendar?year=2027", nil, &cal)
				if len(cal.ImportantDates) != 1 || len(cal.Reminders) != 1 {
					t.Fatalf("unexpected occurrences: %+v", cal)
				}
				event, r := cal.ImportantDates[0], cal.Reminders[0]
				if event.ID != d.ID || r.ID != linked.ID || r.CalendarType != "lunar" || event.CalendarType != "lunar" ||
					!reflect.DeepEqual(event.Month, &tc.nextMonth) || !reflect.DeepEqual(r.Month, &tc.nextMonth) ||
					!reflect.DeepEqual(event.Day, &tc.nextDay) || !reflect.DeepEqual(r.Day, &tc.nextDay) {
					t.Fatalf("2027 anniversary or reminder moved: %+v", cal)
				}
				var current []models.ContactReminderStart
				var due []models.ContactReminderScheduled
				if err := ts.db.Where("contact_reminder_id = ?", linked.ID).Find(&current).Error; err != nil {
					t.Fatal(err)
				}
				if err := ts.db.Where("contact_reminder_id = ? AND triggered_at IS NULL", linked.ID).Find(&due).Error; err != nil {
					t.Fatal(err)
				}
				if len(due) != 1 || (!tc.explicit && len(current) != 1) || (tc.explicit && len(current) != 0) {
					t.Fatalf("unexpected starts or scheduled deliveries: %+v, %+v", current, due)
				}
				if pending == nil {
					starts, pending = current, due
				}
				if !reflect.DeepEqual(starts, current) || !reflect.DeepEqual(pending, due) {
					t.Fatalf("changed starts or scheduled deliveries: %+v %+v -> %+v %+v", starts, pending, current, due)
				}
				return d
			}

			d := check("Family", req.Label)
			var profile dto.ContactResponse
			request(http.MethodPut, path, dto.UpdateContactRequest{FirstName: "Renamed", ImportantDateChanges: &dto.ImportantDateChangesRequest{}}, &profile)
			check("Renamed", req.Label)
			edit := dto.UpdateImportantDateRequest{
				Label: "Celebration", DatePrecision: d.DatePrecision, CalendarType: d.CalendarType,
				Year: d.Year, Month: d.Month, Day: d.Day, OriginalYear: &tc.lunarYear, OriginalMonth: d.OriginalMonth, OriginalDay: d.OriginalDay, RemindMe: &d.RemindMe,
			}
			var saved dto.ImportantDateResponse
			request(http.MethodPut, fmt.Sprintf("%s/dates/%d", path, d.ID), edit, &saved)
			check("Renamed", edit.Label)
			// A client can also echo the stored fields without deriving a year.
			edit.Label, edit.OriginalYear = "Gathering", d.OriginalYear
			request(http.MethodPut, path, dto.UpdateContactRequest{FirstName: "Renamed", ImportantDateChanges: &dto.ImportantDateChangesRequest{
				Update: []dto.UpdateImportantDateWithIDRequest{{ID: d.ID, ImportantDate: edit}},
			}}, &profile)
			check("Renamed", edit.Label)
			var reminder dto.ReminderResponse
			request(http.MethodPut, fmt.Sprintf("%s/reminders/%d", path, linked.ID), dto.UpdateReminderRequest{
				Label: "Plan", Type: linked.Type, CalendarType: d.CalendarType, Year: d.Year, Month: d.Month, Day: d.Day,
				OriginalYear: &tc.lunarYear, OriginalMonth: d.OriginalMonth, OriginalDay: d.OriginalDay,
			}, &reminder)
			if reminder.Label != "Plan" || !reflect.DeepEqual(reminder.Year, d.Year) || !reflect.DeepEqual(reminder.OriginalYear, d.OriginalYear) {
				t.Fatalf("unexpected reminder after rename: %+v", reminder)
			}
			check("Renamed", edit.Label)

			if tc.name == "cross_year" {
				edit.Year, edit.OriginalYear, edit.DatePrecision = nil, nil, "month_day"
				var yearless dto.ImportantDateResponse
				request(http.MethodPut, fmt.Sprintf("%s/dates/%d", path, d.ID), edit, &yearless)
				var reminders []dto.ReminderResponse
				request(http.MethodGet, path+"/reminders", nil, &reminders)
				if yearless.DatePrecision != "month_day" || yearless.Year != nil || yearless.OriginalYear != nil ||
					len(reminders) != 1 || reminders[0].ID != linked.ID || reminders[0].Year != nil || reminders[0].OriginalYear != nil ||
					!reflect.DeepEqual(reminders[0].OriginalMonth, d.OriginalMonth) || !reflect.DeepEqual(reminders[0].OriginalDay, d.OriginalDay) {
					t.Fatalf("explicit removal of lunar year did not propagate: %+v %+v", yearless, reminders)
				}
				return
			}

			// Deliberately keep the old Gregorian fields while changing the
			// lunar year. A real edit must still move the linked reminder.
			edit.OriginalYear = new(tc.lunarYear + 1)
			var moved dto.ImportantDateResponse
			request(http.MethodPut, fmt.Sprintf("%s/dates/%d", path, d.ID), edit, &moved)
			if !reflect.DeepEqual(moved.OriginalYear, edit.OriginalYear) || !reflect.DeepEqual(moved.Year, new(2027)) ||
				!reflect.DeepEqual(moved.Month, &tc.nextMonth) || !reflect.DeepEqual(moved.Day, &tc.nextDay) {
				t.Fatalf("ignored new lunar year: %+v", moved)
			}
			var updated models.ContactReminder
			if err := ts.db.First(&updated, linked.ID).Error; err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(updated.OriginalYear, moved.OriginalYear) || !reflect.DeepEqual(updated.Year, moved.Year) ||
				!reflect.DeepEqual(updated.Month, moved.Month) || !reflect.DeepEqual(updated.Day, moved.Day) {
				t.Fatalf("linked reminder did not move: %+v", updated)
			}
		})
	}
}

func (ts *testServer) calendarRequest(t *testing.T, token string) func(method, url string, payload, dst any) {
	return func(method, url string, payload, dst any) {
		t.Helper()
		var body []byte
		if payload != nil {
			var err error
			if body, err = json.Marshal(payload); err != nil {
				t.Fatal(err)
			}
		}
		rec := ts.doRequest(method, url, string(body), token)
		if rec.Code != http.StatusOK && !(method == http.MethodPost && rec.Code == http.StatusCreated) {
			t.Fatalf("%s %s: %d %s", method, url, rec.Code, rec.Body)
		}
		if err := json.Unmarshal(parseResponse(t, rec).Data, dst); err != nil {
			t.Fatal(err)
		}
	}
}

func TestImportantDateLunarReferenceYear(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "reference@example.com")
	vault := ts.createTestVault(t, token, "Family")
	for _, tc := range []struct {
		name                             string
		month, day                       int
		originalYear, editYear, wantYear *int
		precision                        string
	}{
		{"reference", 1, 2, nil, nil, nil, "month_day"},
		{"second_occurrence", 12, 21, nil, new(2000), new(2000), "full"},
		{"explicit_previous_year", 1, 2, new(1999), new(1999), new(2000), "full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contact := ts.createTestContact(t, token, vault.ID, "Family")
			path := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID
			request := ts.calendarRequest(t, token)
			var created dto.ImportantDateResponse
			request(http.MethodPost, path+"/dates", dto.CreateImportantDateRequest{
				Label: "Festival", CalendarType: "lunar", OriginalYear: tc.originalYear, OriginalMonth: new(11), OriginalDay: new(26), RemindMe: new(true),
			}, &created)
			var linked models.ContactReminder
			if err := ts.db.First(&linked, "important_date_id = ?", created.ID).Error; err != nil {
				t.Fatal(err)
			}
			projection := map[string]any{"year": 2000, "month": tc.month, "day": tc.day}
			if err := ts.db.Model(&linked).Updates(projection).Error; err != nil {
				t.Fatal(err)
			}
			projection["date_precision"], projection["is_year_unknown"] = "full", false
			if err := ts.db.Model(&models.ContactImportantDate{}).Where("id = ?", created.ID).Updates(projection).Error; err != nil {
				t.Fatal(err)
			}
			var pending models.ContactReminderScheduled
			check := func(label, reminderLabel string) {
				t.Helper()
				var dates []dto.ImportantDateResponse
				var reminders []dto.ReminderResponse
				request(http.MethodGet, path+"/dates", nil, &dates)
				request(http.MethodGet, path+"/reminders", nil, &reminders)
				if len(dates) != 1 || len(reminders) != 1 {
					t.Fatal(dates, reminders)
				}
				d, r := dates[0], reminders[0]
				if d.ID != created.ID || r.ID != linked.ID || d.Label != label || r.Label != reminderLabel || d.DatePrecision != tc.precision || !d.RemindMe ||
					!reflect.DeepEqual(d.Year, tc.wantYear) || !reflect.DeepEqual(d.Month, &tc.month) || !reflect.DeepEqual(d.Day, &tc.day) ||
					!reflect.DeepEqual(d.OriginalYear, tc.originalYear) || !reflect.DeepEqual(d.OriginalMonth, new(11)) || !reflect.DeepEqual(d.OriginalDay, new(26)) ||
					!reflect.DeepEqual(r.Year, d.Year) || !reflect.DeepEqual(r.Month, d.Month) || !reflect.DeepEqual(r.Day, d.Day) ||
					!reflect.DeepEqual(r.OriginalYear, d.OriginalYear) || !reflect.DeepEqual(r.OriginalMonth, d.OriginalMonth) || !reflect.DeepEqual(r.OriginalDay, d.OriginalDay) {
					t.Fatalf("lost lunar date or projection: %+v %+v", d, r)
				}
				var rows []models.ContactReminderScheduled
				if err := ts.db.Where("contact_reminder_id = ? AND triggered_at IS NULL", linked.ID).Find(&rows).Error; err != nil || len(rows) != 1 || pending.ID != 0 && !reflect.DeepEqual(pending, rows[0]) {
					t.Fatalf("schedule changed: %+v -> %+v %v", pending, rows, err)
				}
				pending = rows[0]
			}
			check("Festival", "Festival")
			edit := dto.UpdateImportantDateRequest{Label: "Celebration", CalendarType: "lunar", DatePrecision: tc.precision, Year: tc.wantYear, Month: &tc.month, Day: &tc.day, OriginalYear: tc.editYear, OriginalMonth: new(11), OriginalDay: new(26)}
			request(http.MethodPut, fmt.Sprintf("%s/dates/%d", path, created.ID), edit, &created)
			check("Celebration", "Celebration")
			var saved dto.ReminderResponse
			request(http.MethodPut, fmt.Sprintf("%s/reminders/%d", path, linked.ID), dto.UpdateReminderRequest{
				Label: "Plan", Type: linked.Type, CalendarType: "lunar", Year: edit.Year, Month: edit.Month, Day: edit.Day, OriginalYear: edit.OriginalYear, OriginalMonth: edit.OriginalMonth, OriginalDay: edit.OriginalDay,
			}, &saved)
			check("Celebration", "Plan")
		})
	}
}

func TestImportantDateInvalidLunarRollsBack(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "bounds@example.com")
	vault := ts.createTestVault(t, token, "Family")
	contact := ts.createTestContact(t, token, vault.ID, "Family")
	path := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID
	request := ts.calendarRequest(t, token)
	var date dto.ImportantDateResponse
	request(http.MethodPost, path+"/dates", dto.CreateImportantDateRequest{Label: "Birthday", CalendarType: "lunar", OriginalMonth: new(-6), OriginalDay: new(30), RemindMe: new(true)}, &date)
	if !date.RemindMe || !reflect.DeepEqual(date.OriginalDay, new(30)) || !reflect.DeepEqual(date.OriginalMonth, new(-6)) {
		t.Fatal(date)
	}
	type state struct {
		Profile   dto.ContactResponse
		Reminders []dto.ReminderResponse
		Starts    []models.ContactReminderStart
		Schedules []models.ContactReminderScheduled
	}
	read := func() state {
		t.Helper()
		var s state
		request(http.MethodGet, path, nil, &s.Profile)
		request(http.MethodGet, path+"/reminders", nil, &s.Reminders)
		if err := ts.db.Find(&s.Starts).Error; err != nil {
			t.Fatal(err)
		}
		if err := ts.db.Find(&s.Schedules).Error; err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := read()
	if len(before.Profile.ImportantDates) != 1 || len(before.Reminders) != 1 || len(before.Starts) != 1 || len(before.Schedules) != 1 {
		t.Fatalf("missing initial data: %+v", before)
	}
	reject := func(method, url string, body any) {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rec := ts.doRequest(method, url, string(data), token)
		want := http.StatusBadRequest
		resp := parseResponse(t, rec)
		if strings.HasPrefix(url, path+"/reminders") {
			want = http.StatusUnprocessableEntity
			if resp.Error == nil || resp.Error.Details["validation"] != services.ErrReminderInvalidDate.Error() {
				t.Fatalf("expected reminder date validation: %s", rec.Body)
			}
		}
		if rec.Code != want || resp.Success || resp.Error == nil {
			t.Errorf("%s %s: %d %s", method, url, rec.Code, rec.Body)
		}
		if after := read(); !reflect.DeepEqual(after, before) {
			t.Fatalf("invalid lunar date changed profile or reminder state: %+v", after)
		}
	}
	for _, source := range [][2]int{{6, 31}, {0, 1}, {13, 1}, {-13, 15}, {-6, 0}, {6, -1}} {
		// A valid Gregorian fallback must never conceal invalid source fields.
		edit := dto.UpdateImportantDateRequest{Label: "Changed", CalendarType: "lunar", Month: new(8), Day: new(22), OriginalMonth: &source[0], OriginalDay: &source[1]}
		reject(http.MethodPut, fmt.Sprintf("%s/dates/%d", path, date.ID), edit)
		reject(http.MethodPut, path, dto.UpdateContactRequest{FirstName: "Changed", ImportantDateChanges: &dto.ImportantDateChangesRequest{Update: []dto.UpdateImportantDateWithIDRequest{{ID: date.ID, ImportantDate: edit}}}})
		edit.OriginalYear = new(2025)
		reject(http.MethodPost, path+"/dates", dto.CreateImportantDateRequest(edit))
		reminder := dto.CreateReminderRequest{Label: "Plan", Type: "recurring_year", CalendarType: "lunar", Day: edit.Day, Month: edit.Month, OriginalDay: edit.OriginalDay, OriginalMonth: edit.OriginalMonth}
		reject(http.MethodPost, path+"/reminders", reminder)
		reminder.OriginalYear = edit.OriginalYear
		reject(http.MethodPut, fmt.Sprintf("%s/reminders/%d", path, before.Reminders[0].ID), reminder)
	}
}

func TestImportantDatePartialCalendarBounds(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "precision@example.com")
	vault := ts.createTestVault(t, token, "Family")
	contact := ts.createTestContact(t, token, vault.ID, "Family")
	path := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID
	request := ts.calendarRequest(t, token)
	var date dto.ImportantDateResponse
	request(http.MethodPost, path+"/dates", dto.CreateImportantDateRequest{Label: "Birthday", Month: new(2), Day: new(29), RemindMe: new(true)}, &date)
	type state struct {
		Contact   dto.ContactResponse
		Reminders []dto.ReminderResponse
		Schedules []models.ContactReminderScheduled
	}
	read := func() state {
		t.Helper()
		var s state
		request(http.MethodGet, path, nil, &s.Contact)
		request(http.MethodGet, path+"/reminders", nil, &s.Reminders)
		if err := ts.db.Find(&s.Schedules).Error; err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := read()
	if date.DatePrecision != "month_day" || len(before.Contact.ImportantDates) != 1 || len(before.Reminders) != 1 || len(before.Schedules) != 1 {
		t.Fatalf("missing linked leap day: %+v", before)
	}
	reject := func(method, url string, body any) {
		t.Helper()
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rec := ts.doRequest(method, url, string(payload), token)
		result := parseResponse(t, rec)
		if rec.Code != http.StatusBadRequest || result.Success || result.Error == nil {
			t.Errorf("%s %s %s: status %d, want 400", method, url, payload, rec.Code)
		}
	}
	for _, invalid := range []dto.UpdateImportantDateRequest{
		{DatePrecision: "month", Year: new(2025), Month: new(13)},
		{Year: new(2025), Month: new(0)},
		{Year: new(-1), Month: new(4)},
		{DatePrecision: "year", Year: new(0)},
		{Year: new(10000)},
	} {
		invalid.Label = "Changed"
		reject(http.MethodPost, path+"/dates", dto.CreateImportantDateRequest(invalid))
		reject(http.MethodPut, fmt.Sprintf("%s/dates/%d", path, date.ID), invalid)
		reject(http.MethodPut, path, dto.UpdateContactRequest{FirstName: "Changed", ImportantDateChanges: &dto.ImportantDateChangesRequest{Update: []dto.UpdateImportantDateWithIDRequest{{ID: date.ID, ImportantDate: invalid}}}})
	}
	if after := read(); !reflect.DeepEqual(before, after) {
		t.Fatal("rejected dates changed the contact, linked reminder or schedule")
	}
	for _, valid := range []dto.CreateImportantDateRequest{
		{Label: "Lower", Year: new(1), Month: new(1), DatePrecision: "month"},
		{Label: "Upper", Year: new(9999), Month: new(12), DatePrecision: "month"},
		{Label: "Year", Year: new(1), DatePrecision: "year"},
	} {
		var got dto.ImportantDateResponse
		request(http.MethodPost, path+"/dates", valid, &got)
		if !reflect.DeepEqual(got.Year, valid.Year) || !reflect.DeepEqual(got.Month, valid.Month) || got.Day != nil || got.DatePrecision != valid.DatePrecision {
			t.Errorf("partial date changed: %+v", got)
		}
	}
}

func TestContactFirstMetCalendarBounds(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "first-calendar@example.com")
	vault := ts.createTestVault(t, token, "Family")
	contact := ts.createTestContact(t, token, vault.ID, "Family")
	path := "/api/vaults/" + vault.ID + "/contacts"
	for _, body := range []string{
		`{"first_name":"Changed","first_met_date_precision":"year","first_met_year":0}`,
		`{"first_name":"Changed","first_met_date_precision":"month","first_met_year":10000,"first_met_month":12}`,
		`{"first_name":"Changed","first_met_date_precision":"full","first_met_year":-1,"first_met_month":1,"first_met_day":1}`,
		`{"first_name":"Changed","first_met_at":"0000-01-01T00:00:00Z"}`,
	} {
		for method, url := range map[string]string{http.MethodPost: path, http.MethodPut: path + "/" + contact.ID} {
			rec := ts.doRequest(method, url, body, token)
			if rec.Code != http.StatusUnprocessableEntity || parseResponse(t, rec).Success {
				t.Errorf("%s %s: got %d, want 422", method, body, rec.Code)
			}
		}
	}
}

func TestContactFirstMetLegacyRoundTrip(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "historical-meeting@example.com")
	vault := ts.createTestVault(t, token, "Family")
	for _, year := range []int{0, 10000} {
		for _, precision := range []string{"year", "month"} {
			t.Run(fmt.Sprintf("%s/%d", precision, year), func(t *testing.T) {
				request := ts.calendarRequest(t, token)
				contact := ts.createTestContact(t, token, vault.ID, "Original")
				path := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID
				var month *int
				if precision == "month" {
					month = new(12)
				}
				// Older versions accepted years outside the current calendar range.
				if err := ts.db.Model(&models.Contact{}).Where("id = ?", contact.ID).Updates(map[string]any{
					"first_met_date_precision": precision, "first_met_year": year, "first_met_month": month,
				}).Error; err != nil {
					t.Fatal(err)
				}
				read := func(name, wantPrecision string, wantYear, wantMonth *int) dto.ContactResponse {
					t.Helper()
					var got dto.ContactResponse
					request(http.MethodGet, path, nil, &got)
					if got.FirstName != name || got.FirstMetDatePrecision != wantPrecision ||
						!reflect.DeepEqual(got.FirstMetYear, wantYear) || !reflect.DeepEqual(got.FirstMetMonth, wantMonth) ||
						got.FirstMetDay != nil || got.FirstMetAt != nil {
						t.Fatalf("unexpected contact after read: %+v", got)
					}
					return got
				}
				old := read("Original", precision, &year, month)
				form := dto.UpdateContactRequest{FirstName: "Renamed", FirstMetDatePrecision: &old.FirstMetDatePrecision,
					FirstMetYear: old.FirstMetYear, FirstMetMonth: old.FirstMetMonth}
				var updated dto.ContactResponse
				request(http.MethodPut, path, form, &updated)
				read("Renamed", precision, &year, month)

				for _, field := range []string{"year", "month", "precision"} {
					invalid := form
					invalid.FirstName = "Rejected"
					switch field {
					case "year":
						invalid.FirstMetYear = new(10000 - year)
					case "month":
						invalid.FirstMetMonth = new(11)
					case "precision":
						invalid.FirstMetDatePrecision = new("")
					}
					body, err := json.Marshal(invalid)
					if err != nil {
						t.Fatal(err)
					}
					if rec := ts.doRequest(http.MethodPut, path, string(body), token); rec.Code != http.StatusUnprocessableEntity {
						t.Fatalf("changed %s: got %d, want 422", field, rec.Code)
					}
					read("Renamed", precision, &year, month)
				}
				if precision == "year" {
					form.FirstMetYear = new(2024)
					request(http.MethodPut, path, form, &updated)
					read("Renamed", precision, new(2024), nil)
				}
				request(http.MethodPut, path, dto.UpdateContactRequest{FirstName: "Cleared"}, &updated)
				read("Cleared", "", nil, nil)
			})
		}
	}
}

func TestContactMoveCalendarConflict(t *testing.T) {
	ts := setupTestServer(t)
	dav.SetupDAVRoutes(ts.e, ts.db, t.TempDir())
	const email = "calendar-move@example.com"
	token, auth := ts.registerTestUser(t, email)
	source := ts.createTestVault(t, token, "Source")
	target := ts.createTestVault(t, token, "Destination")
	first := ts.createTestContact(t, token, source.ID, "Traveler")
	second := ts.createTestContact(t, token, source.ID, "Friend")
	date, err := services.NewImportantDateService(ts.db).Create(first.ID, source.ID, dto.CreateImportantDateRequest{
		Label: "Birthday", Month: new(8), Day: new(15), DatePrecision: "month_day", RemindMe: new(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	uid := fmt.Sprintf("bonds-important-date-%d", date.ID)
	task := models.ContactTask{VaultID: target.ID, Label: "Plan visit", UUID: &uid}
	if err := ts.db.Create(&task).Error; err != nil {
		t.Fatal(err)
	}

	// A name-only change invalidates the event even without touching the date.
	// Exercise the same DELETE adapter and authentication as the mounted route.
	request := func(method, tag string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, "/dav/calendars/"+auth.User.ID+"/"+source.ID+"/"+uid+".ics", nil)
		req.SetBasicAuth(email, "password123")
		if tag != "" {
			req.Header.Set("If-Match", tag)
		}
		rec := httptest.NewRecorder()
		ts.e.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s: want %d got %d", method, want, rec.Code)
		}
		return rec.Header().Get("ETag")
	}
	old := request("GET", "", 200)
	if err := ts.db.Model(&models.Contact{}).Where("id = ?", first.ID).Update("first_name", "Renamed").Error; err != nil {
		t.Fatal(err)
	}
	current := request("GET", "", 200)
	if old == "" || current == "" || current == old {
		t.Fatal("rename must change the public version")
	}
	request("DELETE", old, 412)

	type birthday struct {
		Date     models.ContactImportantDate
		Reminder models.ContactReminder
		Start    models.ContactReminderStart
		Schedule models.ContactReminderScheduled
	}
	read := func() birthday {
		t.Helper()
		var saved birthday
		for _, row := range []any{&saved.Date, &saved.Reminder, &saved.Start, &saved.Schedule} {
			if err := ts.db.First(row).Error; err != nil {
				t.Fatal(err)
			}
		}
		if saved.Date.ID != date.ID || saved.Reminder.ImportantDateID == nil || *saved.Reminder.ImportantDateID != date.ID ||
			saved.Schedule.ContactReminderID != saved.Reminder.ID || saved.Start.ContactReminderID != saved.Reminder.ID || saved.Schedule.TriggeredAt != nil {
			t.Fatal("birthday must retain its pending reminder and start")
		}
		return saved
	}
	before := read()
	base := "/api/vaults/" + source.ID + "/contacts/"
	for path, body := range map[string]string{
		base + first.ID + "/move": fmt.Sprintf(`{"target_vault_id":%q}`, target.ID),
		base + "move":             fmt.Sprintf(`{"contact_ids":[%q,%q],"target_vault_id":%q}`, second.ID, first.ID, target.ID),
	} {
		rec := ts.doRequest(http.MethodPost, path, body, token)
		if rec.Code != http.StatusConflict {
			t.Fatalf("move %s: got %d %s", path, rec.Code, rec.Body.String())
		}
		assertHandlerContactVault(t, ts, first.ID, source.ID)
		assertHandlerContactVault(t, ts, second.ID, source.ID)
		if !reflect.DeepEqual(before, read()) || request("GET", "", 200) != current {
			t.Fatal("rejected move changed source birthday or reminder")
		}
	}
	request("DELETE", current, 204)
	request("GET", "", 404)
	if err := ts.db.First(&models.ContactTask{}, "id = ? AND vault_id = ?", task.ID, target.ID).Error; err != nil {
		t.Fatal(err)
	}
}

func TestImportantDateReminderUpgrade(t *testing.T) {
	ts := setupTestServer(t)
	dav.SetupDAVRoutes(ts.e, ts.db, t.TempDir())
	const email = "reminder-upgrade@example.com"
	token, auth := ts.registerTestUser(t, email)
	vault := ts.createTestVault(t, token, "Family")
	contact := ts.createTestContact(t, token, vault.ID, "Calendar")
	root := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID + "/dates"
	request := ts.calendarRequest(t, token)
	db := ts.db
	var disabled, active dto.ImportantDateResponse
	edit := dto.UpdateImportantDateRequest{Label: "Birthday", Month: new(8), Day: new(15), DatePrecision: "month_day", RemindMe: new(true)}
	request("POST", root, edit, &disabled)
	edit.Label = "Anniversary"
	request("POST", root, edit, &active)
	var removed, retained models.ContactReminder
	for id, link := range map[uint]*models.ContactReminder{disabled.ID: &removed, active.ID: &retained} {
		if err := db.First(link, "important_date_id = ?", id).Error; err != nil {
			t.Fatal(err)
		}
	}
	var prior models.ContactReminderScheduled
	if err := db.First(&prior, "contact_reminder_id = ?", removed.ID).Error; err != nil {
		t.Fatal(err)
	}
	history := models.UserNotificationSent{UserNotificationChannelID: prior.UserNotificationChannelID, SubjectLine: "Past birthday", SentAt: time.Now()}
	independent := models.ContactReminder{ContactID: contact.ID, Type: "one_time", Label: "Call"}
	if err := db.Create(&history).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&independent).Error; err != nil {
		t.Fatal(err)
	}
	if err := services.NewReminderService(db).Delete(removed.ID, contact.ID, vault.ID); err != nil {
		t.Fatal(err)
	}
	// Reproduce the legacy deletion and an unrelated missing schedule. Only the
	// latter should acquire a pending notification when the server starts.
	if err := db.Model(&models.ContactImportantDate{}).Where("id = ?", disabled.ID).UpdateColumn("remind_me", true).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("contact_reminder_id = ?", retained.ID).Delete(&models.ContactReminderScheduled{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("name = ?", "calendar_publication_and_reminders").Delete(&models.DataMigration{}).Error; err != nil {
		t.Fatal(err)
	}
	check := func(label string, on bool) {
		t.Helper()
		var dates []dto.ImportantDateResponse
		request("GET", root, nil, &dates)
		byID := map[uint]dto.ImportantDateResponse{}
		for _, d := range dates {
			byID[d.ID] = d
		}
		if len(dates) != 2 || byID[disabled.ID].Label != label || byID[disabled.ID].RemindMe != on || !byID[active.ID].RemindMe {
			t.Fatalf("date switches: %+v", dates)
		}
		var links []models.ContactReminder
		var pending []models.ContactReminderScheduled
		if err := db.Order("id").Find(&links).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Find(&pending).Error; err != nil {
			t.Fatal(err)
		}
		expected := 1
		if on {
			expected++
		}
		if len(links) != expected+1 || len(pending) != expected || links[0].ID != retained.ID || links[1].ID != independent.ID || links[1].ImportantDateID != nil || links[1].Label != "Call" {
			t.Fatalf("links: %+v, pending: %+v", links, pending)
		}
		counts := map[uint]int{}
		for _, p := range pending {
			if p.TriggeredAt == nil {
				counts[p.ContactReminderID]++
			}
		}
		if counts[retained.ID] != 1 || (on && (links[2].ImportantDateID == nil || *links[2].ImportantDateID != disabled.ID || counts[links[2].ID] != 1)) {
			t.Fatal("lost or duplicated pending reminder")
		}
		var saved models.UserNotificationSent
		if err := db.First(&saved, history.ID).Error; err != nil || saved.SubjectLine != history.SubjectLine {
			t.Fatal("lost history")
		}
	}
	for range 2 {
		if err := database.AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
		services.BackfillImportantDateReminderSchedules(db)
		check("Birthday", false)
	}
	edit.Label, edit.RemindMe = "Celebration", nil
	path := fmt.Sprintf("%s/%d", root, disabled.ID)
	var updated dto.ImportantDateResponse
	request("PUT", path, edit, &updated)
	check("Celebration", false)
	calendarPath := fmt.Sprintf("/dav/calendars/%s/%s/bonds-important-date-%d.ics", auth.User.ID, vault.ID, disabled.ID)
	get := httptest.NewRequest("GET", calendarPath, nil)
	get.SetBasicAuth(email, "password123")
	event := httptest.NewRecorder()
	ts.e.ServeHTTP(event, get)
	if event.Code != 200 || event.Header().Get("ETag") == "" {
		t.Fatal("missing event for conditional edit")
	}
	put := httptest.NewRequest("PUT", calendarPath, strings.NewReader(strings.Replace(event.Body.String(), "Celebration", "Party", 1)))
	put.SetBasicAuth(email, "password123")
	put.Header.Set("Content-Type", "text/calendar")
	put.Header.Set("If-Match", event.Header().Get("ETag"))
	rec := httptest.NewRecorder()
	ts.e.ServeHTTP(rec, put)
	if rec.Code != 201 {
		t.Fatalf("calendar rename: %d %s", rec.Code, rec.Body)
	}
	check("Party", false)
	edit.Label, edit.RemindMe = "Party", new(true)
	request("PUT", path, edit, &updated)
	check("Party", true)
}

func TestPartialProfileCalendar(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "maple@example.com")
	vault := ts.createTestVault(t, token, "Garden")
	contact := ts.createTestContact(t, token, vault.ID, "Maple")
	path := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID
	request := ts.calendarRequest(t, token)
	var date dto.ImportantDateResponse
	request(http.MethodPost, path+"/dates", dto.CreateImportantDateRequest{
		Label: "Birthday", Month: new(1), Day: new(1), RemindMe: new(true),
	}, &date)

	// An empty mask edits only the named dates. Omitting the mask
	// altogether still requests a full profile replacement.
	met := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	for _, body := range []map[string]any{
		{"changed_fields": []string{"first_met_at"}, "first_met_at": met},
		{"changed_fields": []string{}, "important_date_changes": dto.ImportantDateChangesRequest{
			Update: []dto.UpdateImportantDateWithIDRequest{{
				ID: date.ID, ImportantDate: dto.UpdateImportantDateRequest{Label: "Birthday", Month: new(1), Day: new(2), RemindMe: new(true)},
			}},
		}},
	} {
		var saved dto.ContactResponse
		request(http.MethodPut, path, body, &saved)
		if saved.FirstName != "Maple" || saved.FirstMetAt == nil || !saved.FirstMetAt.Equal(met) {
			t.Fatalf("lost profile after partial save: %+v", saved)
		}
	}
	for _, body := range []string{`{"changed_fields":["first_name","nickname"],"first_name":"","nickname":""}`, `{}`} {
		if rec := ts.doRequest(http.MethodPut, path, body, token); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("missing name: %d %s", rec.Code, rec.Body)
		}
	}
	var dates []dto.ImportantDateResponse
	request(http.MethodGet, path+"/dates", nil, &dates)
	if len(dates) != 1 || dates[0].ID != date.ID || dates[0].Day == nil || *dates[0].Day != 2 {
		t.Fatalf("unexpected calendar after rejected saves: %+v", dates)
	}
}

// A profile retry must be able to edit one of two identical additions without
// inferring ownership from the sorted dates in the contact detail.
func TestProfileImportantDateReceiptsAndSchedules(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "garden@example.com")
	vault := ts.createTestVault(t, token, "Garden")
	contact := ts.createTestContact(t, token, vault.ID, "Iris")
	path := "/api/vaults/" + vault.ID + "/contacts/" + contact.ID
	request := ts.calendarRequest(t, token)
	date := dto.CreateImportantDateRequest{
		Label: "Garden Day", DatePrecision: "full", CalendarType: "gregorian",
		Year: new(1992), Month: new(4), Day: new(9), RemindMe: new(true),
	}
	save := func(changes dto.ImportantDateChangesRequest) []uint {
		t.Helper()
		var response struct {
			dto.ContactResponse
			CreatedIDs []uint `json:"created_important_date_ids"`
		}
		request(http.MethodPut, path, dto.UpdateContactRequest{FirstName: "Iris", ImportantDateChanges: &changes}, &response)
		if response.ID != contact.ID || len(response.CreatedIDs) != len(changes.Create) {
			t.Fatalf("unexpected profile or creation receipt: %+v", response)
		}
		return response.CreatedIDs
	}
	invalid := date
	invalid.Label = ""
	body, err := json.Marshal(dto.UpdateContactRequest{FirstName: "Iris", ImportantDateChanges: &dto.ImportantDateChangesRequest{
		Create: []dto.CreateImportantDateRequest{date, invalid},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if rec := ts.doRequest(http.MethodPut, path, string(body), token); rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "created_important_date_ids") {
		t.Fatalf("unexpected failed batch response: %d %s", rec.Code, rec.Body)
	}

	ids := save(dto.ImportantDateChangesRequest{Create: []dto.CreateImportantDateRequest{date, date}})
	if ids[0] == 0 || ids[1] <= ids[0] {
		t.Fatalf("expected distinct IDs in insertion order: %v", ids)
	}
	check := func(days ...int) []models.ContactReminderScheduled {
		t.Helper()
		var dates []dto.ImportantDateResponse
		request(http.MethodGet, path+"/dates", nil, &dates)
		var reminders []models.ContactReminder
		if err := ts.db.Where("contact_id = ?", contact.ID).Order("important_date_id").Find(&reminders).Error; err != nil {
			t.Fatal(err)
		}
		var scheduled []models.ContactReminderScheduled
		if err := ts.db.Where("triggered_at IS NULL").Order("contact_reminder_id").Find(&scheduled).Error; err != nil {
			t.Fatal(err)
		}
		if len(dates) != len(days) || len(reminders) != len(days) || len(scheduled) != len(days) {
			t.Fatalf("expected one date, reminder and pending delivery per day %v: %+v %+v %+v", days, dates, reminders, scheduled)
		}
		for i, day := range days {
			r, s := reminders[i], scheduled[i]
			if r.ImportantDateID == nil || *r.ImportantDateID != ids[i] || r.Day == nil || *r.Day != day ||
				s.ContactReminderID != r.ID || s.StartDate == nil || !strings.HasSuffix(*s.StartDate, fmt.Sprintf("-04-%02d", day)) {
				t.Fatalf("expected date %d on April %d: %+v %+v", ids[i], day, r, s)
			}
		}
		return scheduled
	}
	first := check(9, 9)
	save(dto.ImportantDateChangesRequest{})
	if retry := check(9, 9); !reflect.DeepEqual(first, retry) {
		t.Fatalf("unchanged retry replaced pending deliveries: %+v -> %+v", first, retry)
	}
	edit := dto.UpdateImportantDateRequest(date)
	edit.Day = new(10)
	save(dto.ImportantDateChangesRequest{
		Update: []dto.UpdateImportantDateWithIDRequest{{ID: ids[0], ImportantDate: edit}}, Delete: ids[1:],
	})
	check(10)
	edit.Day = new(9)
	save(dto.ImportantDateChangesRequest{Update: []dto.UpdateImportantDateWithIDRequest{{ID: ids[0], ImportantDate: edit}}})
	check(9)
	save(dto.ImportantDateChangesRequest{Delete: ids[:1]})
	save(dto.ImportantDateChangesRequest{})
	check()
}

// A profile error leaves the editor's original IDs in use. Retrying the same
// request must be safe even when the last detail query failed after all writes.
func TestProfileDateResponseRollback(t *testing.T) {
	ts := setupTestServer(t)
	token, account := ts.registerTestUser(t, "orchard@example.com")
	vault := ts.createTestVault(t, token, "Orchard")
	base := "/api/vaults/" + vault.ID
	request := ts.calendarRequest(t, token)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var writes atomic.Int64
	var lastBirthday atomic.Value
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		card, err := vcard.NewDecoder(r.Body).Decode()
		if err != nil || r.Method != http.MethodPut || r.URL.Path != "/people/"+card.Value("UID")+".vcf" {
			t.Errorf("unexpected publication %s %s: %v", r.Method, r.URL.Path, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		lastBirthday.Store(card.Value("BDAY"))
		w.Header().Set("ETag", fmt.Sprintf("%q", fmt.Sprintf("edition-%d", writes.Add(1))))
		w.WriteHeader(http.StatusCreated)
	}))
	defer remote.Close()
	book, err := services.NewDavClientService(ts.db, ts.cfg.JWT.Secret).Create(vault.ID, account.User.ID, dto.CreateDavSubscriptionRequest{
		URI: remote.URL + "/", AddressBookPath: "/people/", Username: "reader", Password: "synthetic", SyncWay: services.SyncWayPush,
	})
	check(err)
	interrupt := testutil.InterruptDavPublisher(t, ts.db)
	var fail atomic.Bool
	check(ts.db.Callback().Query().After("gorm:query").Register("test:fail_profile_dates", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*[]models.ContactImportantDate); ok && strings.Contains(tx.Statement.SQL.String(), "created_at DESC, id DESC") && fail.Swap(false) {
			tx.AddError(errors.New("profile dates unavailable"))
		}
	}))
	type profileState struct {
		contacts  []models.Contact
		dates     []models.ContactImportantDate
		reminders []models.ContactReminder
		pending   []models.ContactReminderScheduled
		feed      []models.ContactFeedItem
		books     []models.ContactSubscriptionState
	}
	read := func() profileState {
		t.Helper()
		var s profileState
		for _, rows := range []any{&s.contacts, &s.dates, &s.reminders, &s.feed, &s.books} {
			check(ts.db.Order("id").Find(rows).Error)
		}
		check(ts.db.Where("triggered_at IS NULL").Order("id").Find(&s.pending).Error)
		return s
	}
	var commits int64
	path := base + "/contacts"
	save := func(method string, body any, day int) dto.UpdateContactResponse {
		t.Helper()
		before := read()
		data, err := json.Marshal(body)
		check(err)
		fail.Store(true)
		rec := ts.doRequest(method, path, string(data), token)
		if fail.Load() || rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "created_important_date_ids") {
			t.Fatalf("expected failed detail read, got %d %s", rec.Code, rec.Body)
		}
		if !reflect.DeepEqual(before, read()) || writes.Load() != commits {
			t.Fatalf("failed %s changed profile, feed, reminder or publication state", method)
		}
		wait := interrupt()
		var response dto.UpdateContactResponse
		request(method, path, body, &response)
		wait()
		commits++
		for range 2 {
			var result dto.TriggerSyncResponse
			request(http.MethodPost, base+"/dav/subscriptions/"+book.ID+"/sync", nil, &result)
			if result.Errors != 0 {
				t.Fatalf("sync failed: %+v", result)
			}
		}
		var detail dto.ContactResponse
		request(http.MethodGet, base+"/contacts/"+response.ID, nil, &detail)
		s := read()
		if len(s.contacts) != 1 || s.contacts[0].ID != response.ID || len(s.feed) != int(commits) || len(s.books) != 1 ||
			s.books[0].ContactID != response.ID || s.books[0].PushRequested || s.books[0].PushLeaseUntil != nil || writes.Load() != commits {
			t.Fatalf("expected one profile and one event and publication per commit: commits=%d writes=%d feed=%d books=%+v", commits, writes.Load(), len(s.feed), s.books)
		}
		if !reflect.DeepEqual(detail.ImportantDates, response.ImportantDates) || len(detail.ImportantDates) != len(s.dates) {
			t.Fatal("profile receipt disagrees with reload")
		}
		if day == 0 {
			if len(s.dates)+len(s.reminders)+len(s.pending) != 0 || lastBirthday.Load() != "" {
				t.Fatal("deleted birthday still present")
			}
		} else if len(s.dates) != 1 || len(s.reminders) != 1 || len(s.pending) != 1 ||
			s.dates[0].ID != detail.ImportantDates[0].ID || *detail.ImportantDates[0].Day != day ||
			*s.reminders[0].ImportantDateID != s.dates[0].ID || *s.reminders[0].Day != day ||
			s.pending[0].ContactReminderID != s.reminders[0].ID || !strings.HasSuffix(*s.pending[0].StartDate, fmt.Sprintf("-04-%02d", day)) ||
			lastBirthday.Load() != fmt.Sprintf("1992-04-%02d", day) {
			t.Fatalf("profile, scheduled or published birthday differs from April %d", day)
		}
		return response
	}
	var birth models.ContactImportantDateType
	check(ts.db.First(&birth, "vault_id = ? AND internal_type = ?", vault.ID, "birthdate").Error)
	date := dto.CreateImportantDateRequest{Label: "Birthday", ContactImportantDateTypeID: &birth.ID, DatePrecision: "full",
		CalendarType: "gregorian", Year: new(1992), Month: new(4), Day: new(9), RemindMe: new(true)}
	created := save(http.MethodPost, dto.CreateContactRequest{FirstName: "Pear", ImportantDates: []dto.CreateImportantDateRequest{date}}, 9)
	path += "/" + created.ID
	update := func(changes dto.ImportantDateChangesRequest, day int) dto.UpdateContactResponse {
		t.Helper()
		return save(http.MethodPut, dto.UpdateContactRequest{FirstName: "Pear", ImportantDateChanges: &changes}, day)
	}
	id := created.ImportantDates[0].ID
	for _, day := range []int{10, 9} {
		edit := dto.UpdateImportantDateRequest(date)
		edit.Day = &day
		saved := update(dto.ImportantDateChangesRequest{Update: []dto.UpdateImportantDateWithIDRequest{{ID: id, ImportantDate: edit}}}, day)
		if saved.ImportantDates[0].ID != id {
			t.Fatal("edit replaced the birthday")
		}
	}
	update(dto.ImportantDateChangesRequest{Delete: []uint{id}}, 0)
	added := update(dto.ImportantDateChangesRequest{Create: []dto.CreateImportantDateRequest{date}}, 9)
	if !reflect.DeepEqual(added.CreatedImportantDateIDs, []uint{added.ImportantDates[0].ID}) {
		t.Fatal("missing creation receipt")
	}
}
