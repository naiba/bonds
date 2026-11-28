package handlers

import (
	"errors"
	"strconv"

	"github.com/labstack/echo/v5"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/middleware"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/pkg/response"
)

type InvitationHandler struct {
	invitationService *services.InvitationService
}

func NewInvitationHandler(invitationService *services.InvitationService) *InvitationHandler {
	return &InvitationHandler{invitationService: invitationService}
}

// List godoc
//
//	@Summary		List invitations
//	@Description	Return all invitations for the account
//	@Tags			invitations
//	@Produce		json
//	@Security		BearerAuth
//	@Param			page		query		integer	false	"Page number"
//	@Param			per_page	query		integer	false	"Items per page"
//	@Success		200			{object}	response.APIResponse{data=[]dto.InvitationResponse}
//	@Failure		401			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/settings/invitations [get]
func (h *InvitationHandler) List(c *echo.Context) error {
	accountID := middleware.GetAccountID(c)
	page, _ := strconv.Atoi(c.QueryParam("page"))
	perPage, _ := strconv.Atoi(c.QueryParam("per_page"))
	invitations, meta, err := h.invitationService.List(accountID, page, perPage)
	if err != nil {
		return response.InternalError(c, "err.failed_to_list_invitations")
	}
	return response.Paginated(c, invitations, meta)
}

// Create godoc
//
//	@Summary		Create an invitation
//	@Description	Create a new invitation and send it via email
//	@Tags			invitations
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			request	body		dto.CreateInvitationRequest	true	"Invitation details"
//	@Success		201		{object}	response.APIResponse{data=dto.InvitationResponse}
//	@Failure		400		{object}	response.APIResponse
//	@Failure		401		{object}	response.APIResponse
//	@Failure		422		{object}	response.APIResponse
//	@Failure		500		{object}	response.APIResponse
//	@Router			/settings/invitations [post]
func (h *InvitationHandler) Create(c *echo.Context) error {
	accountID := middleware.GetAccountID(c)
	userID := middleware.GetUserID(c)

	var req dto.CreateInvitationRequest
	if err := c.Bind(&req); err != nil {
		return response.BadRequest(c, "err.invalid_request_body", nil)
	}
	if err := validateRequest(req); err != nil {
		return response.ValidationError(c, map[string]string{"validation": err.Error()})
	}

	invitation, err := h.invitationService.Create(accountID, userID, req)
	if err != nil {
		if errors.Is(err, services.ErrUserAlreadyExists) {
			return response.BadRequest(c, "err.user_already_exists", nil)
		}
		return response.InternalError(c, "err.failed_to_create_invitation")
	}
	return response.Created(c, invitation)
}

// Delete godoc
//
//	@Summary		Delete an invitation
//	@Description	Delete an invitation by ID
//	@Tags			invitations
//	@Security		BearerAuth
//	@Param			id	path	integer	true	"Invitation ID"
//	@Success		204	"No Content"
//	@Failure		400	{object}	response.APIResponse
//	@Failure		401	{object}	response.APIResponse
//	@Failure		404	{object}	response.APIResponse
//	@Failure		500	{object}	response.APIResponse
//	@Router			/settings/invitations/{id} [delete]
func (h *InvitationHandler) Delete(c *echo.Context) error {
	accountID := middleware.GetAccountID(c)
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		return response.BadRequest(c, "err.invalid_invitation_id", nil)
	}

	if err := h.invitationService.Delete(uint(id), accountID); err != nil {
		if errors.Is(err, services.ErrInvitationNotFound) {
			return response.NotFound(c, "err.invitation_not_found")
		}
		return response.InternalError(c, "err.failed_to_delete_invitation")
	}
	return response.NoContent(c)
}

// Accept godoc
//
//	@Summary		Accept an invitation
//	@Description	Accept an invitation and create a new user account
//	@Tags			invitations
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.AcceptInvitationRequest	true	"Acceptance details"
//	@Success		200		{object}	response.APIResponse{data=dto.InvitationResponse}
//	@Failure		400		{object}	response.APIResponse
//	@Failure		404		{object}	response.APIResponse
//	@Failure		422		{object}	response.APIResponse
//	@Failure		500		{object}	response.APIResponse
//	@Router			/invitations/accept [post]
func (h *InvitationHandler) Accept(c *echo.Context) error {
	var req dto.AcceptInvitationRequest
	if err := c.Bind(&req); err != nil {
		return response.BadRequest(c, "err.invalid_request_body", nil)
	}
	if err := validateRequest(req); err != nil {
		return response.ValidationError(c, map[string]string{"validation": err.Error()})
	}

	locale := middleware.GetLocale(c)
	invitation, err := h.invitationService.Accept(req, locale)
	if err != nil {
		if errors.Is(err, services.ErrInvitationNotFound) {
			return response.NotFound(c, "err.invitation_not_found")
		}
		if errors.Is(err, services.ErrInvitationExpired) {
			return response.BadRequest(c, "err.invitation_expired", nil)
		}
		if errors.Is(err, services.ErrExistingUserLoginRequired) {
			return response.Conflict(c, "err.invitation_login_required")
		}
		if errors.Is(err, services.ErrInvitationResendRequired) {
			return response.Conflict(c, "err.invitation_resend_required")
		}
		return response.InternalError(c, "err.failed_to_accept_invitation")
	}
	return response.OK(c, invitation)
}

