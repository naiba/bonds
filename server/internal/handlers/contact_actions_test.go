package handlers_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/naiba/bonds/internal/models"
)

type contactActionLinkData struct {
	ID    uint   `json:"id"`
	Label string `json:"label"`
	URL   string `json:"url"`
}

func emailContactInformationTypeID(t *testing.T, ts *testServer, accountID string) uint {
	t.Helper()
	var infoType models.ContactInformationType
	if err := ts.db.Where("account_id = ? AND type = ?", accountID, "email").First(&infoType).Error; err != nil {
		t.Fatalf("load email contact information type: %v", err)
	}
	return infoType.ID
}

func TestContactActions_AdminConfiguresAndViewerOpensExpandedLink(t *testing.T) {
	ts := setupTestServer(t)
	adminToken, adminAuth := ts.registerTestUser(t, "contact-actions-admin@example.com")
	vault := ts.createTestVault(t, adminToken, "Contact Actions Vault")
	contact := ts.createTestContact(t, adminToken, vault.ID, "Jane")

	emailTypeID := emailContactInformationTypeID(t, ts, adminAuth.User.AccountID)
	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/contactInformation",
		fmt.Sprintf(`{"type_id":%d,"data":"jane+work@example.com"}`, emailTypeID), adminToken)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create email: %d %s", rec.Code, rec.Body.String())
	}

	member := createSecondUser(t, ts, adminAuth.User.AccountID, "contact-actions-viewer@example.com", false)
	addUserToVault(t, ts, member.ID, vault.ID, models.PermissionViewer)
	memberToken := generateJWT(member.ID, member.AccountID, member.Email, false, false)

	rec = ts.doRequest(http.MethodPost, "/api/settings/personalize/contact-actions",
		`{"label":"Compose","url_template":"myapp://compose?to={email}&name={name}"}`, memberToken)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin create must be forbidden, got %d %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodPost, "/api/settings/personalize/contact-actions",
		`{"label":"Run script","url_template":"javascript:alert({name})"}`, adminToken)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("javascript template must be rejected, got %d %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodPost, "/api/settings/personalize/contact-actions",
		`{"label":"Compose","url_template":"myapp://compose?to={email}&name={name}"}`, adminToken)
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin create: %d %s", rec.Code, rec.Body.String())
	}

	var stored []models.ContactAction
	ts.db.Where("account_id = ?", adminAuth.User.AccountID).Find(&stored)
	if len(stored) != 1 || stored[0].URLTemplate != "myapp://compose?to={email}&name={name}" {
		t.Fatalf("expected only the valid action to be stored, got %+v", stored)
	}

	rec = ts.doRequest(http.MethodGet, "/api/settings/personalize/contact-actions", "", memberToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("member list: %d %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/actions", "", memberToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("viewer list links: %d %s", rec.Code, rec.Body.String())
	}
	var links []contactActionLinkData
	if err := json.Unmarshal(parseResponse(t, rec).Data, &links); err != nil {
		t.Fatalf("parse links: %v", err)
	}
	want := "myapp://compose?to=jane%2Bwork%40example.com&name=Jane%20Doe"
	if len(links) != 1 || links[0].Label != "Compose" || links[0].URL != want {
		t.Fatalf("expected expanded link %q, got %+v", want, links)
	}

	rec = ts.doRequest(http.MethodPut, fmt.Sprintf("/api/settings/personalize/contact-actions/%d", stored[0].ID),
		`{"label":"Compose","url_template":"data:text/html,{name}"}`, adminToken)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("update to data: must be rejected, got %d %s", rec.Code, rec.Body.String())
	}
	var unchanged models.ContactAction
	ts.db.First(&unchanged, stored[0].ID)
	if unchanged.URLTemplate != stored[0].URLTemplate {
		t.Fatalf("rejected update changed stored template to %q", unchanged.URLTemplate)
	}

	rec = ts.doRequest(http.MethodDelete, fmt.Sprintf("/api/settings/personalize/contact-actions/%d", stored[0].ID), "", memberToken)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin delete must be forbidden, got %d", rec.Code)
	}
	rec = ts.doRequest(http.MethodDelete, fmt.Sprintf("/api/settings/personalize/contact-actions/%d", stored[0].ID), "", adminToken)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("admin delete: %d %s", rec.Code, rec.Body.String())
	}
	var remaining int64
	ts.db.Model(&models.ContactAction{}).Where("account_id = ?", adminAuth.User.AccountID).Count(&remaining)
	if remaining != 0 {
		t.Fatalf("expected action deleted, %d remain", remaining)
	}
}

func TestContactActions_LinksAreScopedToAccountAndVault(t *testing.T) {
	ts := setupTestServer(t)
	ownerToken, _ := ts.registerTestUser(t, "contact-actions-owner@example.com")
	vault := ts.createTestVault(t, ownerToken, "Owner Vault")
	otherVault := ts.createTestVault(t, ownerToken, "Owner Other Vault")
	contact := ts.createTestContact(t, ownerToken, vault.ID, "Alice")

	outsiderToken, _ := ts.registerTestUser(t, "contact-actions-outsider@example.com")
	rec := ts.doRequest(http.MethodPost, "/api/settings/personalize/contact-actions",
		`{"label":"Outsider action","url_template":"https://example.com/?n={first_name}"}`, outsiderToken)
	if rec.Code != http.StatusCreated {
		t.Fatalf("outsider create: %d %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/actions", "", ownerToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner list links: %d %s", rec.Code, rec.Body.String())
	}
	var links []contactActionLinkData
	if err := json.Unmarshal(parseResponse(t, rec).Data, &links); err != nil {
		t.Fatalf("parse links: %v", err)
	}
	if len(links) != 0 {
		t.Fatalf("another account's actions leaked: %+v", links)
	}

	rec = ts.doRequest(http.MethodGet, "/api/vaults/"+vault.ID+"/contacts/"+contact.ID+"/actions", "", outsiderToken)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("outsider must not read contact links, got %d %s", rec.Code, rec.Body.String())
	}

	rec = ts.doRequest(http.MethodGet, "/api/vaults/"+otherVault.ID+"/contacts/"+contact.ID+"/actions", "", ownerToken)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("contact from another vault must be 404, got %d %s", rec.Code, rec.Body.String())
	}
}
