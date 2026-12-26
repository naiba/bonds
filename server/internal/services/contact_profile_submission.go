package services

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrProfileSubmissionConflict = errors.New("expired, cancelled or mismatched profile submission")
	errProfileAlreadySaved       = errors.New("profile submission already committed")
)

// Both resolution and save take the contact lock first. A delayed PUT can
// therefore either supply its receipt or be fenced out, never both.
func profileSubmission(tx *gorm.DB, contactID, vaultID, userID, id string) (*models.ContactProfileSubmission, error) {
	if err := NewVaultService(tx).CheckUserVaultAccess(userID, vaultID, models.PermissionEditor); err != nil {
		return nil, err
	}
	if id == "" {
		return nil, nil
	}
	var row models.ContactProfileSubmission
	result := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
		Where("id = ? AND contact_id = ? AND vault_id = ? AND user_id = ? AND expires_at > ?", id, contactID, vaultID, userID, time.Now().UTC()).
		Limit(1).Find(&row)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, ErrProfileSubmissionConflict
	}
	return &row, nil
}

func (s *ContactService) PrepareProfileSubmission(contactID, vaultID, userID, previousID string) (*dto.ProfileSubmissionResponse, error) {
	var response dto.ProfileSubmissionResponse
	err := CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		if err := LockContactForWrite(tx, contactID, vaultID); err != nil {
			return err
		}
		// Keep the cleanup cutoff before any receipt locked for resolution.
		now := time.Now().UTC()
		previous, err := profileSubmission(tx, contactID, vaultID, userID, previousID)
		if err != nil {
			return err
		}
		if previous != nil {
			if previous.RequestDigest == nil {
				if err := tx.Model(previous).UpdateColumn("request_digest", "").Error; err != nil {
					return err
				}
			} else if *previous.RequestDigest != "" {
				response.PreviousCommitted = true
				response.CreatedImportantDateIDs = previous.CreatedImportantDateIDs
			}
		}
		// Missing reservations are never accepted, even after cleanup.
		if err := tx.Where("expires_at <= ?", now).Delete(&models.ContactProfileSubmission{}).Error; err != nil {
			return err
		}
		response.SubmissionID = uuid.NewString()
		return tx.Create(&models.ContactProfileSubmission{
			ID: response.SubmissionID, ContactID: contactID, VaultID: vaultID, UserID: userID,
			ExpiresAt: now.Add(7 * 24 * time.Hour),
		}).Error
	})
	if err != nil {
		return nil, err
	}
	return &response, nil
}

// Hash the bound request, independent of JSON field order. Keep only the
// digest and the identity of newly inserted rows, not another profile copy.
func matchProfileSubmission(row *models.ContactProfileSubmission, req dto.UpdateContactRequest) error {
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	if row.RequestDigest != nil {
		if *row.RequestDigest != digest {
			return ErrProfileSubmissionConflict
		}
		return errProfileAlreadySaved
	}
	row.RequestDigest = &digest
	return nil
}