// Preview godoc
//
//	@Summary	Preview a pending invitation
//	@Tags	invitations
//	@Param	token	path	string	true	"Invitation token"
//	@Success	200	{object}	response.APIResponse{data=dto.InvitationResponse}
//	@Router	/invitations/{token} [get]
func (h *InvitationHandler) Preview(c *echo.Context) error {
	invitation, err := h.invitationService.Preview(c.Param("token"))
	if errors.Is(err, services.ErrInvitationResendRequired) {
		return response.Conflict(c, "err.invitation_resend_required")
	}
	if err != nil {
		return response.NotFound(c, "err.invitation_not_found")
	}
	return response.OK(c, invitation)
}

// AcceptExisting godoc
//
//	@Summary	Accept an invitation using the current user's credentials
//	@Tags	invitations
//	@Security	BearerAuth
//	@Param	request	body	dto.AcceptExistingInvitationRequest	true	"Invitation token"
//	@Success	200	{object}	response.APIResponse{data=dto.InvitationResponse}
//	@Router	/invitations/accept-existing [post]
func (h *InvitationHandler) AcceptExisting(c *echo.Context) error {
	var req dto.AcceptExistingInvitationRequest
	if err := c.Bind(&req); err != nil {
		return response.BadRequest(c, "err.invalid_request_body", nil)
	}
	if err := validateRequest(req); err != nil {
		return response.ValidationError(c, map[string]string{"validation": err.Error()})
	}
	invitation, err := h.invitationService.AcceptExisting(req.Token, middleware.GetUserID(c))
	if err != nil {
		if errors.Is(err, services.ErrInvitationIdentityMismatch) {
			return response.Forbidden(c, "err.invitation_identity_mismatch")
		}
		if errors.Is(err, services.ErrInvitationNotFound) {
			return response.NotFound(c, "err.invitation_not_found")
		}
		return response.InternalError(c, "err.failed_to_accept_invitation")
	}
	return response.OK(c, invitation)
}

// Resend godoc
//
//	@Summary		Resend an account invitation
//	@Description	Rotate the invitation token and email it again. Links shown earlier stop working.
//	@Tags			invitations
//	@Security		BearerAuth
//	@Param			id	path		integer	true	"Invitation ID"
//	@Success		200	{object}	response.APIResponse{data=dto.InvitationResponse}
//	@Failure		404	{object}	response.APIResponse
//	@Router			/settings/invitations/{id}/resend [post]
func (h *InvitationHandler) Resend(c *echo.Context) error {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		return response.BadRequest(c, "err.invalid_invitation_id", nil)
	}
	item, err := h.invitationService.Resend(uint(id), middleware.GetAccountID(c))
	return invitationLinkResult(c, item, err)
}

// CopyLink godoc
//
//	@Summary		Show the link of a pending account invitation
//	@Description	Records that the link was disclosed to the inviter. Rejected while the instance requires email verification.
//	@Tags			invitations
//	@Security		BearerAuth
//	@Param			id	path		integer	true	"Invitation ID"
//	@Success		200	{object}	response.APIResponse{data=dto.InvitationResponse}
//	@Failure		403	{object}	response.APIResponse
//	@Failure		404	{object}	response.APIResponse
//	@Router			/settings/invitations/{id}/link [post]
func (h *InvitationHandler) CopyLink(c *echo.Context) error {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		return response.BadRequest(c, "err.invalid_invitation_id", nil)
	}
	item, err := h.invitationService.CopyLink(uint(id), middleware.GetAccountID(c))
	return invitationLinkResult(c, item, err)
}

// ResendVault godoc
//
//	@Summary	Resend a vault invitation
//	@Tags	invitations
//	@Security	BearerAuth
//	@Param	vault_id	path	string	true	"Vault ID"
//	@Param	id	path	integer	true	"Invitation ID"
//	@Success	200	{object}	response.APIResponse{data=dto.InvitationResponse}
//	@Router	/vaults/{vault_id}/settings/invitations/{id}/resend [post]
func (h *InvitationHandler) ResendVault(c *echo.Context) error {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		return response.BadRequest(c, "err.invalid_invitation_id", nil)
	}
	item, err := h.invitationService.ResendVault(uint(id), c.Param("vault_id"))
	return invitationLinkResult(c, item, err)
}

