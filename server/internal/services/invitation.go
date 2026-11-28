package services

import (
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/i18n"
	"github.com/naiba/bonds/internal/models"
	userTimezone "github.com/naiba/bonds/internal/timezone"
	"github.com/naiba/bonds/pkg/response"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

var (
	ErrInvitationNotFound         = errors.New("invitation not found")
	ErrInvitationExpired          = errors.New("invitation expired")
	ErrUserAlreadyExists          = errors.New("user already exists in this account")
	ErrExistingUserLoginRequired  = errors.New("existing user must log in to accept invitation")
	ErrInvitationIdentityMismatch = errors.New("invitation is addressed to another user")
	ErrInvitationForbidden        = errors.New("cannot invite to this vault")
	// ErrInvitationLinkUnavailable: the instance requires email verification, so
	// the accept link may only travel by email and is never shown to the inviter.
	ErrInvitationLinkUnavailable = errors.New("invite link is only sent by email while email verification is required")
	// ErrInvitationResendRequired: the link was shown to the inviter before the
	// instance started requiring verification, so it no longer proves anything.
	ErrInvitationResendRequired = errors.New("invite link was shared outside email; ask the inviter to resend the invitation")
)

type InvitationService struct {
	db       *gorm.DB
	mailer   Mailer
	appURL   string
	settings *SystemSettingService
	auth     *AuthService
}

func NewInvitationService(db *gorm.DB, mailer Mailer, appURL string) *InvitationService {
	return &InvitationService{db: db, mailer: mailer, appURL: appURL}
}

func (s *InvitationService) SetSystemSettings(settings *SystemSettingService) {
	s.settings = settings
}

// SetAuthService lets invitations follow the instance's effective email
// verification rule (auth.require_email_verification on and SMTP configured).
func (s *InvitationService) SetAuthService(auth *AuthService) {
	s.auth = auth
}

func (s *InvitationService) emailVerificationRequired() bool {
	return s.auth != nil && s.auth.isEmailVerificationRequired()
}

func (s *InvitationService) getAppURL() string {
	if s.settings != nil {
		return s.settings.GetWithDefault("app.url", s.appURL)
	}
	return s.appURL
}

func (s *InvitationService) Create(accountID, createdBy string, req dto.CreateInvitationRequest) (*dto.InvitationResponse, error) {
	var existing int64
	if err := s.db.Model(&models.AccountMembership{}).
		Joins("JOIN users ON users.id = account_memberships.user_id").
		Where("LOWER(users.email) = LOWER(?) AND account_memberships.account_id = ?", strings.TrimSpace(req.Email), accountID).
		Count(&existing).Error; err != nil {
		return nil, err
	}
	if existing > 0 {
		return nil, ErrUserAlreadyExists
	}
	// Account membership has two roles (administrator/member), independent of
	// vault permissions. All invitations start as members; an administrator may
	// explicitly promote a member after acceptance.
	return s.create(accountID, nil, createdBy, req.Email, models.PermissionViewer)
}

func (s *InvitationService) CreateVault(vaultID, createdBy string, req dto.CreateVaultInvitationRequest) (*dto.InvitationResponse, error) {
	var vault models.Vault
	if err := s.db.Select("account_id").First(&vault, "id = ?", vaultID).Error; err != nil {
		return nil, ErrInvitationForbidden
	}
	var count int64
	if err := s.db.Model(&models.UserVault{}).
		Where("vault_id = ? AND user_id = ? AND permission <= ?", vaultID, createdBy, models.PermissionManager).
		Count(&count).Error; err != nil {
		return nil, err
	}
	if count != 1 {
		return nil, ErrInvitationForbidden
	}
	var existing int64
	if err := s.db.Model(&models.UserVault{}).
		Joins("JOIN users ON users.id = user_vault.user_id").
		Where("user_vault.vault_id = ? AND LOWER(users.email) = LOWER(?)", vaultID, strings.TrimSpace(req.Email)).
		Count(&existing).Error; err != nil {
		return nil, err
	}
	if existing != 0 {
		return nil, ErrUserAlreadyInVault
	}
	return s.create(vault.AccountID, &vaultID, createdBy, req.Email, req.Permission)
}

func (s *InvitationService) create(accountID string, vaultID *string, createdBy, email string, permission int) (*dto.InvitationResponse, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if permission == 0 {
		permission = models.PermissionViewer
	}
	if permission != models.PermissionManager && permission != models.PermissionEditor && permission != models.PermissionViewer {
		return nil, ErrInvitationForbidden
	}
	token := uuid.New().String()
	invitation := models.Invitation{
		AccountID:  accountID,
		VaultID:    vaultID,
		Email:      email,
		Token:      token,
		Permission: permission,
		ExpiresAt:  time.Now().Add(7 * 24 * time.Hour),
		CreatedBy:  createdBy,
	}

	if err := s.db.Transaction(func(tx *gorm.DB) error {
		query := tx.Where("account_id = ? AND LOWER(email) = ? AND accepted_at IS NULL", accountID, email)
		if vaultID == nil {
			query = query.Where("vault_id IS NULL")
		} else {
			query = query.Where("vault_id = ?", *vaultID)
		}
		if err := query.Delete(&models.Invitation{}).Error; err != nil {
			return err
		}
		return tx.Create(&invitation).Error
	}); err != nil {
		return nil, err
	}
	return s.deliver(&invitation), nil
}

// deliver mails the accept link and reports the outcome.
// Issue #306: sending used to run inside the transaction, so instances without
// (working) SMTP lost every invitation. The invitation is always kept.
// PR #308: when the instance requires email verification the link travels by
// email only, even if sending fails (the inviter can resend). Otherwise a
// failed delivery hands the link to the inviter, recorded as disclosed first:
// accepting a link the inviter saw proves nothing about who owns the address.
func (s *InvitationService) deliver(invitation *models.Invitation) *dto.InvitationResponse {
	inviteLink := invitationAcceptLink(s.getAppURL(), invitation.Token)
	// Localize on the inviter's locale, not the invitee's: the invitee has no
	// account yet so no stored preference exists. The inviter at least
	// understands the language they themselves chose, and is the one who can
	// re-send a different version if needed.
	locale := i18n.Default
	var creator models.User
	if err := s.db.Select("locale").Where("id = ?", invitation.CreatedBy).First(&creator).Error; err == nil && creator.Locale != "" {
		locale = creator.Locale
	}
	subject := i18n.T(locale, "email.invitation.subject")
	bodyKey := "email.invitation.body"
	if invitation.VaultID != nil {
		bodyKey = "email.vault_invitation.body"
	}
	body := i18n.Tt(locale, bodyKey, map[string]string{"link": inviteLink})

	emailSent := true
	resp := toInvitationResponse(invitation)
	if sendErr := s.mailer.Send(invitation.Email, subject, body); sendErr != nil {
		log.Printf("[InvitationService] invitation email %d not sent: %v", invitation.ID, sendErr)
		emailSent = false
		if !s.emailVerificationRequired() {
			if err := s.disclose(invitation); err != nil {
				log.Printf("[InvitationService] invitation link %d withheld: %v", invitation.ID, err)
			} else {
				resp.InviteLink = inviteLink
			}
		}
	}
	resp.EmailSent = &emailSent
	resp.CanCopyLink = !s.emailVerificationRequired()
	return &resp
}

func (s *InvitationService) disclose(invitation *models.Invitation) error {
	if invitation.LinkDisclosedAt != nil {
		return nil
	}
	now := time.Now()
	if err := s.db.Model(invitation).Update("link_disclosed_at", now).Error; err != nil {
		return err
	}
	invitation.LinkDisclosedAt = &now
	return nil
}

// scopedPending finds an unaccepted invitation in the account or vault scope.
// Expired invitations are included so they can still be resent.
func (s *InvitationService) scopedPending(id uint, accountID string, vaultID *string) (*models.Invitation, error) {
	query := s.db.Where("id = ? AND accepted_at IS NULL", id)
	if vaultID == nil {
		query = query.Where("account_id = ? AND vault_id IS NULL", accountID)
	} else {
		query = query.Where("vault_id = ?", *vaultID)
	}
	var invitation models.Invitation
	if err := query.First(&invitation).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrInvitationNotFound
		}
		return nil, err
	}
	return &invitation, nil
}

