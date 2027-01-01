package services

import (
	"errors"
	"log"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/pkg/response"
	"gorm.io/gorm"
)

var (
	ErrContactNotFound        = errors.New("contact not found")
	ErrContactNameRequired    = errors.New("contact first name or nickname required")
	ErrContactDeleteEmpty     = errors.New("contact delete list is empty")
	ErrContactDeleteChanged   = errors.New("contact references changed during deletion")
	ErrContactCannotBeDeleted = errors.New("contact cannot be deleted")
)

type ContactService struct {
	db             *gorm.DB
	feedRecorder   *FeedRecorder
	searchService  *SearchService
	davPushService *DavPushService
}

func NewContactService(db *gorm.DB) *ContactService {
	return &ContactService{db: db}
}

func (s *ContactService) SetFeedRecorder(fr *FeedRecorder) {
	s.feedRecorder = fr
}

func (s *ContactService) SetSearchService(ss *SearchService) {
	s.searchService = ss
}

func (s *ContactService) SetDavPushService(ps *DavPushService) {
	s.davPushService = ps
}

func reloadContactWithSameVaultFirstMetThrough(db *gorm.DB, contact *models.Contact, vaultID string) error {
	if contact.FirstMetThroughContactID == nil {
		return nil
	}
	// Reload the optional introducer inside the same vault before serializing so
	// single-contact responses keep first_met_through metadata without leaking cross-vault data.
	return db.Preload("FirstMetThrough", "vault_id = ?", vaultID).First(contact, "id = ?", contact.ID).Error
}

func (s *ContactService) ListContacts(vaultID, userID string, page, perPage int, search, sort, filter string) ([]dto.ContactResponse, response.Meta, error) {
	return s.ListContactsWithCompany(vaultID, userID, page, perPage, search, sort, filter, 0)
}

func (s *ContactService) ListContactsWithCompany(vaultID, userID string, page, perPage int, search, sort, filter string, companyID uint) ([]dto.ContactResponse, response.Meta, error) {
	return s.contactPage(vaultID, userID, page, perPage, search, sort, filter, companyID, nil)
}

func (s *ContactService) ListContactsByLabel(vaultID, userID string, labelID uint, page, perPage int, sort, filter string) ([]dto.ContactResponse, response.Meta, error) {
	return s.contactPage(vaultID, userID, page, perPage, "", sort, filter, 0, &labelID)
}

// Collect the page, including the birthday and groups, before a move can
// associate any of these contact IDs with another vault's data.
func (s *ContactService) contactPage(vaultID, userID string, page, perPage int, search, sort, filter string, companyID uint, labelID *uint) ([]dto.ContactResponse, response.Meta, error) {
	var result []dto.ContactResponse
	var meta response.Meta
	err := ReadCalendarSnapshot(s.db, func(tx *gorm.DB) error {
		var err error
		result, meta, err = NewContactService(tx).readContactPage(vaultID, userID, page, perPage, search, sort, filter, companyID, labelID)
		return err
	})
	return result, meta, err
}

func (s *ContactService) readContactPage(vaultID, userID string, page, perPage int, search, sort, filter string, companyID uint, labelID *uint) ([]dto.ContactResponse, response.Meta, error) {
	viewer, err := GetCalendarViewer(s.db, userID)
	if err != nil {
		return nil, response.Meta{}, err
	}

	query := s.db.Where("vault_id = ?", vaultID)
	if labelID != nil {
		query = query.Where("id IN (SELECT contact_id FROM contact_label WHERE label_id = ?)", *labelID)
	}
	if companyID != 0 {
		query = query.Where(`EXISTS (SELECT 1 FROM contact_companies cc JOIN companies co ON co.id = cc.company_id
			WHERE cc.contact_id = contacts.id AND co.vault_id = ? AND co.id = ?)`, vaultID, companyID)
	}
	switch filter {
	case "archived":
		query = query.Where("listed = ?", false)
	case "all":
		// no additional filter
	case "favorites":
		query = query.Where("listed = ?", true)
		query = query.Where("id IN (SELECT contact_id FROM contact_vault_user WHERE user_id = ? AND is_favorite = ?)", userID, true)
	case "needs_verification":
		// Spans active and archived: a contact flagged for verification should
		// remain discoverable even if the user archived it before reviewing.
		query = query.Where("needs_verification = ?", true)
	default: // "active" or empty
		query = query.Where("listed = ?", true)
	}
	if search != "" {
		like := "%" + strings.ToLower(search) + "%"
		query = query.Where(
			s.contactNameMatches(search).
				Or(`EXISTS (SELECT 1 FROM contact_companies cc JOIN companies co ON co.id = cc.company_id
					WHERE cc.contact_id = contacts.id AND co.vault_id = ? AND LOWER(co.name) LIKE ?)`, vaultID, like),
		)
	}
	var total int64
	if err := query.Model(&models.Contact{}).Count(&total).Error; err != nil {
		return nil, response.Meta{}, err
	}
	if page < 1 {
		page = 1
	}
	if perPage < 1 {
		perPage = 15
	}
	offset := (page - 1) * perPage
	orderClause := contactSortOrder(sort)
	finalOrder := favoriteOrderClause(userID) + ", " + orderClause
	var contacts []models.Contact
	if err := query.Preload("FirstMetThrough", "vault_id = ?", vaultID).Offset(offset).Limit(perPage).Order(finalOrder).Find(&contacts).Error; err != nil {
		return nil, response.Meta{}, err
	}
	contactIDs := make([]string, len(contacts))
	for i, c := range contacts {
		contactIDs[i] = c.ID
	}
	favoriteMap := make(map[string]bool)
	if len(contactIDs) > 0 {
		var cvus []models.ContactVaultUser
		if err := s.db.Where("contact_id IN ? AND user_id = ?", contactIDs, userID).Find(&cvus).Error; err != nil {
			return nil, response.Meta{}, err
		}
		for _, cvu := range cvus {
			favoriteMap[cvu.ContactID] = cvu.IsFavorite
		}
	}

	birthdayMap, groupMap, err := s.fetchBirthdayAndGroupMaps(contactIDs)
	if err != nil {
		return nil, response.Meta{}, err
	}
	result := make([]dto.ContactResponse, len(contacts))
	for i, c := range contacts {
		resp, err := toContactResponse(&c, favoriteMap[c.ID], viewer.nameFormatter())
		if err != nil {
			return nil, response.Meta{}, err
		}
		result[i] = resp
	}

	enrichContactsWithBirthdayAndGroups(result, contacts, birthdayMap, groupMap, viewer.Now)
	meta := response.Meta{
		Page:       page,
		PerPage:    perPage,
		Total:      total,
		TotalPages: int(math.Ceil(float64(total) / float64(perPage))),
	}
	return result, meta, nil
}

