package services

import (
	"errors"
	"testing"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
	"gorm.io/gorm"
)

func setupContactLabelTest(t *testing.T) (*ContactLabelService, string, string, *gorm.DB) {
	t.Helper()
	db := testutil.SetupTestDB(t)
	cfg := testutil.TestJWTConfig()
	authSvc := NewAuthService(db, cfg)
	vaultSvc := NewVaultService(db)

	resp, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "Test",
		LastName:  "User",
		Email:     "contact-label-test@example.com",
		Password:  "password123",
	}, "en")
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	vault, err := vaultSvc.CreateVault(resp.User.AccountID, resp.User.ID, dto.CreateVaultRequest{Name: "Test Vault"}, "en")
	if err != nil {
		t.Fatalf("CreateVault failed: %v", err)
	}

	contactSvc := NewContactService(db)
	contact, err := contactSvc.CreateContact(vault.ID, resp.User.ID, dto.CreateContactRequest{FirstName: "John"})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	return NewContactLabelService(db), contact.ID, vault.ID, db
}

func createTestLabel(t *testing.T, db *gorm.DB, vaultID string) models.Label {
	t.Helper()
	label := models.Label{
		VaultID:   vaultID,
		Name:      "Test Label",
		Slug:      "test-label",
		BgColor:   "bg-blue-200",
		TextColor: "text-blue-700",
	}
	if err := db.Create(&label).Error; err != nil {
		t.Fatalf("Create label failed: %v", err)
	}
	return label
}

func TestContactLabelAdd(t *testing.T) {
	svc, contactID, vaultID, db := setupContactLabelTest(t)
	label := createTestLabel(t, db, vaultID)

	resp, err := svc.Add(contactID, vaultID, dto.AddContactLabelRequest{LabelID: label.ID})
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}
	if resp.LabelID != label.ID {
		t.Errorf("Expected label_id %d, got %d", label.ID, resp.LabelID)
	}
	if resp.Name != "Test Label" {
		t.Errorf("Expected name 'Test Label', got '%s'", resp.Name)
	}
	if resp.ID == 0 {
		t.Error("Expected contact label ID to be non-zero")
	}
}

func TestContactLabelList(t *testing.T) {
	svc, contactID, vaultID, db := setupContactLabelTest(t)
	label := createTestLabel(t, db, vaultID)

	_, err := svc.Add(contactID, vaultID, dto.AddContactLabelRequest{LabelID: label.ID})
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}

	labels, err := svc.List(contactID, vaultID)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(labels) != 1 {
		t.Errorf("Expected 1 label, got %d", len(labels))
	}
}

func TestContactLabelRemove(t *testing.T) {
	svc, contactID, vaultID, db := setupContactLabelTest(t)
	label := createTestLabel(t, db, vaultID)

	added, err := svc.Add(contactID, vaultID, dto.AddContactLabelRequest{LabelID: label.ID})
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}

	if err := svc.Remove(contactID, vaultID, added.ID); err != nil {
		t.Fatalf("Remove failed: %v", err)
	}

	labels, err := svc.List(contactID, vaultID)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(labels) != 0 {
		t.Errorf("Expected 0 labels after remove, got %d", len(labels))
	}
}

func TestContactLabelRemoveNotFound(t *testing.T) {
	svc, contactID, vaultID, _ := setupContactLabelTest(t)

	err := svc.Remove(contactID, vaultID, 9999)
	if err != ErrContactLabelNotFound {
		t.Errorf("Expected ErrContactLabelNotFound, got %v", err)
	}
}

func TestContactLabelAddLabelNotFound(t *testing.T) {
	svc, contactID, vaultID, _ := setupContactLabelTest(t)

	_, err := svc.Add(contactID, vaultID, dto.AddContactLabelRequest{LabelID: 9999})
	if err != ErrLabelNotFound {
		t.Errorf("Expected ErrLabelNotFound, got %v", err)
	}
}

