package dto

type UpdateCardDAVMemberSyncRequest struct {
	// Null or omitted synchronizes contacts regardless of labels.
	LabelID *uint `json:"label_id" example:"1"`
	// Empty synchronizes every field group.
	SyncFields []string `json:"sync_fields" example:"phone,email"`
}

type CardDAVSyncLabelOption struct {
	ID   uint   `json:"id" example:"1"`
	Name string `json:"name" example:"Phone Sync"`
}

type CardDAVMemberSyncResponse struct {
	LabelID    *uint                    `json:"label_id" example:"1"`
	SyncFields []string                 `json:"sync_fields" example:"phone,email"`
	Labels     []CardDAVSyncLabelOption `json:"labels"`
}

type BulkLabelContactsRequest struct {
	ContactIDs []string `json:"contact_ids" validate:"required,min=1,max=500" example:"[\"550e8400-e29b-41d4-a716-446655440000\"]"`
}

type BulkLabelContactsResponse struct {
	LabeledCount int `json:"labeled_count" example:"2"`
}