func (s *ContactService) CreateContact(vaultID, userID string, req dto.CreateContactRequest) (*dto.ContactResponse, error) {
	if err := validateContactName(req.FirstName, req.Nickname); err != nil {
		return nil, err
	}
	if err := validateContactFirstMetRequest(req.FirstMetAt, req.FirstMetDatePrecision, req.FirstMetYear, req.FirstMetMonth, req.FirstMetDay); err != nil {
		return nil, err
	}
	if req.FirstMetThroughContactID != nil {
		if err := validateContactBelongsToVault(s.db, *req.FirstMetThroughContactID, vaultID); err != nil {
			return nil, err
		}
	}
	if err := validateContactTemplateBelongsToVault(s.db, req.TemplateID, vaultID); err != nil {
		return nil, err
	}

	now := time.Now()
	contact := models.Contact{
		VaultID:                  vaultID,
		FirstName:                &req.FirstName,
		LastName:                 strPtrOrNil(req.LastName),
		MiddleName:               strPtrOrNil(req.MiddleName),
		Nickname:                 strPtrOrNil(req.Nickname),
		MaidenName:               strPtrOrNil(req.MaidenName),
		Prefix:                   strPtrOrNil(req.Prefix),
		Suffix:                   strPtrOrNil(req.Suffix),
		GenderID:                 req.GenderID,
		PronounID:                req.PronounID,
		TemplateID:               req.TemplateID,
		LastTalkedTo:             req.LastTalkedTo,
		FirstMetAt:               req.FirstMetAt,
		FirstMetThroughContactID: req.FirstMetThroughContactID,
		StayInTouchFrequencyDays: req.StayInTouchFrequencyDays,
		StayInTouchTriggerDate:   calculateStayInTouchTriggerDate(req.LastTalkedTo, req.StayInTouchFrequencyDays),
		LastUpdatedAt:            &now,
	}
	if err := applyContactFirstMet(req.FirstMetAt, req.FirstMetDatePrecision, req.FirstMetYear, req.FirstMetMonth, req.FirstMetDay, &contact); err != nil {
		return nil, err
	}
	if req.NeedsVerification != nil {
		contact.NeedsVerification = *req.NeedsVerification
	}

	return s.writeProfile(&contact.ID, userID, vaultID, func(tx *gorm.DB, publication *DavPublication) error {
		if contact.FirstMetThroughContactID != nil {
			if err := lockContactsBelongToVault(tx, []string{*contact.FirstMetThroughContactID}, vaultID); err != nil {
				return err
			}
		}
		if err := tx.Create(&contact).Error; err != nil {
			return err
		}
		cvu := models.ContactVaultUser{
			ContactID: contact.ID,
			UserID:    userID,
			VaultID:   vaultID,
		}
		if err := tx.Create(&cvu).Error; err != nil {
			return err
		}
		if req.Listed != nil && !*req.Listed {
			if err := tx.Model(&contact).Update("listed", false).Error; err != nil {
				return err
			}
			contact.Listed = false
		}
		importantDateService := NewImportantDateService(tx)
		for _, importantDate := range req.ImportantDates {
			if _, err := importantDateService.create(contact.ID, vaultID, importantDate); err != nil {
				return err
			}
		}

		if s.feedRecorder != nil {
			desc := "Created contact " + req.FirstName
			if err := NewFeedRecorder(tx).Record(contact.ID, userID, ActionContactCreated, desc, nil, nil); err != nil {
				return err
			}
		}
		return publication.Queue(tx, contact.ID)
	})
}

// The editor retries POST and PUT on a failed detail read. Build the receipt
// before committing the dates, schedules, feed and publication requests.
// Only a successful commit may update the external search index.
func (s *ContactService) writeProfile(contactID *string, userID, vaultID string, write func(*gorm.DB, *DavPublication) error) (*dto.ContactResponse, error) {
	var contact models.Contact
	var resp *dto.ContactResponse
	err := s.davPushService.writeContact(s.db, vaultID, func(tx *gorm.DB, publication *DavPublication) error {
		writeErr := write(tx, publication)
		if writeErr != nil && !errors.Is(writeErr, errProfileAlreadySaved) {
			return writeErr
		}
		var err error
		resp, err = readContactDetail(tx, &contact, *contactID, userID, vaultID)
		if err != nil {
			return err
		}
		// A replay reads current detail but must skip publication and indexing.
		return writeErr
	})
	if errors.Is(err, errProfileAlreadySaved) {
		return resp, nil
	}
	if err != nil {
		return nil, err
	}
	if s.searchService != nil {
		if err := s.searchService.IndexContact(&contact); err != nil {
			s.refreshSearchVisibility(contact.ID)
		}
	}
	return resp, nil
}