// CopyLink explicitly shows a pending invitation's link to the inviter and
// records the disclosure. Only allowed while verification is not required.
func (s *InvitationService) CopyLink(id uint, accountID string) (*dto.InvitationResponse, error) {
	return s.copyLink(id, accountID, nil)
}

func (s *InvitationService) CopyVaultLink(id uint, vaultID string) (*dto.InvitationResponse, error) {
	return s.copyLink(id, "", &vaultID)
}

func (s *InvitationService) copyLink(id uint, accountID string, vaultID *string) (*dto.InvitationResponse, error) {
	if s.emailVerificationRequired() {
		return nil, ErrInvitationLinkUnavailable
	}
	invitation, err := s.scopedPending(id, accountID, vaultID)
	if err != nil {
		return nil, err
	}
	if !invitation.ExpiresAt.After(time.Now()) {
		return nil, ErrInvitationExpired
	}
	if err := s.disclose(invitation); err != nil {
		return nil, err
	}
	resp := toInvitationResponse(invitation)
	resp.InviteLink = invitationAcceptLink(s.getAppURL(), invitation.Token)
	resp.CanCopyLink = true
	return &resp, nil
}

// Resend issues a fresh token and mails it. Rotating the token retires any
// link shown earlier, so a resent invitation is accepted only through the new
// email (or a newly disclosed link when verification is not required).
func (s *InvitationService) Resend(id uint, accountID string) (*dto.InvitationResponse, error) {
	return s.resend(id, accountID, nil)
}

