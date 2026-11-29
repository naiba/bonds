package handlers_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/naiba/bonds/internal/models"
)

func TestViewerSavesOwnCardDAVSyncWithoutAffectingOthers(t *testing.T) {
	ts := setupTestServer(t)
	ownerToken, owner := ts.registerTestUser(t, "carddav-sync-owner@example.com")
	vault := ts.createTestVault(t, ownerToken, "Shared family book")
	viewer := createSecondUser(t, ts, owner.User.AccountID, "carddav-sync-viewer@example.com", false)
	addUserToVault(t, ts, viewer.ID, vault.ID, models.PermissionViewer)
	viewerToken := generateJWT(viewer.ID, viewer.AccountID, viewer.Email, false, false)

	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/settings/labels", `{"name":"Phone Sync"}`, ownerToken)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create label: %d %s", rec.Code, rec.Body.String())
	}
	var label struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &label); err != nil {
		t.Fatal(err)
	}

	path := "/api/vaults/" + vault.ID + "/carddav-sync"
	rec = ts.doRequest(http.MethodGet, path, "", viewerToken)
	var config struct {
		Match      string                        `json:"match"`
		Conditions []models.CardDAVSyncCondition `json:"conditions"`
		SyncFields []string                      `json:"sync_fields"`
		Labels     []struct {
			ID   uint   `json:"id"`
			Name string `json:"name"`
		} `json:"labels"`
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("viewer GET: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &config); err != nil {
		t.Fatal(err)
	}
	if config.Match != "all" || len(config.Conditions) != 0 || len(config.SyncFields) != 0 || len(config.Labels) != 1 || config.Labels[0].Name != "Phone Sync" {
		t.Fatalf("unexpected default config: %+v", config)
	}

	body := fmt.Sprintf(`{"match":"all","conditions":[{"type":"has_label","label_id":%d},{"type":"field_filled","field":"phone"}],"sync_fields":["phone"]}`, label.ID)
	rec = ts.doRequest(http.MethodPut, path, body, viewerToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("viewer PUT: %d %s", rec.Code, rec.Body.String())
	}
	viewerMembership := getHandlerUserVault(t, ts, viewer.ID, vault.ID)
	if viewerMembership.CardDAVSync == nil || viewerMembership.CardDAVSync.Match != "all" || len(viewerMembership.CardDAVSync.Conditions) != 2 ||
		*viewerMembership.CardDAVSync.Conditions[0].LabelID != label.ID || viewerMembership.CardDAVSync.Conditions[1].Field != "phone" ||
		viewerMembership.Permission != models.PermissionViewer {
		t.Fatalf("viewer config not stored: %+v", viewerMembership)
	}
	if ownerMembership := getHandlerUserVault(t, ts, owner.User.ID, vault.ID); ownerMembership.CardDAVSync != nil {
		t.Fatalf("viewer changed the owner's config: %+v", ownerMembership.CardDAVSync)
	}
	rec = ts.doRequest(http.MethodGet, path, "", ownerToken)
	if err := json.Unmarshal(parseResponse(t, rec).Data, &config); err != nil {
		t.Fatal(err)
	}
	if len(config.Conditions) != 0 || len(config.SyncFields) != 0 {
		t.Fatalf("owner sees the viewer's config: %+v", config)
	}

	rec = ts.doRequest(http.MethodPut, path, `{"sync_fields":["password"]}`, viewerToken)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid field: %d %s", rec.Code, rec.Body.String())
	}
	if after := getHandlerUserVault(t, ts, viewer.ID, vault.ID); after.CardDAVSync == nil || after.CardDAVSync.SyncFields[0] != "phone" {
		t.Fatalf("rejected update changed config: %+v", after.CardDAVSync)
	}

	outsiderToken, _ := ts.registerTestUser(t, "carddav-sync-outsider@example.com")
	rec = ts.doRequest(http.MethodPut, path, `{"sync_fields":["phone"]}`, outsiderToken)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-member PUT: %d %s", rec.Code, rec.Body.String())
	}
}

func TestBulkLabelContacts(t *testing.T) {
	ts := setupTestServer(t)
	ownerToken, owner := ts.registerTestUser(t, "bulk-label-owner@example.com")
	vault := ts.createTestVault(t, ownerToken, "Bulk label vault")
	otherVault := ts.createTestVault(t, ownerToken, "Other vault")
	first := ts.createTestContact(t, ownerToken, vault.ID, "First")
	second := ts.createTestContact(t, ownerToken, vault.ID, "Second")
	foreign := ts.createTestContact(t, ownerToken, otherVault.ID, "Foreign")
	rec := ts.doRequest(http.MethodPost, "/api/vaults/"+vault.ID+"/settings/labels", `{"name":"Phone Sync"}`, ownerToken)
	var label struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &label); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/api/vaults/%s/contacts/labels/%d", vault.ID, label.ID)
	countLabeled := func() int64 {
		t.Helper()
		var count int64
		if err := ts.db.Model(&models.ContactLabel{}).Where("label_id = ?", label.ID).Count(&count).Error; err != nil {
			t.Fatal(err)
		}
		return count
	}

	viewer := createSecondUser(t, ts, owner.User.AccountID, "bulk-label-viewer@example.com", false)
	addUserToVault(t, ts, viewer.ID, vault.ID, models.PermissionViewer)
	viewerToken := generateJWT(viewer.ID, viewer.AccountID, viewer.Email, false, false)
	rec = ts.doRequest(http.MethodPost, path, fmt.Sprintf(`{"contact_ids":["%s"]}`, first.ID), viewerToken)
	if rec.Code != http.StatusForbidden || countLabeled() != 0 {
		t.Fatalf("viewer bulk label: %d %s", rec.Code, rec.Body.String())
	}

	// A contact from another vault rejects the whole batch.
	rec = ts.doRequest(http.MethodPost, path, fmt.Sprintf(`{"contact_ids":["%s","%s"]}`, first.ID, foreign.ID), ownerToken)
	if rec.Code != http.StatusNotFound || countLabeled() != 0 {
		t.Fatalf("foreign contact batch: %d %s, labeled=%d", rec.Code, rec.Body.String(), countLabeled())
	}

	rec = ts.doRequest(http.MethodPost, path, fmt.Sprintf(`{"contact_ids":["%s"]}`, first.ID), ownerToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("label first: %d %s", rec.Code, rec.Body.String())
	}
	rec = ts.doRequest(http.MethodPost, path, fmt.Sprintf(`{"contact_ids":["%s","%s","%s"]}`, first.ID, second.ID, second.ID), ownerToken)
	var result struct {
		LabeledCount int `json:"labeled_count"`
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("bulk label: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(parseResponse(t, rec).Data, &result); err != nil {
		t.Fatal(err)
	}
	if result.LabeledCount != 1 || countLabeled() != 2 {
		t.Fatalf("already-labelled contact relabelled: count=%d stored=%d", result.LabeledCount, countLabeled())
	}

	otherPath := fmt.Sprintf("/api/vaults/%s/contacts/labels/%d", otherVault.ID, label.ID)
	rec = ts.doRequest(http.MethodPost, otherPath, fmt.Sprintf(`{"contact_ids":["%s"]}`, foreign.ID), ownerToken)
	if rec.Code != http.StatusNotFound || countLabeled() != 2 {
		t.Fatalf("foreign-vault label: %d %s", rec.Code, rec.Body.String())
	}
}
