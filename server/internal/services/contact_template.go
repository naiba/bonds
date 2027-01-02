package services

import (
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

type ContactTemplateService struct {
	db *gorm.DB
}

func NewContactTemplateService(db *gorm.DB) *ContactTemplateService {
	return &ContactTemplateService{db: db}
}

func (s *ContactTemplateService) UpdateTemplate(contactID, vaultID, userID string, req dto.UpdateContactTemplateRequest) (*dto.ContactResponse, error) {
	return changeContactProfile(s.db, contactID, vaultID, userID, func(tx *gorm.DB, c *models.Contact) error {
		if err := validateContactTemplateBelongsToVault(tx, req.TemplateID, vaultID); err != nil {
			return err
		}
		c.TemplateID = req.TemplateID
		return nil
	}, "template_id")
}

func validateContactTemplateBelongsToVault(db *gorm.DB, templateID *uint, vaultID string) error {
	if templateID == nil {
		return nil
	}
	var count int64
	if err := db.Model(&models.VaultContactTemplate{}).
		Where("id = ? AND vault_id = ?", *templateID, vaultID).
		Count(&count).Error; err != nil {
		return err
	}
	if count != 1 {
		return ErrContactLayoutNotFound
	}
	return nil
}
