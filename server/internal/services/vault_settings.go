package services

import (
	"errors"
	"slices"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

var (
	ErrInvalidCardDAVFilter = errors.New("CardDAV filter requires match all or any, at most eight unique supported fields, a label of this vault and unique supported sync fields")
	ErrVaultUserNotFound    = errors.New("vault user not found")
	ErrUserEmailNotFound    = errors.New("user with this email not found")
	ErrUserAlreadyInVault   = errors.New("user already in vault")
	ErrCannotRemoveSelf     = errors.New("cannot remove yourself from vault")
	ErrLastVaultManager     = errors.New("vault must retain at least one manager")
	ErrLabelNotFound        = errors.New("label not found")
	ErrDateTypeNotFound     = errors.New("important date type not found")
	ErrCannotDeleteDefault  = errors.New("cannot delete default item")
	ErrMoodParamNotFound    = errors.New("mood tracking parameter not found")
	ErrLifeCategoryNotFound = errors.New("activity category not found")
	ErrLifeTypeNotFound     = errors.New("activity type not found")
	ErrQuickFactTplNotFound = errors.New("quick fact template not found")
)

type VaultSettingsService struct {
	db *gorm.DB
}

func NewVaultSettingsService(db *gorm.DB) *VaultSettingsService {
	return &VaultSettingsService{db: db}
}

func (s *VaultSettingsService) Get(vaultID string) (*dto.VaultSettingsResponse, error) {
	var vault models.Vault
	if err := s.db.First(&vault, "id = ?", vaultID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrVaultNotFound
		}
		return nil, err
	}
	return toVaultSettingsResponse(&vault), nil
}

func (s *VaultSettingsService) Update(vaultID string, req dto.UpdateVaultSettingsRequest) (*dto.VaultSettingsResponse, error) {
	if req.CardDAVFilter != nil {
		filter := req.CardDAVFilter
		if (len(filter.Fields) > 0 && filter.Match != "all" && filter.Match != "any") || len(filter.Fields) > 8 {
			return nil, ErrInvalidCardDAVFilter
		}
		allowed := []string{"phone", "email", "first_name", "last_name", "nickname", "organization", "job_title", "address"}
		for i, field := range filter.Fields {
			if !slices.Contains(allowed, field) || slices.Contains(filter.Fields[:i], field) {
				return nil, ErrInvalidCardDAVFilter
			}
		}
		for i, field := range filter.SyncFields {
			if !hasCardDAVSyncField(field) || slices.Contains(filter.SyncFields[:i], field) {
				return nil, ErrInvalidCardDAVFilter
			}
		}
		if filter.LabelID != nil {
			// A foreign label would never match and could reveal label IDs of other vaults.
			var count int64
			if err := s.db.Model(&models.Label{}).Where("id = ? AND vault_id = ?", *filter.LabelID, vaultID).Count(&count).Error; err != nil {
				return nil, err
			}
			if count == 0 {
				return nil, ErrInvalidCardDAVFilter
			}
		}
	}

	var vault models.Vault
	if err := s.db.First(&vault, "id = ?", vaultID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrVaultNotFound
		}
		return nil, err
	}
	if req.CardDAVFilter != nil {
		vault.CardDAVFilter = req.CardDAVFilter
		if len(req.CardDAVFilter.Fields) == 0 && req.CardDAVFilter.LabelID == nil && len(req.CardDAVFilter.SyncFields) == 0 {
			vault.CardDAVFilter = nil
		}
	}
	vault.Name = req.Name
	desc := req.Description
	vault.Description = &desc
	if err := s.db.Save(&vault).Error; err != nil {
		return nil, err
	}
	return toVaultSettingsResponse(&vault), nil
}

func (s *VaultSettingsService) UpdateVisibility(vaultID string, req dto.UpdateTabVisibilityRequest) (*dto.VaultSettingsResponse, error) {
	var vault models.Vault
	if err := s.db.First(&vault, "id = ?", vaultID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrVaultNotFound
		}
		return nil, err
	}
	updates := map[string]interface{}{}
	if req.ShowGroupTab != nil {
		updates["show_group_tab"] = *req.ShowGroupTab
	}
	if req.ShowTasksTab != nil {
		updates["show_tasks_tab"] = *req.ShowTasksTab
	}
	if req.ShowFilesTab != nil {
		updates["show_files_tab"] = *req.ShowFilesTab
	}
	if req.ShowJournalTab != nil {
		updates["show_journal_tab"] = *req.ShowJournalTab
	}
	if req.ShowCompaniesTab != nil {
		updates["show_companies_tab"] = *req.ShowCompaniesTab
	}
	if req.ShowReportsTab != nil {
		updates["show_reports_tab"] = *req.ShowReportsTab
	}
	if req.ShowCalendarTab != nil {
		updates["show_calendar_tab"] = *req.ShowCalendarTab
	}
	if len(updates) > 0 {
		if err := s.db.Model(&vault).Updates(updates).Error; err != nil {
			return nil, err
		}
		if err := s.db.First(&vault, "id = ?", vaultID).Error; err != nil {
			return nil, err
		}
	}
	return toVaultSettingsResponse(&vault), nil
}

func toVaultSettingsResponse(v *models.Vault) *dto.VaultSettingsResponse {
	desc := ""
	if v.Description != nil {
		desc = *v.Description
	}
	return &dto.VaultSettingsResponse{
		CardDAVFilter:     v.CardDAVFilter,
		ID:                v.ID,
		Name:              v.Name,
		Description:       desc,
		DefaultTemplateID: v.DefaultTemplateID,
		ShowGroupTab:      v.ShowGroupTab,
		ShowTasksTab:      v.ShowTasksTab,
		ShowFilesTab:      v.ShowFilesTab,
		ShowJournalTab:    v.ShowJournalTab,
		ShowCompaniesTab:  v.ShowCompaniesTab,
		ShowReportsTab:    v.ShowReportsTab,
		ShowCalendarTab:   v.ShowCalendarTab,
		CreatedAt:         v.CreatedAt,
		UpdatedAt:         v.UpdatedAt,
	}
}
