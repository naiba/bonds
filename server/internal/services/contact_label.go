package services

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrContactLabelNotFound = errors.New("contact label not found")
var ErrContactLabelConflict = errors.New("contact label assignment changed")
var ErrContactLabelNameRequired = errors.New("label name is required")

type ContactLabelService struct {
	db *gorm.DB
}

func NewContactLabelService(db *gorm.DB) *ContactLabelService {
	return &ContactLabelService{db: db}
}

func (s *ContactLabelService) List(contactID, vaultID string) ([]dto.ContactLabelResponse, error) {
	if err := validateContactBelongsToVault(s.db, contactID, vaultID); err != nil {
		return nil, err
	}
	var pivots []models.ContactLabel
	if err := s.db.Where("contact_id = ?", contactID).Order("created_at DESC").Find(&pivots).Error; err != nil {
		return nil, err
	}
	if len(pivots) == 0 {
		return []dto.ContactLabelResponse{}, nil
	}

	labelIDs := make([]uint, len(pivots))
	for i, p := range pivots {
		labelIDs[i] = p.LabelID
	}
	var labels []models.Label
	if err := s.db.Where("id IN ?", labelIDs).Find(&labels).Error; err != nil {
		return nil, err
	}
	labelMap := make(map[uint]models.Label)
	for _, l := range labels {
		labelMap[l.ID] = l
	}

	result := make([]dto.ContactLabelResponse, len(pivots))
	for i, p := range pivots {
		l := labelMap[p.LabelID]
		result[i] = dto.ContactLabelResponse{
			ID:        p.ID,
			LabelID:   p.LabelID,
			Name:      l.Name,
			BgColor:   l.BgColor,
			TextColor: l.TextColor,
			CreatedAt: p.CreatedAt,
		}
	}
	return result, nil
}

func (s *ContactLabelService) Add(contactID, vaultID string, req dto.AddContactLabelRequest) (*dto.ContactLabelResponse, error) {
	return s.AddWithSubmission(contactID, vaultID, req, "", "")
}

// The assignment can disappear or change label in place. Order by
// contact and label, not by the lifetime of a particular pivot row.
func labelResource(id uint) string { return fmt.Sprintf("label:%d", id) }

func orderLabelAssignment(tx *gorm.DB, contactID string, row *models.ContactProfileSubmission, labels ...uint) error {
	resources := make([]string, 0, len(labels))
	for _, id := range labels {
		resources = append(resources, labelResource(id))
	}
	return orderContactEdit(tx, contactID, row, resources)
}

// Resolve a lost response under the same contact lock as the write. A
// resolved reservation cannot be replayed, even if the assignment has
// since been removed or replaced. The editor reads the receipt via
// PrepareContactEdit rather than inferring completion from a label list.
func beginLabelAssignment(tx *gorm.DB, contactID, vaultID, userID, key string, labelID, removeID uint) (*models.ContactProfileSubmission, error) {
	row, err := beginContactEdit(tx, contactID, vaultID, userID, key, "label", labelID, struct{ LabelID, RemoveID uint }{labelID, removeID})
	if errors.Is(err, errProfileAlreadySaved) {
		return nil, ErrProfileSubmissionConflict
	}
	return row, err
}

func (s *ContactLabelService) AddWithSubmission(contactID, vaultID string, req dto.AddContactLabelRequest, userID, key string) (*dto.ContactLabelResponse, error) {
	var label models.Label
	var pivot models.ContactLabel
	err := CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		if err := lockContactsBelongToVault(tx, []string{contactID}, vaultID); err != nil {
			return err
		}
		receipt, err := beginLabelAssignment(tx, contactID, vaultID, userID, key, req.LabelID, 0)
		if err != nil {
			return err
		}
		if err := orderLabelAssignment(tx, contactID, receipt, req.LabelID); err != nil {
			return err
		}
		if err := tx.Where("id = ? AND vault_id = ?", req.LabelID, vaultID).First(&label).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrLabelNotFound
			}
			return err
		}
		if _, err := assignContactLabel(tx, contactID, label.ID, &pivot); err != nil {
			return err
		}
		return commitContactEdit(tx, receipt, 0)
	})
	if err != nil {
		return nil, err
	}

	resp := dto.ContactLabelResponse{
		ID:        pivot.ID,
		LabelID:   pivot.LabelID,
		Name:      label.Name,
		BgColor:   label.BgColor,
		TextColor: label.TextColor,
		CreatedAt: pivot.CreatedAt,
	}
	return &resp, nil
}

// Both callers hold the contact lock. Editors may have read the same
// missing assignment, or be retrying a POST whose response was lost.
func assignContactLabel(tx *gorm.DB, contactID string, labelID uint, pivot *models.ContactLabel) (alreadyAssigned bool, err error) {
	if err := tx.Where("label_id = ? AND contact_id = ?", labelID, contactID).Limit(1).Find(pivot).Error; err != nil {
		return false, err
	}
	if pivot.ID != 0 {
		return true, nil
	}
	*pivot = models.ContactLabel{LabelID: labelID, ContactID: contactID}
	return false, tx.Create(pivot).Error
}

