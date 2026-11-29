package services

import (
	"errors"
	"slices"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

var ErrInvalidCardDAVMemberSync = errors.New("CardDAV sync requires match all or any, at most 16 unique conditions on supported fields or labels of this vault, and unique supported sync fields")

// CardDAVPresenceFields are the contact fields a "field is filled" condition can test.
var CardDAVPresenceFields = []string{"phone", "email", "first_name", "last_name", "nickname", "organization", "job_title", "address"}

const maxCardDAVSyncConditions = 16

// CardDAVMemberSyncService manages each vault member's own CardDAV address
// book choices. The user ID always comes from the authenticated request, so a
// member (including a Viewer) can only read and change their own membership row.
type CardDAVMemberSyncService struct {
	db *gorm.DB
}

func NewCardDAVMemberSyncService(db *gorm.DB) *CardDAVMemberSyncService {
	return &CardDAVMemberSyncService{db: db}
}

func (s *CardDAVMemberSyncService) Get(vaultID, userID string) (*dto.CardDAVMemberSyncResponse, error) {
	var membership models.UserVault
	if err := s.db.Where("vault_id = ? AND user_id = ?", vaultID, userID).First(&membership).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrVaultUserNotFound
		}
		return nil, err
	}
	return s.toResponse(vaultID, membership.CardDAVSync)
}

func (s *CardDAVMemberSyncService) Update(vaultID, userID string, req dto.UpdateCardDAVMemberSyncRequest) (*dto.CardDAVMemberSyncResponse, error) {
	for i, field := range req.SyncFields {
		if !hasCardDAVSyncField(field) || slices.Contains(req.SyncFields[:i], field) {
			return nil, ErrInvalidCardDAVMemberSync
		}
	}
	if len(req.Conditions) > maxCardDAVSyncConditions || (len(req.Conditions) > 0 && req.Match != "all" && req.Match != "any") {
		return nil, ErrInvalidCardDAVMemberSync
	}
	conditions := make([]models.CardDAVSyncCondition, 0, len(req.Conditions))
	for _, condition := range req.Conditions {
		switch condition.Type {
		case models.CardDAVConditionFieldFilled:
			if condition.LabelID != nil || !slices.Contains(CardDAVPresenceFields, condition.Field) {
				return nil, ErrInvalidCardDAVMemberSync
			}
		case models.CardDAVConditionHasLabel:
			if condition.LabelID == nil || condition.Field != "" {
				return nil, ErrInvalidCardDAVMemberSync
			}
			// A foreign label would never match and could reveal label IDs of other vaults.
			var count int64
			if err := s.db.Model(&models.Label{}).Where("id = ? AND vault_id = ?", *condition.LabelID, vaultID).Count(&count).Error; err != nil {
				return nil, err
			}
			if count == 0 {
				return nil, ErrInvalidCardDAVMemberSync
			}
		default:
			return nil, ErrInvalidCardDAVMemberSync
		}
		if slices.ContainsFunc(conditions, func(existing models.CardDAVSyncCondition) bool {
			return existing.Type == condition.Type && existing.Field == condition.Field &&
				(existing.LabelID == nil || *existing.LabelID == *condition.LabelID)
		}) {
			return nil, ErrInvalidCardDAVMemberSync
		}
		conditions = append(conditions, condition)
	}
	var sync *models.CardDAVMemberSync
	if len(conditions) > 0 || len(req.SyncFields) > 0 {
		sync = &models.CardDAVMemberSync{SyncFields: req.SyncFields}
		if len(conditions) > 0 {
			sync.Match = req.Match
			sync.Conditions = conditions
		}
	}
	// Struct updates run the JSON serializer; Select writes NULL when clearing.
	result := s.db.Model(&models.UserVault{}).
		Where("vault_id = ? AND user_id = ?", vaultID, userID).
		Select("CardDAVSync").
		Updates(&models.UserVault{CardDAVSync: sync})
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, ErrVaultUserNotFound
	}
	return s.toResponse(vaultID, sync)
}

func (s *CardDAVMemberSyncService) toResponse(vaultID string, sync *models.CardDAVMemberSync) (*dto.CardDAVMemberSyncResponse, error) {
	// Members choose among the shared vault labels; Viewers cannot open the
	// Manager-only label settings, so the options travel with their config.
	var labels []models.Label
	if err := s.db.Where("vault_id = ?", vaultID).Order("name ASC").Find(&labels).Error; err != nil {
		return nil, err
	}
	resp := &dto.CardDAVMemberSyncResponse{Match: "all", Conditions: []models.CardDAVSyncCondition{}, SyncFields: []string{}, Labels: make([]dto.CardDAVSyncLabelOption, 0, len(labels))}
	if sync != nil {
		if sync.Match != "" {
			resp.Match = sync.Match
		}
		resp.Conditions = append(resp.Conditions, sync.Conditions...)
		resp.SyncFields = append(resp.SyncFields, sync.SyncFields...)
	}
	for _, label := range labels {
		resp.Labels = append(resp.Labels, dto.CardDAVSyncLabelOption{ID: label.ID, Name: label.Name})
	}
	return resp, nil
}