func (s *ContactService) GetContact(contactID, userID, vaultID string) (*dto.ContactResponse, error) {
	// Viewing updates history. Keep the write outside the read-only snapshot.
	if err := recordContactView(s.db, contactID, userID, vaultID); err != nil {
		return nil, err
	}
	var resp *dto.ContactResponse
	err := ReadCalendarSnapshot(s.db, func(tx *gorm.DB) error {
		var err error
		resp, err = readContactDetail(tx, &models.Contact{}, contactID, userID, vaultID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// EditSnapshot reads the whole form from a fresh snapshot. Opening an
// editor must not increment the contact's visit count.
func (s *ContactService) EditSnapshot(contactID, userID, vaultID string) (*dto.ContactResponse, error) {
	var resp *dto.ContactResponse
	err := ReadCalendarSnapshot(s.db, func(tx *gorm.DB) error {
		if err := NewVaultService(tx).CheckUserVaultAccess(userID, vaultID, models.PermissionEditor); err != nil {
			return err
		}
		var err error
		resp, err = readContactDetail(tx, &models.Contact{}, contactID, userID, vaultID)
		return err
	})
	return resp, err
}

func readContactDetail(tx *gorm.DB, contact *models.Contact, contactID, userID, vaultID string) (*dto.ContactResponse, error) {
	if err := tx.Preload("FirstMetThrough", "vault_id = ?", vaultID).Where("id = ? AND vault_id = ?", contactID, vaultID).First(contact).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrContactNotFound
		}
		return nil, err
	}
	viewer, err := GetCalendarViewer(tx, userID)
	if err != nil {
		return nil, err
	}
	favorite, err := readContactFavorite(tx, contactID, userID)
	if err != nil {
		return nil, err
	}
	resp, err := toContactResponse(contact, favorite, viewer.nameFormatter())
	if err != nil {
		return nil, err
	}
	if err := enrichContactWithImportantDates(tx, &resp, viewer.Now); err != nil {
		return nil, err
	}
	return &resp, nil
}

func editsProfileField(req dto.UpdateContactRequest, field string) bool {
	return req.ChangedFields == nil || slices.Contains(*req.ChangedFields, field)
}

// Use the same write set for reservation ordering and the SQL update.
// Omitted optional controls keep their values even for legacy clients.
func profileEditColumns(req dto.UpdateContactRequest) []string {
	fields := []string{"first_name", "last_name", "middle_name", "nickname", "maiden_name", "prefix", "suffix", "gender_id", "pronoun_id", "last_talked_to", "first_met_through_contact_id", "stay_in_touch_frequency_days"}
	if req.TemplateID != nil {
		fields = append(fields, "template_id")
	}
	if req.Listed != nil {
		fields = append(fields, "listed")
	}
	if req.NeedsVerification != nil {
		fields = append(fields, "needs_verification")
	}
	return slices.DeleteFunc(fields, func(name string) bool { return !editsProfileField(req, name) })
}

func orderProfileEdit(tx *gorm.DB, contactID string, row *models.ContactProfileSubmission, req dto.UpdateContactRequest, columns []string) error {
	var resources []string
	for _, column := range columns {
		resources = append(resources, profileResource(column))
	}
	if editsProfileField(req, "first_met_at") {
		resources = append(resources, profileMeeting)
	}
	if changes := req.ImportantDateChanges; changes != nil {
		for _, update := range changes.Update {
			resources = append(resources, dateResource(update.ID))
		}
		for _, id := range changes.Delete {
			resources = append(resources, dateResource(id))
		}
	}
	return orderContactEdit(tx, contactID, row, resources)
}

func (s *ContactService) UpdateContact(contactID, vaultID, userID string, req dto.UpdateContactRequest) (*dto.UpdateContactResponse, error) {
	// A detail snapshot can contain both a timestamp and its precision.
	// Their write-time exclusivity only matters when editing this date.
	if editsProfileField(req, "first_met_at") {
		if err := validateContactFirstMetRequest(req.FirstMetAt, req.FirstMetDatePrecision, req.FirstMetYear, req.FirstMetMonth, req.FirstMetDay); err != nil {
			return nil, err
		}
	}

	var contact models.Contact
	if err := s.db.Where("id = ? AND vault_id = ?", contactID, vaultID).First(&contact).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrContactNotFound
		}
		return nil, err
	}
	var createdIDs []uint
	var visibilityChanged bool
	detail, err := s.writeProfile(&contact.ID, userID, vaultID, func(tx *gorm.DB, publication *DavPublication) error {
		owners := []string{contactID}
		if editsProfileField(req, "first_met_through_contact_id") && req.FirstMetThroughContactID != nil {
			owners = append(owners, *req.FirstMetThroughContactID)
		}
		// Lock all available owners in ID order. A former introducer may
		// have moved since a committed save. We can still read that receipt
		// and the current profile, never write the obsolete association.
		ownerErr := lockContactsBelongToVault(tx, owners, vaultID)
		if ownerErr != nil && !errors.Is(ownerErr, ErrContactNotFound) {
			return ownerErr
		}
		submission, err := beginContactEdit(tx, contactID, vaultID, userID, req.SubmissionID, "profile", 0, req)
		if err != nil {
			if errors.Is(err, errProfileAlreadySaved) {
				createdIDs = submission.CreatedImportantDateIDs
			}
			return err
		}
		if ownerErr != nil {
			return ownerErr
		}
		// A save may wait for another edit. Partial forms must use current
		// values for untouched fields, including derived scheduling data.
		contact = models.Contact{}
		if err := tx.Where("id = ? AND vault_id = ?", contactID, vaultID).Take(&contact).Error; err != nil {
			return err
		}
		columns := profileEditColumns(req)
		if err := orderProfileEdit(tx, contactID, submission, req, columns); err != nil {
			return err
		}
		if !editsProfileField(req, "first_name") {
			req.FirstName = ptrToStr(contact.FirstName)
		}
		if !editsProfileField(req, "nickname") {
			req.Nickname = ptrToStr(contact.Nickname)
		}
		// Validate the merged name under the lock, after recognizing replays.
		if err := validateContactName(req.FirstName, req.Nickname); err != nil && !retainsStructuredName(contact, req) {
			return err
		}
		if !editsProfileField(req, "last_talked_to") {
			req.LastTalkedTo = contact.LastTalkedTo
		}
		if !editsProfileField(req, "stay_in_touch_frequency_days") {
			req.StayInTouchFrequencyDays = contact.StayInTouchFrequencyDays
		}
		if !editsProfileField(req, "first_met_through_contact_id") {
			req.FirstMetThroughContactID = nil
		}
		if !editsProfileField(req, "template_id") {
			req.TemplateID = nil
		}
		if !editsProfileField(req, "listed") {
			req.Listed = nil
		}
		if !editsProfileField(req, "needs_verification") {
			req.NeedsVerification = nil
		}
		// The batch lock normalizes its input. The stored reference must
		// match a live contact exactly, including for legacy clients.
		if req.FirstMetThroughContactID != nil {
			if err := validateContactBelongsToVault(tx, *req.FirstMetThroughContactID, vaultID); err != nil {
				return err
			}
		}
		if err := validateContactTemplateBelongsToVault(tx, req.TemplateID, vaultID); err != nil {
			return err
		}
		if err := validateContactPromotionRequest(tx, &contact, req); err != nil {
			return err
		}

		now := time.Now()
		// A plain-text edit supplies one value. Keep the list boundaries
		// on every unchanged or omitted component, including partial edits.
		nameChanged := ptrToStr(contact.Nickname) != req.Nickname
		previousLists := len(contact.NameLists)
		for i, part := range []struct {
			field string
			old   *string
			value string
		}{
			{"last_name", contact.LastName, req.LastName}, {"first_name", contact.FirstName, req.FirstName},
			{"middle_name", contact.MiddleName, req.MiddleName}, {"prefix", contact.Prefix, req.Prefix}, {"suffix", contact.Suffix, req.Suffix},
		} {
			if editsProfileField(req, part.field) && ptrToStr(part.old) != part.value {
				nameChanged = true
				delete(contact.NameLists, i)
			}
		}
		if len(contact.NameLists) != previousLists {
			if len(contact.NameLists) == 0 {
				contact.NameLists = nil
			}
			columns = append(columns, "name_lists")
		}
		contact.FirstName = &req.FirstName
		contact.LastName = strPtrOrNil(req.LastName)
		contact.MiddleName = strPtrOrNil(req.MiddleName)
		contact.Nickname = strPtrOrNil(req.Nickname)
		contact.MaidenName = strPtrOrNil(req.MaidenName)
		contact.Prefix = strPtrOrNil(req.Prefix)
		contact.Suffix = strPtrOrNil(req.Suffix)
		contact.GenderID = req.GenderID
		contact.PronounID = req.PronounID
		// template_id 缺省时保持原值。联系人编辑表单不带这个字段，按“整体替换”处理的话，
		// 每次编辑联系人都会把它的自定义模板清空。模板有自己的接口负责修改。
		if req.TemplateID != nil {
			contact.TemplateID = req.TemplateID
		}
		contact.LastTalkedTo = req.LastTalkedTo
		contact.FirstMetThroughContactID = req.FirstMetThroughContactID
		contact.StayInTouchFrequencyDays = req.StayInTouchFrequencyDays
		contact.StayInTouchTriggerDate = calculateStayInTouchTriggerDate(req.LastTalkedTo, req.StayInTouchFrequencyDays)
		// The profile form echoes historical dates, including years no longer
		// accepted on write. An unrelated edit must leave those columns alone.
		changeFirstMet := editsProfileField(req, "first_met_at") && !matchesContactFirstMet(&contact, req)
		if changeFirstMet {
			if err := applyContactFirstMet(req.FirstMetAt, req.FirstMetDatePrecision, req.FirstMetYear, req.FirstMetMonth, req.FirstMetDay, &contact); err != nil {
				return err
			}
		}
		if req.Listed != nil {
			visibilityChanged = contact.Listed != *req.Listed
			contact.Listed = *req.Listed
		}
		if req.NeedsVerification != nil {
			contact.NeedsVerification = *req.NeedsVerification
		}

		// last_updated_at arbitrates incoming CardDAV revisions. A form
		// receipt, label change or local-only field is not a vCard edit.
		if nameChanged {
			contact.LastUpdatedAt = &now
			columns = append(columns, "last_updated_at")
		}
		if editsProfileField(req, "last_talked_to") || editsProfileField(req, "stay_in_touch_frequency_days") {
			columns = append(columns, "stay_in_touch_trigger_date")
		}
		if changeFirstMet {
			columns = append(columns, "first_met_at", "first_met_is_instant", "first_met_date_precision", "first_met_year", "first_met_month", "first_met_day")
		}
		if len(columns) > 0 {
			if err := updateContactProfile(tx, &contact, vaultID, columns...); err != nil {
				return err
			}
		}
		// A mixed edit needs one publication even when only the name
		// changes on the card. A date-only batch can be entirely local.
		writeDates := func() error {
			var dateErr error
			createdIDs, dateErr = applyContactImportantDateChanges(tx, contactID, vaultID, req.ImportantDateChanges)
			return dateErr
		}
		if nameChanged {
			if err := writeDates(); err != nil {
				return err
			}
			if err := publication.Queue(tx, contactID); err != nil {
				return err
			}
		} else if req.ImportantDateChanges != nil {
			if err := publication.writeLocalDates(tx, contactID, vaultID, writeDates); err != nil {
				return err
			}
		}

		if s.feedRecorder != nil && (len(columns) > 0 || req.ImportantDateChanges != nil) {
			desc := "Updated contact " + req.FirstName
			if err := NewFeedRecorder(tx).Record(contact.ID, "", ActionContactUpdated, desc, nil, nil); err != nil {
				return err
			}
		}
		if submission != nil {
			submission.CreatedImportantDateIDs = createdIDs
			return commitContactEdit(tx, submission, 0)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// writeProfile already published the contact. The remaining documents
	// follow the same visibility change, including notes saved while archived.
	if visibilityChanged && s.searchService != nil && s.searchService.db != nil {
		if err := s.searchService.refreshContactNotes([]string{contactID}); err != nil {
			s.refreshSearchVisibility(contactID)
		}
	}
	return &dto.UpdateContactResponse{ContactResponse: *detail, CreatedImportantDateIDs: createdIDs}, nil
}

func (s *ContactService) ToggleArchive(contactID, vaultID, userID string) (*dto.ContactResponse, error) {
	contact, err := commitContactProfileChange(s.db, contactID, vaultID, func(_ *gorm.DB, c *models.Contact) error {
		if !c.CanBeDeleted {
			return ErrContactCannotBeDeleted
		}
		c.Listed = !c.Listed
		return nil
	}, "listed")
	if err != nil {
		return nil, err
	}
	// Visibility committed even if the introducer or name preference
	// cannot be read for the response. Refresh both documents first.
	s.refreshSearchVisibility(contactID)
	return contactProfileResponse(s.db, contact, vaultID, userID)
}

func (s *ContactService) refreshSearchVisibility(id string) {
	if s.searchService != nil && s.searchService.db != nil {
		if err := s.searchService.refreshOwnership([]string{id}); err != nil {
			log.Print("Failed to refresh contact and notes in search")
		}
	}
}

// Use the same first history row for snapshots, recovery and legacy toggles.
// No row means the user has never marked this contact as a favorite.
func readContactFavorite(tx *gorm.DB, contactID, userID string) (bool, error) {
	var history models.ContactVaultUser
	err := tx.Select("is_favorite").Where("contact_id = ? AND user_id = ?", contactID, userID).Order("id").Limit(1).Find(&history).Error
	return history.IsFavorite, err
}

// GetFavorite lets viewers recover a lost receipt without opening an editor
// or registering an extra visit.
func (s *ContactService) GetFavorite(contactID, userID, vaultID string) (bool, error) {
	var favorite bool
	err := ReadCalendarSnapshot(s.db, func(tx *gorm.DB) error {
		if err := NewVaultService(tx).CheckUserVaultAccess(userID, vaultID, models.PermissionViewer); err != nil {
			return err
		}
		if err := tx.Select("id").Where("id = ? AND vault_id = ?", contactID, vaultID).Take(&models.Contact{}).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrContactNotFound
			}
			return err
		}
		var err error
		favorite, err = readContactFavorite(tx, contactID, userID)
		return err
	})
	return favorite, err
}

func (s *ContactService) ToggleFavorite(contactID, userID, vaultID string) (*dto.ContactResponse, error) {
	return s.writeFavorite(contactID, userID, vaultID, nil)
}

// A different window may already have made the requested change.
func (s *ContactService) SetFavorite(contactID, userID, vaultID string, favorite bool) (*dto.ContactResponse, error) {
	return s.writeFavorite(contactID, userID, vaultID, &favorite)
}

func (s *ContactService) writeFavorite(contactID, userID, vaultID string, target *bool) (*dto.ContactResponse, error) {
	var result *dto.ContactResponse
	err := CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		// Use the same contact-first lock order as merging, including first favorites.
		if err := lockContactHistoryOwner(tx, contactID, vaultID); err != nil {
			return err
		}
		service := *s
		service.db = tx
		var err error
		result, err = service.applyFavorite(contactID, userID, vaultID, target)
		return err
	})
	return result, err
}

