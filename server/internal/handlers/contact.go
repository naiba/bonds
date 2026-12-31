package handlers

import (
	"errors"
	"net/url"
	"slices"
	"strconv"

	"github.com/labstack/echo/v5"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/middleware"
	"github.com/naiba/bonds/internal/services"
	"github.com/naiba/bonds/pkg/response"
)

type ContactHandler struct {
	contactService *services.ContactService
}

func NewContactHandler(contactService *services.ContactService) *ContactHandler {
	return &ContactHandler{contactService: contactService}
}

// List godoc
//
//	@Summary		List contacts
//	@Description	Return paginated contacts in a vault
//	@Tags			contacts
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string	true	"Vault ID"
//	@Param			page		query		integer	false	"Page number"
//	@Param			per_page	query		integer	false	"Items per page"
//	@Param			search		query		string	false	"Search term"
//	@Param			sort		query		string	false	"Sort order: first_name, last_name, created_at, first_met_at, updated_at (default)"
//	@Param			filter		query		string	false	"Filter: active (default), archived, all, favorites, needs_verification"
//	@Param			company_id	query		integer	false	"Filter by company in this vault"
//	@Success		200			{object}	response.APIResponse{data=[]dto.ContactResponse}
//	@Failure		401			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/contacts [get]
func (h *ContactHandler) List(c *echo.Context) error {
	vaultID := c.Param("vault_id")
	userID := middleware.GetUserID(c)
	page, _ := strconv.Atoi(c.QueryParam("page"))
	perPage, _ := strconv.Atoi(c.QueryParam("per_page"))
	search := c.QueryParam("search")
	sort := c.QueryParam("sort")
	filter := c.QueryParam("filter")
	var companyID uint64
	if raw := c.QueryParam("company_id"); raw != "" {
		var err error
		companyID, err = strconv.ParseUint(raw, 10, 64)
		if err != nil || companyID == 0 {
			return response.BadRequest(c, "err.invalid_company_id", nil)
		}
	}

	contacts, meta, err := h.contactService.ListContactsWithCompany(vaultID, userID, page, perPage, search, sort, filter, uint(companyID))
	if err != nil {
		return response.InternalError(c, "err.failed_to_list_contacts")
	}
	return response.Paginated(c, contacts, meta)
}

// ListSelectable godoc
//
//	@Summary		List selectable contacts
//	@Description	Return the full selectable contact set for a vault, including archived contacts and optionally filtering by search term.
//	@Tags			contacts
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string	true	"Vault ID"
//	@Param			search		query		string	false	"Optional search term"
//	@Success		200			{object}	response.APIResponse{data=[]dto.ContactSearchItem}
//	@Failure		401			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/contacts/selectable [get]
func (h *ContactHandler) ListSelectable(c *echo.Context) error {
	vaultID := c.Param("vault_id")
	userID := middleware.GetUserID(c)
	search := c.QueryParam("search")

	contacts, err := h.contactService.ListSelectableContacts(vaultID, userID, search)
	if err != nil {
		return response.InternalError(c, "err.failed_to_list_contacts")
	}
	return response.OK(c, contacts)
}

// ListCatchUpPrompts godoc
//
//	@Summary		List due catch-up prompts
//	@Description	Return due stay-in-touch prompts for listed contacts in a vault
//	@Tags			dashboard
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string	true	"Vault ID"
//	@Success		200			{object}	response.APIResponse{data=[]dto.CatchUpPromptResponse}
//	@Failure		401			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/dashboard/catchUp [get]
func (h *ContactHandler) ListCatchUpPrompts(c *echo.Context) error {
	vaultID := c.Param("vault_id")
	userID := middleware.GetUserID(c)

	prompts, err := h.contactService.ListCatchUpPrompts(vaultID, userID)
	if err != nil {
		return response.InternalError(c, "err.failed_to_list_catch_up_prompts")
	}
	return response.OK(c, prompts)
}

