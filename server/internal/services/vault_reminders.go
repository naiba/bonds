package services

import (
	"sort"
	"time"

	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/utils"
	"gorm.io/gorm"
)

type VaultReminderService struct {
	db *gorm.DB
}

func NewVaultReminderService(db *gorm.DB) *VaultReminderService {
	return &VaultReminderService{db: db}
}

func (s *VaultReminderService) List(vaultID, userID string) ([]dto.VaultReminderItem, error) {
	var contacts []models.Contact
	if err := s.db.Where("vault_id = ?", vaultID).Select("id, vault_id, first_name, last_name, middle_name, nickname, maiden_name, prefix, suffix").Find(&contacts).Error; err != nil {
		return nil, err
	}
	if len(contacts) == 0 {
		return []dto.VaultReminderItem{}, nil
	}
	viewer, err := GetCalendarViewer(s.db, userID)
	if err != nil {
		return nil, err
	}

	contactMap := make(map[string]models.Contact, len(contacts))
	contactIDs := calendarContactIDs(s.db, vaultID)
	for _, c := range contacts {
		contactMap[c.ID] = c
	}

	var reminders []models.ContactReminder
	if err := s.db.Where("contact_id IN (?)", contactIDs).Find(&reminders).Error; err != nil {
		return nil, err
	}

	// The dashboard takes the first five rows. Sort by the next delivery,
	// never the lunar date's stored reference-year projection.
	dates, err := viewer.reminderScheduleDates(s.db, reminders)
	if err != nil {
		return nil, err
	}
	result := make([]dto.VaultReminderItem, len(reminders))
	for i, r := range reminders {
		contact := contactMap[r.ContactID]
		contactName := utils.FormatContactName(viewer.User.NameOrder, &contact, "")
		result[i] = dto.VaultReminderItem{
			ReminderResponse: toReminderResponse(&r),
			ContactFirstName: ptrToStr(contact.FirstName),
			ContactLastName:  ptrToStr(contact.LastName),
			ContactName:      contactName,
		}
		// Keep history in the full list, but never let past or consumed
		// occurrences displace an upcoming reminder on the dashboard.
		if next, ok := dates[r.ID]; ok && !next.delivered && !next.instant.Before(viewer.Now) {
			result[i].NextOccurrence = new(next.day.Format(time.DateOnly))
		}
	}

	sort.SliceStable(result, func(i, j int) bool {
		left, right := dates[result[i].ID], dates[result[j].ID]
		if (result[i].NextOccurrence == nil) != (result[j].NextOccurrence == nil) {
			return result[i].NextOccurrence != nil
		}
		return left.instant.Before(right.instant)
	})
	return result, nil
}

// GetCalendarMonth returns calendar data for a specific year/month
func (s *CalendarService) GetCalendarMonth(vaultID, userID string, year, month int, locale string) (*dto.CalendarResponse, error) {
	// Month and day routes always name a year.
	if year == 0 {
		return nil, ErrInvalidCalendarYear
	}
	if month == 0 {
		return nil, ErrInvalidCalendarMonth
	}
	return s.GetCalendar(vaultID, userID, month, year, locale)
}

// GetCalendarDay returns calendar data for a specific day
func (s *CalendarService) GetCalendarDay(vaultID, userID string, year, month, day int, locale string) (*dto.CalendarResponse, error) {
	resp, err := s.GetCalendarMonth(vaultID, userID, year, month, locale)
	if err != nil {
		return nil, err
	}
	// Filter to only items matching the specific day
	filteredDates := make([]dto.CalendarDateItem, 0)
	for _, d := range resp.ImportantDates {
		if d.Day != nil && *d.Day == day {
			filteredDates = append(filteredDates, d)
		}
	}
	filteredReminders := make([]dto.CalendarReminderItem, 0)
	for _, r := range resp.Reminders {
		if r.Day != nil && *r.Day == day {
			filteredReminders = append(filteredReminders, r)
		}
	}
	resp.ImportantDates = filteredDates
	resp.Reminders = filteredReminders
	return resp, nil
}
