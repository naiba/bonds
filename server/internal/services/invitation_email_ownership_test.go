package services

import (
	"errors"
	"strings"
	"testing"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
)

// When the invitation email is not delivered the link is returned to the
// inviter, so accepting it proves nothing about who owns the address. A manager
// could otherwise invite someone else's email, accept the link with a password
// of their choosing, and have the real owner's later OAuth login linked into it.
func TestInvitationAcceptDoesNotProveEmailOwnership(t *testing.T) {
	db := testutil.SetupTestDB(t)
	auth := NewAuthService(db, testutil.TestJWTConfig())
	owner, err := auth.Register(dto.RegisterRequest{Email: "manager@example.test", FirstName: "Manager", Password: "password123"}, "en")
	if err != nil {
		t.Fatal(err)
	}
	vaults := NewVaultService(db)
	firstVault, err := vaults.CreateVault(owner.User.AccountID, owner.User.ID, dto.CreateVaultRequest{Name: "Family"}, "en")
	if err != nil {
		t.Fatal(err)
	}
	secondVault, err := vaults.CreateVault(owner.User.AccountID, owner.User.ID, dto.CreateVaultRequest{Name: "Friends"}, "en")
	if err != nil {
		t.Fatal(err)
	}
	invitations := NewInvitationService(db, &capturedCredentialMailer{err: ErrMailerNotConfigured}, "https://bonds.test")
	inviteToken := func(vaultID string) string {
		created, err := invitations.CreateVault(vaultID, owner.User.ID, dto.CreateVaultInvitationRequest{Email: "invitee@example.test", Permission: models.PermissionViewer})
		if err != nil {
			t.Fatal(err)
		}
		if created.EmailSent == nil || *created.EmailSent {
			t.Fatal("expected the invitation email to be undelivered so the link is disclosed")
		}
		_, token, found := strings.Cut(created.InviteLink, "token=")
		if !found || token == "" {
			t.Fatalf("invite link %q carries no token", created.InviteLink)
		}
		return token
	}

	if _, err := invitations.Accept(dto.AcceptInvitationRequest{Token: inviteToken(firstVault.ID), FirstName: "Invitee", Password: "inviteepass1"}, "en"); err != nil {
		t.Fatal(err)
	}
	var invitee models.User
	if err := db.First(&invitee, "email = ?", "invitee@example.test").Error; err != nil {
		t.Fatal(err)
	}
	if invitee.EmailVerifiedAt == nil {
		t.Fatal("without required verification the invitee keeps feature access, like self-registration")
	}
	if !invitee.EmailOwnershipUnproven {
		t.Fatal("accepting an inviter-visible link must leave email ownership unproven")
	}

	_, _, err = NewOAuthService(db, testutil.TestJWTConfig()).FindOrCreateUser("github", "gh-invitee", "invitee@example.test", true, "Invitee", "en")
	if !errors.Is(err, ErrOAuthAccountNotLinked) {
		t.Fatalf("OAuth login with the invited email must not auto-link, got %v", err)
	}
	var linkedTokens int64
	db.Model(&models.UserToken{}).Where("user_id = ?", invitee.ID).Count(&linkedTokens)
	if linkedTokens != 0 {
		t.Fatalf("expected no linked OAuth identity, got %d", linkedTokens)
	}
	var reloaded models.User
	db.First(&reloaded, "id = ?", invitee.ID)
	if reloaded.Password == nil || *reloaded.Password != *invitee.Password {
		t.Fatal("rejected OAuth login must leave the invitee's password untouched")
	}

	// The invitee's own account still accepts further invitations to that email.
	if _, err := invitations.AcceptExisting(inviteToken(secondVault.ID), invitee.ID); err != nil {
		t.Fatalf("AcceptExisting for the invitee: %v", err)
	}
	var grants int64
	db.Model(&models.UserVault{}).Where("user_id = ? AND vault_id IN ?", invitee.ID, []string{firstVault.ID, secondVault.ID}).Count(&grants)
	if grants != 2 {
		t.Fatalf("expected access to both vaults, got %d", grants)
	}
}
