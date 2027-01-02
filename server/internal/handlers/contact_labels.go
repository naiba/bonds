package handlers

import (
	"errors"
	"net/url"
	"strconv"

	"github.com/labstack/echo/v5"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/middleware"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/pkg/response"
)

type ContactLabelHandler struct {
	contactLabelService *services.ContactLabelService
}

func NewContactLabelHandler(contactLabelService *services.ContactLabelService) *ContactLabelHandler {
	return &ContactLabelHandler{contactLabelService: contactLabelService}
}

// List godoc
//
//	@Summary		List contact labels
//	@Description	Return all labels assigned to a contact
//	@Tags			contact-labels
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string	true	"Vault ID"
//	@Param			contact_id	path		string	true	"Contact ID"
//	@Success		200			{object}	response.APIResponse{data=[]dto.ContactLabelResponse}
//	@Failure		401			{object}	response.APIResponse
//	@Failure		404			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/contacts/{contact_id}/labels [get]
func (h *ContactLabelHandler) List(c *echo.Context) error {
	contactID := c.Param("contact_id")
	vaultID := c.Param("vault_id")

	labels, err := h.contactLabelService.List(contactID, vaultID)
	if err != nil {
		if errors.Is(err, services.ErrContactNotFound) {
			return response.NotFound(c, "err.contact_not_found")
		}
		return response.InternalError(c, "err.failed_to_list_contact_labels")
	}
	return response.OK(c, labels)
}

// Add godoc
//
//	@Summary		Add a label to a contact
//	@Description	Assign a label to a contact
//	@Tags			contact-labels
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string						true	"Vault ID"
//	@Param			contact_id	path		string						true	"Contact ID"
//	@Param			request		body		dto.AddContactLabelRequest	true	"Label details"
//	@Param Idempotency-Key header string false "Reserved label submission ID"
//	@Failure 409 {object} response.APIResponse
//	@Success		201			{object}	response.APIResponse{data=dto.ContactLabelResponse}
//	@Failure		400			{object}	response.APIResponse
//	@Failure		401			{object}	response.APIResponse
//	@Failure		404			{object}	response.APIResponse
//	@Failure		422			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/contacts/{contact_id}/labels [post]
func (h *ContactLabelHandler) Add(c *echo.Context) error {
	contactID := c.Param("contact_id")
	vaultID := c.Param("vault_id")

	var req dto.AddContactLabelRequest
	if err := c.Bind(&req); err != nil {
		return response.BadRequest(c, "err.invalid_request_body", nil)
	}
	if req.LabelID == 0 {
		return response.ValidationError(c, map[string]string{"label_id": "label_id is required"})
	}

	label, err := h.contactLabelService.AddWithSubmission(contactID, vaultID, req, middleware.GetUserID(c), c.Request().Header.Get("Idempotency-Key"))
	if err != nil {
		if errors.Is(err, services.ErrProfileSubmissionConflict) || errors.Is(err, services.ErrVaultForbidden) || errors.Is(err, services.ErrInsufficientPerm) {
			return profileSubmissionError(c, err)
		}
		if errors.Is(err, services.ErrContactNotFound) {
			return response.NotFound(c, "err.contact_not_found")
		}
		if errors.Is(err, services.ErrLabelNotFound) {
			return response.NotFound(c, "err.label_not_found")
		}
		return response.InternalError(c, "err.failed_to_add_contact_label")
	}
	return response.Created(c, label)
}