// ListByLabel godoc
//
//	@Summary		List contacts by label
//	@Description	Return paginated contacts that have a specific label
//	@Tags			contacts
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string	true	"Vault ID"
//	@Param			labelId		path		integer	true	"Label ID"
//	@Param			page		query		integer	false	"Page number"
//	@Param			per_page	query		integer	false	"Items per page"
//	@Param			sort		query		string	false	"Sort order: first_name, last_name, created_at, first_met_at, updated_at (default)"
//	@Param			filter		query		string	false	"Filter: active (default), archived, all, favorites, needs_verification"
//	@Success		200			{object}	response.APIResponse{data=[]dto.ContactResponse}
//	@Failure		400			{object}	response.APIResponse
//	@Failure		401			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/contacts/labels/{labelId} [get]
func (h *ContactHandler) ListByLabel(c *echo.Context) error {
	vaultID := c.Param("vault_id")
	userID := middleware.GetUserID(c)
	labelID, err := strconv.ParseUint(c.Param("labelId"), 10, 64)
	if err != nil {
		return response.BadRequest(c, "err.invalid_label_id", nil)
	}
	page, _ := strconv.Atoi(c.QueryParam("page"))
	perPage, _ := strconv.Atoi(c.QueryParam("per_page"))
	sort := c.QueryParam("sort")
	filter := c.QueryParam("filter")

	contacts, meta, err := h.contactService.ListContactsByLabel(vaultID, userID, uint(labelID), page, perPage, sort, filter)
	if err != nil {
		return response.InternalError(c, "err.failed_to_list_contacts")
	}
	return response.Paginated(c, contacts, meta)
}

// Create godoc
//
//	@Summary		Create a contact
//	@Description	Create a new contact in the vault
//	@Tags			contacts
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string						true	"Vault ID"
//	@Param			request		body		dto.CreateContactRequest		true	"Contact details"
//	@Success		201			{object}	response.APIResponse{data=dto.ContactResponse}
//	@Failure		400			{object}	response.APIResponse
//	@Failure		401			{object}	response.APIResponse
//	@Failure		404			{object}	response.APIResponse
//	@Failure		409			{object}	response.APIResponse
//	@Failure		422			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/contacts [post]
func (h *ContactHandler) Create(c *echo.Context) error {
	vaultID := c.Param("vault_id")
	userID := middleware.GetUserID(c)

	var req dto.CreateContactRequest
	if err := c.Bind(&req); err != nil {
		if errors.Is(err, dto.ErrFirstMeetingOffset) {
			return response.ValidationError(c, map[string]string{"validation": services.ErrContactInvalidFirstMetPrecision.Error()})
		}
		return response.BadRequest(c, "err.invalid_request_body", nil)
	}
	if err := validateRequest(req); err != nil {
		return response.ValidationError(c, map[string]string{"validation": err.Error()})
	}

	contact, err := h.contactService.CreateContact(vaultID, userID, req)
	if err != nil {
		if errors.Is(err, services.ErrContactNotFound) {
			return response.NotFound(c, "err.contact_not_found")
		}
		if errors.Is(err, services.ErrContactLayoutNotFound) {
			return response.NotFound(c, "err.contact_layout_not_found")
		}
		if errors.Is(err, services.ErrContactNameRequired) {
			return response.ValidationError(c, map[string]string{"validation": err.Error()})
		}
		if errors.Is(err, services.ErrContactInvalidFirstMetPrecision) || errors.Is(err, services.ErrContactPromotionNotAllowed) {
			return response.ValidationError(c, map[string]string{"validation": err.Error()})
		}
		if errors.Is(err, services.ErrImportantDateLabelRequired) || errors.Is(err, services.ErrImportantDateInvalidPrecision) || errors.Is(err, services.ErrImportantDateTypeNotFound) {
			return response.BadRequest(c, "err.invalid_important_date", nil)
		}
		if errors.Is(err, services.ErrImportantDateSingletonConflict) {
			return importantDateSingletonConflict(c)
		}
		return response.InternalError(c, "err.failed_to_create_contact")
	}
	return response.Created(c, contact)
}

