package services

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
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
	return s.PrepareContactEdit(contactID, vaultID, userID, dto.PrepareProfileSubmissionRequest{PreviousSubmissionID: previousID})
}

// Reserve only when a save leaves the contact queue. Opening a window or
// abandoning an unsent edit cannot supersede another writer.
func (s *ContactService) PrepareContactEdit(contactID, vaultID, userID string, req dto.PrepareProfileSubmissionRequest) (*dto.ProfileSubmissionResponse, error) {
	if req.Kind == "" {
		req.Kind = "profile"
	}
	switch req.Kind {
	case "profile":
		if req.TargetID != 0 {
			return nil, ErrProfileSubmissionConflict
		}
	case "date", "reminder":
	case "del_date", "del_reminder", "label":
		if req.TargetID == 0 {
			return nil, ErrProfileSubmissionConflict
		}
	default:
		return nil, ErrProfileSubmissionConflict
	}
	response := dto.ProfileSubmissionResponse{TargetID: req.TargetID}
	err := CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		if err := LockContactForWrite(tx, contactID, vaultID); err != nil {
			return err
		}
		// Keep the cleanup cutoff before any receipt locked for resolution.
		now := time.Now().UTC()
		previous, err := profileSubmission(tx, contactID, vaultID, userID, req.PreviousSubmissionID)
		if err != nil {
			return err
		}
		if previous != nil {
			if previous.Kind != req.Kind || previous.TargetID != req.TargetID {
				return ErrProfileSubmissionConflict
			}
			if previous.RequestDigest == nil {
				if err := tx.Model(previous).UpdateColumn("request_digest", "").Error; err != nil {
					return err
				}
			} else if *previous.RequestDigest != "" {
				response.PreviousCommitted = true
				if previous.CreatedID != 0 {
					response.TargetID = previous.CreatedID
				}
				response.CreatedImportantDateIDs = previous.CreatedImportantDateIDs
			} else {
				// The resolution itself can lose its response. There must be
				// just one replacement key, even for creates with no row ID.
				var pending models.ContactProfileSubmission
				found := tx.Select("id").Where("contact_id = ? AND sequence = ? AND user_id = ? AND vault_id = ?", contactID, previous.Sequence, userID, vaultID).
					Where("kind = ? AND target_id = ? AND request_digest IS NULL AND expires_at > ?", req.Kind, req.TargetID, now).
					Limit(1).Find(&pending)
				if found.Error != nil {
					return found.Error
				}
				if found.RowsAffected == 0 {
					return ErrProfileSubmissionConflict
				}
				response.SubmissionID = pending.ID
				return nil
			}
		}
		// Missing reservations are never accepted, even after cleanup.
		if err := tx.Where("expires_at <= ?", now).Delete(&models.ContactProfileSubmission{}).Error; err != nil {
			return err
		}
		if err := tx.Where("expires_at <= ?", now).Delete(&models.ContactEditOrder{}).Error; err != nil {
			return err
		}
		var sequence int64
		var expires time.Time
		if previous != nil && !response.PreviousCommitted {
			// A lost conflict response is indistinguishable from a request
			// that never arrived. Neither can renew the old draft or let it
			// outlive the resource orders that protect newer edits.
			sequence, expires = previous.Sequence, previous.ExpiresAt
		} else {
			latest, err := latestContactReservation(tx, contactID)
			if err != nil {
				return err
			}
			// A receipt may be cleaned up before a resource order (for
			// example after a clock correction). Never reuse a live order.
			var accepted int64
			if err := tx.Model(&models.ContactEditOrder{}).Where("contact_id = ?", contactID).
				Select("COALESCE(MAX(sequence), 0)").Scan(&accepted).Error; err != nil {
				return err
			}
			sequence, expires = max(accepted, latest.Sequence)+1, now.Add(7*24*time.Hour)
		}
		response.SubmissionID = uuid.NewString()
		return tx.Create(&models.ContactProfileSubmission{
			ID: response.SubmissionID, ContactID: contactID, VaultID: vaultID, UserID: userID,
			Kind: req.Kind, TargetID: response.TargetID, Sequence: sequence, ExpiresAt: expires,
		}).Error
	})
	if err != nil {
		return nil, err
	}
	return &response, nil
}

