package handlers_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/naiba/bonds/internal/models"
)

type mcpToolOutcome struct {
	IsError           bool            `json:"isError"`
	StructuredContent json.RawMessage `json:"structuredContent"`
}

func callMCPTool(t *testing.T, ts *testServer, token, name string, args interface{}) mcpToolOutcome {
	t.Helper()
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal %s args: %v", name, err)
	}
	rec := ts.doRequest(http.MethodPost, "/mcp", mcpToolCall(1, name, string(encoded)), token)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: expected 200, got %d: %s", name, rec.Code, rec.Body.String())
	}
	resp := parseMCPResponse(t, rec.Body.String())
	if resp.Error != nil {
		t.Fatalf("%s: JSON-RPC error %+v", name, resp.Error)
	}
	var outcome mcpToolOutcome
	if err := json.Unmarshal(resp.Result, &outcome); err != nil {
		t.Fatalf("%s: parse result: %v", name, err)
	}
	return outcome
}

func mustMCPTool(t *testing.T, ts *testServer, token, name string, args interface{}, target interface{}) {
	t.Helper()
	outcome := callMCPTool(t, ts, token, name, args)
	if outcome.IsError {
		t.Fatalf("%s unexpectedly failed: %s", name, outcome.StructuredContent)
	}
	if target != nil {
		if err := json.Unmarshal(outcome.StructuredContent, target); err != nil {
			t.Fatalf("%s: decode structured content: %v\n%s", name, err, outcome.StructuredContent)
		}
	}
}

func countVaultContacts(t *testing.T, ts *testServer, vaultID string) int64 {
	t.Helper()
	var count int64
	if err := ts.db.Model(&models.Contact{}).Where("vault_id = ?", vaultID).Count(&count).Error; err != nil {
		t.Fatalf("count contacts: %v", err)
	}
	return count
}

