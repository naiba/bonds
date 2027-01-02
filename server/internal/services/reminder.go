package services

import (
	"errors"
	"slices"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

const reminderQueryBatchSize = 400

var (
	ErrReminderNotFound               = errors.New("reminder not found")
	ErrReminderInvalidAudience        = errors.New("invalid reminder audience")
	ErrReminderAudienceUserNotInVault = errors.New("reminder audience user is not in vault")
)

type ReminderService struct {
	db           *gorm.DB
	feedRecorder *FeedRecorder
}

func NewReminderService(db *gorm.DB) *ReminderService {
	return &ReminderService{db: db}
}

func (s *ReminderService) SetFeedRecorder(fr *FeedRecorder) {
	s.feedRecorder = fr
}

func (s *ReminderService) List(contactID, vaultID string) ([]dto.ReminderResponse, error) {
	var reminders []models.ContactReminder
	var selected []models.ContactReminderSelectedUser
	err := ReadCalendarSnapshot(s.db, func(tx *gorm.DB) error {
		if err := validateContactBelongsToVault(tx, contactID, vaultID); err != nil {
			return err
		}
		if err := tx.Where("contact_id = ?", contactID).Order(contactCalendarOrder).Find(&reminders).Error; err != nil {
			return err
		}
		// Preload would bind every reminder ID to a single IN expression.
		ids := tx.Model(&models.ContactReminder{}).Select("id").Where("contact_id = ?", contactID)
		return tx.Where("contact_reminder_id IN (?)", ids).Find(&selected).Error
	})
	if err != nil {
		return nil, err
	}
	byReminder := make(map[uint][]models.ContactReminderSelectedUser)
	for _, row := range selected {
		byReminder[row.ContactReminderID] = append(byReminder[row.ContactReminderID], row)
	}
	result := make([]dto.ReminderResponse, len(reminders))
	for i, r := range reminders {
		r.SelectedUsers = byReminder[r.ID]
		result[i] = toReminderResponse(&r)
	}
	return result, nil
}

func (s *ReminderService) Create(contactID, vaultID string, req dto.CreateReminderRequest) (*dto.ReminderResponse, error) {
	return s.submitReminder(contactID, vaultID, req.SubmissionUserID, req.SubmissionID, 0, req, func(tx *gorm.DB, reminder *models.ContactReminder) error {
		req.FrequencyNumber = normalizeReminderFrequency(req.FrequencyNumber)
		*reminder = models.ContactReminder{
			ContactID:       contactID,
			Label:           req.Label,
			Day:             req.Day,
			Month:           req.Month,
			Year:            req.Year,
			Type:            req.Type,
			FrequencyNumber: req.FrequencyNumber,
		}
		audience, selectedUserIDs, err := normalizeReminderAudience(req.Audience, req.SelectedUserIDs)
		if err != nil {
			return err
		}
		reminder.Audience = audience
		if err := validateAndApplyReminderDate(&reminder.Day, &reminder.Month, &reminder.Year, &reminder.CalendarType, &reminder.OriginalDay, &reminder.OriginalMonth, &reminder.OriginalYear,
			req.CalendarType, req.OriginalDay, req.OriginalMonth, req.OriginalYear); err != nil {
			return err
		}
		if err := createScheduledReminder(tx, vaultID, reminder, selectedUserIDs); err != nil {
			return err
		}
		if s.feedRecorder != nil {
			entityType := "ContactReminder"
			if err := NewFeedRecorder(tx).Record(contactID, "", ActionReminderCreated, "Created reminder: "+req.Label, &reminder.ID, &entityType); err != nil {
				return err
			}
		}

		for _, user := range selectedUserIDs {
			reminder.SelectedUsers = append(reminder.SelectedUsers, models.ContactReminderSelectedUser{UserID: user})
		}
		return nil
	})
}

func (s *ReminderService) submitReminder(contactID, vaultID, userID, key string, id uint, req any, write func(*gorm.DB, *models.ContactReminder) error) (*dto.ReminderResponse, error) {
	var reminder models.ContactReminder
	err := CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		if err := LockContactForWrite(tx, contactID, vaultID); err != nil {
			return err
		}
		row, err := beginContactEdit(tx, contactID, vaultID, userID, key, "reminder", id, req)
		if errors.Is(err, errProfileAlreadySaved) {
			err := tx.Preload("SelectedUsers").Where("contact_id = ? AND id = ?", contactID, max(id, row.CreatedID)).Take(&reminder).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrReminderNotFound
			}
			return err
		}
		if err != nil {
			return err
		}
		if id != 0 {
			if err := orderReminderEdit(tx, contactID, id, row); err != nil {
				return err
			}
		}
		if err := write(tx, &reminder); err != nil {
			return err
		}
		if id == 0 {
			return commitContactEdit(tx, row, reminder.ID)
		}
		return commitContactEdit(tx, row, 0)
	})
	if err != nil {
		return nil, err
	}
	return new(toReminderResponse(&reminder)), nil
}