// Get godoc
//
//	@Summary		Get a contact
//	@Description	Return a single contact by ID
//	@Tags			contacts
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string	true	"Vault ID"
//	@Param			id			path		string	true	"Contact ID"
//	@Success		200			{object}	response.APIResponse{data=dto.ContactResponse}
//	@Failure		401			{object}	response.APIResponse
//	@Failure		404			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/contacts/{id} [get]
func (h *ContactHandler) Get(c *echo.Context) error {
	contactID := c.Param("id")
	vaultID := c.Param("vault_id")
	userID := middleware.GetUserID(c)

	contact, err := h.contactService.GetContact(contactID, userID, vaultID)
	if err != nil {
		if errors.Is(err, services.ErrContactNotFound) {
			return response.NotFound(c, "err.contact_not_found")
		}
		return response.InternalError(c, "err.failed_to_get_contact")
	}
	return response.OK(c, contact)
}

// EditSnapshot godoc
// @Summary Read current contact and dates without recording a visit
// @Tags contacts
// @Produce json
// @Security BearerAuth
// @Param vault_id path string true "Vault ID"
// @Param id path string true "Contact ID"
// @Success 200 {object} response.APIResponse{data=dto.ContactResponse}
// @Router /vaults/{vault_id}/contacts/{id}/edit-snapshot [get]
func (h *ContactHandler) EditSnapshot(c *echo.Context) error {
	detail, err := h.contactService.EditSnapshot(c.Param("id"), middleware.GetUserID(c), c.Param("vault_id"))
	if err != nil {
		return profileSubmissionError(c, err)
	}
	return response.OK(c, detail)
}

// PrepareProfileSubmission godoc
//
// @Summary Reserve a profile save for seven days and resolve any previous save
// @Description A pending previous save is cancelled. A committed one returns its ordered created date IDs. Use the new submission_id for one immutable contact update.
// @Tags contacts
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param vault_id path string true "Vault ID"
// @Param id path string true "Contact ID"
// @Param request body dto.PrepareProfileSubmissionRequest true "Previous save, if any"
// @Success 200 {object} response.APIResponse{data=dto.ProfileSubmissionResponse}
// @Failure 403 {object} response.APIResponse
// @Failure 404 {object} response.APIResponse
// @Failure 409 {object} response.APIResponse
// @Router /vaults/{vault_id}/contacts/{id}/profile-submissions [post]
func (h *ContactHandler) PrepareProfileSubmission(c *echo.Context) error {
	var req dto.PrepareProfileSubmissionRequest
	if err := c.Bind(&req); err != nil {
		return response.BadRequest(c, "err.invalid_request_body", nil)
	}
	if err := validateRequest(req); err != nil {
		return response.ValidationError(c, map[string]string{"validation": err.Error()})
	}
	result, err := h.contactService.PrepareContactEdit(c.Param("id"), c.Param("vault_id"), middleware.GetUserID(c), req)
	if err != nil {
		return profileSubmissionError(c, err)
	}
	return response.OK(c, result)
}

func profileSubmissionError(c *echo.Context, err error) error {
	switch {
	case errors.Is(err, services.ErrContactNotFound):
		return response.NotFound(c, "err.contact_not_found")
	case errors.Is(err, services.ErrProfileSubmissionConflict):
		return response.Conflict(c, "err.profile_submission_conflict")
	case errors.Is(err, services.ErrVaultForbidden), errors.Is(err, services.ErrInsufficientPerm):
		return response.Forbidden(c, "err.vault_forbidden")
	default:
		return response.InternalError(c, "err.failed_to_update_contact")
	}
}

// An imported name may be longer than the limit for a manual edit.
// Validate only selected name components on a copy. The original request
// still identifies the submission, and its mask and ID are always checked.
func validateContactUpdate(req dto.UpdateContactRequest) error {
	if req.ChangedFields != nil {
		for field, value := range map[string]*string{
			"first_name": &req.FirstName, "middle_name": &req.MiddleName, "last_name": &req.LastName,
			"nickname": &req.Nickname, "maiden_name": &req.MaidenName, "prefix": &req.Prefix, "suffix": &req.Suffix,
		} {
			if !slices.Contains(*req.ChangedFields, field) {
				*value = ""
			}
		}
	}
	return validateRequest(req)
}