func TestContactLabelUpdate(t *testing.T) {
	svc, contactID, vaultID, db := setupContactLabelTest(t)
	label1 := createTestLabel(t, db, vaultID)
	label2 := models.Label{
		VaultID:   vaultID,
		Name:      "Updated Label",
		Slug:      "updated-label",
		BgColor:   "bg-red-200",
		TextColor: "text-red-700",
	}
	if err := db.Create(&label2).Error; err != nil {
		t.Fatalf("Create label2 failed: %v", err)
	}

	added, err := svc.Add(contactID, vaultID, dto.AddContactLabelRequest{LabelID: label1.ID})
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}

	updated, err := svc.Update(contactID, vaultID, added.ID, dto.UpdateContactLabelRequest{LabelID: label2.ID})
	if err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	if updated.LabelID != label2.ID {
		t.Errorf("Expected label_id %d, got %d", label2.ID, updated.LabelID)
	}
	if updated.Name != "Updated Label" {
		t.Errorf("Expected name 'Updated Label', got '%s'", updated.Name)
	}
}

func TestContactLabelUpdateNotFound(t *testing.T) {
	svc, contactID, vaultID, _ := setupContactLabelTest(t)

	_, err := svc.Update(contactID, vaultID, 9999, dto.UpdateContactLabelRequest{LabelID: 1})
	if err != ErrContactLabelNotFound {
		t.Errorf("Expected ErrContactLabelNotFound, got %v", err)
	}
}

func TestContactLabelUpdateLabelNotFound(t *testing.T) {
	svc, contactID, vaultID, db := setupContactLabelTest(t)
	label := createTestLabel(t, db, vaultID)

	added, err := svc.Add(contactID, vaultID, dto.AddContactLabelRequest{LabelID: label.ID})
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}

	_, err = svc.Update(contactID, vaultID, added.ID, dto.UpdateContactLabelRequest{LabelID: 9999})
	if err != ErrLabelNotFound {
		t.Errorf("Expected ErrLabelNotFound, got %v", err)
	}
}

func countVaultLabelsBySlug(t *testing.T, db *gorm.DB, vaultID, slug string) int64 {
	t.Helper()
	var count int64
	if err := db.Model(&models.Label{}).Where("vault_id = ? AND slug = ?", vaultID, slug).Count(&count).Error; err != nil {
		t.Fatalf("count labels: %v", err)
	}
	return count
}