// AssignByName finds the vault label whose slug matches the name (the same
// uniqueness key Vault Settings uses) or creates it with default colors, then
// assigns it to the contact. Everything runs in one transaction so a rejected
// contact never leaves a newly created label behind, and an existing
// assignment is returned instead of duplicated.
//
// Slug matching only happens here: a JS re-implementation diverged from Go on
// Unicode case mapping ("İstanbul", final sigma) and showed "Create" for names
// that resolved to an existing label. The response flags tell the client what
// really happened instead.
func (s *ContactLabelService) AssignByName(contactID, vaultID string, req dto.AssignContactLabelByNameRequest) (*dto.AssignContactLabelByNameResponse, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, ErrContactLabelNameRequired
	}
	var label models.Label
	var pivot models.ContactLabel
	labelCreated := false
	alreadyAssigned := false
	err := CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		if err := lockContactsBelongToVault(tx, []string{contactID}, vaultID); err != nil {
			return err
		}
		candidate := models.Label{
			VaultID:   vaultID,
			Name:      name,
			Slug:      generateSlug(name),
			BgColor:   "bg-zinc-200",
			TextColor: "text-zinc-700",
		}
		// A concurrent request may insert the same slug first; DO NOTHING lets
		// both requests converge on the single stored label instead of failing
		// on the (vault_id, slug) unique index.
		insert := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&candidate)
		if insert.Error != nil {
			return insert.Error
		}
		labelCreated = insert.RowsAffected == 1
		if err := tx.Where("vault_id = ? AND slug = ?", vaultID, candidate.Slug).First(&label).Error; err != nil {
			return err
		}
		if err := orderLabelAssignment(tx, contactID, nil, label.ID); err != nil {
			return err
		}
		var err error
		alreadyAssigned, err = assignContactLabel(tx, contactID, label.ID, &pivot)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &dto.AssignContactLabelByNameResponse{
		ContactLabelResponse: dto.ContactLabelResponse{
			ID:        pivot.ID,
			LabelID:   pivot.LabelID,
			Name:      label.Name,
			BgColor:   label.BgColor,
			TextColor: label.TextColor,
			CreatedAt: pivot.CreatedAt,
		},
		LabelCreated:    labelCreated,
		AlreadyAssigned: alreadyAssigned,
	}, nil
}

// AddToContacts assigns one vault label to many contacts at once, so members can
// adopt a label-filtered CardDAV book. Contacts already carrying the label are
// left unchanged; any foreign or missing contact rejects the whole request.
func (s *ContactLabelService) AddToContacts(vaultID string, labelID uint, contactIDs []string) (*dto.BulkLabelContactsResponse, error) {
	uniqueContactIDs, err := validateAndDedupeContactIDs(contactIDs)
	if err != nil {
		return nil, err
	}
	labeled := 0
	err = CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		if err := lockContactsBelongToVault(tx, uniqueContactIDs, vaultID); err != nil {
			return err
		}
		var label models.Label
		if err := tx.Where("id = ? AND vault_id = ?", labelID, vaultID).First(&label).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrLabelNotFound
			}
			return err
		}
		var alreadyLabeled []string
		if err := tx.Model(&models.ContactLabel{}).Where("label_id = ? AND contact_id IN ?", labelID, uniqueContactIDs).Pluck("contact_id", &alreadyLabeled).Error; err != nil {
			return err
		}
		// An idempotent assignment still supersedes older edits. Fence it
		// in the same transaction without a round trip per locked contact.
		if err := orderBulkLabelAssignment(tx, uniqueContactIDs, labelID); err != nil {
			return err
		}
		existing := make(map[string]bool, len(alreadyLabeled))
		for _, id := range alreadyLabeled {
			existing[id] = true
		}
		var additions []models.ContactLabel
		for _, id := range uniqueContactIDs {
			if !existing[id] {
				additions = append(additions, models.ContactLabel{LabelID: labelID, ContactID: id})
			}
		}
		labeled = len(additions)
		if labeled == 0 {
			return nil
		}
		return tx.CreateInBatches(additions, 100).Error
	})
	if err != nil {
		return nil, err
	}
	return &dto.BulkLabelContactsResponse{LabeledCount: labeled}, nil
}