func (s *ReminderService) Update(id uint, contactID, vaultID string, req dto.UpdateReminderRequest) (*dto.ReminderResponse, error) {
	if id == 0 {
		return nil, ErrReminderNotFound
	}
	return s.submitReminder(contactID, vaultID, req.SubmissionUserID, req.SubmissionID, id, req, func(tx *gorm.DB, result *models.ContactReminder) error {
		var reminder models.ContactReminder
		var selectedUserIDs []string
		// A stale full form can echo both audience fields during a label edit.
		// Treat them as omitted together, before locking or reconciling members.
		if !editsCalendarField(req.ChangedFields, "audience") {
			req.Audience, req.SelectedUserIDs = nil, nil
		}
		// As on creation, serialize selection with membership changes. An
		// uncommitted removal can otherwise pass validation and leave a
		// deleted user in the audience after the recipient lock is released.
		if req.Audience != nil || req.SelectedUserIDs != nil {
			if err := lockReminderMemberships(tx, vaultID); err != nil {
				return err
			}
		}
		// Read the previous date under the write lock. Another editor can
		// commit a different date while a stale form waits to save its label.
		if err := reminderWrite(tx).Preload("SelectedUsers").Where("id = ? AND contact_id = ?", id, contactID).First(&reminder).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrReminderNotFound
			}
			return err
		}
		if !editsCalendarField(req.ChangedFields, "label") {
			req.Label = reminder.Label
		}
		if !editsCalendarField(req.ChangedFields, "type") {
			req.Type = reminder.Type
			req.FrequencyNumber = nil
		}
		var audience string
		var err error
		audience, selectedUserIDs, err = reminderAudienceForUpdate(req, &reminder)
		if err != nil {
			return err
		}
		// An editor that only exposes the recurrence unit must not reset
		// an imported interval. An explicit zero still selects the default.
		if req.FrequencyNumber == nil && req.Type == reminder.Type {
			req.FrequencyNumber = reminder.FrequencyNumber
		}
		req.FrequencyNumber = normalizeReminderFrequency(req.FrequencyNumber)
		previous := reminder
		reminder.Label = req.Label
		reminder.Type = req.Type
		reminder.FrequencyNumber = req.FrequencyNumber
		reminder.Audience = audience
		// Monica imports can lack an initial date. A label edit leaves
		// that absence intact. New or previously set dates must be complete.
		dateOmitted := req.Day == nil && req.Month == nil && req.Year == nil &&
			req.OriginalDay == nil && req.OriginalMonth == nil && req.OriginalYear == nil && req.CalendarType == ""
		if editsCalendarField(req.ChangedFields, "date") && (hasReminderDate(&previous) || !dateOmitted) &&
			!keepsLunarProjection(&previous, req.CalendarType, req.Year, req.Month, req.Day, req.OriginalYear, req.OriginalMonth, req.OriginalDay) {
			reminder.Day, reminder.Month, reminder.Year = req.Day, req.Month, req.Year
			if err := validateAndApplyReminderDate(&reminder.Day, &reminder.Month, &reminder.Year, &reminder.CalendarType, &reminder.OriginalDay, &reminder.OriginalMonth, &reminder.OriginalYear,
				req.CalendarType, req.OriginalDay, req.OriginalMonth, req.OriginalYear); err != nil {
				return err
			}
		}
		if err := validateReminderAudienceUsers(tx, vaultID, audience, selectedUserIDs); err != nil {
			return err
		}
		dateChanged := recordReminderDateChange(&reminder, &previous)
		oldIDs := reminderSelectedUserIDs(&previous)
		slices.Sort(oldIDs)
		slices.Sort(selectedUserIDs)
		audienceChanged := audience != reminderAudienceOrDefault(previous.Audience) || !slices.Equal(selectedUserIDs, oldIDs)
		intervalChanged := reminder.Type != "one_time" && reminderInterval(&previous) != reminderInterval(&reminder)
		if !dateChanged && (audienceChanged || intervalChanged) {
			if err := lockReminderRecipients(tx, reminder.ID); err != nil {
				return err
			}
			// Resolve the old series before an interval or audience change
			// can discard a due delivery as a future projection.
			schedules := tx.Model(&models.ContactReminderScheduled{}).Where("contact_reminder_id = ?", reminder.ID)
			if err := reconcileLegacySchedules(tx, schedules, time.Now().UTC()); err != nil {
				return err
			}
			// The old selection is still available until the update below.
			if audienceChanged && previous.Audience == models.ReminderAudienceSelectedUsers {
				if err := discardIneligiblePendingReminders(tx, reminder.ID, reminderRecipients(tx)); err != nil {
					return err
				}
			}
		}
		if err := updateContactRecord(tx, &reminder, contactID, vaultID, ErrReminderNotFound, "date_changed_at",
			"label", "day", "month", "year",
			"type", "frequency_number", "audience", "calendar_type",
			"original_day", "original_month", "original_year",
		); err != nil {
			return err
		}
		*result = reminder
		if audienceChanged {
			result.SelectedUsers = nil
			for _, user := range selectedUserIDs {
				result.SelectedUsers = append(result.SelectedUsers, models.ContactReminderSelectedUser{UserID: user})
			}
			if err := replaceReminderSelectedUsers(tx, reminder.ID, selectedUserIDs); err != nil {
				return err
			}
		}
		if dateChanged {
			// The query for the new audience excludes removed recipients.
			// Of those remaining, only new recipients must wait for a future date.
			if audienceChanged && previous.Audience == models.ReminderAudienceSelectedUsers {
				return rescheduleEditedReminder(tx, &reminder, &previous, func(userID string) bool {
					_, selected := slices.BinarySearch(oldIDs, userID)
					return selected
				})
			}
			return rescheduleEditedReminder(tx, &reminder, &previous, nil)
		}
		if audienceChanged || intervalChanged {
			now := time.Now().UTC()
			if intervalChanged {
				if err := deletePendingReminders(futureReminderProjections(tx, now), "contact_reminder_id = ?", reminder.ID); err != nil {
					return err
				}
			}
			return reconcileReminderAudience(tx, &reminder, reminderRecipients(tx), now)
		}
		return nil
	})
}