func (s *ContactService) applyFavorite(contactID, userID, vaultID string, target *bool) (*dto.ContactResponse, error) {
	var contact models.Contact
	if err := s.db.Where("id = ? AND vault_id = ?", contactID, vaultID).First(&contact).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrContactNotFound
		}
		return nil, err
	}

	// Historical contacts may have more than one visit row. Compute the
	// legacy toggle from the same row as the snapshot, then keep all rows
	// consistent: the favorites filter matches any of them.
	var history []models.ContactVaultUser
	if err := s.db.Where("contact_id = ? AND user_id = ?", contactID, userID).Order("id").Find(&history).Error; err != nil {
		return nil, err
	}
	favorite := len(history) == 0 || !history[0].IsFavorite
	if target != nil {
		favorite = *target
	}
	if len(history) == 0 && favorite {
		row := models.ContactVaultUser{ContactID: contactID, UserID: userID, VaultID: vaultID, IsFavorite: true}
		if err := s.db.Create(&row).Error; err != nil {
			return nil, err
		}
	}
	for i := range history {
		row := &history[i]
		if row.IsFavorite == favorite {
			continue
		}
		row.IsFavorite = favorite
		if err := updateContactRecord(s.db, row, contactID, vaultID, ErrContactNotFound, "is_favorite"); err != nil {
			return nil, err
		}
	}

	if err := reloadContactWithSameVaultFirstMetThrough(s.db, &contact, vaultID); err != nil {
		return nil, err
	}

	formatter, err := newContactNameFormatter(s.db, userID)
	if err != nil {
		return nil, err
	}
	resp, err := toContactResponse(&contact, favorite, formatter)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