// Update godoc
//
//	@Summary		Update a contact
//	@Description	Update an existing contact's details
//	@Tags			contacts
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string						true	"Vault ID"
//	@Param			id			path		string						true	"Contact ID"
//	@Param			request		body		dto.UpdateContactRequest		true	"Contact details"
//	@Success		200			{object}	response.APIResponse{data=dto.UpdateContactResponse}
//	@Failure		400			{object}	response.APIResponse
//	@Failure		401			{object}	response.APIResponse
//	@Failure		404			{object}	response.APIResponse
//	@Failure		409			{object}	response.APIResponse
//	@Failure		422			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/contacts/{id} [put]
func (h *ContactHandler) Update(c *echo.Context) error {
	contactID := c.Param("id")
	vaultID := c.Param("vault_id")
	userID := middleware.GetUserID(c)

	var req dto.UpdateContactRequest
	if err := c.Bind(&req); err != nil {
		if errors.Is(err, dto.ErrFirstMeetingOffset) {
			return response.ValidationError(c, map[string]string{"validation": services.ErrContactInvalidFirstMetPrecision.Error()})
		}
		return response.BadRequest(c, "err.invalid_request_body", nil)
	}
	if err := validateContactUpdate(req); err != nil {
		return response.ValidationError(c, map[string]string{"validation": err.Error()})
	}

	// The request validator does not descend into a nested date DTO.
	// Check its mask just as for a standalone date PUT, before any writes.
	if changes := req.ImportantDateChanges; changes != nil {
		for _, update := range changes.Update {
			if err := validateRequest(update.ImportantDate); err != nil {
				return response.ValidationError(c, map[string]string{"validation": err.Error()})
			}
		}
	}

	contact, err := h.contactService.UpdateContact(contactID, vaultID, userID, req)
	if err != nil {
		if errors.Is(err, services.ErrContactLayoutNotFound) {
			return response.NotFound(c, "err.contact_layout_not_found")
		}
		if errors.Is(err, services.ErrContactNameRequired) {
			return response.ValidationError(c, map[string]string{"validation": err.Error()})
		}
		if errors.Is(err, services.ErrContactInvalidFirstMetPrecision) || errors.Is(err, services.ErrContactPromotionNotAllowed) {
			return response.ValidationError(c, map[string]string{"validation": err.Error()})
		}
		if errors.Is(err, services.ErrImportantDateNotFound) {
			return response.NotFound(c, "err.important_date_not_found")
		}
		if errors.Is(err, services.ErrImportantDateLabelRequired) || errors.Is(err, services.ErrImportantDateInvalidPrecision) || errors.Is(err, services.ErrImportantDateTypeNotFound) {
			return response.BadRequest(c, "err.invalid_important_date", nil)
		}
		if errors.Is(err, services.ErrImportantDateSingletonConflict) {
			return importantDateSingletonConflict(c)
		}
		return profileSubmissionError(c, err)
	}
	return response.OK(c, contact)
}

// MarkCaughtUp godoc
//
//	@Summary		Mark a contact as caught up
//	@Description	Set last_talked_to to now and recompute the stay-in-touch trigger date
//	@Tags			contacts
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string	true	"Vault ID"
//	@Param			contact_id	path		string	true	"Contact ID"
//	@Success		200			{object}	response.APIResponse{data=dto.ContactResponse}
//	@Failure		401			{object}	response.APIResponse
//	@Failure		404			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/contacts/{contact_id}/catchUp [post]
func (h *ContactHandler) MarkCaughtUp(c *echo.Context) error {
	contactID := c.Param("contact_id")
	vaultID := c.Param("vault_id")
	userID := middleware.GetUserID(c)

	contact, err := h.contactService.MarkCaughtUp(contactID, vaultID, userID)
	if err != nil {
		if errors.Is(err, services.ErrContactNotFound) {
			return response.NotFound(c, "err.contact_not_found")
		}
		return response.InternalError(c, "err.failed_to_mark_contact_caught_up")
	}
	return response.OK(c, contact)
}

