package services

import (
	"errors"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"gorm.io/gorm"
)

var ErrCalendarProjectionEdit = errors.New("cannot change a projected date via CalDAV")
var ErrImportantDateNotFound = errors.New("important date not found")
var ErrImportantDateLabelRequired = errors.New("label is required when no type is selected")
var ErrImportantDateTypeNotFound = errors.New("important date type not found")
var ErrImportantDateSingletonConflict = errors.New("important date type already exists for contact")

var singletonImportantDateInternalTypes = map[string]struct{}{
	"birthdate":     {},
	"deceased_date": {},
}

type ImportantDateService struct {
	db             *gorm.DB
	davPushService *DavPushService
}

func NewImportantDateService(db *gorm.DB) *ImportantDateService {
	return &ImportantDateService{db: db}
}

func (s *ImportantDateService) SetDavPushService(push *DavPushService) {
	s.davPushService = push
}

func (s *ImportantDateService) List(contactID, vaultID string) ([]dto.ImportantDateResponse, error) {
	var dates []models.ContactImportantDate
	err := ReadCalendarSnapshot(s.db, func(tx *gorm.DB) error {
		if err := validateContactBelongsToVault(tx, contactID, vaultID); err != nil {
			return err
		}
		return tx.Where("contact_id = ?", contactID).Order(contactCalendarOrder).Find(&dates).Error
	})
	if err != nil {
		return nil, err
	}
	result := make([]dto.ImportantDateResponse, len(dates))
	for i, d := range dates {
		result[i] = toImportantDateResponse(&d)
	}
	return result, nil
}

// Commit the date, its reminder and each book's request together. Waiting
// until an asynchronous worker acquires the process lock can lose the edit.
// Lock the contact before any date or reminder rows, matching merge order.
func (s *ImportantDateService) writeDate(contactID, vaultID string, write func(*gorm.DB) error) error {
	return s.davPushService.writeContact(s.db, vaultID, func(tx *gorm.DB, publication *DavPublication) error {
		if err := lockContactsBelongToVault(tx, []string{contactID}, vaultID); err != nil {
			return err
		}
		// An unrelated date must not restart an exhausted address book push.
		return publication.WriteCalendarDate(tx, contactID, func() error { return write(tx) })
	})
}

func (s *ImportantDateService) Create(contactID, vaultID string, req dto.CreateImportantDateRequest) (*dto.ImportantDateResponse, error) {
	return s.submitDate(contactID, vaultID, req.SubmissionUserID, req.SubmissionID, 0, req, func(dates *ImportantDateService) (*dto.ImportantDateResponse, error) {
		result, err := dates.create(contactID, vaultID, req)
		if err != nil {
			return nil, err
		}
		_, err = dates.markBirthdayChange(contactID, vaultID, req.ContactImportantDateTypeID)
		return result, err
	})
}

func (s *ImportantDateService) submitDate(contactID, vaultID, userID, key string, id uint, req any, write func(*ImportantDateService) (*dto.ImportantDateResponse, error)) (*dto.ImportantDateResponse, error) {
	var result *dto.ImportantDateResponse
	err := s.writeDate(contactID, vaultID, func(tx *gorm.DB) error {
		row, err := beginContactEdit(tx, contactID, vaultID, userID, key, "date", id, req)
		if errors.Is(err, errProfileAlreadySaved) {
			var current models.ContactImportantDate
			if readErr := tx.Where("contact_id = ? AND id = ?", contactID, max(id, row.CreatedID)).Take(&current).Error; readErr != nil {
				if errors.Is(readErr, gorm.ErrRecordNotFound) {
					return ErrImportantDateNotFound
				}
				return readErr
			}
			result = new(toImportantDateResponse(&current))
			return err // Skip the publication request as well as the date mutation.
		}
		if err != nil {
			return err
		}
		if id != 0 {
			if err := orderContactEdit(tx, contactID, row, []string{dateResource(id)}); err != nil {
				return err
			}
		}
		result, err = write(NewImportantDateService(tx))
		if err != nil {
			return err
		}
		if id == 0 {
			return commitContactEdit(tx, row, result.ID)
		}
		return commitContactEdit(tx, row, 0)
	})
	if err != nil && !errors.Is(err, errProfileAlreadySaved) {
		return nil, err
	}
	return result, nil
}