func (s *ContactService) ListCatchUpPrompts(vaultID, userID string) ([]dto.CatchUpPromptResponse, error) {
	formatter, err := newContactNameFormatter(s.db, userID)
	if err != nil {
		return nil, err
	}

	now := time.Now()
	var contacts []models.Contact
	if err := s.db.Where("vault_id = ?", vaultID).
		Where("listed = ?", true).
		Where("last_talked_to IS NOT NULL").
		Where("stay_in_touch_frequency_days IS NOT NULL AND stay_in_touch_frequency_days > ?", 0).
		Find(&contacts).Error; err != nil {
		return nil, err
	}

	prompts := make([]dto.CatchUpPromptResponse, 0, len(contacts))
	for _, contact := range contacts {
		triggerDate := resolveStayInTouchTriggerDate(&contact)
		if triggerDate == nil || triggerDate.After(now) {
			continue
		}
		daysSinceLastContact := daysBetween(*contact.LastTalkedTo, now)
		daysOverdue := daysBetween(*triggerDate, now)
		frequencyDays := *contact.StayInTouchFrequencyDays
		name, err := formatter.format(&contact, "")
		if err != nil {
			return nil, err
		}
		prompts = append(prompts, dto.CatchUpPromptResponse{
			ContactID:                contact.ID,
			Name:                     name,
			FirstName:                ptrToStr(contact.FirstName),
			LastName:                 ptrToStr(contact.LastName),
			LastTalkedTo:             *contact.LastTalkedTo,
			StayInTouchFrequencyDays: frequencyDays,
			StayInTouchTriggerDate:   *triggerDate,
			DaysSinceLastContact:     daysSinceLastContact,
			DaysOverdue:              daysOverdue,
			PriorityScore:            float64(daysOverdue) / float64(frequencyDays),
		})
	}

	sort.SliceStable(prompts, func(i, j int) bool {
		return prompts[i].PriorityScore > prompts[j].PriorityScore
	})
	return prompts, nil
}

