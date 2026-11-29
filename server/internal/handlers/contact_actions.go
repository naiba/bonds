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

type ContactActionHandler struct {
	svc *services.ContactActionService
}

func NewContactActionHandler(svc *services.ContactActionService) *ContactActionHandler {
	return &ContactActionHandler{svc: svc}
}

// List godoc
//
//	@Summary		List contact actions
//	@Description	Return the account's contact action link templates
//	@Tags			contact-actions
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{object}	response.APIResponse{data=[]dto.ContactActionResponse}
//	@Failure		401	{object}	response.APIResponse
//	@Failure		500	{object}	response.APIResponse
//	@Router			/settings/personalize/contact-actions [get]
func (h *ContactActionHandler) List(c *echo.Context) error {
	actions, err := h.svc.List(middleware.GetAccountID(c))
	if err != nil {
		return response.InternalError(c, "err.failed_to_list_entities")
	}
	return response.OK(c, actions)
}

// Create godoc
//
//	@Summary		Create a contact action
//	@Description	Create a link template opened from contact pages. Placeholders: {first_name}, {middle_name}, {last_name}, {nickname}, {name}, {email}, {phone}
//	@Tags			contact-actions
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			request	body		dto.ContactActionRequest	true	"Contact action"
//	@Success		201		{object}	response.APIResponse{data=dto.ContactActionResponse}
//	@Failure		400		{object}	response.APIResponse
//	@Failure		401		{object}	response.APIResponse
//	@Failure		403		{object}	response.APIResponse
//	@Failure		422		{object}	response.APIResponse
//	@Failure		500		{object}	response.APIResponse
//	@Router			/settings/personalize/contact-actions [post]
func (h *ContactActionHandler) Create(c *echo.Context) error {
	var req dto.ContactActionRequest
	if err := c.Bind(&req); err != nil {
		return response.BadRequest(c, "err.invalid_request_body", nil)
	}
	if err := validateRequest(req); err != nil {
		return response.ValidationError(c, map[string]string{"validation": err.Error()})
	}
	action, err := h.svc.Create(middleware.GetAccountID(c), req)
	if err != nil {
		if errors.Is(err, services.ErrInvalidContactActionURLTemplate) {
			return response.BadRequest(c, "err.invalid_contact_action_url_template", nil)
		}
		return response.InternalError(c, "err.failed_to_create_entity")
	}
	return response.Created(c, action)
}

// Update godoc
//
//	@Summary		Update a contact action
//	@Tags			contact-actions
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id		path		integer						true	"Contact action ID"
//	@Param			request	body		dto.ContactActionRequest	true	"Contact action"
//	@Success		200		{object}	response.APIResponse{data=dto.ContactActionResponse}
//	@Failure		400		{object}	response.APIResponse
//	@Failure		401		{object}	response.APIResponse
//	@Failure		403		{object}	response.APIResponse
//	@Failure		404		{object}	response.APIResponse
//	@Failure		422		{object}	response.APIResponse
//	@Failure		500		{object}	response.APIResponse
//	@Router			/settings/personalize/contact-actions/{id} [put]
func (h *ContactActionHandler) Update(c *echo.Context) error {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		return response.BadRequest(c, "err.invalid_entity_id", nil)
	}
	var req dto.ContactActionRequest
	if err := c.Bind(&req); err != nil {
		return response.BadRequest(c, "err.invalid_request_body", nil)
	}
	if err := validateRequest(req); err != nil {
		return response.ValidationError(c, map[string]string{"validation": err.Error()})
	}
	action, err := h.svc.Update(middleware.GetAccountID(c), uint(id), req)
	if err != nil {
		if errors.Is(err, services.ErrInvalidContactActionURLTemplate) {
			return response.BadRequest(c, "err.invalid_contact_action_url_template", nil)
		}
		if errors.Is(err, services.ErrContactActionNotFound) {
			return response.NotFound(c, "err.contact_action_not_found")
		}
		return response.InternalError(c, "err.failed_to_update_entity")
	}
	return response.OK(c, action)
}

// Delete godoc
//
//	@Summary		Delete a contact action
//	@Tags			contact-actions
//	@Security		BearerAuth
//	@Param			id	path	integer	true	"Contact action ID"
//	@Success		204
//	@Failure		400	{object}	response.APIResponse
//	@Failure		401	{object}	response.APIResponse
//	@Failure		403	{object}	response.APIResponse
//	@Failure		404	{object}	response.APIResponse
//	@Failure		500	{object}	response.APIResponse
//	@Router			/settings/personalize/contact-actions/{id} [delete]
func (h *ContactActionHandler) Delete(c *echo.Context) error {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		return response.BadRequest(c, "err.invalid_entity_id", nil)
	}
	if err := h.svc.Delete(middleware.GetAccountID(c), uint(id)); err != nil {
		if errors.Is(err, services.ErrContactActionNotFound) {
			return response.NotFound(c, "err.contact_action_not_found")
		}
		return response.InternalError(c, "err.failed_to_delete_entity")
	}
	return response.NoContent(c)
}

// ListForContact godoc
//
//	@Summary		List contact action links for a contact
//	@Description	Return the account's contact actions with placeholders expanded (percent-encoded) for this contact
//	@Tags			contact-actions
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string	true	"Vault ID"
//	@Param			contact_id	path		string	true	"Contact ID"
//	@Success		200			{object}	response.APIResponse{data=[]dto.ContactActionLinkResponse}
//	@Failure		401			{object}	response.APIResponse
//	@Failure		403			{object}	response.APIResponse
//	@Failure		404			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/contacts/{contact_id}/actions [get]
func (h *ContactActionHandler) ListForContact(c *echo.Context) error {
	links, err := h.svc.ListLinksForContact(middleware.GetVaultAccountID(c), c.Param("vault_id"), c.Param("contact_id"))
	if err != nil {
		if errors.Is(err, services.ErrContactNotFound) {
			return response.NotFound(c, "err.contact_not_found")
		}
		return response.InternalError(c, "err.failed_to_list_entities")
	}
	return response.OK(c, links)
}