func TestContactLabelAssignByNameCreatesLabelAndAssignment(t *testing.T) {
	svc, contactID, vaultID, db := setupContactLabelTest(t)

	resp, err := svc.AssignByName(contactID, vaultID, dto.AssignContactLabelByNameRequest{Name: "  Climbing buddies  "})
	if err != nil {
		t.Fatalf("AssignByName failed: %v", err)
	}
	var label models.Label
	if err := db.Where("vault_id = ? AND slug = ?", vaultID, "climbing-buddies").First(&label).Error; err != nil {
		t.Fatalf("label was not stored: %v", err)
	}
	if label.Name != "Climbing buddies" || label.BgColor != "bg-zinc-200" || label.TextColor != "text-zinc-700" {
		t.Fatalf("unexpected stored label: %+v", label)
	}
	if resp.LabelID != label.ID || resp.Name != "Climbing buddies" || resp.ID == 0 {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if !resp.LabelCreated || resp.AlreadyAssigned {
		t.Fatalf("expected label_created=true already_assigned=false, got %+v", resp)
	}
	assigned, err := svc.List(contactID, vaultID)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(assigned) != 1 || assigned[0].ID != resp.ID || assigned[0].LabelID != label.ID {
		t.Fatalf("unexpected assignments: %+v", assigned)
	}
}

func TestContactLabelAssignByNameReusesExistingLabelAndAssignment(t *testing.T) {
	svc, contactID, vaultID, db := setupContactLabelTest(t)
	existing := createTestLabel(t, db, vaultID)

	first, err := svc.AssignByName(contactID, vaultID, dto.AssignContactLabelByNameRequest{Name: "test label"})
	if err != nil {
		t.Fatalf("first AssignByName failed: %v", err)
	}
	second, err := svc.AssignByName(contactID, vaultID, dto.AssignContactLabelByNameRequest{Name: "Test Label"})
	if err != nil {
		t.Fatalf("second AssignByName failed: %v", err)
	}
	if first.LabelID != existing.ID || second.ID != first.ID {
		t.Fatalf("expected reuse of label %d and assignment %d, got %+v / %+v", existing.ID, first.ID, first, second)
	}
	if first.LabelCreated || first.AlreadyAssigned {
		t.Fatalf("first call should assign the existing label without creating it: %+v", first)
	}
	if second.LabelCreated || !second.AlreadyAssigned {
		t.Fatalf("second call should report the existing assignment: %+v", second)
	}
	// The existing label keeps its name and colors; only the assignment is added.
	if first.Name != "Test Label" || first.BgColor != "bg-blue-200" {
		t.Fatalf("existing label appearance changed: %+v", first)
	}
	if count := countVaultLabelsBySlug(t, db, vaultID, "test-label"); count != 1 {
		t.Fatalf("expected 1 label, got %d", count)
	}
	var assignments int64
	if err := db.Model(&models.ContactLabel{}).Where("contact_id = ?", contactID).Count(&assignments).Error; err != nil {
		t.Fatal(err)
	}
	if assignments != 1 {
		t.Fatalf("expected 1 assignment, got %d", assignments)
	}
}

// Labels are unique per vault by slug, and only the server computes slugs.
// Names whose slug matches an existing label (including Unicode case mapping
// such as "İstanbul" -> "istanbul") reuse it, names whose Go slug differs
// (Greek final sigma: "ΟΔΟΣ" -> "οδοσ" vs stored "οδος") create a new label.
// The response flags must match what was actually stored in each case.
func TestContactLabelAssignByNameReportsSlugResolutionAccurately(t *testing.T) {
	cases := []struct {
		existingName    string
		existingSlug    string
		typedName       string
		wantLabelReused bool
	}{
		{"Test Label", "test-label", "TEST-label", true},
		{"istanbul", "istanbul", "İstanbul", true},
		{"οδος", "οδος", "ΟΔΟΣ", false},
	}
	for _, tc := range cases {
		t.Run(tc.typedName, func(t *testing.T) {
			svc, contactID, vaultID, db := setupContactLabelTest(t)
			existing := models.Label{VaultID: vaultID, Name: tc.existingName, Slug: tc.existingSlug, BgColor: "bg-blue-200", TextColor: "text-blue-700"}
			if err := db.Create(&existing).Error; err != nil {
				t.Fatal(err)
			}
			countRows := func(model any, column, value string) int64 {
				var count int64
				if err := db.Model(model).Where(column+" = ?", value).Count(&count).Error; err != nil {
					t.Fatal(err)
				}
				return count
			}
			labelsBefore := countRows(&models.Label{}, "vault_id", vaultID)

			first, err := svc.AssignByName(contactID, vaultID, dto.AssignContactLabelByNameRequest{Name: tc.typedName})
			if err != nil {
				t.Fatalf("AssignByName failed: %v", err)
			}
			if first.LabelCreated == tc.wantLabelReused || first.AlreadyAssigned {
				t.Fatalf("unexpected flags: %+v", first)
			}
			if tc.wantLabelReused && (first.LabelID != existing.ID || first.Name != tc.existingName) {
				t.Fatalf("expected existing label %d, got %+v", existing.ID, first)
			}
			if !tc.wantLabelReused && (first.LabelID == existing.ID || first.Name != tc.typedName) {
				t.Fatalf("expected a new label named %q, got %+v", tc.typedName, first)
			}
			wantLabels := labelsBefore
			if !tc.wantLabelReused {
				wantLabels++
			}
			if got := countRows(&models.Label{}, "vault_id", vaultID); got != wantLabels {
				t.Fatalf("labels: want %d, got %d", wantLabels, got)
			}

			second, err := svc.AssignByName(contactID, vaultID, dto.AssignContactLabelByNameRequest{Name: tc.typedName})
			if err != nil {
				t.Fatalf("repeat AssignByName failed: %v", err)
			}
			if second.LabelCreated || !second.AlreadyAssigned || second.ID != first.ID {
				t.Fatalf("repeat should report the existing assignment %d: %+v", first.ID, second)
			}
			if got := countRows(&models.Label{}, "vault_id", vaultID); got != wantLabels {
				t.Fatalf("repeat changed labels: want %d, got %d", wantLabels, got)
			}
			if got := countRows(&models.ContactLabel{}, "contact_id", contactID); got != 1 {
				t.Fatalf("assignments: want 1, got %d", got)
			}
		})
	}
}

func TestContactLabelAssignByNameRejectsBlankName(t *testing.T) {
	svc, contactID, vaultID, db := setupContactLabelTest(t)

	if _, err := svc.AssignByName(contactID, vaultID, dto.AssignContactLabelByNameRequest{Name: "   "}); !errors.Is(err, ErrContactLabelNameRequired) {
		t.Fatalf("expected ErrContactLabelNameRequired, got %v", err)
	}
	var labels int64
	if err := db.Model(&models.Label{}).Where("vault_id = ?", vaultID).Count(&labels).Error; err != nil {
		t.Fatal(err)
	}
	if labels != 0 {
		t.Fatalf("blank name created %d labels", labels)
	}
}

func TestContactLabelAssignByNameRejectsContactFromOtherVaultWithoutCreatingLabel(t *testing.T) {
	svc, contactID, vaultID, db := setupContactLabelTest(t)
	var ownerVault models.Vault
	if err := db.First(&ownerVault, "id = ?", vaultID).Error; err != nil {
		t.Fatal(err)
	}
	otherVault := models.Vault{AccountID: ownerVault.AccountID, Name: "Other"}
	if err := db.Create(&otherVault).Error; err != nil {
		t.Fatalf("create other vault: %v", err)
	}

	_, err := svc.AssignByName(contactID, otherVault.ID, dto.AssignContactLabelByNameRequest{Name: "Leaked"})
	if !errors.Is(err, ErrContactNotFound) {
		t.Fatalf("expected ErrContactNotFound, got %v", err)
	}
	if count := countVaultLabelsBySlug(t, db, otherVault.ID, "leaked"); count != 0 {
		t.Fatalf("rejected request created %d labels", count)
	}
}

// Two editors can both read the same missing assignment before either POST.
func TestContactLabelConcurrentSelection(t *testing.T) {
	svc, contact, vault, db := setupContactLabelTest(t)
	label := createTestLabel(t, db, vault)
	start := make(chan struct{})
	type result struct {
		assignment *dto.ContactLabelResponse
		err        error
	}
	done := make(chan result, 2)
	for range 2 {
		go func() {
			<-start
			a, err := svc.Add(contact, vault, dto.AddContactLabelRequest{LabelID: label.ID})
			done <- result{a, err}
		}()
	}
	close(start)
	first, second := <-done, <-done
	if first.err != nil || second.err != nil {
		t.Fatalf("concurrent assignments: %v, %v", first.err, second.err)
	}
	rows, err := svc.List(contact, vault)
	if err != nil || len(rows) != 1 || rows[0].ID != first.assignment.ID || rows[0].ID != second.assignment.ID || rows[0].LabelID != label.ID {
		t.Fatalf("expected one shared assignment, returned %d and %d, stored %d, err %v", first.assignment.ID, second.assignment.ID, len(rows), err)
	}
}

func TestContactLabelSubmissionRecovery(t *testing.T) {
	for _, method := range []string{"POST", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			svc, contact, vault, db := setupContactLabelTest(t)
			label := createTestLabel(t, db, vault)
			var member models.UserVault
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			check(db.First(&member, "vault_id=?", vault).Error)
			user := member.UserID
			request := dto.AddContactLabelRequest{LabelID: label.ID}
			var pivot uint
			initial := 0
			if method == "DELETE" {
				row, err := svc.Add(contact, vault, request)
				check(err)
				pivot = row.ID
				initial = 1
			}
			count := func(want int) {
				t.Helper()
				rows, err := svc.List(contact, vault)
				check(err)
				if len(rows) != want || want == 1 && rows[0].LabelID != label.ID {
					t.Fatalf("expected %d assignments, got %+v", want, rows)
				}
			}
			reserve := func(previous string, committed bool) string {
				t.Helper()
				receipt, err := NewContactService(db).PrepareContactEdit(contact, vault, user, dto.PrepareProfileSubmissionRequest{Kind: "label", TargetID: label.ID, PreviousSubmissionID: previous})
				check(err)
				if receipt.PreviousCommitted != committed || receipt.TargetID != label.ID || receipt.SubmissionID == "" {
					t.Fatal("incorrect label receipt")
				}
				return receipt.SubmissionID
			}
			write := func(key string) error {
				if method == "DELETE" {
					return svc.RemoveWithSubmission(contact, vault, pivot, &label.ID, user, key)
				}
				_, err := svc.AddWithSubmission(contact, vault, request, user, key)
				return err
			}
			// A retry locks the contact before a queued original request.
			delayed := reserve("", false)
			next := reserve(delayed, false)
			if !errors.Is(write(delayed), ErrProfileSubmissionConflict) {
				t.Fatal("accepted superseded label operation")
			}
			count(initial)
			// Roll back after the pivot changed but before the receipt was written.
			failure := errors.New("receipt unavailable")
			const hook = "labels:fail_receipt"
			check(db.Callback().Update().Before("gorm:update").Register(hook, func(tx *gorm.DB) {
				if _, ok := tx.Statement.Model.(*models.ContactProfileSubmission); ok {
					tx.AddError(failure)
				}
			}))
			err := write(next)
			check(db.Callback().Update().Remove(hook))
			if !errors.Is(err, failure) {
				t.Fatalf("did not reach receipt: %v", err)
			}
			count(initial)
			retry := reserve(next, false)
			if !errors.Is(write(next), ErrProfileSubmissionConflict) {
				t.Fatal("rolled-back writer not cancelled")
			}
			wrong := dto.AddContactLabelRequest{LabelID: label.ID + 1}
			if _, err := svc.AddWithSubmission(contact, vault, wrong, user, retry); !errors.Is(err, ErrProfileSubmissionConflict) {
				t.Fatal("wrong label accepted")
			}
			// The write commits first but loses its response. A later independent
			// change cannot be undone by resolving or replaying that receipt.
			check(write(retry))
			count(1 - initial)
			if method == "POST" {
				rows, err := svc.List(contact, vault)
				check(err)
				check(svc.Remove(contact, vault, rows[0].ID))
			} else {
				_, err := svc.Add(contact, vault, request)
				check(err)
			}
			reserve(retry, true)
			if !errors.Is(write(retry), ErrProfileSubmissionConflict) {
				t.Fatal("accepted replay after independent edit")
			}
			count(initial)
		})
	}
}