// Hash the bound request, independent of JSON field order. Keep only the
// digest and the identity of newly inserted rows, not another profile copy.
func matchProfileSubmission(row *models.ContactProfileSubmission, req any) error {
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

func latestContactReservation(tx *gorm.DB, contactID string) (models.ContactProfileSubmission, error) {
	var latest models.ContactProfileSubmission
	// Writers' clocks may differ. A later sequence can expire before
	// an older key, so keep the fence until the last reservation expires.
	err := tx.Select("MAX(sequence) OVER () AS sequence, expires_at").
		Where("contact_id = ?", contactID).Order("expires_at DESC").Limit(1).Find(&latest).Error
	return latest, err
}

// The caller holds the contact lock. Resolve a committed receipt before
// checking edit order: a replay only reads, even after a later successful edit.
func beginContactEdit(tx *gorm.DB, contactID, vaultID, userID, id, kind string, target uint, req any) (*models.ContactProfileSubmission, error) {
	if id == "" {
		return nil, nil
	}
	row, err := profileSubmission(tx, contactID, vaultID, userID, id)
	if err != nil {
		return nil, err
	}
	if row.Kind != kind || row.TargetID != target {
		return nil, ErrProfileSubmissionConflict
	}
	return row, matchProfileSubmission(row, req)
}

func commitContactEdit(tx *gorm.DB, row *models.ContactProfileSubmission, created uint) error {
	if row == nil {
		return nil
	}
	row.CreatedID = created
	result := tx.Model(row).Where("request_digest IS NULL").Select("RequestDigest", "CreatedID", "CreatedImportantDateIDs").Updates(row)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrProfileSubmissionConflict
	}
	return nil
}

func dateResource(id uint) string { return fmt.Sprintf("date:%d", id) }

// The date editor can reschedule or delete a linked reminder. Use its
// parent's order for both paths, without changing the birthday when only
// the reminder is rescheduled.
func orderReminderEdit(tx *gorm.DB, contactID string, id uint, row *models.ContactProfileSubmission) error {
	var reminder models.ContactReminder
	if err := tx.Select("important_date_id").Where("id = ? AND contact_id = ?", id, contactID).Limit(1).Find(&reminder).Error; err != nil {
		return err
	}
	resource := fmt.Sprintf("reminder:%d", id)
	if reminder.ImportantDateID != nil {
		resource = dateResource(*reminder.ImportantDateID)
	}
	return orderContactEdit(tx, contactID, row, []string{resource})
}

// Record acceptance in the business transaction, never on reservation.
// A legacy write fences every reservation already issued, but cannot
// invalidate a subsequent save. Nothing is kept without a live reservation.
func orderContactEdit(tx *gorm.DB, contactID string, row *models.ContactProfileSubmission, resources []string) error {
	if len(resources) == 0 {
		return nil
	}
	latest, err := latestContactReservation(tx, contactID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if row != nil && !row.ExpiresAt.After(now) {
		return ErrProfileSubmissionConflict
	}
	if !latest.ExpiresAt.After(now) {
		return nil
	}
	sequence := latest.Sequence
	if row != nil {
		sequence = row.Sequence
		// Read older, broader orders until expiry without renewing them.
		compare := slices.Clone(resources)
		for _, r := range resources {
			if strings.HasPrefix(r, "profile:") {
				if !slices.Contains(compare, "profile") {
					compare = append(compare, "profile")
				}
				if r != profileNames && r != profileMeeting {
					compare = append(compare, profileOther)
					break
				}
			}
		}
		var newer int64
		if err := tx.Model(&models.ContactEditOrder{}).Where("contact_id = ? AND resource IN ? AND sequence >= ? AND expires_at > ?", contactID, compare, sequence, now).Count(&newer).Error; err != nil {
			return err
		}
		if newer != 0 {
			return ErrProfileSubmissionConflict
		}
	}
	orders := make([]models.ContactEditOrder, 0, len(resources))
	seen := make(map[string]bool, len(resources))
	for _, resource := range resources {
		if seen[resource] {
			continue
		}
		seen[resource] = true
		orders = append(orders, models.ContactEditOrder{ContactID: contactID, Resource: resource, Sequence: sequence, ExpiresAt: latest.ExpiresAt})
	}
	return saveContactEditOrders(tx, orders)
}

func saveContactEditOrders(tx *gorm.DB, orders []models.ContactEditOrder) error {
	if len(orders) == 0 {
		return nil
	}
	return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "contact_id"}, {Name: "resource"}}, DoUpdates: clause.AssignmentColumns([]string{"sequence", "expires_at"})}).CreateInBatches(orders, 100).Error
}