func (s *ContactService) MarkCaughtUp(contactID, vaultID, userID string) (*dto.ContactResponse, error) {
	return changeContactProfile(s.db, contactID, vaultID, userID, func(tx *gorm.DB, c *models.Contact) error {
		now := tx.NowFunc()
		c.LastTalkedTo = &now
		c.StayInTouchTriggerDate = calculateStayInTouchTriggerDate(c.LastTalkedTo, c.StayInTouchFrequencyDays)
		return nil
	}, "last_talked_to", "stay_in_touch_trigger_date")
}

// A vCard may have only a middle name or honorifics. Look for the
// displayed words in the same contact, allowing omitted fields and the
// separators used by surname-first and parenthesized nickname formats.
func (s *ContactService) contactNameMatches(term string) *gorm.DB {
	// Keep the literal match: separators can be part of a vCard name.
	const givenFirst = "LOWER(concat_ws(' ', prefix, first_name, middle_name, last_name, nickname, maiden_name, suffix))"
	const familyFirst = "LOWER(concat_ws(' ', prefix, last_name, first_name, middle_name, nickname, maiden_name, suffix))"

	// SQLite's lower() handles ASCII only. Lower both sides in SQL so an
	// exact copy of É still matches. Also retain the previous match for é.
	query := s.db.Where(givenFirst+" LIKE LOWER(?)", "%"+term+"%")
	if folded := strings.ToLower(term); folded != term && strings.ContainsFunc(term, func(r rune) bool { return r > unicode.MaxASCII }) {
		query = query.Or(givenFirst+" LIKE ?", "%"+folded+"%")
	}

	words := strings.FieldsFunc(term, func(r rune) bool {
		return unicode.IsSpace(r) || r == ',' || r == '(' || r == ')'
	})
	if len(words) != 0 {
		pattern := strings.Join(words, "% %")
		if pattern != term {
			query = query.Or(givenFirst+" LIKE LOWER(?)", "%"+pattern+"%")
		}
		if len(words) > 1 {
			query = query.Or(familyFirst+" LIKE LOWER(?)", "%"+pattern+"%")
		}
	}
	return query
}

func (s *ContactService) QuickSearch(vaultID, term, userID string) ([]dto.ContactSearchItem, error) {
	if term == "" {
		return []dto.ContactSearchItem{}, nil
	}

	var contacts []models.Contact
	if err := s.db.Where("vault_id = ?", vaultID).
		Where(s.contactNameMatches(term)).
		Order("first_name ASC, last_name ASC").
		Limit(5).
		Find(&contacts).Error; err != nil {
		return nil, err
	}

	formatter, err := newContactNameFormatter(s.db, userID)
	if err != nil {
		return nil, err
	}
	result := make([]dto.ContactSearchItem, len(contacts))
	for i := range contacts {
		name, err := formatter.format(&contacts[i], "")
		if err != nil {
			return nil, err
		}
		result[i] = dto.ContactSearchItem{
			ID:   contacts[i].ID,
			Name: name,
		}
	}
	return result, nil
}

func (s *ContactService) ListSelectableContacts(vaultID, userID, search string) ([]dto.ContactSearchItem, error) {
	query := s.db.Where("vault_id = ?", vaultID)
	if search != "" {
		query = query.Where(s.contactNameMatches(search))
	}

	var contacts []models.Contact
	if err := query.Order("listed DESC, first_name ASC, last_name ASC").Find(&contacts).Error; err != nil {
		return nil, err
	}

	formatter, err := newContactNameFormatter(s.db, userID)
	if err != nil {
		return nil, err
	}

	result := make([]dto.ContactSearchItem, len(contacts))
	for i := range contacts {
		name, err := formatter.format(&contacts[i], "")
		if err != nil {
			return nil, err
		}
		result[i] = dto.ContactSearchItem{
			ID:   contacts[i].ID,
			Name: name,
		}
	}

	return result, nil
}

// validateContactBelongsToVault checks that a contact exists and belongs to the given vault.
// Returns ErrContactNotFound if the contact does not exist or belongs to a different vault.
func validateContactBelongsToVault(db *gorm.DB, contactID, vaultID string) error {
	var contact models.Contact
	if err := db.Where("id = ? AND vault_id = ?", contactID, vaultID).First(&contact).Error; err != nil {
		return ErrContactNotFound
	}
	return nil
}

// Imported names can consist entirely of structured components. Keep
// those profiles editable without allowing an ordinary name to be cleared.
func retainsStructuredName(contact models.Contact, req dto.UpdateContactRequest) bool {
	if validateContactName(ptrToStr(contact.FirstName), ptrToStr(contact.Nickname)) == nil {
		return false
	}
	var before, after bool
	for _, component := range []struct {
		key    string
		stored *string
		value  string
	}{
		{"middle_name", contact.MiddleName, req.MiddleName},
		{"last_name", contact.LastName, req.LastName},
		{"prefix", contact.Prefix, req.Prefix},
		{"suffix", contact.Suffix, req.Suffix},
	} {
		present := strings.TrimSpace(ptrToStr(component.stored)) != ""
		before = before || present
		if editsProfileField(req, component.key) {
			present = strings.TrimSpace(component.value) != ""
		}
		after = after || present
	}
	return before && after
}

