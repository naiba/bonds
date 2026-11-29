package dto

import "github.com/naiba/bonds/internal/models"

type UpdateCardDAVMemberSyncRequest struct {
	// "all" or "any"; required when conditions are given.
	Match string `json:"match" example:"all"`
	// Empty synchronizes every contact of the vault.
	Conditions []models.CardDAVSyncCondition `json:"conditions"`
	// Empty synchronizes every field group.
	SyncFields []string `json:"sync_fields" example:"phone,email"`
}

type CardDAVSyncLabelOption struct {
	ID   uint   `json:"id" example:"1"`
	Name string `json:"name" example:"Phone Sync"`
}

type CardDAVMemberSyncResponse struct {
	Match      string                        `json:"match" example:"all"`
	Conditions []models.CardDAVSyncCondition `json:"conditions"`
	SyncFields []string                      `json:"sync_fields" example:"phone,email"`
	Labels     []CardDAVSyncLabelOption      `json:"labels"`
}

type BulkLabelContactsRequest struct {
	ContactIDs []string `json:"contact_ids" validate:"required,min=1,max=500" example:"[\"550e8400-e29b-41d4-a716-446655440000\"]"`
}

type BulkLabelContactsResponse struct {
	LabeledCount int `json:"labeled_count" example:"2"`
}