// Calendar editors send complete values for compatibility. The optional
// mask distinguishes a deliberate reschedule from a label edit made before
// another editor changed the date. Date precision and source form one field.
func editsCalendarField(fields *[]string, name string) bool {
	return fields == nil || slices.Contains(*fields, name)
}

const (
	profileNames   = "profile:names"
	profileMeeting = "profile:first_met"
	profileOther   = "profile:other"
)

// Group values that must remain consistent, including the two inputs
// to the derived catch-up date. Other controls can be edited independently.
func profileResource(column string) string {
	switch column {
	case "first_name", "last_name", "middle_name", "nickname", "prefix", "suffix", "maiden_name":
		return profileNames
	case "first_met_at":
		return profileMeeting
	case "last_talked_to", "stay_in_touch_frequency_days":
		return "profile:interaction"
	default:
		return "profile:" + column
	}
}

// OrderContactProfileChanges is called under the contact lock by device,
// subscription and merge writers. Remote ETags and local timestamps alone
// cannot invalidate a pending edit. Compare only the editable values.
func OrderContactProfileChanges(tx *gorm.DB, before, after *models.Contact) error {
	names := func(c *models.Contact) [7]string {
		return [7]string{
			ptrToStr(c.FirstName), ptrToStr(c.LastName), ptrToStr(c.MiddleName), ptrToStr(c.Nickname),
			ptrToStr(c.Prefix), ptrToStr(c.Suffix), ptrToStr(c.MaidenName),
		}
	}
	var resources []string
	if names(before) != names(after) || !maps.Equal(before.NameLists, after.NameLists) {
		resources = append(resources, profileNames)
	}
	if !sameProfileValue(before.FirstMetIsInstant, after.FirstMetIsInstant) || !sameProfileTime(before.FirstMetAt, after.FirstMetAt) || !sameProfileValue(before.FirstMetYear, after.FirstMetYear) ||
		!sameProfileValue(before.FirstMetMonth, after.FirstMetMonth) || !sameProfileValue(before.FirstMetDay, after.FirstMetDay) ||
		!sameProfileValue(before.FirstMetDatePrecision, after.FirstMetDatePrecision) {
		resources = append(resources, profileMeeting)
	}
	changed := func(field string, different bool) {
		if different {
			resources = append(resources, profileResource(field))
		}
	}
	changed("first_met_through_contact_id", !sameProfileValue(before.FirstMetThroughContactID, after.FirstMetThroughContactID))
	changed("gender_id", !sameProfileValue(before.GenderID, after.GenderID))
	changed("pronoun_id", !sameProfileValue(before.PronounID, after.PronounID))
	changed("listed", before.Listed != after.Listed)
	changed("template_id", !sameProfileValue(before.TemplateID, after.TemplateID))
	changed("needs_verification", before.NeedsVerification != after.NeedsVerification)
	changed("last_talked_to", !sameProfileTime(before.LastTalkedTo, after.LastTalkedTo))
	changed("stay_in_touch_frequency_days", !sameProfileValue(before.StayInTouchFrequencyDays, after.StayInTouchFrequencyDays))
	return orderContactEdit(tx, before.ID, nil, resources)
}

func sameProfileValue[T comparable](a, b *T) bool { return a == b || a != nil && b != nil && *a == *b }

func sameProfileTime(a, b *time.Time) bool { return a == b || a != nil && b != nil && a.Equal(*b) }