// Delete godoc
//
//	@Summary		Delete a contact
//	@Description	Permanently delete a contact
//	@Tags			contacts
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path	string	true	"Vault ID"
//	@Param			id			path	string	true	"Contact ID"
//	@Success		204			"No Content"
//	@Failure		401			{object}	response.APIResponse
//	@Failure		404			{object}	response.APIResponse
//	@Failure		409			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/contacts/{id} [delete]
func (h *ContactHandler) Delete(c *echo.Context) error {
	contactID := c.Param("id")
	vaultID := c.Param("vault_id")
	if err := h.contactService.DeleteContact(contactID, vaultID); err != nil {
		if errors.Is(err, services.ErrContactNotFound) {
			return response.NotFound(c, "err.contact_not_found")
		}
		if errors.Is(err, services.ErrContactDeleteChanged) {
			return response.Conflict(c, "err.contact_delete_changed")
		}
		if errors.Is(err, services.ErrContactCannotBeDeleted) {
			return response.Conflict(c, "err.contact_cannot_be_deleted")
		}
		return response.InternalError(c, "err.failed_to_delete_contact")
	}
	return response.NoContent(c)
}

// DeleteMany godoc
//
//	@Summary		Delete multiple contacts
//	@ID				ContactsBulkDelete
//	@Description	Permanently delete multiple contacts in a single transaction
//	@Tags			contacts
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string						true	"Vault ID"
//	@Param			request		body		dto.BulkDeleteContactsRequest	true	"Contacts to delete"
//	@Success		200			{object}	response.APIResponse{data=dto.BulkDeleteContactsResponse}
//	@Failure		400			{object}	response.APIResponse
//	@Failure		401			{object}	response.APIResponse
//	@Failure		403			{object}	response.APIResponse
//	@Failure		404			{object}	response.APIResponse
//	@Failure		409			{object}	response.APIResponse
//	@Failure		422			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/contacts [delete]
func (h *ContactHandler) DeleteMany(c *echo.Context) error {
	vaultID := c.Param("vault_id")
	var req dto.BulkDeleteContactsRequest
	if err := c.Bind(&req); err != nil {
		return response.BadRequest(c, "err.invalid_request_body", nil)
	}
	if err := validateRequest(req); err != nil {
		return response.ValidationError(c, map[string]string{"validation": err.Error()})
	}

	result, err := h.contactService.DeleteContacts(req.ContactIDs, vaultID)
	if err != nil {
		switch {
		case errors.Is(err, services.ErrContactDeleteEmpty),
			errors.Is(err, services.ErrContactIDInvalid),
			errors.Is(err, services.ErrContactIDsLimitExceeded):
			return response.ValidationError(c, map[string]string{"contact_ids": "contact_ids is invalid"})
		case errors.Is(err, services.ErrContactNotFound):
			return response.NotFound(c, "err.contact_not_found")
		case errors.Is(err, services.ErrContactDeleteChanged):
			return response.Conflict(c, "err.contact_delete_changed")
		case errors.Is(err, services.ErrContactCannotBeDeleted):
			return response.Conflict(c, "err.contact_cannot_be_deleted")
		default:
			return response.InternalError(c, "err.failed_to_delete_contact")
		}
	}
	return response.OK(c, result)
}

// ToggleArchive godoc
//
//	@Summary		Toggle contact archive status
//	@Description	Archive or unarchive a contact
//	@Tags			contacts
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string	true	"Vault ID"
//	@Param			id			path		string	true	"Contact ID"
//	@Success		200			{object}	response.APIResponse{data=dto.ContactResponse}
//	@Failure		401			{object}	response.APIResponse
//	@Failure		404			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/contacts/{id}/archive [put]
func (h *ContactHandler) ToggleArchive(c *echo.Context) error {
	contactID := c.Param("id")
	vaultID := c.Param("vault_id")
	userID := middleware.GetUserID(c)
	contact, err := h.contactService.ToggleArchive(contactID, vaultID, userID)
	if err != nil {
		if errors.Is(err, services.ErrContactNotFound) {
			return response.NotFound(c, "err.contact_not_found")
		}
		if errors.Is(err, services.ErrContactCannotBeDeleted) {
			return response.Conflict(c, "err.contact_cannot_be_deleted")
		}
		return response.InternalError(c, "err.failed_to_toggle_archive")
	}
	return response.OK(c, contact)
}