func (s *ReminderService) Delete(id uint, contactID, vaultID string) error {
	return s.DeleteWithSubmission(id, contactID, vaultID, "", "")
}

// Match a committed DELETE before looking for the now absent row. Return
// the replay sentinel through the transaction to skip all publication work.
func (s *ReminderService) DeleteWithSubmission(id uint, contactID, vaultID, userID, key string) error {
	err := CalendarWriteTransaction(s.db, func(tx *gorm.DB) error {
		// A move can change vaults before deletion starts. Keep the contact
		// locked through both dependent cleanup and the scoped parent delete.
		if err := lockContactsBelongToVault(tx, []string{contactID}, vaultID); err != nil {
			return err
		}
		row, err := beginContactEdit(tx, contactID, vaultID, userID, key, "del_reminder", id, id)
		if err != nil {
			return err
		}
		if err := orderReminderEdit(tx, contactID, id, row); err != nil {
			return err
		}
		reminder := tx.Where("id = ? AND contact_id = ?", id, contactID).Session(&gorm.Session{})
		var target models.ContactReminder
		if err := reminder.Select("important_date_id").Take(&target).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrReminderNotFound
			}
			return err
		}
		if err := deleteReminderDependents(tx, reminder); err != nil {
			return err
		}
		result := reminder.Delete(&models.ContactReminder{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrReminderNotFound
		}
		if target.ImportantDateID == nil {
			return commitContactEdit(tx, row, 0)
		}
		// A later label edit repairs missing reminders when the switch is on.
		// Turn it off atomically only when the last linked reminder is gone.
		remaining := tx.Model(&models.ContactReminder{}).Select("1").
			Where("contact_id = ? AND important_date_id = ?", contactID, *target.ImportantDateID)
		if err := tx.Model(&models.ContactImportantDate{}).
			Where("id = ? AND contact_id = ? AND remind_me = ?", *target.ImportantDateID, contactID, true).
			Where("NOT EXISTS (?)", remaining).Update("remind_me", false).Error; err != nil {
			return err
		}
		return commitContactEdit(tx, row, 0)
	})
	if errors.Is(err, errProfileAlreadySaved) {
		return nil
	}
	return err
}

// normalizeReminderFrequency 把小于 1 的重复间隔存成 nil（即默认间隔 1）。
// 不能直接拒绝：接口一直接受 0，已有的 API / MCP 调用方会因此开始失败。
// 但也不能原样存下：间隔为 0 时“下一次”等于本次，调度器会每轮重发同一条提醒。
func normalizeReminderFrequency(frequency *int) *int {
	if frequency != nil && *frequency < 1 {
		return nil
	}
	return frequency
}

func lockReminderIDs(reminders *gorm.DB) ([]uint, error) {
	var ids []uint
	err := reminderWrite(reminders).Model(&models.ContactReminder{}).Order("id").Pluck("id", &ids).Error
	return ids, err
}

// Lock the same parents as successful delivery before deleting their rows.
// Triggered schedules also reference the parent with NO ACTION. The
// independent notification log preserves sent messages after deletion.
func deleteReminderDependents(tx, reminders *gorm.DB) error {
	ids, err := lockReminderIDs(reminders.Session(&gorm.Session{}))
	if err != nil || len(ids) == 0 {
		return err
	}
	if err := lockRecipientsForReminders(tx, reminders); err != nil {
		return err
	}
	return deleteLockedReminderDependents(tx, ids)
}

func deleteLockedReminderDependents(tx *gorm.DB, ids []uint) error {
	for batch := range slices.Chunk(ids, reminderQueryBatchSize) {
		for _, child := range []any{&models.ContactReminderAcceptance{}, &models.ContactReminderScheduled{}, &models.ContactReminderStart{}, &models.ContactReminderSelectedUser{}} {
			if err := tx.Where("contact_reminder_id IN ?", batch).Delete(child).Error; err != nil {
				return err
			}
		}
	}
	return nil
}
