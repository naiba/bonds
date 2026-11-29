package services

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
)

// Issue #306: mail delivery used to run inside the invitation transaction, so
// an unconfigured or failing SMTP server rolled the invitation back and a
// second user could never be added. Delivery is now best-effort and the
// manager receives the accept link to share manually, only when delivery failed.
func TestVaultInvitationSurvivesEveryMailerOutcome(t *testing.T) {
	cases := []struct {
		name      string
		mailErr   error
		emailSent bool
	}{
		{name: "not configured", mailErr: ErrMailerNotConfigured, emailSent: false},
		{name: "failing", mailErr: errors.New("SMTP unreachable"), emailSent: false},
		{name: "working", mailErr: nil, emailSent: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := testutil.SetupTestDB(t)
			auth := NewAuthService(db, testutil.TestJWTConfig())
			owner, err := auth.Register(dto.RegisterRequest{Email: "owner@example.test", FirstName: "Owner", Password: "password123"}, "en")
			if err != nil {
				t.Fatal(err)
			}
			vault, err := NewVaultService(db).CreateVault(owner.User.AccountID, owner.User.ID, dto.CreateVaultRequest{Name: "Family"}, "en")
			if err != nil {
				t.Fatal(err)
			}
			mailer := &capturedCredentialMailer{err: tc.mailErr}
			svc := NewInvitationService(db, mailer, "https://bonds.example.test")

			created, err := svc.CreateVault(vault.ID, owner.User.ID, dto.CreateVaultInvitationRequest{Email: "Agent@Example.Test", Permission: models.PermissionEditor})
			if err != nil {
				t.Fatalf("CreateVault invitation: %v", err)
			}
			if created.EmailSent == nil || *created.EmailSent != tc.emailSent {
				t.Fatalf("email_sent = %v, want %v", created.EmailSent, tc.emailSent)
			}
			var stored models.Invitation
			if err := db.First(&stored, created.ID).Error; err != nil {
				t.Fatalf("invitation was not persisted: %v", err)
			}
			mailedLink := "https://bonds.example.test/accept-invite?token=" + stored.Token
			if mailer.recipient != "agent@example.test" || !strings.Contains(mailer.body, mailedLink) {
				t.Fatalf("mail attempt recipient=%q body=%q", mailer.recipient, mailer.body)
			}
			// A delivered link stays in the mailbox: showing it to the inviter would
			// let them accept it in the invitee's name (PR #308 review).
			wantLink := ""
			if !tc.emailSent {
				wantLink = mailedLink
			}
			if created.InviteLink != wantLink || (stored.LinkDisclosedAt != nil) != !tc.emailSent {
				t.Fatalf("invite_link = %q disclosed=%v, want %q", created.InviteLink, stored.LinkDisclosedAt, wantLink)
			}

			pending, _, err := svc.ListVault(vault.ID, 1, 20)
			if err != nil || len(pending) != 1 || pending[0].InviteLink != wantLink || pending[0].EmailSent != nil {
				t.Fatalf("pending list = %+v, %v", pending, err)
			}
			preview, err := svc.Preview(stored.Token)
			if err != nil || preview.InviteLink != "" {
				t.Fatalf("public preview must not echo the link: %+v, %v", preview, err)
			}

			if err := db.Model(&stored).Update("expires_at", time.Now().Add(-time.Minute)).Error; err != nil {
				t.Fatal(err)
			}
			expired, _, err := svc.ListVault(vault.ID, 1, 20)
			if err != nil || len(expired) != 1 || expired[0].InviteLink != "" {
				t.Fatalf("expired invitation must not offer a dead link: %+v, %v", expired, err)
			}
			if err := db.Model(&models.Invitation{}).Where("id = ?", stored.ID).Update("expires_at", time.Now().Add(time.Hour)).Error; err != nil {
				t.Fatal(err)
			}

			if _, err := svc.Accept(dto.AcceptInvitationRequest{Token: stored.Token, FirstName: "Agent", Password: "password123"}, "en"); err != nil {
				t.Fatalf("Accept: %v", err)
			}
			login, err := auth.Login(dto.LoginRequest{Email: "agent@example.test", Password: "password123"})
			if err != nil {
				t.Fatalf("invited user cannot log in: %v", err)
			}
			var invitee models.User
			if err := db.First(&invitee, "id = ?", login.User.ID).Error; err != nil {
				t.Fatal(err)
			}
			if invitee.EmailVerifiedAt == nil || invitee.EmailOwnershipUnproven != !tc.emailSent {
				t.Fatalf("verified=%v unproven=%v, want unproven=%v", invitee.EmailVerifiedAt, invitee.EmailOwnershipUnproven, !tc.emailSent)
			}
			var membership models.UserVault
			if err := db.Where("vault_id = ? AND user_id = ?", vault.ID, login.User.ID).First(&membership).Error; err != nil || membership.Permission != models.PermissionEditor {
				t.Fatalf("invited role not applied: %+v, %v", membership, err)
			}
			accepted, _, err := svc.ListVault(vault.ID, 1, 20)
			if err != nil || len(accepted) != 1 || accepted[0].InviteLink != "" {
				t.Fatalf("accepted invitation still exposes its link: %+v, %v", accepted, err)
			}
		})
	}
}