func (s *ImportantDateService) create(contactID, vaultID string, req dto.CreateImportantDateRequest) (*dto.ImportantDateResponse, error) {
	if err := validateContactBelongsToVault(s.db, contactID, vaultID); err != nil {
		return nil, err
	}
	if !validCalendarSource(req.CalendarType, req.OriginalYear, req.OriginalMonth, req.OriginalDay) {
		return nil, ErrImportantDateInvalidPrecision
	}
	label := req.Label
	var dateType *models.ContactImportantDateType
	if label == "" && req.ContactImportantDateTypeID != nil {
		resolved, err := s.resolveType(*req.ContactImportantDateTypeID, vaultID)
		if err != nil {
			return nil, err
		}
		dateType = resolved
		label = resolved.Label
	} else if req.ContactImportantDateTypeID != nil {
		resolved, err := s.resolveType(*req.ContactImportantDateTypeID, vaultID)
		if err != nil {
			return nil, err
		}
		dateType = resolved
	}
	if label == "" {
		return nil, ErrImportantDateLabelRequired
	}
	if err := s.ensureSingletonAvailable(contactID, dateType, 0); err != nil {
		return nil, err
	}
	date := models.ContactImportantDate{
		ContactID:                  contactID,
		Label:                      label,
		DatePrecision:              req.DatePrecision,
		Day:                        req.Day,
		Month:                      req.Month,
		Year:                       req.Year,
		ContactImportantDateTypeID: req.ContactImportantDateTypeID,
	}
	if !applyCalendarFields(&date.CalendarType, &date.OriginalDay, &date.OriginalMonth, &date.OriginalYear,
		&date.Day, &date.Month, &date.Year,
		req.CalendarType, req.OriginalDay, req.OriginalMonth, req.OriginalYear) {
		return nil, ErrImportantDateInvalidPrecision
	}
	if err := applyImportantDatePrecision(&date, req.DatePrecision); err != nil {
		return nil, err
	}
	date.RemindMe = req.RemindMe != nil && *req.RemindMe && ImportantDateHasCalendarDay(&date)
	if err := models.CreateCalendarRecord(s.db, vaultID, &date); err != nil {
		return nil, err
	}

	if date.RemindMe {
		if err := s.ensureReminder(vaultID, &date, nil); err != nil {
			return nil, err
		}
	}

	resp := toImportantDateResponse(&date)
	return &resp, nil
}

func (s *ImportantDateService) Update(id uint, contactID, vaultID string, req dto.UpdateImportantDateRequest) (*dto.ImportantDateResponse, error) {
	if id == 0 {
		return nil, ErrImportantDateNotFound
	}
	return s.submitDate(contactID, vaultID, req.SubmissionUserID, req.SubmissionID, id, req, func(dates *ImportantDateService) (*dto.ImportantDateResponse, error) {
		return dates.update(id, contactID, vaultID, req)
	})
}