func validateContactName(firstName, nickname string) error {
	if strings.TrimSpace(firstName) == "" && strings.TrimSpace(nickname) == "" {
		return ErrContactNameRequired
	}
	return nil
}

func strPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func favoriteOrderClause(userID string) string {
	return "CASE WHEN id IN (SELECT contact_id FROM contact_vault_user WHERE user_id = '" + userID + "' AND is_favorite = true) THEN 0 ELSE 1 END"
}

func contactSortOrder(sort string) string {
	switch sort {
	case "first_name":
		return "first_name ASC, last_name ASC"
	case "last_name":
		return "last_name ASC, first_name ASC"
	case "created_at":
		return "created_at DESC, first_name ASC, last_name ASC"
	case "first_met_at":
		return "CASE WHEN first_met_at IS NOT NULL OR first_met_year IS NOT NULL THEN 0 ELSE 1 END ASC, CASE WHEN first_met_at IS NOT NULL THEN 1 ELSE 0 END DESC, first_met_at DESC, first_met_year DESC, first_met_month DESC, first_met_day DESC, first_name ASC, last_name ASC"
	default:
		return "updated_at DESC, first_name ASC, last_name ASC"
	}
}

func toContactResponse(c *models.Contact, isFavorite bool, formatter *contactNameFormatter) (dto.ContactResponse, error) {
	var firstMetThroughContact *dto.ContactSearchItem
	var firstMetThroughContactID *string
	if c.FirstMetThrough != nil && c.FirstMetThrough.VaultID == c.VaultID {
		firstMetThroughContactID = c.FirstMetThroughContactID
		name, err := formatter.format(c.FirstMetThrough, "")
		if err != nil {
			return dto.ContactResponse{}, err
		}
		firstMetThroughContact = &dto.ContactSearchItem{
			ID:   c.FirstMetThrough.ID,
			Name: name,
		}
	}

	return dto.ContactResponse{
		ID:                       c.ID,
		VaultID:                  c.VaultID,
		FirstName:                ptrToStr(c.FirstName),
		LastName:                 ptrToStr(c.LastName),
		MiddleName:               ptrToStr(c.MiddleName),
		Nickname:                 ptrToStr(c.Nickname),
		MaidenName:               ptrToStr(c.MaidenName),
		Prefix:                   ptrToStr(c.Prefix),
		Suffix:                   ptrToStr(c.Suffix),
		GenderID:                 c.GenderID,
		PronounID:                c.PronounID,
		TemplateID:               c.TemplateID,
		CompanyID:                c.CompanyID,
		ReligionID:               c.ReligionID,
		FileID:                   c.FileID,
		JobPosition:              ptrToStr(c.JobPosition),
		LastTalkedTo:             c.LastTalkedTo,
		FirstMetIsInstant:        c.FirstMetIsInstant,
		FirstMetAt:               ContactFirstMetResponse(c.FirstMetAt, c.FirstMetIsInstant),
		FirstMetDatePrecision:    responseContactFirstMetPrecision(c),
		FirstMetYear:             c.FirstMetYear,
		FirstMetMonth:            c.FirstMetMonth,
		FirstMetDay:              c.FirstMetDay,
		FirstMetThroughContactID: firstMetThroughContactID,
		FirstMetThroughContact:   firstMetThroughContact,
		StayInTouchFrequencyDays: c.StayInTouchFrequencyDays,
		StayInTouchTriggerDate:   c.StayInTouchTriggerDate,
		Listed:                   c.Listed,
		ShowQuickFacts:           c.ShowQuickFacts,
		IsArchived:               !c.Listed,
		IsFavorite:               isFavorite,
		NeedsVerification:        c.NeedsVerification,
		CreatedAt:                c.CreatedAt,
		UpdatedAt:                c.UpdatedAt,
	}, nil
}

func calculateStayInTouchTriggerDate(lastTalkedTo *time.Time, frequencyDays *int) *time.Time {
	if lastTalkedTo == nil || frequencyDays == nil {
		return nil
	}
	triggerDate := lastTalkedTo.AddDate(0, 0, *frequencyDays)
	return &triggerDate
}

func validateContactFirstMetRequest(firstMetAt *time.Time, precision *string, year *int, month *int, day *int) error {
	if firstMetAt != nil {
		if precision != nil || year != nil || month != nil || day != nil {
			return ErrContactInvalidFirstMetPrecision
		}
		return nil
	}
	if precision == nil || *precision == "" {
		if year != nil || month != nil || day != nil {
			return ErrContactInvalidFirstMetPrecision
		}
		return nil
	}
	return nil
}

func resolveStayInTouchTriggerDate(contact *models.Contact) *time.Time {
	if contact.StayInTouchTriggerDate != nil {
		return contact.StayInTouchTriggerDate
	}
	return calculateStayInTouchTriggerDate(contact.LastTalkedTo, contact.StayInTouchFrequencyDays)
}

func daysBetween(from, to time.Time) int {
	if to.Before(from) {
		return 0
	}
	return int(to.Sub(from).Hours() / 24)
}

