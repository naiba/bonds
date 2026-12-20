package services

import (
	"errors"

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
	if err := validateContactBelongsToVault(s.db, contactID, vaultID); err != nil {
		return nil, err
	}
	var dates []models.ContactImportantDate
	if err := s.db.Where("contact_id = ?", contactID).Order("created_at DESC").Find(&dates).Error; err != nil {
		return nil, err
	}
	result := make([]dto.ImportantDateResponse, len(dates))
	for i, d := range dates {
		result[i] = toImportantDateResponse(&d)
	}
	return result, nil
}

func (s *ImportantDateService) Create(contactID, vaultID string, req dto.CreateImportantDateRequest) (*dto.ImportantDateResponse, error) {
	var result *dto.ImportantDateResponse
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := lockContactsBelongToVault(tx, []string{contactID}, vaultID); err != nil {
			return err
		}
		var err error
		result, err = NewImportantDateService(tx).create(contactID, vaultID, req)
		return err
	})
	if err == nil {
		pushContactDetailChange(s.davPushService, vaultID, contactID)
	}
	return result, err
}

func (s *ImportantDateService) create(contactID, vaultID string, req dto.CreateImportantDateRequest) (*dto.ImportantDateResponse, error) {
	if err := validateContactBelongsToVault(s.db, contactID, vaultID); err != nil {
		return nil, err
	}
	if !validCalendarSource(req.CalendarType, req.OriginalMonth, req.OriginalDay) {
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
	applyCalendarFields(&date.CalendarType, &date.OriginalDay, &date.OriginalMonth, &date.OriginalYear,
		&date.Day, &date.Month, &date.Year,
		req.CalendarType, req.OriginalDay, req.OriginalMonth, req.OriginalYear)
	if err := applyImportantDatePrecision(&date, req.DatePrecision); err != nil {
		return nil, err
	}
	if err := validateImportantDateCalendarDay(&date); err != nil {
		return nil, err
	}
	date.RemindMe = req.RemindMe != nil && *req.RemindMe && ImportantDateHasCalendarDay(&date)
	if err := s.db.Create(&date).Error; err != nil {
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
	var result *dto.ImportantDateResponse
	err := s.db.Transaction(func(tx *gorm.DB) error {
		// Reminder creation takes a contact FK lock. Acquire the parent before
		// the date row, matching merge order instead of forming a lock cycle.
		if err := lockContactsBelongToVault(tx, []string{contactID}, vaultID); err != nil {
			return err
		}

		var err error
		result, err = NewImportantDateService(tx).update(id, contactID, vaultID, req)
		return err
	})
	if err == nil {
		pushContactDetailChange(s.davPushService, vaultID, contactID)
	}
	return result, err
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
	if !validCalendarSource(req.CalendarType, req.OriginalMonth, req.OriginalDay) {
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
	if !keepsLunarProjection(&stored, req.CalendarType, req.Year, req.Month, req.Day, req.OriginalYear, req.OriginalMonth, req.OriginalDay) {
		date.Day, date.Month, date.Year = req.Day, req.Month, req.Year
		applyCalendarFields(&date.CalendarType, &date.OriginalDay, &date.OriginalMonth, &date.OriginalYear,
			&date.Day, &date.Month, &date.Year,
			req.CalendarType, req.OriginalDay, req.OriginalMonth, req.OriginalYear)
	}
	if err := applyImportantDatePrecision(&date, req.DatePrecision); err != nil {
		return nil, err
	}
	if err := validateImportantDateCalendarDay(&date); err != nil {
		return nil, err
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

	resp := toImportantDateResponse(&date)
	return &resp, nil
}

func (s *ImportantDateService) Delete(id uint, contactID, vaultID string) error {
	err := s.db.Transaction(func(tx *gorm.DB) error {
		// Deleting reminders before their date must not race a merge that moves
		// the date before its reminders; both operations lock the parent first.
		if err := lockContactsBelongToVault(tx, []string{contactID}, vaultID); err != nil {
			return err
		}
		return NewImportantDateService(tx).delete(id, contactID, vaultID)
	})
	if err == nil {
		pushContactDetailChange(s.davPushService, vaultID, contactID)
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

func (s *ImportantDateService) ensureReminder(vaultID string, date, previous *models.ContactImportantDate) error {
	var existing models.ContactReminder
	err := reminderWrite(s.db).Where("contact_id = ? AND important_date_id = ?", date.ContactID, date.ID).First(&existing).Error
	if err == nil {
		if previous == nil || !previous.RemindMe || linkedReminderDateChanged(date, previous) {
			existing.Label = date.Label
			return syncLinkedReminderDate(s.db, vaultID, &existing, date)
		}
		var columns []string
		if previous.Label != date.Label {
			existing.Label = date.Label
			columns = append(columns, "label")
		}
		// A legacy projection year can still be stored on the reminder.
		// Normalize its own year without moving an independently edited day.
		if existing.Year != nil && ReminderSourceYear(&existing) == nil {
			existing.Year = nil
			columns = append(columns, "year")
		}
		if len(columns) == 0 {
			return nil
		}
		return updateContactRecord(s.db, &existing, date.ContactID, vaultID, ErrReminderNotFound, columns...)
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	reminder := models.ContactReminder{
		ContactID:       date.ContactID,
		ImportantDateID: &date.ID,
		Label:           date.Label,
		Type:            "recurring_year",
	}
	setLinkedReminderDate(&reminder, date)
	return createScheduledReminder(s.db, vaultID, &reminder, nil)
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

func validateImportantDateCalendarDay(date *models.ContactImportantDate) error {
	if date.Day == nil || date.Month == nil {
		return nil
	}
	if !isValidCalendarMonth(*date.Month) {
		return ErrImportantDateInvalidPrecision
	}
	if date.Year == nil {
		if !isValidReminderMonthDay(*date.Month, *date.Day) {
			return ErrImportantDateInvalidPrecision
		}
		return nil
	}
	if !isValidReminderDay(*date.Year, *date.Month, *date.Day) {
		return ErrImportantDateInvalidPrecision
	}
	return nil
}

// A client may still have the UID of an event whose day has since been
// removed in Bonds. Recheck the projection under the same lock as the edit.
func loadCalendarDateForWrite(tx *gorm.DB, id uint, contactID, vaultID string, date *models.ContactImportantDate) error {
	if err := lockContactsBelongToVault(tx, []string{contactID}, vaultID); err != nil {
		return err
	}
	if err := tx.Where("id = ? AND contact_id = ?", id, contactID).First(date).Error; err != nil {
		return err
	}
	if !ImportantDateHasCalendarDay(date) {
		return ErrImportantDateNotFound
	}
	return nil
}

func (s *ImportantDateService) DeleteCalendarEvent(id uint, contactID, vaultID string) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		var date models.ContactImportantDate
		if err := loadCalendarDateForWrite(tx, id, contactID, vaultID, &date); err != nil {
			return err
		}
		return NewImportantDateService(tx).delete(id, contactID, vaultID)
	})
}

// UpdateCalendarFields applies the fields writable through a calendar projection.
// Re-read under the parent lock: saving a preloaded date after a merge would
// restore its old ContactID and detach it from its migrated reminders.
func (s *ImportantDateService) UpdateCalendarFields(id uint, contactID, vaultID, label string, day, month, year *int) (*models.ContactImportantDate, error) {
	var date models.ContactImportantDate
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := loadCalendarDateForWrite(tx, id, contactID, vaultID, &date); err != nil {
			return err
		}
		// CalDAV requires a full DTSTART even for a yearless anniversary.
		// Compare the exported projection under the lock before interpreting
		// a PUT as a date edit, or a sync will write its year into both rows.
		if year == nil || month == nil || day == nil {
			return ErrCalendarProjectionEdit
		}
		previous := date
		start := importantDateStart(&date, *year)
		columns := []string{"label"}
		if *year != start.Year() || *month != int(start.Month()) || *day != start.Day() {
			// DTSTART cannot express a change to source precision or lunar fields.
			if (date.CalendarType != "" && date.CalendarType != "gregorian") || responseImportantDatePrecision(&date) != importantDatePrecisionFull {
				return ErrCalendarProjectionEdit
			}
			date.Day, date.Month, date.Year = day, month, year
			columns = append(columns, "day", "month", "year")
		} else if date.Label == label {
			return nil
		}
		// A SUMMARY edit leaves the source date intact, even when only
		// OriginalMonth and OriginalDay exist. It must never disable reminders.
		date.Label = label
		if err := updateContactRecord(tx, &date, contactID, vaultID, ErrImportantDateNotFound, columns...); err != nil {
			return err
		}
		if date.RemindMe {
			return NewImportantDateService(tx).ensureReminder(vaultID, &date, &previous)
		}
		return nil
	})
	return &date, err
}