func (s *ImportantDateService) update(id uint, contactID, vaultID string, req dto.UpdateImportantDateRequest) (*dto.ImportantDateResponse, error) {
	if err := validateContactBelongsToVault(s.db, contactID, vaultID); err != nil {
		return nil, err
	}
	var date models.ContactImportantDate
	if err := s.db.Where("id = ? AND contact_id = ?", id, contactID).First(&date).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrImportantDateNotFound
		}
		return nil, err
	}
	previous := date
	if !editsCalendarField(req.ChangedFields, "label") {
		req.Label = date.Label
	}
	if !editsCalendarField(req.ChangedFields, "contact_important_date_type_id") {
		req.ContactImportantDateTypeID = date.ContactImportantDateTypeID
	}
	if !editsCalendarField(req.ChangedFields, "remind_me") {
		req.RemindMe = nil
	}
	changeDate := editsCalendarField(req.ChangedFields, "date")
	if changeDate && !validCalendarSource(req.CalendarType, req.OriginalYear, req.OriginalMonth, req.OriginalDay) {
		return nil, ErrImportantDateInvalidPrecision
	}
	label := req.Label
	var dateType *models.ContactImportantDateType
	if label == "" && req.ContactImportantDateTypeID != nil {
		resolved, err := s.resolveType(*req.ContactImportantDateTypeID, vaultID)
		if err != nil {
			return nil, err
		}
		dateType = resolved
		label = resolved.Label
	} else if req.ContactImportantDateTypeID != nil {
		resolved, err := s.resolveType(*req.ContactImportantDateTypeID, vaultID)
		if err != nil {
			return nil, err
		}
		dateType = resolved
	}
	if label == "" {
		return nil, ErrImportantDateLabelRequired
	}
	if req.ContactImportantDateTypeID == nil || date.ContactImportantDateTypeID == nil || *req.ContactImportantDateTypeID != *date.ContactImportantDateTypeID {
		if err := s.ensureSingletonAvailable(contactID, dateType, date.ID); err != nil {
			return nil, err
		}
	}
	date.Label = label
	date.ContactImportantDateTypeID = req.ContactImportantDateTypeID
	var stored models.ContactReminder
	setLinkedReminderDate(&stored, &previous)
	if changeDate && !keepsLunarProjection(&stored, req.CalendarType, req.Year, req.Month, req.Day, req.OriginalYear, req.OriginalMonth, req.OriginalDay) {
		date.Day, date.Month, date.Year = req.Day, req.Month, req.Year
		if !applyCalendarFields(&date.CalendarType, &date.OriginalDay, &date.OriginalMonth, &date.OriginalYear,
			&date.Day, &date.Month, &date.Year,
			req.CalendarType, req.OriginalDay, req.OriginalMonth, req.OriginalYear) {
			return nil, ErrImportantDateInvalidPrecision
		}
	}
	if changeDate {
		if err := applyImportantDatePrecision(&date, req.DatePrecision); err != nil {
			return nil, err
		}
	}
	if req.RemindMe != nil {
		date.RemindMe = *req.RemindMe
	}
	hasDay := ImportantDateHasCalendarDay(&date)
	date.RemindMe = date.RemindMe && hasDay
	if err := updateContactRecord(s.db, &date, contactID, vaultID, ErrImportantDateNotFound,
		"label", "date_precision", "is_year_unknown", "day",
		"month", "year", "contact_important_date_type_id", "calendar_type",
		"original_day", "original_month", "original_year", "remind_me",
	); err != nil {
		return nil, err
	}

	if date.RemindMe {
		if err := s.ensureReminder(vaultID, &date, &previous); err != nil {
			return nil, err
		}
	} else if !hasDay || req.RemindMe != nil {
		if err := s.removeReminder(contactID, date.ID); err != nil {
			return nil, err
		}
	}

	// A type change can remove BDAY even when every date field is unchanged.
	if !sameOptionalUint(date.ContactImportantDateTypeID, previous.ContactImportantDateTypeID) || linkedReminderDateChanged(&date, &previous) {
		if _, err := s.markBirthdayChange(contactID, vaultID, previous.ContactImportantDateTypeID, date.ContactImportantDateTypeID); err != nil {
			return nil, err
		}
	}
	resp := toImportantDateResponse(&date)
	return &resp, nil
}

func (s *ImportantDateService) Delete(id uint, contactID, vaultID string) error {
	return s.DeleteWithSubmission(id, contactID, vaultID, "", "")
}

// Match a committed DELETE before looking for the now absent row. Return
// the replay sentinel through the transaction to skip all publication work.
func (s *ImportantDateService) DeleteWithSubmission(id uint, contactID, vaultID, userID, key string) error {
	err := s.writeDate(contactID, vaultID, func(tx *gorm.DB) error {
		row, err := beginContactEdit(tx, contactID, vaultID, userID, key, "del_date", id, id)
		if err != nil {
			return err
		}
		var date models.ContactImportantDate
		if err := tx.Where("id = ? AND contact_id = ?", id, contactID).First(&date).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrImportantDateNotFound
			}
			return err
		}
		_, err = NewImportantDateService(tx).deleteCalendarEvent(&date, vaultID, row)
		if err != nil {
			return err
		}
		return commitContactEdit(tx, row, 0)
	})
	if errors.Is(err, errProfileAlreadySaved) {
		return nil
	}
	return err
}

func (s *ImportantDateService) delete(id uint, contactID, vaultID string) error {
	if err := validateContactBelongsToVault(s.db, contactID, vaultID); err != nil {
		return err
	}
	if err := s.removeReminder(contactID, id); err != nil {
		return err
	}
	result := s.db.Where("id = ? AND contact_id = ?", id, contactID).Delete(&models.ContactImportantDate{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrImportantDateNotFound
	}
	return nil
}

// Only the explicit birthdate type participates in BDAY reconciliation.
// Changing an unrelated anniversary must still allow incoming vCard updates.
func (s *ImportantDateService) markBirthdayChange(contactID, vaultID string, types ...*uint) (bool, error) {
	var ids []uint
	for _, id := range types {
		if id != nil {
			ids = append(ids, *id)
		}
	}
	if len(ids) == 0 {
		return false, nil
	}
	var birthdays int64
	if err := s.db.Model(&models.ContactImportantDateType{}).
		Where("vault_id = ? AND id IN ? AND internal_type = ?", vaultID, ids, "birthdate").
		Count(&birthdays).Error; err != nil {
		return false, err
	}
	if birthdays != 0 {
		return true, markLocalVCardChanged(s.db, contactID, vaultID)
	}
	return false, nil
}

func (s *ImportantDateService) resolveType(typeID uint, vaultID string) (*models.ContactImportantDateType, error) {
	var dateType models.ContactImportantDateType
	if err := s.db.Where("id = ? AND vault_id = ?", typeID, vaultID).First(&dateType).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrImportantDateTypeNotFound
		}
		return nil, err
	}
	return &dateType, nil
}