// AssignByName godoc
//
//	@Summary		Assign a label to a contact by name
//	@Description	Assign the vault label with this name (matched by slug) to the contact, creating the label with default colors if it does not exist. label_created and already_assigned report what happened. Returns 200 when the contact already had the label. Requires Manager permission because it can create vault labels.
//	@Tags			contact-labels
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string									true	"Vault ID"
//	@Param			contact_id	path		string									true	"Contact ID"
//	@Param			request		body		dto.AssignContactLabelByNameRequest	true	"Label name"
//	@Success		200			{object}	response.APIResponse{data=dto.AssignContactLabelByNameResponse}
//	@Success		201			{object}	response.APIResponse{data=dto.AssignContactLabelByNameResponse}
//	@Failure		400			{object}	response.APIResponse
//	@Failure		401			{object}	response.APIResponse
//	@Failure		403			{object}	response.APIResponse
//	@Failure		404			{object}	response.APIResponse
//	@Failure		422			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/contacts/{contact_id}/labels/by-name [post]
func (h *ContactLabelHandler) AssignByName(c *echo.Context) error {
	var req dto.AssignContactLabelByNameRequest
	if err := c.Bind(&req); err != nil {
		return response.BadRequest(c, "err.invalid_request_body", nil)
	}
	label, err := h.contactLabelService.AssignByName(c.Param("contact_id"), c.Param("vault_id"), req)
	if err != nil {
		if errors.Is(err, services.ErrContactLabelNameRequired) {
			return response.ValidationError(c, map[string]string{"name": "name is required"})
		}
		if errors.Is(err, services.ErrContactNotFound) {
			return response.NotFound(c, "err.contact_not_found")
		}
		return response.InternalError(c, "err.failed_to_add_contact_label")
	}
	if label.AlreadyAssigned {
		return response.OK(c, label)
	}
	return response.Created(c, label)
}

// AddToContacts godoc
//
//	@Summary		Add a label to multiple contacts
//	@Description	Assign one vault label to several contacts in a single transaction; contacts that already have it are skipped
//	@ID				ContactsBulkLabelCreate
//	@Tags			contact-labels
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string							true	"Vault ID"
//	@Param			labelId		path		int								true	"Label ID"
//	@Param			request		body		dto.BulkLabelContactsRequest	true	"Contacts to label"
//	@Success		200			{object}	response.APIResponse{data=dto.BulkLabelContactsResponse}
//	@Failure		400			{object}	response.APIResponse
//	@Failure		401			{object}	response.APIResponse
//	@Failure		403			{object}	response.APIResponse
//	@Failure		404			{object}	response.APIResponse
//	@Failure		422			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/contacts/labels/{labelId} [post]
func (h *ContactLabelHandler) AddToContacts(c *echo.Context) error {
	labelID, err := strconv.ParseUint(c.Param("labelId"), 10, 64)
	if err != nil {
		return response.BadRequest(c, "err.invalid_label_id", nil)
	}
	var req dto.BulkLabelContactsRequest
	if err := c.Bind(&req); err != nil {
		return response.BadRequest(c, "err.invalid_request_body", nil)
	}
	if err := validateRequest(req); err != nil {
		return response.ValidationError(c, map[string]string{"validation": err.Error()})
	}
	result, err := h.contactLabelService.AddToContacts(c.Param("vault_id"), uint(labelID), req.ContactIDs)
	if err != nil {
		switch {
		case errors.Is(err, services.ErrContactIDInvalid),
			errors.Is(err, services.ErrContactIDsLimitExceeded):
			return response.ValidationError(c, map[string]string{"contact_ids": "contact_ids is invalid"})
		case errors.Is(err, services.ErrContactNotFound):
			return response.NotFound(c, "err.contact_not_found")
		case errors.Is(err, services.ErrLabelNotFound):
			return response.NotFound(c, "err.label_not_found")
		default:
			return response.InternalError(c, "err.failed_to_add_contact_label")
		}
	}
	return response.OK(c, result)
}