func TestContactLabelReservationOrder(t *testing.T) {
	for _, op := range []string{"other-editor", "legacy", "replace", "by-name", "bulk", "same", "independent"} {
		t.Run(op, func(t *testing.T) {
			svc, c, v, db := setupContactLabelTest(t)
			a := createTestLabel(t, db, v)
			b := models.Label{VaultID: v, Name: "Separate", Slug: "separate"}
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			check(db.Create(&b).Error)
			var member models.UserVault
			check(db.First(&member, "vault_id=?", v).Error)
			user := member.UserID
			reserve := func(label uint) string {
				r, err := NewContactService(db).PrepareContactEdit(c, v, user, dto.PrepareProfileSubmissionRequest{Kind: "label", TargetID: label})
				check(err)
				return r.SubmissionID
			}
			req := dto.AddContactLabelRequest{LabelID: a.ID}
			removing := op == "by-name" || op == "bulk" || op == "same"
			var pivot uint
			if removing {
				p, err := svc.Add(c, v, req)
				check(err)
				pivot = p.ID
			}
			delayed := reserve(a.ID)
			want := 1
			switch op {
			case "other-editor":
				p, err := svc.AddWithSubmission(c, v, req, user, reserve(a.ID))
				check(err)
				check(svc.RemoveWithSubmission(c, v, p.ID, &a.ID, user, reserve(a.ID)))
				want = 0
			case "legacy", "replace":
				p, err := svc.Add(c, v, req)
				check(err)
				if op == "legacy" {
					check(svc.Remove(c, v, p.ID))
					want = 0
				} else {
					_, err = svc.Update(c, v, p.ID, dto.UpdateContactLabelRequest{LabelID: b.ID})
					check(err)
				}
			case "by-name":
				_, err := svc.AssignByName(c, v, dto.AssignContactLabelByNameRequest{Name: a.Name})
				check(err)
			case "bulk":
				_, err := svc.AddToContacts(v, a.ID, []string{c})
				check(err)
			case "same":
				_, err := svc.Update(c, v, pivot, dto.UpdateContactLabelRequest{LabelID: a.ID})
				check(err)
			case "independent":
				_, err := svc.AddWithSubmission(c, v, dto.AddContactLabelRequest{LabelID: b.ID}, user, reserve(b.ID))
				check(err)
				want = 2
			}
			var err error
			if removing {
				err = svc.RemoveWithSubmission(c, v, pivot, &a.ID, user, delayed)
			} else {
				_, err = svc.AddWithSubmission(c, v, req, user, delayed)
			}
			rows, readErr := NewContactLabelService(db).List(c, v)
			check(readErr)
			t.Logf("late request=%v assignments=%d", err, len(rows))
			if (op != "independent" && !errors.Is(err, ErrProfileSubmissionConflict)) || (op == "independent" && err != nil) || len(rows) != want || want == 1 && ((rows[0].LabelID == a.ID) != removing) {
				t.Fatal("late request changed the accepted assignment")
			}
		})
	}
}