func (s *ImportantDateService) ensureSingletonAvailable(contactID string, dateType *models.ContactImportantDateType, excludeID uint) error {
	if dateType == nil || dateType.InternalType == nil {
		return nil
	}
	if _, singleton := singletonImportantDateInternalTypes[*dateType.InternalType]; !singleton {
		return nil
	}
	query := s.db.Model(&models.ContactImportantDate{}).
		Joins("JOIN contact_important_date_types ON contact_important_date_types.id = contact_important_dates.contact_important_date_type_id").
		Where("contact_important_dates.contact_id = ? AND contact_important_date_types.internal_type = ?", contactID, *dateType.InternalType)
	if excludeID != 0 {
		query = query.Where("contact_important_dates.id <> ?", excludeID)
	}
	var count int64
	if err := query.Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return ErrImportantDateSingletonConflict
	}
	return nil
}

// Calendar edits and birthday imports must lock the same set in the same order.
func linkedReminders(db *gorm.DB, date *models.ContactImportantDate) ([]models.ContactReminder, error) {
	var reminders []models.ContactReminder
	err := reminderWrite(db).Where("contact_id = ? AND important_date_id = ?", date.ContactID, date.ID).Order("id").Find(&reminders).Error
	return reminders, err
}

func (s *ImportantDateService) ensureReminder(vaultID string, date, previous *models.ContactImportantDate) error {
	reminders, err := linkedReminders(s.db, date)
	if err != nil {
		return err
	}
	if len(reminders) == 0 {
		reminder := models.ContactReminder{
			ContactID:       date.ContactID,
			ImportantDateID: &date.ID,
			Label:           date.Label,
			Type:            "recurring_year",
		}
		setLinkedReminderDate(&reminder, date)
		return createScheduledReminder(s.db, vaultID, &reminder, nil)
	}
	move := previous == nil || !previous.RemindMe || linkedReminderDateChanged(date, previous)
	for i := range reminders {
		r := &reminders[i]
		// A reminder can be renamed independently. Only inherited titles follow a rename.
		var columns []string
		if previous != nil && previous.Label != date.Label && r.Label == previous.Label {
			r.Label = date.Label
			columns = append(columns, "label")
		}
		if move {
			if err := syncLinkedReminderDate(s.db, vaultID, r, date); err != nil {
				return err
			}
			continue
		}
		// Normalize a legacy projection without moving an independently edited day.
		if r.Year != nil && ReminderSourceYear(r) == nil {
			r.Year = nil
			columns = append(columns, "year")
		}
		if len(columns) > 0 {
			if err := updateContactRecord(s.db, r, date.ContactID, vaultID, ErrReminderNotFound, columns...); err != nil {
				return err
			}
		}
	}
	return nil
}

// Compare the important date before and after the edit. A linked reminder
// can have its own delivery day, which a label edit must leave alone.
func linkedReminderDateChanged(date, previous *models.ContactImportantDate) bool {
	var before, after models.ContactReminder
	setLinkedReminderDate(&before, previous)
	setLinkedReminderDate(&after, date)
	return reminderDateChanged(&after, &before)
}

func setLinkedReminderDate(r *models.ContactReminder, date *models.ContactImportantDate) {
	r.Year, r.Month, r.Day = importantDateYear(date), date.Month, date.Day
	r.CalendarType = date.CalendarType
	r.OriginalYear, r.OriginalMonth, r.OriginalDay = date.OriginalYear, date.OriginalMonth, date.OriginalDay
}

