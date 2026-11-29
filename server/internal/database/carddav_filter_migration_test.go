package database

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/naiba/bonds/internal/config"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

func TestMigrateVaultCardDAVFiltersToMembersSQLite(t *testing.T) {
	db, err := Connect(&config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "legacy.db")}, false)
	if err != nil {
		t.Fatal(err)
	}
	assertVaultCardDAVFilterMigration(t, db)
}

func TestMigrateVaultCardDAVFiltersToMembersPostgres(t *testing.T) {
	db, _ := openPostgresActivityMigrationTestDB(t)
	assertVaultCardDAVFilterMigration(t, db)
}

func assertVaultCardDAVFilterMigration(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	if hasColumn(db, "vaults", "card_dav_filter") {
		t.Fatal("fresh schema must not have the vault-level CardDAV filter")
	}
	// Recreate the released schema: the filter lived on the vault.
	if err := db.Exec("ALTER TABLE vaults ADD COLUMN card_dav_filter text").Error; err != nil {
		t.Fatal(err)
	}
	account := models.Account{}
	if err := db.Create(&account).Error; err != nil {
		t.Fatal(err)
	}
	users := make([]models.User, 3)
	for i := range users {
		users[i] = models.User{AccountID: account.ID, Email: []string{"manager@example.test", "viewer@example.test", "custom@example.test"}[i]}
		if err := db.Create(&users[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	newVault := func(name string, filter *string) string {
		vault := models.Vault{AccountID: account.ID, Type: "personal", Name: name}
		if err := db.Create(&vault).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec("UPDATE vaults SET card_dav_filter = ? WHERE id = ?", filter, vault.ID).Error; err != nil {
			t.Fatal(err)
		}
		return vault.ID
	}
	text := func(value string) *string { return &value }
	filtered := newVault("Filtered", text(`{"match":"any","fields":["phone","last_name"]}`))
	invalid := newVault("Invalid combinator", text(`{"match":"unknown","fields":["email"]}`))
	empty := newVault("Empty filter", text(`{"match":"all","fields":[]}`))
	unfiltered := newVault("Unfiltered", nil)
	labelID := uint(7)
	custom := &models.CardDAVMemberSync{Match: "all", Conditions: []models.CardDAVSyncCondition{{Type: models.CardDAVConditionHasLabel, LabelID: &labelID}}}
	member := func(vaultID string, user models.User, sync *models.CardDAVMemberSync) {
		if err := db.Create(&models.UserVault{VaultID: vaultID, UserID: user.ID, Permission: models.PermissionViewer, CardDAVSync: sync}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, vaultID := range []string{filtered, invalid, empty, unfiltered} {
		member(vaultID, users[0], nil)
		member(vaultID, users[1], nil)
	}
	// A member who already has an own configuration keeps it.
	member(filtered, users[2], custom)

	for range 2 {
		if err := AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
	}
	if hasColumn(db, "vaults", "card_dav_filter") {
		t.Fatal("vault-level CardDAV filter column was not removed")
	}
	fieldFilled := func(field string) models.CardDAVSyncCondition {
		return models.CardDAVSyncCondition{Type: models.CardDAVConditionFieldFilled, Field: field}
	}
	want := map[string]map[string]*models.CardDAVMemberSync{
		filtered: {
			users[0].ID: {Match: "any", Conditions: []models.CardDAVSyncCondition{fieldFilled("phone"), fieldFilled("last_name")}},
			users[1].ID: {Match: "any", Conditions: []models.CardDAVSyncCondition{fieldFilled("phone"), fieldFilled("last_name")}},
			users[2].ID: custom,
		},
		invalid:    {users[0].ID: {Match: "unknown", Conditions: []models.CardDAVSyncCondition{fieldFilled("email")}}, users[1].ID: {Match: "unknown", Conditions: []models.CardDAVSyncCondition{fieldFilled("email")}}},
		empty:      {users[0].ID: nil, users[1].ID: nil},
		unfiltered: {users[0].ID: nil, users[1].ID: nil},
	}
	assertMembers := func() {
		t.Helper()
		for vaultID, members := range want {
			var memberships []models.UserVault
			if err := db.Where("vault_id = ?", vaultID).Find(&memberships).Error; err != nil {
				t.Fatal(err)
			}
			if len(memberships) != len(members) {
				t.Fatalf("vault %s has %d memberships, want %d", vaultID, len(memberships), len(members))
			}
			for _, membership := range memberships {
				if !reflect.DeepEqual(membership.CardDAVSync, members[membership.UserID]) {
					t.Fatalf("vault %s user %s sync = %+v, want %+v", vaultID, membership.UserID, membership.CardDAVSync, members[membership.UserID])
				}
			}
		}
	}
	assertMembers()

	// An interruption after the copy transaction leaves the cleared column
	// behind. Re-running must not copy any filter again, so a member who joins
	// a formerly filtered vault later still starts with the whole vault.
	if err := db.Exec("ALTER TABLE vaults ADD COLUMN card_dav_filter text").Error; err != nil {
		t.Fatal(err)
	}
	member(invalid, users[2], nil)
	want[invalid][users[2].ID] = nil
	if err := AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	if hasColumn(db, "vaults", "card_dav_filter") {
		t.Fatal("re-run did not remove the vault-level CardDAV filter column")
	}
	assertMembers()
}
