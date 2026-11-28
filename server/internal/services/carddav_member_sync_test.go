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
	if initial.LabelID != nil || len(initial.SyncFields) != 0 || len(initial.Labels) != 1 || initial.Labels[0].ID != own.ID {
		t.Fatalf("unexpected default config: %+v", initial)
	}
	request := dto.UpdateCardDAVMemberSyncRequest{LabelID: &own.ID, SyncFields: []string{"phone", "email"}}
	if _, err := svc.Update(vaultID, viewer.UserID, request); err != nil {
		t.Fatal(err)
	}
	var stored models.UserVault
	if err := db.First(&stored, viewer.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.CardDAVSync == nil || *stored.CardDAVSync.LabelID != own.ID || !reflect.DeepEqual(stored.CardDAVSync.SyncFields, request.SyncFields) || stored.Permission != models.PermissionViewer {
		t.Fatalf("viewer config not stored on membership: %+v", stored)
	}
	var ownerAfter models.UserVault
	if err := db.First(&ownerAfter, owner.ID).Error; err != nil || ownerAfter.CardDAVSync != nil {
		t.Fatalf("viewer config leaked to another member: %+v %v", ownerAfter.CardDAVSync, err)
	}

	missing := uint(999999)
	for _, invalid := range []dto.UpdateCardDAVMemberSyncRequest{
		{LabelID: &foreign.ID},
		{LabelID: &missing},
		{SyncFields: []string{"secret"}},
		{SyncFields: []string{"phone", "phone"}},
	} {
		if _, err := svc.Update(vaultID, viewer.UserID, invalid); !errors.Is(err, ErrInvalidCardDAVMemberSync) {
			t.Fatalf("invalid config %+v accepted: %v", invalid, err)
		}
	}
	if got, err := svc.Get(vaultID, viewer.UserID); err != nil || got.LabelID == nil || *got.LabelID != own.ID {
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
}