// CopyVaultLink godoc
//
//	@Summary	Show the link of a pending vault invitation
//	@Tags	invitations
//	@Security	BearerAuth
//	@Param	vault_id	path	string	true	"Vault ID"
//	@Param	id	path	integer	true	"Invitation ID"
//	@Success	200	{object}	response.APIResponse{data=dto.InvitationResponse}
//	@Router	/vaults/{vault_id}/settings/invitations/{id}/link [post]
func (h *InvitationHandler) CopyVaultLink(c *echo.Context) error {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		return response.BadRequest(c, "err.invalid_invitation_id", nil)
	}
	item, err := h.invitationService.CopyVaultLink(uint(id), c.Param("vault_id"))
	return invitationLinkResult(c, item, err)
}

func invitationLinkResult(c *echo.Context, item *dto.InvitationResponse, err error) error {
	if errors.Is(err, services.ErrInvitationNotFound) {
		return response.NotFound(c, "err.invitation_not_found")
	}
	if errors.Is(err, services.ErrInvitationExpired) {
		return response.BadRequest(c, "err.invitation_expired", nil)
	}
	if errors.Is(err, services.ErrInvitationLinkUnavailable) {
		return response.Forbidden(c, "err.invitation_link_unavailable")
	}
	if err != nil {
		return response.InternalError(c, "err.failed_to_create_invitation")
	}
	return response.OK(c, item)
}

// ListVault godoc
//
//	@Summary	List invitations to a vault
//	@Tags	invitations
//	@Security	BearerAuth
//	@Param	vault_id	path	string	true	"Vault ID"
//	@Success	200	{object}	response.APIResponse{data=[]dto.InvitationResponse}
//	@Router	/vaults/{vault_id}/settings/invitations [get]
func (h *InvitationHandler) ListVault(c *echo.Context) error {
	page, _ := strconv.Atoi(c.QueryParam("page"))
	perPage, _ := strconv.Atoi(c.QueryParam("per_page"))
	items, meta, err := h.invitationService.ListVault(c.Param("vault_id"), page, perPage)
	if err != nil {
		return response.InternalError(c, "err.failed_to_list_invitations")
	}
	return response.Paginated(c, items, meta)
}

// CreateVault godoc
//
//	@Summary	Invite a user to a specific vault
//	@Tags	invitations
//	@Security	BearerAuth
//	@Param	vault_id	path	string	true	"Vault ID"
//	@Param	request	body	dto.CreateVaultInvitationRequest	true	"Invitation"
//	@Success	201	{object}	response.APIResponse{data=dto.InvitationResponse}
//	@Router	/vaults/{vault_id}/settings/invitations [post]
func (h *InvitationHandler) CreateVault(c *echo.Context) error {
	var req dto.CreateVaultInvitationRequest
	if err := c.Bind(&req); err != nil {
		return response.BadRequest(c, "err.invalid_request_body", nil)
	}
	if err := validateRequest(req); err != nil {
		return response.ValidationError(c, map[string]string{"validation": err.Error()})
	}
	item, err := h.invitationService.CreateVault(c.Param("vault_id"), middleware.GetUserID(c), req)
	if err != nil {
		if errors.Is(err, services.ErrUserAlreadyInVault) {
			return response.Conflict(c, "err.user_already_in_vault")
		}
		if errors.Is(err, services.ErrInvitationForbidden) {
			return response.Forbidden(c, "err.insufficient_permissions_short")
		}
		return response.InternalError(c, "err.failed_to_create_invitation")
	}
	return response.Created(c, item)
}

// DeleteVault godoc
//
//	@Summary	Cancel a vault invitation
//	@Tags	invitations
//	@Security	BearerAuth
//	@Param	vault_id	path	string	true	"Vault ID"
//	@Param	id	path	integer	true	"Invitation ID"
//	@Success	204	"No Content"
//	@Router	/vaults/{vault_id}/settings/invitations/{id} [delete]
func (h *InvitationHandler) DeleteVault(c *echo.Context) error {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		return response.BadRequest(c, "err.invalid_invitation_id", nil)
	}
	if err := h.invitationService.DeleteVault(uint(id), c.Param("vault_id")); err != nil {
		if errors.Is(err, services.ErrInvitationNotFound) {
			return response.NotFound(c, "err.invitation_not_found")
		}
		return response.InternalError(c, "err.failed_to_delete_invitation")
	}
	return response.NoContent(c)
}
