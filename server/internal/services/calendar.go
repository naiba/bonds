package services

import (
	"strconv"
	"time"

	calendarPkg "github.com/naiba/bonds/internal/calendar"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/i18n"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/utils"
	"gorm.io/gorm"
)

type CalendarService struct {
	db *gorm.DB
}

func NewCalendarService(db *gorm.DB) *CalendarService {
	return &CalendarService{db: db}
}

func (s *CalendarService) GetCalendar(vaultID, userID string, month, year int, locale string) (*dto.CalendarResponse, error) {
	nameOrder, err := GetUserNameOrder(s.db, userID)
	if err != nil {
		return nil, err
	}

	var contacts []models.Contact
	if err := s.db.Where("vault_id = ?", vaultID).
		Select("id, first_name, middle_name, last_name, nickname, maiden_name, prefix, suffix").
		Find(&contacts).Error; err != nil {
		return nil, err
	}
	contactIDs := make([]string, len(contacts))
	contactNames := make(map[string]string, len(contacts))
	for i, c := range contacts {
		contactIDs[i] = c.ID
		contactNames[c.ID] = utils.FormatContactName(nameOrder, &contacts[i], i18n.T(locale, "reminder.unknown_contact"))
	}

	resp := &dto.CalendarResponse{
		ImportantDates: []dto.CalendarDateItem{},
		Reminders:      []dto.CalendarReminderItem{},
	}

	if len(contactIDs) == 0 {
		return resp, nil
	}

	var dates []models.ContactImportantDate
	query := s.db.Where("contact_id IN ?", contactIDs)
	if month > 0 {
		query = query.Where(
			"month = ? OR (calendar_type <> ? AND original_day IS NOT NULL AND original_month IS NOT NULL)",
			month, string(calendarPkg.Gregorian),
		)
	}
	// Important dates (especially birthdays) should appear every year regardless
	// of what year is stored. The year field is only used for display, not filtering.
	if err := query.Find(&dates).Error; err != nil {
		return nil, err
	}

	importantDates := make([]dto.CalendarDateItem, 0, len(dates))
	for _, d := range dates {
		day, itemMonth := d.Day, d.Month
		if projectedDay, projectedMonth, ok := projectAlternativeCalendarDate(
			d.CalendarType, d.OriginalDay, d.OriginalMonth, year,
		); ok {
			day = projectedDay
			itemMonth = projectedMonth
		}
		if month > 0 && (itemMonth == nil || *itemMonth != month) {
			continue
		}
		importantDates = append(importantDates, dto.CalendarDateItem{
			ID:            d.ID,
			ContactID:     d.ContactID,
			ContactName:   contactNames[d.ContactID],
			Label:         d.Label,
			Day:           day,
			Month:         itemMonth,
			Year:          d.Year,
			CalendarType:  d.CalendarType,
			OriginalDay:   d.OriginalDay,
			OriginalMonth: d.OriginalMonth,
			OriginalYear:  d.OriginalYear,
		})
	}
	resp.ImportantDates = importantDates

	var reminders []models.ContactReminder
	// Filtering the stored month in SQL loses lunar occurrences that move
	// between Gregorian months, as well as weekly and monthly repetitions.
	if err := s.db.Where("contact_id IN ?", contactIDs).Find(&reminders).Error; err != nil {
		return nil, err
	}
	schedules, err := reminderScheduleDates(s.db, userID, reminders)
	if err != nil {
		return nil, err
	}
	reminderItems := make([]dto.CalendarReminderItem, 0, len(reminders))
	for i := range reminders {
		r := &reminders[i]
		item := dto.CalendarReminderItem{
			ID:            r.ID,
			ContactID:     r.ContactID,
			ContactName:   contactNames[r.ContactID],
			Label:         r.Label,
			Day:           r.Day,
			Month:         r.Month,
			Year:          r.Year,
			CalendarType:  r.CalendarType,
			OriginalDay:   r.OriginalDay,
			OriginalMonth: r.OriginalMonth,
			OriginalYear:  r.OriginalYear,
			Type:          r.Type,
			CreatedAt:     r.CreatedAt,
		}
		schedule := schedules[r.ID]
		start := reminderCalendarStart(r, schedule.date)
		switch r.Type {
		case "one_time":
			// Legacy Gregorian month/day records without a delivery have
			// no known year. Keep their floating dates in the calendar.
			if r.Year == nil && !isYearlessLunarReminder(r) && !schedule.hasDelivery {
				break
			}
			if year > 0 && start.Year() != year {
				continue
			}
			item.Day, item.Month, item.Year = new(start.Day()), new(int(start.Month())), new(start.Year())
		case "recurring_week", "recurring_month":
			if year > 0 {
				for _, date := range reminderOccurrencesInPeriod(r, start, year, month) {
					item.Day, item.Month, item.Year = new(date.Day()), new(int(date.Month())), new(date.Year())
					reminderItems = append(reminderItems, item)
				}
				continue
			}
			item.Day, item.Month, item.Year = new(start.Day()), new(int(start.Month())), new(start.Year())
		case "recurring_year":
			if year > 0 {
				if day, m, ok := projectAlternativeCalendarDate(r.CalendarType, r.OriginalDay, r.OriginalMonth, year); ok {
					item.Day, item.Month = day, m
				}
				if item.Day != nil && item.Month != nil && !matchesAnnualInterval(r, start, time.Date(year, time.Month(*item.Month), *item.Day, 0, 0, 0, 0, time.UTC)) {
					continue
				}
			} else if isYearlessLunarReminder(r) {
				item.Day, item.Month = new(start.Day()), new(int(start.Month()))
			}
		}
		if month > 0 && (item.Month == nil || *item.Month != month) {
			continue
		}
		reminderItems = append(reminderItems, item)
	}
	resp.Reminders = reminderItems

	return resp, nil
}

func projectAlternativeCalendarDate(calendarType string, originalDay, originalMonth *int, year int) (*int, *int, bool) {
	if year <= 0 || calendarType == "" || calendarType == "gregorian" || originalDay == nil || originalMonth == nil {
		return nil, nil, false
	}
	converter, ok := calendarPkg.Get(calendarPkg.CalendarType(calendarType))
	if !ok {
		return nil, nil, false
	}
	gd, err := calendarOccurrenceInYear(converter, calendarPkg.DateInfo{
		Day:   *originalDay,
		Month: *originalMonth,
	}, year)
	if err != nil {
		return nil, nil, false
	}
	return &gd.Day, &gd.Month, true
}

func ParseIntParam(s string, def int) int {
	if s == "" {
		return def
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return v
}