// GetFavorite godoc
// @Summary Read the current user's favorite status without recording a visit
// @Tags contacts
// @Produce json
// @Security BearerAuth
// @Param vault_id path string true "Vault ID"
// @Param id path string true "Contact ID"
// @Success 200 {object} response.APIResponse{data=boolean}
// @Failure 401 {object} response.APIResponse
// @Failure 403 {object} response.APIResponse
// @Failure 404 {object} response.APIResponse
// @Failure 500 {object} response.APIResponse
// @Router /vaults/{vault_id}/contacts/{id}/favorite [get]
func (h *ContactHandler) GetFavorite(c *echo.Context) error {
	favorite, err := h.contactService.GetFavorite(c.Param("id"), middleware.GetUserID(c), c.Param("vault_id"))
	switch {
	case errors.Is(err, services.ErrContactNotFound):
		return response.NotFound(c, "err.contact_not_found")
	case errors.Is(err, services.ErrVaultForbidden), errors.Is(err, services.ErrInsufficientPerm):
		return response.Forbidden(c, "err.vault_forbidden")
	case err != nil:
		return response.InternalError(c, "err.failed_to_get_contact")
	}
	return response.OK(c, favorite)
}

// ToggleFavorite godoc
//
//	@Summary		Toggle contact favorite status
//	@Description	Set the requested favorite status. Omit favorite to toggle.
//	@Tags			contacts
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string	true	"Vault ID"
//	@Param			id			path		string	true	"Contact ID"
//	@Param			favorite	query		bool	false "Desired favorite status"
//	@Failure		400			{object}	response.APIResponse
//	@Success		200			{object}	response.APIResponse{data=dto.ContactResponse}
//	@Failure		401			{object}	response.APIResponse
//	@Failure		404			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/contacts/{id}/favorite [put]
func (h *ContactHandler) ToggleFavorite(c *echo.Context) error {
	contactID := c.Param("id")
	vaultID := c.Param("vault_id")
	userID := middleware.GetUserID(c)

	// A malformed target must never fall back to the legacy toggle.
	params, err := url.ParseQuery(c.Request().URL.RawQuery)
	values, explicit := params["favorite"]
	if err != nil || explicit && (len(values) != 1 || values[0] != "true" && values[0] != "false") {
		return response.BadRequest(c, "err.invalid_request_body", nil)
	}
	var contact *dto.ContactResponse
	if explicit {
		contact, err = h.contactService.SetFavorite(contactID, userID, vaultID, values[0] == "true")
	} else {
		contact, err = h.contactService.ToggleFavorite(contactID, userID, vaultID)
	}
	if err != nil {
		if errors.Is(err, services.ErrContactNotFound) {
			return response.NotFound(c, "err.contact_not_found")
		}
		return response.InternalError(c, "err.failed_to_toggle_favorite")
	}
	return response.OK(c, contact)
}

// QuickSearch godoc
//
//	@Summary		Quick search contacts
//	@Description	Search contacts by name within a vault
//	@Tags			contacts
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			vault_id	path		string						true	"Vault ID"
//	@Param			request		body		dto.ContactSearchRequest	true	"Search criteria"
//	@Success		200			{object}	response.APIResponse{data=[]dto.ContactSearchItem}
//	@Failure		400			{object}	response.APIResponse
//	@Failure		401			{object}	response.APIResponse
//	@Failure		422			{object}	response.APIResponse
//	@Failure		500			{object}	response.APIResponse
//	@Router			/vaults/{vault_id}/search/contacts [post]
func (h *ContactHandler) QuickSearch(c *echo.Context) error {
	vaultID := c.Param("vault_id")
	userID := middleware.GetUserID(c)

	var req dto.ContactSearchRequest
	if err := c.Bind(&req); err != nil {
		return response.BadRequest(c, "err.invalid_request_body", nil)
	}
	if err := validateRequest(req); err != nil {
		return response.ValidationError(c, map[string]string{"validation": err.Error()})
	}

	results, err := h.contactService.QuickSearch(vaultID, req.SearchTerm, userID)
	if err != nil {
		return response.InternalError(c, "err.failed_to_search_contacts")
	}
	return response.OK(c, results)
}