func applyContactImportantDateChanges(db *gorm.DB, contactID, vaultID string, changes *dto.ImportantDateChangesRequest) ([]uint, error) {
	if changes == nil {
		return nil, nil
	}
	// A later update or creation in this batch may add a linked reminder.
	if err := lockReminderMemberships(db, vaultID); err != nil {
		return nil, err
	}
	// An early reschedule locks users, while a later date or reminder
	// creation needs publication. Take publication first, as moves do.
	if err := models.LockCalendarPublicationShared(db, vaultID); err != nil {
		return nil, err
	}
	// Lock the entire batch before the first change locks recipients.
	// Otherwise a direct edit can hold a later reminder and wait for those users.
	dateIDs := make([]uint, 0, len(changes.Delete)+len(changes.Update))
	dateIDs = append(dateIDs, changes.Delete...)
	for _, update := range changes.Update {
		dateIDs = append(dateIDs, update.ID)
	}
	if len(dateIDs) > 1 {
		if _, err := lockReminderIDs(db.Where("contact_id = ? AND important_date_id IN ?", contactID, dateIDs)); err != nil {
			return nil, err
		}
	}
	importantDateService := NewImportantDateService(db)
	for _, id := range changes.Delete {
		if err := importantDateService.delete(id, contactID, vaultID); err != nil {
			return nil, err
		}
	}
	for _, update := range changes.Update {
		if _, err := importantDateService.update(update.ID, contactID, vaultID, update.ImportantDate); err != nil {
			return nil, err
		}
	}
	// Capture each insert here. Equal dates are legitimate distinct rows,
	// and a later read cannot identify which ones this transaction created.
	var createdIDs []uint
	for _, create := range changes.Create {
		created, err := importantDateService.create(contactID, vaultID, create)
		if err != nil {
			return nil, err
		}
		createdIDs = append(createdIDs, created.ID)
	}
	return createdIDs, nil
}

func (viewer *CalendarViewer) nameFormatter() *contactNameFormatter {
	return &contactNameFormatter{userNameOrder: viewer.User.NameOrder}
}

// Use one viewer day for the response, including every row of a list.
func enrichContactWithImportantDates(db *gorm.DB, contact *dto.ContactResponse, today time.Time) error {
	var dates []models.ContactImportantDate
	if err := db.Preload("ContactImportantDateType").
		Where("contact_id = ?", contact.ID).
		Order(contactCalendarOrder).
		Find(&dates).Error; err != nil {
		return err
	}
	contact.ImportantDates = make([]dto.ImportantDateResponse, len(dates))
	for i := range dates {
		dateResponse := toImportantDateResponse(&dates[i])
		contact.ImportantDates[i] = dateResponse
		if contact.Birthdate == nil && dates[i].ContactImportantDateType != nil &&
			dates[i].ContactImportantDateType.InternalType != nil &&
			*dates[i].ContactImportantDateType.InternalType == "birthdate" {
			birthdate := dateResponse
			contact.Birthdate = &birthdate
			contact.Age = calculateAgeFromDate(&dates[i], today)
		}
	}
	return nil
}

func (s *ContactService) fetchBirthdayAndGroupMaps(contactIDs []string) (map[string]*models.ContactImportantDate, map[string][]dto.ContactGroupBrief, error) {
	birthdayMap := make(map[string]*models.ContactImportantDate)
	if len(contactIDs) > 0 {
		var dates []models.ContactImportantDate
		if err := s.db.Joins("JOIN contact_important_date_types ON contact_important_date_types.id = contact_important_dates.contact_important_date_type_id").
			Where("contact_important_dates.contact_id IN ? AND contact_important_date_types.internal_type = ?", contactIDs, "birthdate").
			Where("contact_important_dates.deleted_at IS NULL").
			Order("contact_important_dates.created_at ASC, contact_important_dates.id ASC").
			Find(&dates).Error; err != nil {
			return nil, nil, err
		}
		for i := range dates {
			birthdayMap[dates[i].ContactID] = &dates[i]
		}
	}

	groupMap := make(map[string][]dto.ContactGroupBrief)
	if len(contactIDs) > 0 {
		type groupRow struct {
			ContactID string
			GroupID   uint
			GroupName string
		}
		var rows []groupRow
		if err := s.db.Table("contact_group").
			Select("contact_group.contact_id, groups.id as group_id, groups.name as group_name").
			Joins("JOIN groups ON groups.id = contact_group.group_id").
			Where("contact_group.contact_id IN ?", contactIDs).
			Where("groups.deleted_at IS NULL").
			Scan(&rows).Error; err != nil {
			return nil, nil, err
		}
		for _, r := range rows {
			groupMap[r.ContactID] = append(groupMap[r.ContactID], dto.ContactGroupBrief{ID: r.GroupID, Name: r.GroupName})
		}
	}

	return birthdayMap, groupMap, nil
}

func enrichContactsWithBirthdayAndGroups(result []dto.ContactResponse, contacts []models.Contact, birthdayMap map[string]*models.ContactImportantDate, groupMap map[string][]dto.ContactGroupBrief, today time.Time) {
	for i, c := range contacts {
		if bd, ok := birthdayMap[c.ID]; ok {
			birthdate := toImportantDateResponse(bd)
			result[i].Birthdate = &birthdate
			result[i].Age = calculateAgeFromDate(bd, today)
		}
		if groups, ok := groupMap[c.ID]; ok {
			result[i].Groups = groups
		}
	}
}

func calculateAgeFromDate(d *models.ContactImportantDate, today time.Time) *int {
	// Contact views show an exact age. Only age bands allow partial dates.
	if d.Month == nil || d.Day == nil {
		return nil
	}
	return ageFromPartialBirthdate(d, today)
}

// A missing month or day can still give a useful age band. Invalid parts
// from older imports (including a known year zero) cannot establish an age.
func ageFromPartialBirthdate(date *models.ContactImportantDate, now time.Time) *int {
	// A plausible Gregorian projection does not validate the lunar source,
	// even when the original year is known.
	if !validCalendarSource(date.CalendarType, date.OriginalYear, date.OriginalMonth, date.OriginalDay) {
		return nil
	}
	year := importantDateYear(date)
	if year == nil || !validCalendarParts(year, date.Month, date.Day) {
		return nil
	}
	age := now.Year() - *year
	if date.Month != nil {
		beforeBirthdayMonth := int(now.Month()) < *date.Month
		inBirthdayMonth := int(now.Month()) == *date.Month
		beforeBirthday := date.Day != nil && now.Day() < *date.Day
		if beforeBirthdayMonth || (inBirthdayMonth && beforeBirthday) {
			age--
		}
	}
	if age < 0 {
		return nil
	}
	return &age
}