func orderBulkLabelAssignment(tx *gorm.DB, contactIDs []string, labelID uint) error {
	// As in latestContactReservation, the largest sequence and longest
	// lifetime may belong to different reservations. Select expires_at
	// directly so the SQLite driver keeps its timestamp type.
	ranked := tx.Model(&models.ContactProfileSubmission{}).
		Select("contact_id, MAX(sequence) OVER (PARTITION BY contact_id) AS sequence, expires_at, "+
			"ROW_NUMBER() OVER (PARTITION BY contact_id ORDER BY expires_at DESC) AS expiry_rank").
		Where("contact_id IN ?", contactIDs)
	var latest []models.ContactProfileSubmission
	if err := tx.Table("(?) AS reservations", ranked).Select("contact_id, sequence, expires_at").Where("expiry_rank = 1").Find(&latest).Error; err != nil {
		return err
	}
	now := time.Now().UTC()
	resource := labelResource(labelID)
	orders := make([]models.ContactEditOrder, 0, len(latest))
	for _, r := range latest {
		if r.ExpiresAt.After(now) {
			orders = append(orders, models.ContactEditOrder{ContactID: r.ContactID, Resource: resource, Sequence: r.Sequence, ExpiresAt: r.ExpiresAt})
		}
	}
	return saveContactEditOrders(tx, orders)
}

func (s *ContactLabelService) Update(contactID, vaultID string, pivotID uint, req dto.UpdateContactLabelRequest) (*dto.ContactLabelResponse, error) {
	var pivot models.ContactLabel
	var newLabel models.Label
	err := CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		if err := LockContactForWrite(tx, contactID, vaultID); err != nil {
			return err
		}
		if err := tx.Where("id = ? AND contact_id = ?", pivotID, contactID).First(&pivot).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrContactLabelNotFound
			}
			return err
		}
		// A second editor may have replaced the label in place, or
		// independently assigned the requested label to this contact.
		if req.ExpectedLabelID != nil && *req.ExpectedLabelID != pivot.LabelID {
			return ErrContactLabelConflict
		}
		if err := tx.Where("id = ? AND vault_id = ?", req.LabelID, vaultID).First(&newLabel).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrLabelNotFound
			}
			return err
		}
		if err := orderLabelAssignment(tx, contactID, nil, pivot.LabelID, req.LabelID); err != nil {
			return err
		}
		if pivot.LabelID == req.LabelID {
			return nil
		}
		var count int64
		if err := tx.Model(&models.ContactLabel{}).Where("contact_id = ? AND label_id = ?", contactID, req.LabelID).Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			return ErrContactLabelConflict
		}
		pivot.LabelID = req.LabelID
		return updateContactRecord(tx, &pivot, contactID, vaultID, ErrContactLabelNotFound, "label_id")
	})
	if err != nil {
		return nil, err
	}
	resp := dto.ContactLabelResponse{
		ID:        pivot.ID,
		LabelID:   pivot.LabelID,
		Name:      newLabel.Name,
		BgColor:   newLabel.BgColor,
		TextColor: newLabel.TextColor,
		CreatedAt: pivot.CreatedAt,
	}
	return &resp, nil
}

func (s *ContactLabelService) Remove(contactID, vaultID string, pivotID uint) error {
	return s.RemoveAssignment(contactID, vaultID, pivotID, nil)
}

func (s *ContactLabelService) RemoveAssignment(contactID, vaultID string, pivotID uint, expected *uint) error {
	return s.RemoveWithSubmission(contactID, vaultID, pivotID, expected, "", "")
}

func (s *ContactLabelService) RemoveWithSubmission(contactID, vaultID string, pivotID uint, expected *uint, userID, key string) error {
	if key != "" && expected == nil {
		return ErrProfileSubmissionConflict
	}
	return CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		if err := LockContactForWrite(tx, contactID, vaultID); err != nil {
			return err
		}
		// PUT can reuse the assignment ID between the editor's read and
		// this DELETE. Only the original pair is part of the user's edit.
		query := tx.Where("id = ? AND contact_id = ?", pivotID, contactID)
		var receipt *models.ContactProfileSubmission
		if expected != nil {
			var err error
			receipt, err = beginLabelAssignment(tx, contactID, vaultID, userID, key, *expected, pivotID)
			if err != nil {
				return err
			}
			query = query.Where("label_id = ?", *expected)
			if err := orderLabelAssignment(tx, contactID, receipt, *expected); err != nil {
				if !errors.Is(err, ErrProfileSubmissionConflict) {
					return err
				}
				// A newer edit may already have removed this exact pair.
				// Confirm the no-op without changing its order. If the
				// pair was restored in place, the stale delete must fail.
				var matches int64
				if countErr := query.Model(&models.ContactLabel{}).Count(&matches).Error; countErr != nil {
					return countErr
				}
				if matches == 0 {
					return commitContactEdit(tx, receipt, 0)
				}
				return err
			}
		} else {
			var pivot models.ContactLabel
			if err := tx.Where("id = ? AND contact_id = ?", pivotID, contactID).Take(&pivot).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return ErrContactLabelNotFound
				}
				return err
			}
			if err := orderLabelAssignment(tx, contactID, nil, pivot.LabelID); err != nil {
				return err
			}
		}
		result := query.Delete(&models.ContactLabel{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 && expected == nil {
			return ErrContactLabelNotFound
		}
		return commitContactEdit(tx, receipt, 0)
	})
}