func (s *InvitationService) ResendVault(id uint, vaultID string) (*dto.InvitationResponse, error) {
	return s.resend(id, "", &vaultID)
}

func (s *InvitationService) resend(id uint, accountID string, vaultID *string) (*dto.InvitationResponse, error) {
	invitation, err := s.scopedPending(id, accountID, vaultID)
	if err != nil {
		return nil, err
	}
	invitation.Token = uuid.New().String()
	invitation.ExpiresAt = time.Now().Add(7 * 24 * time.Hour)
	invitation.LinkDisclosedAt = nil
	if err := s.db.Model(invitation).Select("token", "expires_at", "link_disclosed_at").Updates(invitation).Error; err != nil {
		return nil, err
	}
	return s.deliver(invitation), nil
}

func (s *InvitationService) Accept(req dto.AcceptInvitationRequest, locale string) (*dto.InvitationResponse, error) {
	invitation, err := s.pendingInvitation(req.Token)
	if err != nil {
		return nil, err
	}
	var existing models.User
	err = s.db.Where("LOWER(email) = LOWER(?)", invitation.Email).First(&existing).Error
	if err == nil {
		return nil, ErrExistingUserLoginRequired
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}

	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		return nil, err
	}

	hashedStr := string(hashedPassword)
	now := time.Now()
	defaultTimezone := userTimezone.Default
	// 只有链接仅经邮件送达时，接受它才证明邮箱归属。邀请人见过的链接只会在实例
	// 不要求邮箱验证时出现（pendingInvitation 已拒绝验证开启后的旧披露链接），
	// 此时按自助注册规则直接可用，但归属仍记为未证明，防止 OAuth 自动绑定预劫持。
	ownershipUnproven := invitation.LinkDisclosedAt != nil
	var user models.User

	err = s.db.Transaction(func(tx *gorm.DB) error {
		homeAccountID := invitation.AccountID
		if invitation.VaultID != nil {
			// A vault-only invitation must never turn its account into the new
			// user's home account: home-account auth includes account settings.
			home := models.Account{}
			if err := tx.Create(&home).Error; err != nil {
				return err
			}
			homeAccountID = home.ID
		}
		user = models.User{
			AccountID:            homeAccountID,
			FirstName:            strPtrOrNil(req.FirstName),
			LastName:             strPtrOrNil(req.LastName),
			Email:                invitation.Email,
			Password:             &hashedStr,
			Timezone:             &defaultTimezone,
			Locale:               locale,
			InvitationCode:       &invitation.Token,
			InvitationAcceptedAt: &now,
			EmailVerifiedAt:      &now,
			// 若把邀请人见过的链接按已证明处理，邀请人可替别人的邮箱设密码，再让真正的
			// 主人第三方登录时被自动绑定进这个账号（预劫持），见 User.EmailOwnershipUnproven。
			EmailOwnershipUnproven: ownershipUnproven,
			IsAccountAdministrator: invitation.VaultID != nil,
		}
		if err := tx.Create(&user).Error; err != nil {
			return err
		}
		if invitation.VaultID != nil {
			if err := tx.Create(&models.AccountMembership{AccountID: homeAccountID, UserID: user.ID, IsAdmin: true}).Error; err != nil {
				return err
			}
			if err := models.SeedAccountDefaults(tx, homeAccountID, user.ID, user.Email, locale); err != nil {
				return err
			}
		} else {
			if err := models.SeedUserNotificationChannel(tx, user.ID, user.Email, locale); err != nil {
				return err
			}
		}
		return s.grantInvitation(tx, invitation, &user, now)
	})
	if err != nil {
		return nil, err
	}
	resp := toInvitationResponse(invitation)
	return &resp, nil
}