func TestMCPInitializeReturnsServerInstructions(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "mcp-instructions@example.com")
	rec := ts.doRequest(http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"initialize"}`, token)
	resp := parseMCPResponse(t, rec.Body.String())
	var result struct {
		Instructions string `json:"instructions"`
	}
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("parse initialize: %v", err)
	}
	for _, want := range []string{"find_contact", "add_note", "set_birthday", "merge_contacts", "confirm=true"} {
		if !strings.Contains(result.Instructions, want) {
			t.Fatalf("instructions must mention %q, got %q", want, result.Instructions)
		}
	}
}

func TestMCPTaskToolsCoverPersonalCRMWorkflow(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "mcp-task-tools@example.com")
	vault := ts.createTestVault(t, token, "Task Tools Vault")
	bystander := ts.createTestContact(t, token, vault.ID, "Bystander")

	var created struct {
		ID string `json:"id"`
	}
	mustMCPTool(t, ts, token, "create_contact", map[string]interface{}{"vault_id": vault.ID, "first_name": "Alice", "last_name": "Example"}, &created)
	if created.ID == "" {
		t.Fatal("create_contact must return the new contact id")
	}

	// Duplicate creation is rejected with the existing candidate and writes nothing.
	before := countVaultContacts(t, ts, vault.ID)
	dup := callMCPTool(t, ts, token, "create_contact", map[string]interface{}{"vault_id": vault.ID, "first_name": "alice", "last_name": "EXAMPLE"})
	if !dup.IsError || !strings.Contains(string(dup.StructuredContent), created.ID) {
		t.Fatalf("duplicate create must fail and list the existing contact, got %s", dup.StructuredContent)
	}
	if after := countVaultContacts(t, ts, vault.ID); after != before {
		t.Fatalf("rejected duplicate must not create a contact: %d -> %d", before, after)
	}

	var forced struct {
		ID string `json:"id"`
	}
	mustMCPTool(t, ts, token, "create_contact", map[string]interface{}{"vault_id": vault.ID, "first_name": "Alice", "last_name": "Example", "allow_duplicate": true}, &forced)
	if forced.ID == "" || forced.ID == created.ID {
		t.Fatalf("allow_duplicate must create a separate contact, got %q", forced.ID)
	}

	var found struct {
		Candidates []struct {
			ID string `json:"id"`
		} `json:"candidates"`
	}
	mustMCPTool(t, ts, token, "find_contact", map[string]interface{}{"vault_id": vault.ID, "name": "ali exam"}, &found)
	if len(found.Candidates) != 2 {
		t.Fatalf("find_contact must match both Alice Example contacts and not the bystander, got %+v", found.Candidates)
	}

	mustMCPTool(t, ts, token, "add_note", map[string]interface{}{"vault_id": vault.ID, "contact_id": created.ID, "body": "Has a new girlfriend named Yara"}, nil)
	var note models.Note
	if err := ts.db.Where("contact_id = ?", created.ID).First(&note).Error; err != nil || note.Body != "Has a new girlfriend named Yara" {
		t.Fatalf("add_note must persist the note, got %+v err=%v", note, err)
	}

	var options map[string][]struct {
		ID    uint   `json:"id"`
		Label string `json:"label"`
		Type  string `json:"type"`
	}
	mustMCPTool(t, ts, token, "list_contact_options", map[string]interface{}{"vault_id": vault.ID}, &options)
	for _, key := range []string{"important_date_types", "gift_occasions", "gift_states", "address_types", "genders", "pronouns", "relationship_types", "contact_information_types"} {
		if len(options[key]) == 0 {
			t.Fatalf("list_contact_options must return %s, got %+v", key, options)
		}
	}
	// Issue #324: adding contact information needs a type_id, so the options must expose every
	// account contact information type with its id, label and kind (email/phone/social).
	var infoTypes []models.ContactInformationType
	if err := ts.db.Where("account_id = (SELECT account_id FROM vaults WHERE id = ?)", vault.ID).Order("id").Find(&infoTypes).Error; err != nil || len(infoTypes) == 0 {
		t.Fatalf("load contact information types: %v (%d)", err, len(infoTypes))
	}
	if len(options["contact_information_types"]) != len(infoTypes) {
		t.Fatalf("expected %d contact_information_types, got %+v", len(infoTypes), options["contact_information_types"])
	}
	for idx, infoType := range infoTypes {
		got := options["contact_information_types"][idx]
		if got.ID != infoType.ID || got.Label != *infoType.Name || got.Type != *infoType.Type {
			t.Fatalf("contact_information_types[%d] = %+v, want id=%d label=%q type=%q", idx, got, infoType.ID, *infoType.Name, *infoType.Type)
		}
	}

	var birthdateType models.ContactImportantDateType
	if err := ts.db.Where("vault_id = ? AND internal_type = ?", vault.ID, "birthdate").First(&birthdateType).Error; err != nil {
		t.Fatalf("load birthdate type: %v", err)
	}
	mustMCPTool(t, ts, token, "set_birthday", map[string]interface{}{"vault_id": vault.ID, "contact_id": created.ID, "year": 1990, "month": 6, "day": 15}, nil)
	// A second call replaces the birthday instead of adding another birthdate row.
	mustMCPTool(t, ts, token, "set_birthday", map[string]interface{}{"vault_id": vault.ID, "contact_id": created.ID, "month": 7, "day": 20}, nil)
	var birthdates []models.ContactImportantDate
	if err := ts.db.Where("contact_id = ? AND contact_important_date_type_id = ?", created.ID, birthdateType.ID).Find(&birthdates).Error; err != nil {
		t.Fatalf("load birthdates: %v", err)
	}
	if len(birthdates) != 1 || *birthdates[0].Month != 7 || *birthdates[0].Day != 20 || birthdates[0].Year != nil || !birthdates[0].RemindMe {
		t.Fatalf("expected one updated yearless birthdate with reminder, got %+v", birthdates)
	}

	mustMCPTool(t, ts, token, "add_important_date", map[string]interface{}{"vault_id": vault.ID, "contact_id": created.ID, "label": "Wedding", "year": 2020, "month": 5, "day": 2, "remind": false}, nil)
	var wedding models.ContactImportantDate
	if err := ts.db.Where("contact_id = ? AND label = ?", created.ID, "Wedding").First(&wedding).Error; err != nil || wedding.RemindMe || *wedding.Year != 2020 {
		t.Fatalf("add_important_date must persist the wedding without reminder, got %+v err=%v", wedding, err)
	}

	mustMCPTool(t, ts, token, "add_address", map[string]interface{}{"vault_id": vault.ID, "contact_id": created.ID, "city": "Lisbon", "country": "PT"}, nil)
	rec := ts.doRequest(http.MethodGet, fmt.Sprintf("/api/vaults/%s/contacts/%s/addresses", vault.ID, created.ID), "", token)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Lisbon") {
		t.Fatalf("add_address must persist the address, got %d: %s", rec.Code, rec.Body.String())
	}

	ideaState := options["gift_states"][0]
	occasion := options["gift_occasions"][0]
	mustMCPTool(t, ts, token, "add_gift", map[string]interface{}{"vault_id": vault.ID, "contact_id": created.ID, "name": "Ceramics class", "gift_occasion_id": occasion.ID, "gift_state_id": ideaState.ID}, nil)
	var gift models.Gift
	if err := ts.db.Where("contact_id = ? AND name = ?", created.ID, "Ceramics class").First(&gift).Error; err != nil || gift.GiftStateID == nil || *gift.GiftStateID != ideaState.ID || gift.Type != "given" {
		t.Fatalf("add_gift must persist the gift idea, got %+v err=%v", gift, err)
	}

	mustMCPTool(t, ts, token, "add_relationship", map[string]interface{}{"vault_id": vault.ID, "contact_id": created.ID, "relationship_type_id": options["relationship_types"][0].ID, "related_contact_id": bystander.ID}, nil)
	var relationshipCount int64
	if err := ts.db.Model(&models.Relationship{}).Where("contact_id = ? AND related_contact_id = ?", created.ID, bystander.ID).Count(&relationshipCount).Error; err != nil || relationshipCount != 1 {
		t.Fatalf("add_relationship must persist one relationship, got %d err=%v", relationshipCount, err)
	}

	// update_contact only changes the given fields; the rest of the record and the birthday survive.
	mustMCPTool(t, ts, token, "update_contact", map[string]interface{}{"vault_id": vault.ID, "contact_id": created.ID, "nickname": "Ally"}, nil)
	var updated models.Contact
	if err := ts.db.Where("id = ?", created.ID).First(&updated).Error; err != nil {
		t.Fatalf("load updated contact: %v", err)
	}
	if updated.Nickname == nil || *updated.Nickname != "Ally" || *updated.FirstName != "Alice" || updated.LastName == nil || *updated.LastName != "Example" {
		t.Fatalf("update_contact must keep untouched names, got %+v", updated)
	}
	var birthdateCount int64
	ts.db.Model(&models.ContactImportantDate{}).Where("contact_id = ? AND contact_important_date_type_id = ?", created.ID, birthdateType.ID).Count(&birthdateCount)
	if birthdateCount != 1 {
		t.Fatalf("update_contact must not touch important dates, got %d birthdates", birthdateCount)
	}

	// merge_contacts previews without confirm and only merges after confirm=true.
	mustMCPTool(t, ts, token, "add_note", map[string]interface{}{"vault_id": vault.ID, "contact_id": forced.ID, "body": "Note on the duplicate"}, nil)
	var preview struct {
		DryRun      bool   `json:"dry_run"`
		ReviewToken string `json:"review_token"`
	}
	mustMCPTool(t, ts, token, "merge_contacts", map[string]interface{}{"vault_id": vault.ID, "contact_id": created.ID, "duplicate_contact_id": forced.ID}, &preview)
	if !preview.DryRun || preview.ReviewToken == "" {
		t.Fatalf("merge_contacts without confirm must be a dry run returning a review_token, got %+v", preview)
	}
	if err := ts.db.Where("id = ?", forced.ID).First(&models.Contact{}).Error; err != nil {
		t.Fatalf("dry run must keep the duplicate: %v", err)
	}
	mustMCPTool(t, ts, token, "merge_contacts", map[string]interface{}{"vault_id": vault.ID, "contact_id": created.ID, "duplicate_contact_id": forced.ID, "confirm": true, "review_token": preview.ReviewToken}, nil)
	if err := ts.db.Where("id = ?", forced.ID).First(&models.Contact{}).Error; err == nil {
		t.Fatal("confirmed merge must remove the duplicate contact")
	}
	var movedNote models.Note
	if err := ts.db.Where("body = ?", "Note on the duplicate").First(&movedNote).Error; err != nil || movedNote.ContactID != created.ID {
		t.Fatalf("confirmed merge must move the duplicate's note to the kept contact, got %+v err=%v", movedNote, err)
	}
	if err := ts.db.Where("id = ?", bystander.ID).First(&models.Contact{}).Error; err != nil {
		t.Fatalf("unrelated contact must remain: %v", err)
	}
}

func TestMCPTaskToolsEnforceVaultPermissions(t *testing.T) {
	ts := setupTestServer(t)
	managerToken, managerAuth := ts.registerTestUser(t, "mcp-task-manager@example.com")
	vault := ts.createTestVault(t, managerToken, "Task Permission Vault")
	contact := ts.createTestContact(t, managerToken, vault.ID, "Guarded")

	viewer := createSecondUser(t, ts, managerAuth.User.AccountID, "mcp-task-viewer@example.com", false)
	addUserToVault(t, ts, viewer.ID, vault.ID, models.PermissionViewer)
	viewerToken := generateJWT(viewer.ID, viewer.AccountID, viewer.Email, false, false)

	var found struct {
		Total int `json:"total"`
	}
	mustMCPTool(t, ts, viewerToken, "find_contact", map[string]interface{}{"vault_id": vault.ID, "name": "guard"}, &found)
	if found.Total != 1 {
		t.Fatalf("viewer can search contacts, got %d", found.Total)
	}
	before := countVaultContacts(t, ts, vault.ID)
	for name, args := range map[string]map[string]interface{}{
		"add_note":       {"vault_id": vault.ID, "contact_id": contact.ID, "body": "viewer note"},
		"create_contact": {"vault_id": vault.ID, "first_name": "Viewer", "last_name": "Made"},
		"set_birthday":   {"vault_id": vault.ID, "contact_id": contact.ID, "month": 1, "day": 2},
	} {
		outcome := callMCPTool(t, ts, viewerToken, name, args)
		if !outcome.IsError || !strings.Contains(string(outcome.StructuredContent), "403") {
			t.Fatalf("viewer %s must be rejected by the route permission (403), got %s", name, outcome.StructuredContent)
		}
	}
	var noteCount, dateCount int64
	ts.db.Model(&models.Note{}).Where("contact_id = ?", contact.ID).Count(&noteCount)
	ts.db.Model(&models.ContactImportantDate{}).Where("contact_id = ?", contact.ID).Count(&dateCount)
	if noteCount != 0 || dateCount != 0 || countVaultContacts(t, ts, vault.ID) != before {
		t.Fatalf("rejected viewer writes must not persist: notes=%d dates=%d", noteCount, dateCount)
	}

	outsiderToken, _ := ts.registerTestUser(t, "mcp-task-outsider@example.com")
	for _, name := range []string{"find_contact", "list_contact_options"} {
		outcome := callMCPTool(t, ts, outsiderToken, name, map[string]interface{}{"vault_id": vault.ID, "name": "guard"})
		if !outcome.IsError || strings.Contains(string(outcome.StructuredContent), contact.ID) {
			t.Fatalf("outsider %s must be denied without leaking data, got %s", name, outcome.StructuredContent)
		}
	}
}

func TestMCPExecuteActionRequiresConfirmForDeleteAndRawContactCreate(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "mcp-confirm@example.com")
	vault := ts.createTestVault(t, token, "Confirm Vault")
	contact := ts.createTestContact(t, token, vault.ID, "Keep")

	deleteArgs := map[string]interface{}{"action_id": "delete_vaults_by_vault_id_contacts_by_id", "path_params": map[string]string{"vault_id": vault.ID, "id": contact.ID}}
	outcome := callMCPTool(t, ts, token, "execute_action", deleteArgs)
	if !outcome.IsError || !strings.Contains(string(outcome.StructuredContent), "confirmation required") {
		t.Fatalf("unconfirmed delete must be rejected, got %s", outcome.StructuredContent)
	}
	if err := ts.db.Where("id = ?", contact.ID).First(&models.Contact{}).Error; err != nil {
		t.Fatalf("unconfirmed delete must keep the contact: %v", err)
	}

	before := countVaultContacts(t, ts, vault.ID)
	createArgs := map[string]interface{}{"action_id": "post_vaults_by_vault_id_contacts", "path_params": map[string]string{"vault_id": vault.ID}, "body": map[string]string{"first_name": "Keep"}}
	outcome = callMCPTool(t, ts, token, "execute_action", createArgs)
	if !outcome.IsError || !strings.Contains(string(outcome.StructuredContent), "create_contact") {
		t.Fatalf("unconfirmed raw contact create must be rejected and point to create_contact, got %s", outcome.StructuredContent)
	}
	if after := countVaultContacts(t, ts, vault.ID); after != before {
		t.Fatalf("unconfirmed raw create must not persist: %d -> %d", before, after)
	}

	// Read and non-destructive writes keep working without confirm.
	mustMCPTool(t, ts, token, "execute_action", map[string]interface{}{"action_id": "get_vaults_by_vault_id_contacts_by_id", "path_params": map[string]string{"vault_id": vault.ID, "id": contact.ID}}, nil)

	deleteArgs["confirm"] = true
	mustMCPTool(t, ts, token, "execute_action", deleteArgs, nil)
	if err := ts.db.Where("id = ?", contact.ID).First(&models.Contact{}).Error; err == nil {
		t.Fatal("confirmed delete must remove the contact")
	}
}

func TestMCPDescribeCapabilityReturnsRequestContract(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "mcp-describe@example.com")
	var described struct {
		Summary         string                 `json:"summary"`
		RequiredFields  []string               `json:"required_fields"`
		RequestBody     map[string]interface{} `json:"request_body"`
		RequiresConfirm bool                   `json:"requires_confirm"`
	}
	mustMCPTool(t, ts, token, "describe_capability", map[string]string{"action_id": "post_vaults_by_vault_id_contacts_by_contact_id_notes"}, &described)
	if described.Summary == "" || len(described.RequiredFields) != 1 || described.RequiredFields[0] != "body" || described.RequiresConfirm {
		t.Fatalf("describe_capability must expose summary and required body fields, got %+v", described)
	}
	properties, _ := described.RequestBody["properties"].(map[string]interface{})
	if _, ok := properties["title"]; !ok {
		t.Fatalf("request body schema must resolve DTO properties, got %+v", described.RequestBody)
	}

	var filtered struct {
		Actions []struct {
			ID string `json:"id"`
		} `json:"actions"`
	}
	mustMCPTool(t, ts, token, "discover_capabilities", map[string]interface{}{"filter": strings.ToLower(described.Summary)}, &filtered)
	if len(filtered.Actions) == 0 {
		t.Fatalf("discover_capabilities must match action summaries, summary=%q", described.Summary)
	}
}

// The confirmed merge must be bound to the preview the user reviewed: a missing
// or stale review_token must not delete the duplicate.
func TestMCPMergeContactsRejectsMissingOrStaleReviewToken(t *testing.T) {
	ts := setupTestServer(t)
	token, _ := ts.registerTestUser(t, "mcp-merge-token@example.com")
	vault := ts.createTestVault(t, token, "Merge Token Vault")
	// Identical names so the merge has no field conflicts: only the token decides.
	kept := ts.createTestContact(t, token, vault.ID, "Twin")
	duplicate := ts.createTestContact(t, token, vault.ID, "Twin")
	mustMCPTool(t, ts, token, "add_note", map[string]interface{}{"vault_id": vault.ID, "contact_id": kept.ID, "body": "kept note"}, nil)
	mustMCPTool(t, ts, token, "add_note", map[string]interface{}{"vault_id": vault.ID, "contact_id": duplicate.ID, "body": "duplicate note"}, nil)

	assertNothingMerged := func(step string) {
		t.Helper()
		for _, id := range []string{kept.ID, duplicate.ID} {
			if err := ts.db.Where("id = ?", id).First(&models.Contact{}).Error; err != nil {
				t.Fatalf("%s: contact %s must remain: %v", step, id, err)
			}
		}
		for contactID, body := range map[string]string{kept.ID: "kept note", duplicate.ID: "duplicate note"} {
			var note models.Note
			if err := ts.db.Where("body = ?", body).First(&note).Error; err != nil || note.ContactID != contactID {
				t.Fatalf("%s: note %q must stay on %s, got %+v err=%v", step, body, contactID, note, err)
			}
		}
	}

	base := map[string]interface{}{"vault_id": vault.ID, "contact_id": kept.ID, "duplicate_contact_id": duplicate.ID}
	var preview struct {
		ReviewToken string `json:"review_token"`
	}
	mustMCPTool(t, ts, token, "merge_contacts", base, &preview)

	missing := map[string]interface{}{"confirm": true}
	for key, value := range base {
		missing[key] = value
	}
	if outcome := callMCPTool(t, ts, token, "merge_contacts", missing); !outcome.IsError || !strings.Contains(string(outcome.StructuredContent), "review_token is required") {
		t.Fatalf("confirm without review_token must be rejected, got %s", outcome.StructuredContent)
	}
	assertNothingMerged("missing token")

	// The duplicate gains data after the user reviewed the preview.
	mustMCPTool(t, ts, token, "add_note", map[string]interface{}{"vault_id": vault.ID, "contact_id": duplicate.ID, "body": "added after review"}, nil)
	stale := map[string]interface{}{"review_token": preview.ReviewToken}
	for key, value := range missing {
		stale[key] = value
	}
	if outcome := callMCPTool(t, ts, token, "merge_contacts", stale); !outcome.IsError {
		t.Fatalf("confirm with a stale review_token must be rejected, got %s", outcome.StructuredContent)
	}
	assertNothingMerged("stale token")

	// A fresh preview token for the same pair still merges, so the rejection above came from the stale token.
	mustMCPTool(t, ts, token, "merge_contacts", base, &preview)
	stale["review_token"] = preview.ReviewToken
	mustMCPTool(t, ts, token, "merge_contacts", stale, nil)
	if err := ts.db.Where("id = ?", duplicate.ID).First(&models.Contact{}).Error; err == nil {
		t.Fatal("merge with the current review_token must remove the duplicate")
	}
}