func syncLinkedReminderDate(db *gorm.DB, vaultID string, r *models.ContactReminder, date *models.ContactImportantDate) error {
	// An independently edited reminder can still use a lunar source. Replace
	// the whole date before comparing it, including clearing obsolete fields.
	previous := *r
	setLinkedReminderDate(r, date)
	changed := recordReminderDateChange(r, &previous)
	if err := updateContactRecord(db, r, date.ContactID, vaultID, ErrReminderNotFound,
		"label", "date_changed_at", "year", "month", "day", "calendar_type",
		"original_year", "original_month", "original_day"); err != nil {
		return err
	}
	if !changed {
		return nil
	}
	return rescheduleEditedReminder(db, r, nil)
}

func (s *ImportantDateService) removeReminder(contactID string, dateID uint) error {
	reminders := s.db.Where("contact_id = ? AND important_date_id = ?", contactID, dateID)
	if err := deleteReminderDependents(s.db, reminders); err != nil {
		return err
	}
	// Delete the reminder
	return s.db.Where("contact_id = ? AND important_date_id = ?", contactID, dateID).
		Delete(&models.ContactReminder{}).Error
}

func toImportantDateResponse(d *models.ContactImportantDate) dto.ImportantDateResponse {
	return dto.ImportantDateResponse{
		ID:                         d.ID,
		ContactID:                  d.ContactID,
		Label:                      d.Label,
		DatePrecision:              responseImportantDatePrecision(d),
		Day:                        d.Day,
		Month:                      d.Month,
		Year:                       importantDateYear(d),
		CalendarType:               d.CalendarType,
		OriginalDay:                d.OriginalDay,
		OriginalMonth:              d.OriginalMonth,
		OriginalYear:               d.OriginalYear,
		ContactImportantDateTypeID: d.ContactImportantDateTypeID,
		RemindMe:                   d.RemindMe,
		CreatedAt:                  d.CreatedAt,
		UpdatedAt:                  d.UpdatedAt,
	}
}

// DeleteCalendarEvent cascades from the same locked row whose projection
// and version the DAV writer just validated in this transaction.
func (s *ImportantDateService) DeleteCalendarEvent(date *models.ContactImportantDate, vaultID string) (bool, error) {
	return s.deleteCalendarEvent(date, vaultID, nil)
}

func (s *ImportantDateService) deleteCalendarEvent(date *models.ContactImportantDate, vaultID string, row *models.ContactProfileSubmission) (bool, error) {
	if err := orderContactEdit(s.db, date.ContactID, row, []string{dateResource(date.ID)}); err != nil {
		return false, err
	}
	if err := s.delete(date.ID, date.ContactID, vaultID); err != nil {
		return false, err
	}
	return s.markBirthdayChange(date.ContactID, vaultID, date.ContactImportantDateTypeID)
}

// UpdateCalendarFields applies an edit to the same locked date that the
// CalDAV caller just validated. Its transaction includes the linked reminder.
func (s *ImportantDateService) UpdateCalendarFields(date *models.ContactImportantDate, vaultID, label string, dt time.Time) (bool, error) {
	previous := *date
	// A yearless anniversary also needs a full DTSTART. Do not copy
	// the projection year back to the source or the linked reminder.
	start, ok := importantDateStart(date, dt.Year())
	if !ok {
		return false, ErrImportantDateNotFound
	}
	columns := []string{"label"}
	if dt.Year() != start.Year() || dt.Month() != start.Month() || dt.Day() != start.Day() {
		// DTSTART cannot express a change to source precision or lunar fields.
		if (date.CalendarType != "" && date.CalendarType != "gregorian") || responseImportantDatePrecision(date) != importantDatePrecisionFull {
			return false, ErrCalendarProjectionEdit
		}
		date.Day, date.Month, date.Year = new(dt.Day()), new(int(dt.Month())), new(dt.Year())
		columns = append(columns, "day", "month", "year")
	} else if date.Label == label {
		return false, nil
	}
	if err := orderContactEdit(s.db, date.ContactID, nil, []string{dateResource(date.ID)}); err != nil {
		return false, err
	}
	date.Label = label
	if err := updateContactRecord(s.db, date, date.ContactID, vaultID, ErrImportantDateNotFound, columns...); err != nil {
		return false, err
	}
	if date.RemindMe {
		if err := s.ensureReminder(vaultID, date, &previous); err != nil {
			return false, err
		}
	}
	// This marker protects BDAY during pulls. The caller compares both
	// exported dates independently when deciding whether to publish.
	if linkedReminderDateChanged(date, &previous) {
		return s.markBirthdayChange(date.ContactID, vaultID, date.ContactImportantDateTypeID)
	}
	return false, nil
}
