package services

import (
	"errors"
	"testing"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/testutil"
)

// A password setup link handed to the admin lets the admin choose the
// password, so using it must not prove the email belongs to the new user.
// Otherwise the real owner's later OAuth sign-in would be linked into an
// account whose password the admin knows. A mailed link still proves it.
func TestAdminPasswordSetupLinkOwnershipFollowsWhoReceivedIt(t *testing.T) {
	cases := []struct {
		name          string
		mailErr       error
		wantUnproven  bool
		wantOAuthLink bool
	}{
		{name: "not configured", mailErr: ErrMailerNotConfigured, wantUnproven: true, wantOAuthLink: false},
		{name: "failing", mailErr: errors.New("SMTP unreachable"), wantUnproven: true, wantOAuthLink: false},
		{name: "delivered", mailErr: nil, wantUnproven: false, wantOAuthLink: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := testutil.SetupTestDB(t)
			mailer := &capturedCredentialMailer{err: tc.mailErr}
			credentials := NewCredentialActionService(db, mailer, "http://example.test", nil)
			admin := NewAdminService(db, t.TempDir())
			admin.SetCredentialActions(credentials)
			created, err := admin.CreateUser(dto.AdminCreateUserRequest{Email: "owner@example.test", FirstName: "Owner"})
			if err != nil {
				t.Fatal(err)
			}
			if err := credentials.Complete(credentialToken(t, mailer), "chosenpass1"); err != nil {
				t.Fatal(err)
			}
			var user models.User
			if err := db.First(&user, "id = ?", created.ID).Error; err != nil {
				t.Fatal(err)
			}
			if user.EmailVerifiedAt == nil {
				t.Fatal("completed setup must keep feature access (email_verified_at set)")
			}
			if user.EmailOwnershipUnproven != tc.wantUnproven {
				t.Fatalf("email_ownership_unproven = %v, want %v", user.EmailOwnershipUnproven, tc.wantUnproven)
			}

			_, _, err = NewOAuthService(db, testutil.TestJWTConfig()).FindOrCreateUser("github", "gh-owner", "owner@example.test", true, "Owner", "en")
			var linkedTokens int64
			db.Model(&models.UserToken{}).Where("user_id = ?", user.ID).Count(&linkedTokens)
			if tc.wantOAuthLink {
				if err != nil || linkedTokens != 1 {
					t.Fatalf("mailed setup proves ownership, OAuth should link: err=%v tokens=%d", err, linkedTokens)
				}
				return
			}
			if !errors.Is(err, ErrOAuthAccountNotLinked) || linkedTokens != 0 {
				t.Fatalf("disclosed setup link must not let OAuth auto-link: err=%v tokens=%d", err, linkedTokens)
			}
			if _, err := NewAuthService(db, testutil.TestJWTConfig()).Login(dto.LoginRequest{Email: "owner@example.test", Password: "chosenpass1"}); err != nil {
				t.Fatalf("rejected OAuth login must leave the password usable: %v", err)
			}

			// A reset link that really reaches the mailbox proves ownership later.
			mailer.err = nil
			if err := admin.SendPasswordReset(user.ID); err != nil {
				t.Fatal(err)
			}
			if err := credentials.Complete(credentialToken(t, mailer), "ownerpass22"); err != nil {
				t.Fatal(err)
			}
			db.First(&user, "id = ?", created.ID)
			if user.EmailOwnershipUnproven {
				t.Fatal("a mailed password reset must prove email ownership")
			}
		})
	}
}
