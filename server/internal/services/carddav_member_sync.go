package services

import (
	"errors"
	"slices"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

var ErrInvalidCardDAVMemberSync = errors.New("CardDAV sync requires a label of this vault and unique supported sync fields")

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
	if req.LabelID != nil {
		// A foreign label would never match and could reveal label IDs of other vaults.
		var count int64
		if err := s.db.Model(&models.Label{}).Where("id = ? AND vault_id = ?", *req.LabelID, vaultID).Count(&count).Error; err != nil {
			return nil, err
		}
		if count == 0 {
			return nil, ErrInvalidCardDAVMemberSync
		}
	}
	var sync *models.CardDAVMemberSync
	if req.LabelID != nil || len(req.SyncFields) > 0 {
		sync = &models.CardDAVMemberSync{LabelID: req.LabelID, SyncFields: req.SyncFields}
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
	resp := &dto.CardDAVMemberSyncResponse{SyncFields: []string{}, Labels: make([]dto.CardDAVSyncLabelOption, 0, len(labels))}
	if sync != nil {
		resp.LabelID = sync.LabelID
		resp.SyncFields = append(resp.SyncFields, sync.SyncFields...)
	}
	for _, label := range labels {
		resp.Labels = append(resp.Labels, dto.CardDAVSyncLabelOption{ID: label.ID, Name: label.Name})
	}
	return resp, nil
}