// Update godoc
//
//	@Summary		Update a contact label
//	@Description	Update a label assignment on a contact
//	@Tags			contact-labels
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string							true	"Vault ID"
//	@Param			contact_id	path		string							true	"Contact ID"
//	@Param			id			path		integer							true	"Contact Label ID"
//	@Param			request		body		dto.UpdateContactLabelRequest	true	"Label details"
//	@Success		200			{object}	response.APIResponse{data=dto.ContactLabelResponse}
//	@Failure		400			{object}	response.APIResponse
//	@Failure		401			{object}	response.APIResponse
//	@Failure		404			{object}	response.APIResponse
//	@Failure		422			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Failure		409			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/contacts/{contact_id}/labels/{id} [put]
func (h *ContactLabelHandler) Update(c *echo.Context) error {
	contactID := c.Param("contact_id")
	vaultID := c.Param("vault_id")
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		return response.BadRequest(c, "err.invalid_label_id", nil)
	}

	var req dto.UpdateContactLabelRequest
	if err := c.Bind(&req); err != nil {
		return response.BadRequest(c, "err.invalid_request_body", nil)
	}
	if req.LabelID == 0 {
		return response.ValidationError(c, map[string]string{"label_id": "label_id is required"})
	}

	if req.ExpectedLabelID != nil && *req.ExpectedLabelID == 0 {
		return response.BadRequest(c, "err.invalid_label_id", nil)
	}
	label, err := h.contactLabelService.Update(contactID, vaultID, uint(id), req)
	if err != nil {
		if errors.Is(err, services.ErrContactLabelConflict) {
			return response.Conflict(c, "err.profile_submission_conflict")
		}
		if errors.Is(err, services.ErrContactNotFound) {
			return response.NotFound(c, "err.contact_not_found")
		}
		if errors.Is(err, services.ErrContactLabelNotFound) {
			return response.NotFound(c, "err.contact_label_not_found")
		}
		if errors.Is(err, services.ErrLabelNotFound) {
			return response.NotFound(c, "err.label_not_found")
		}
		return response.InternalError(c, "err.failed_to_update_contact_label")
	}
	return response.OK(c, label)
}

// Remove godoc
//
//	@Summary		Remove a label from a contact
//	@Description	Remove a label assignment. With expected_label_id, an already removed or replaced assignment is a successful no-op.
//	@Param expected_label_id query integer false "Only remove this label from the assignment"
//	@Tags			contact-labels
//	@Security		BearerAuth
//	@Param			vault_id	path	string	true	"Vault ID"
//	@Param			contact_id	path	string	true	"Contact ID"
//	@Param			id			path	integer	true	"Contact Label ID"
//	@Param Idempotency-Key header string false "Reserved label submission ID"
//	@Failure 409 {object} response.APIResponse
//	@Success		204			"No Content"
//	@Failure		400			{object}	response.APIResponse
//	@Failure		401			{object}	response.APIResponse
//	@Failure		404			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/contacts/{contact_id}/labels/{id} [delete]
func (h *ContactLabelHandler) Remove(c *echo.Context) error {
	contactID := c.Param("contact_id")
	vaultID := c.Param("vault_id")
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		return response.BadRequest(c, "err.invalid_label_id", nil)
	}

	var expected *uint
	query, err := url.ParseQuery(c.Request().URL.RawQuery)
	if err != nil {
		return response.BadRequest(c, "err.invalid_label_id", nil)
	}
	if values, ok := query["expected_label_id"]; ok {
		raw, err := strconv.ParseUint(query.Get("expected_label_id"), 10, strconv.IntSize)
		if len(values) != 1 || err != nil || raw == 0 {
			return response.BadRequest(c, "err.invalid_label_id", nil)
		}
		value := uint(raw)
		expected = &value
	}
	if err := h.contactLabelService.RemoveWithSubmission(contactID, vaultID, uint(id), expected, middleware.GetUserID(c), c.Request().Header.Get("Idempotency-Key")); err != nil {
		if errors.Is(err, services.ErrProfileSubmissionConflict) || errors.Is(err, services.ErrVaultForbidden) || errors.Is(err, services.ErrInsufficientPerm) {
			return profileSubmissionError(c, err)
		}
		if errors.Is(err, services.ErrContactNotFound) {
			return response.NotFound(c, "err.contact_not_found")
		}
		if errors.Is(err, services.ErrContactLabelNotFound) {
			return response.NotFound(c, "err.contact_label_not_found")
		}
		return response.InternalError(c, "err.failed_to_remove_contact_label")
	}
	return response.NoContent(c)
}