// A conditional delete has already achieved its goal if the original
// assignment disappeared, even if its ID now belongs to another label.
func TestContactLabelConditionalDeleteReceipt(t *testing.T) {
	for _, change := range []string{"remove", "replace", "restore"} {
		t.Run(change, func(t *testing.T) {
			svc, contact, vault, db := setupContactLabelTest(t)
			first := createTestLabel(t, db, vault)
			next := models.Label{VaultID: vault, Name: "Winter", Slug: "winter"}
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			check(db.Create(&next).Error)
			var member models.UserVault
			check(db.First(&member, "vault_id=?", vault).Error)
			row, err := svc.Add(contact, vault, dto.AddContactLabelRequest{LabelID: first.ID})
			check(err)
			reserve := func(previous string) *dto.ProfileSubmissionResponse {
				r, err := NewContactService(db).PrepareContactEdit(contact, vault, member.UserID, dto.PrepareProfileSubmissionRequest{Kind: "label", TargetID: first.ID, PreviousSubmissionID: previous})
				check(err)
				return r
			}
			key := reserve("").SubmissionID
			if change == "remove" {
				check(svc.Remove(contact, vault, row.ID))
			} else {
				_, err := svc.Update(contact, vault, row.ID, dto.UpdateContactLabelRequest{LabelID: next.ID})
				check(err)
				if change == "restore" {
					_, err = svc.Update(contact, vault, row.ID, dto.UpdateContactLabelRequest{LabelID: first.ID})
					check(err)
				}
			}
			remove := func() error {
				return svc.RemoveWithSubmission(contact, vault, row.ID, &first.ID, member.UserID, key)
			}
			err = remove()
			accepted := reserve(key).PreviousCommitted
			t.Logf("conditional delete: %v, committed=%v", err, accepted)
			if change == "restore" {
				if !errors.Is(err, ErrProfileSubmissionConflict) || accepted {
					t.Fatal("stale removal accepted for a restored assignment")
				}
			} else if err != nil || !accepted {
				t.Fatal("missing receipt for a completed conditional removal")
			}
			if !errors.Is(remove(), ErrProfileSubmissionConflict) {
				t.Fatal("replayed a resolved submission")
			}
			rows, err := NewContactLabelService(db).List(contact, vault)
			check(err)
			if change == "remove" {
				if len(rows) != 0 {
					t.Fatal("removed assignment returned")
				}
			} else if len(rows) != 1 || rows[0].ID != row.ID || change == "restore" && rows[0].LabelID != first.ID || change == "replace" && rows[0].LabelID != next.ID {
				t.Fatal("lost the new assignment")
			}
		})
	}
}
