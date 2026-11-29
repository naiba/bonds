package services

import (
	"errors"
	"net/url"
	"regexp"
	"strings"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

var ErrContactActionNotFound = errors.New("contact action not found")
var ErrInvalidContactActionURLTemplate = errors.New("invalid contact action url template")

// The template must start with a literal scheme so placeholder values can
// never decide which protocol handler opens the link.
var contactActionSchemePattern = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9+.-]*):`)

// Schemes that would run script inside the Bonds page instead of handing the
// link to an external application.
var blockedContactActionSchemes = map[string]bool{"javascript": true, "vbscript": true, "data": true}

type ContactActionService struct {
	db *gorm.DB
}

func NewContactActionService(db *gorm.DB) *ContactActionService {
	return &ContactActionService{db: db}
}

func validateContactActionURLTemplate(template string) error {
	match := contactActionSchemePattern.FindStringSubmatch(strings.TrimSpace(template))
	if match == nil || blockedContactActionSchemes[strings.ToLower(match[1])] {
		return ErrInvalidContactActionURLTemplate
	}
	return nil
}

func (s *ContactActionService) List(accountID string) ([]dto.ContactActionResponse, error) {
	var actions []models.ContactAction
	if err := s.db.Where("account_id = ?", accountID).Order("id ASC").Find(&actions).Error; err != nil {
		return nil, err
	}
	result := make([]dto.ContactActionResponse, len(actions))
	for i := range actions {
		result[i] = toContactActionResponse(&actions[i])
	}
	return result, nil
}

func (s *ContactActionService) Create(accountID string, req dto.ContactActionRequest) (*dto.ContactActionResponse, error) {
	if err := validateContactActionURLTemplate(req.URLTemplate); err != nil {
		return nil, err
	}
	action := models.ContactAction{
		AccountID:   accountID,
		Label:       strings.TrimSpace(req.Label),
		URLTemplate: strings.TrimSpace(req.URLTemplate),
	}
	if err := s.db.Create(&action).Error; err != nil {
		return nil, err
	}
	resp := toContactActionResponse(&action)
	return &resp, nil
}

func (s *ContactActionService) Update(accountID string, id uint, req dto.ContactActionRequest) (*dto.ContactActionResponse, error) {
	if err := validateContactActionURLTemplate(req.URLTemplate); err != nil {
		return nil, err
	}
	var action models.ContactAction
	if err := s.db.Where("id = ? AND account_id = ?", id, accountID).First(&action).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrContactActionNotFound
		}
		return nil, err
	}
	action.Label = strings.TrimSpace(req.Label)
	action.URLTemplate = strings.TrimSpace(req.URLTemplate)
	if err := s.db.Save(&action).Error; err != nil {
		return nil, err
	}
	resp := toContactActionResponse(&action)
	return &resp, nil
}

func (s *ContactActionService) Delete(accountID string, id uint) error {
	result := s.db.Where("id = ? AND account_id = ?", id, accountID).Delete(&models.ContactAction{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrContactActionNotFound
	}
	return nil
}

// ListLinksForContact expands every account action for a contact of the vault.
// Placeholder values are percent-encoded so contact data cannot inject extra
// query parameters or change the URL structure chosen by the administrator.
func (s *ContactActionService) ListLinksForContact(accountID, vaultID, contactID string) ([]dto.ContactActionLinkResponse, error) {
	var contact models.Contact
	if err := s.db.Where("id = ? AND vault_id = ?", contactID, vaultID).First(&contact).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrContactNotFound
		}
		return nil, err
	}
	var actions []models.ContactAction
	if err := s.db.Where("account_id = ?", accountID).Order("id ASC").Find(&actions).Error; err != nil {
		return nil, err
	}
	result := make([]dto.ContactActionLinkResponse, 0, len(actions))
	if len(actions) == 0 {
		return result, nil
	}

	firstName := ptrToStr(contact.FirstName)
	lastName := ptrToStr(contact.LastName)
	email, err := s.firstContactInformation(contactID, "email")
	if err != nil {
		return nil, err
	}
	phone, err := s.firstContactInformation(contactID, "phone")
	if err != nil {
		return nil, err
	}
	values := map[string]string{
		"first_name":  firstName,
		"middle_name": ptrToStr(contact.MiddleName),
		"last_name":   lastName,
		"nickname":    ptrToStr(contact.Nickname),
		"name":        strings.TrimSpace(firstName + " " + lastName),
		"email":       email,
		"phone":       phone,
	}
	replacements := make([]string, 0, len(values)*2)
	for key, value := range values {
		escaped := strings.ReplaceAll(url.QueryEscape(value), "+", "%20")
		replacements = append(replacements, "{"+key+"}", escaped)
	}
	replacer := strings.NewReplacer(replacements...)

	for _, action := range actions {
		// Rows written before validation existed (or edited directly in the
		// database) are skipped instead of rendering an unsafe link.
		if validateContactActionURLTemplate(action.URLTemplate) != nil {
			continue
		}
		result = append(result, dto.ContactActionLinkResponse{
			ID:    action.ID,
			Label: action.Label,
			URL:   replacer.Replace(action.URLTemplate),
		})
	}
	return result, nil
}

// firstContactInformation returns the oldest value of the given contact
// information kind (email/phone), matching the order shown on the contact page.
func (s *ContactActionService) firstContactInformation(contactID, infoType string) (string, error) {
	var data []string
	err := s.db.Model(&models.ContactInformation{}).
		Joins("JOIN contact_information_types ON contact_information_types.id = contact_information.type_id").
		Where("contact_information.contact_id = ? AND contact_information_types.type = ?", contactID, infoType).
		Order("contact_information.id ASC").
		Limit(1).
		Pluck("contact_information.data", &data).Error
	if err != nil || len(data) == 0 {
		return "", err
	}
	return data[0], nil
}

func toContactActionResponse(action *models.ContactAction) dto.ContactActionResponse {
	return dto.ContactActionResponse{
		ID:          action.ID,
		Label:       action.Label,
		URLTemplate: action.URLTemplate,
		CreatedAt:   action.CreatedAt,
		UpdatedAt:   action.UpdatedAt,
	}
}
