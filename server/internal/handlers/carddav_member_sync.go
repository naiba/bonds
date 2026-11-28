package handlers

import (
	"errors"

	"github.com/labstack/echo/v5"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/middleware"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/pkg/response"
)

type CardDAVMemberSyncHandler struct {
	service *services.CardDAVMemberSyncService
}

func NewCardDAVMemberSyncHandler(service *services.CardDAVMemberSyncService) *CardDAVMemberSyncHandler {
	return &CardDAVMemberSyncHandler{service: service}
}

// Get godoc
//
//	@Summary		Get my CardDAV sync settings for a vault
//	@Description	Return the current member's own CardDAV label filter and synchronized fields, plus the vault labels to choose from
//	@ID				CarddavSyncGet
//	@Tags			carddav-sync
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string	true	"Vault ID"
//	@Success		200			{object}	response.APIResponse{data=dto.CardDAVMemberSyncResponse}
//	@Failure		401			{object}	response.APIResponse
//	@Failure		403			{object}	response.APIResponse
//	@Failure		404			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/carddav-sync [get]
func (h *CardDAVMemberSyncHandler) Get(c *echo.Context) error {
	settings, err := h.service.Get(c.Param("vault_id"), middleware.GetUserID(c))
	if err != nil {
		if errors.Is(err, services.ErrVaultUserNotFound) {
			return response.NotFound(c, "err.vault_not_found")
		}
		return response.InternalError(c, "err.failed_to_get_vault_settings")
	}
	return response.OK(c, settings)
}

// Update godoc
//
//	@Summary		Update my CardDAV sync settings for a vault
//	@Description	Set the current member's own CardDAV label filter and synchronized fields; other members are unaffected
//	@ID				CarddavSyncUpdate
//	@Tags			carddav-sync
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string								true	"Vault ID"
//	@Param			request		body		dto.UpdateCardDAVMemberSyncRequest	true	"CardDAV sync settings"
//	@Success		200			{object}	response.APIResponse{data=dto.CardDAVMemberSyncResponse}
//	@Failure		400			{object}	response.APIResponse
//	@Failure		401			{object}	response.APIResponse
//	@Failure		403			{object}	response.APIResponse
//	@Failure		404			{object}	response.APIResponse
//	@Failure		422			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/carddav-sync [put]
func (h *CardDAVMemberSyncHandler) Update(c *echo.Context) error {
	var req dto.UpdateCardDAVMemberSyncRequest
	if err := c.Bind(&req); err != nil {
		return response.BadRequest(c, "err.invalid_request_body", nil)
	}
	settings, err := h.service.Update(c.Param("vault_id"), middleware.GetUserID(c), req)
	if err != nil {
		if errors.Is(err, services.ErrInvalidCardDAVMemberSync) {
			return response.ValidationError(c, map[string]string{"carddav_sync": err.Error()})
		}
		if errors.Is(err, services.ErrVaultUserNotFound) {
			return response.NotFound(c, "err.vault_not_found")
		}
		return response.InternalError(c, "err.failed_to_update_vault_settings")
	}
	return response.OK(c, settings)
}