func (s *InvitationService) AcceptExisting(token, userID string) (*dto.InvitationResponse, error) {
	var resp dto.InvitationResponse
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var invitation models.Invitation
		if err := tx.Where("token = ? AND accepted_at IS NULL AND expires_at > ?", token, time.Now()).First(&invitation).Error; err != nil {
			return ErrInvitationNotFound
		}
		var user models.User
		if err := tx.First(&user, "id = ?", userID).Error; err != nil {
			return ErrInvitationIdentityMismatch
		}
		if user.EmailVerifiedAt == nil || !strings.EqualFold(user.Email, invitation.Email) {
			return ErrInvitationIdentityMismatch
		}
		if err := s.grantInvitation(tx, &invitation, &user, time.Now()); err != nil {
			return err
		}
		resp = toInvitationResponse(&invitation)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

func (s *InvitationService) pendingInvitation(token string) (*models.Invitation, error) {
	var invitation models.Invitation
	if err := s.db.Where("token = ?", token).First(&invitation).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrInvitationNotFound
		}
		return nil, err
	}
	if invitation.AcceptedAt != nil {
		return nil, ErrInvitationNotFound
	}
	if time.Now().After(invitation.ExpiresAt) {
		return nil, ErrInvitationExpired
	}
	// 验证开启前披露给邀请人的链接，在验证开启后不能再用于新建账号，否则等于绕过验证。
	if invitation.LinkDisclosedAt != nil && s.emailVerificationRequired() {
		return nil, ErrInvitationResendRequired
	}
	return &invitation, nil
}

func (s *InvitationService) grantInvitation(tx *gorm.DB, invitation *models.Invitation, user *models.User, now time.Time) error {
	claim := tx.Model(&models.Invitation{}).
		Where("id = ? AND accepted_at IS NULL AND expires_at > ?", invitation.ID, now).
		Update("accepted_at", now)
	if claim.Error != nil {
		return claim.Error
	}
	if claim.RowsAffected != 1 {
		return ErrInvitationNotFound
	}
	if invitation.VaultID != nil {
		var vault models.Vault
		if err := tx.Select("account_id").First(&vault, "id = ?", *invitation.VaultID).Error; err != nil || vault.AccountID != invitation.AccountID {
			return ErrInvitationNotFound
		}
		var count int64
		if err := tx.Model(&models.UserVault{}).Where("vault_id = ? AND user_id = ?", *invitation.VaultID, user.ID).Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			if err := tx.Create(&models.UserVault{UserID: user.ID, VaultID: *invitation.VaultID, Permission: invitation.Permission}).Error; err != nil {
				return err
			}
			if err := scheduleAllVaultUserRemindersForNewMember(tx, *invitation.VaultID, user.ID, now); err != nil {
				return err
			}
		}
	} else {
		membership := models.AccountMembership{AccountID: invitation.AccountID, UserID: user.ID}
		if err := tx.Where("account_id = ? AND user_id = ?", invitation.AccountID, user.ID).
			FirstOrCreate(&membership).Error; err != nil {
			return err
		}
	}
	invitation.AcceptedAt = &now
	return nil
}

