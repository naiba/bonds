package services

import (
	"errors"
	"reflect"
	"testing"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
)

func TestCardDAVMemberSyncPersistsPerMembership(t *testing.T) {
	settings, vaultID := setupVaultSettingsTest(t)
	db := settings.db
	var owner models.UserVault
	if err := db.First(&owner, "vault_id = ?", vaultID).Error; err != nil {
		t.Fatal(err)
	}
	viewer := models.UserVault{VaultID: vaultID, UserID: "viewer-user", Permission: models.PermissionViewer}
	if err := db.Create(&viewer).Error; err != nil {
		t.Fatal(err)
	}
	var vault models.Vault
	if err := db.First(&vault, "id = ?", vaultID).Error; err != nil {
		t.Fatal(err)
	}
	other, err := NewVaultService(db).CreateVault(vault.AccountID, "", dto.CreateVaultRequest{Name: "Other"}, "en")
	if err != nil {
		t.Fatal(err)
	}
	labels := NewVaultLabelService(db)
	own, err := labels.Create(vaultID, dto.CreateLabelRequest{Name: "Phone Sync"})
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := labels.Create(other.ID, dto.CreateLabelRequest{Name: "Phone Sync"})
	if err != nil {
		t.Fatal(err)
	}

	svc := NewCardDAVMemberSyncService(db)
	initial, err := svc.Get(vaultID, viewer.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if initial.Match != "all" || len(initial.Conditions) != 0 || len(initial.SyncFields) != 0 || len(initial.Labels) != 1 || initial.Labels[0].ID != own.ID {
		t.Fatalf("unexpected default config: %+v", initial)
	}
	request := dto.UpdateCardDAVMemberSyncRequest{Match: "any", Conditions: []models.CardDAVSyncCondition{
		{Type: models.CardDAVConditionHasLabel, LabelID: &own.ID},
		{Type: models.CardDAVConditionFieldFilled, Field: "phone"},
	}, SyncFields: []string{"phone", "email"}}
	if _, err := svc.Update(vaultID, viewer.UserID, request); err != nil {
		t.Fatal(err)
	}
	var stored models.UserVault
	if err := db.First(&stored, viewer.ID).Error; err != nil {
		t.Fatal(err)
	}
	want := &models.CardDAVMemberSync{Match: request.Match, Conditions: request.Conditions, SyncFields: request.SyncFields}
	if !reflect.DeepEqual(stored.CardDAVSync, want) || stored.Permission != models.PermissionViewer {
		t.Fatalf("viewer config not stored on membership: %+v", stored)
	}
	var ownerAfter models.UserVault
	if err := db.First(&ownerAfter, owner.ID).Error; err != nil || ownerAfter.CardDAVSync != nil {
		t.Fatalf("viewer config leaked to another member: %+v %v", ownerAfter.CardDAVSync, err)
	}

	missing := uint(999999)
	hasLabel := func(id *uint) []models.CardDAVSyncCondition {
		return []models.CardDAVSyncCondition{{Type: models.CardDAVConditionHasLabel, LabelID: id}}
	}
	tooMany := make([]models.CardDAVSyncCondition, 0, 17)
	for i := range 17 {
		id := uint(i)
		tooMany = append(tooMany, models.CardDAVSyncCondition{Type: models.CardDAVConditionHasLabel, LabelID: &id})
	}
	for _, invalid := range []dto.UpdateCardDAVMemberSyncRequest{
		{Match: "all", Conditions: hasLabel(&foreign.ID)},
		{Match: "all", Conditions: hasLabel(&missing)},
		{Match: "all", Conditions: hasLabel(nil)},
		{Match: "all", Conditions: append(hasLabel(&own.ID), hasLabel(&own.ID)...)},
		{Match: "unknown", Conditions: hasLabel(&own.ID)},
		{Conditions: hasLabel(&own.ID)},
		{Match: "all", Conditions: []models.CardDAVSyncCondition{{Type: models.CardDAVConditionFieldFilled, Field: "secret"}}},
		{Match: "all", Conditions: []models.CardDAVSyncCondition{{Type: models.CardDAVConditionFieldFilled, Field: "phone", LabelID: &own.ID}}},
		{Match: "all", Conditions: []models.CardDAVSyncCondition{{Type: models.CardDAVConditionFieldFilled, Field: "phone"}, {Type: models.CardDAVConditionFieldFilled, Field: "phone"}}},
		{Match: "all", Conditions: []models.CardDAVSyncCondition{{Type: "label_name", Field: "Phone Sync"}}},
		{Match: "all", Conditions: tooMany},
		{SyncFields: []string{"secret"}},
		{SyncFields: []string{"phone", "phone"}},
	} {
		if _, err := svc.Update(vaultID, viewer.UserID, invalid); !errors.Is(err, ErrInvalidCardDAVMemberSync) {
			t.Fatalf("invalid config %+v accepted: %v", invalid, err)
		}
	}
	if got, err := svc.Get(vaultID, viewer.UserID); err != nil || got.Match != "any" || !reflect.DeepEqual(got.Conditions, request.Conditions) || !reflect.DeepEqual(got.SyncFields, request.SyncFields) {
		t.Fatalf("rejected update changed config: %+v %v", got, err)
	}
	if _, err := svc.Update(other.ID, viewer.UserID, dto.UpdateCardDAVMemberSyncRequest{SyncFields: []string{"phone"}}); !errors.Is(err, ErrVaultUserNotFound) {
		t.Fatalf("non-member update: %v", err)
	}

	if _, err := svc.Update(vaultID, viewer.UserID, dto.UpdateCardDAVMemberSyncRequest{}); err != nil {
		t.Fatal(err)
	}
	var cleared models.UserVault
	if err := db.First(&cleared, viewer.ID).Error; err != nil || cleared.CardDAVSync != nil {
		t.Fatalf("empty config did not clear membership: %+v %v", cleared.CardDAVSync, err)
	}
	// Fields only: no conditions are stored, so the whole vault stays visible.
	if _, err := svc.Update(vaultID, viewer.UserID, dto.UpdateCardDAVMemberSyncRequest{Match: "any", SyncFields: []string{"address"}}); err != nil {
		t.Fatal(err)
	}
	if err := db.First(&cleared, viewer.ID).Error; err != nil || !reflect.DeepEqual(cleared.CardDAVSync, &models.CardDAVMemberSync{SyncFields: []string{"address"}}) {
		t.Fatalf("fields-only config stored as %+v %v", cleared.CardDAVSync, err)
	}
}
