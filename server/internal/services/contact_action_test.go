package services

import (
	"testing"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
)

func TestContactActionLinksEncodeValuesAndSkipUnsafeLegacyRows(t *testing.T) {
	db := testutil.SetupTestDB(t)
	authSvc := NewAuthService(db, testutil.TestJWTConfig())
	registered, err := authSvc.Register(dto.RegisterRequest{
		FirstName: "Test", LastName: "User", Email: "contact-action-service@example.com", Password: "password123",
	}, "en")
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}
	accountID := registered.User.AccountID
	vault, err := NewVaultService(db).CreateVault(accountID, registered.User.ID, dto.CreateVaultRequest{Name: "Actions"}, "en")
	if err != nil {
		t.Fatalf("CreateVault failed: %v", err)
	}
	contact, err := NewContactService(db).CreateContact(vault.ID, registered.User.ID, dto.CreateContactRequest{
		FirstName: "Zoë", LastName: "O'Neil & Co", Nickname: "zo?",
	})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	svc := NewContactActionService(db)
	if _, err := svc.Create(accountID, dto.ContactActionRequest{Label: "Search", URLTemplate: "https://example.com/search?q={name}&nick={nickname}&mail={email}"}); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	for _, template := range []string{"JavaScript:alert(1)", " vbscript:x", "{email}", "mailto"} {
		if _, err := svc.Create(accountID, dto.ContactActionRequest{Label: "Bad", URLTemplate: template}); err != ErrInvalidContactActionURLTemplate {
			t.Errorf("template %q: expected ErrInvalidContactActionURLTemplate, got %v", template, err)
		}
	}
	// Simulates a row stored before validation existed.
	if err := db.Create(&models.ContactAction{AccountID: accountID, Label: "Legacy", URLTemplate: "javascript:alert({name})"}).Error; err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}

	links, err := svc.ListLinksForContact(accountID, vault.ID, contact.ID)
	if err != nil {
		t.Fatalf("ListLinksForContact failed: %v", err)
	}
	want := "https://example.com/search?q=Zo%C3%AB%20O%27Neil%20%26%20Co&nick=zo%3F&mail="
	if len(links) != 1 || links[0].Label != "Search" || links[0].URL != want {
		t.Fatalf("expected one encoded link %q, got %+v", want, links)
	}

	if err := svc.Delete("other-account", links[0].ID); err != ErrContactActionNotFound {
		t.Fatalf("delete from another account: expected ErrContactActionNotFound, got %v", err)
	}
	if _, err := svc.Update("other-account", links[0].ID, dto.ContactActionRequest{Label: "x", URLTemplate: "https://x"}); err != ErrContactActionNotFound {
		t.Fatalf("update from another account: expected ErrContactActionNotFound, got %v", err)
	}
}