func (s *InvitationService) List(accountID string, page, perPage int) ([]dto.InvitationResponse, response.Meta, error) {
	query := s.db.Where("account_id = ? AND vault_id IS NULL", accountID)
	return s.list(query, page, perPage)
}

func (s *InvitationService) ListVault(vaultID string, page, perPage int) ([]dto.InvitationResponse, response.Meta, error) {
	return s.list(s.db.Where("vault_id = ?", vaultID), page, perPage)
}

func (s *InvitationService) list(query *gorm.DB, page, perPage int) ([]dto.InvitationResponse, response.Meta, error) {

	var total int64
	if err := query.Model(&models.Invitation{}).Count(&total).Error; err != nil {
		return nil, response.Meta{}, err
	}

	if page < 1 {
		page = 1
	}
	if perPage < 1 {
		perPage = 20
	}
	offset := (page - 1) * perPage

	var invitations []models.Invitation
	if err := query.Order("created_at DESC").Offset(offset).Limit(perPage).Find(&invitations).Error; err != nil {
		return nil, response.Meta{}, err
	}
	result := make([]dto.InvitationResponse, len(invitations))
	appURL := s.getAppURL()
	linksAllowed := !s.emailVerificationRequired()
	now := time.Now()
	for i, inv := range invitations {
		result[i] = toInvitationResponse(&inv)
		pending := inv.AcceptedAt == nil && inv.ExpiresAt.After(now)
		result[i].CanCopyLink = pending && linksAllowed
		if pending && linksAllowed && inv.LinkDisclosedAt != nil {
			result[i].InviteLink = invitationAcceptLink(appURL, inv.Token)
		}
	}

	meta := response.Meta{
		Page:       page,
		PerPage:    perPage,
		Total:      total,
		TotalPages: int(math.Ceil(float64(total) / float64(perPage))),
	}
	return result, meta, nil
}

func (s *InvitationService) Delete(id uint, accountID string) error {
	var invitation models.Invitation
	if err := s.db.Where("id = ? AND account_id = ? AND vault_id IS NULL", id, accountID).First(&invitation).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrInvitationNotFound
		}
		return err
	}
	if invitation.AcceptedAt != nil {
		return ErrInvitationNotFound
	}
	return s.db.Delete(&invitation).Error
}

func (s *InvitationService) DeleteVault(id uint, vaultID string) error {
	var invitation models.Invitation
	if err := s.db.Where("id = ? AND vault_id = ? AND accepted_at IS NULL", id, vaultID).First(&invitation).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrInvitationNotFound
		}
		return err
	}
	return s.db.Delete(&invitation).Error
}

func (s *InvitationService) Preview(token string) (*dto.InvitationResponse, error) {
	invitation, err := s.pendingInvitation(token)
	if err != nil {
		return nil, err
	}
	resp := toInvitationResponse(invitation)
	return &resp, nil
}

func toInvitationResponse(inv *models.Invitation) dto.InvitationResponse {
	return dto.InvitationResponse{
		ID:         inv.ID,
		Email:      inv.Email,
		VaultID:    inv.VaultID,
		Permission: inv.Permission,
		ExpiresAt:  inv.ExpiresAt,
		AcceptedAt: inv.AcceptedAt,
		CreatedAt:  inv.CreatedAt,
	}
}

func invitationAcceptLink(appURL, token string) string {
	return fmt.Sprintf("%s/accept-invite?token=%s", appURL, token)
}
