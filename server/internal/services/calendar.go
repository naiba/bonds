package services

import (
	"database/sql"
	"errors"
	"strconv"
	"time"

	calendarPkg "github.com/naiba/bonds/internal/calendar"
	"github.com/naiba/bonds/internal/dto"
	"github.com/naiba/bonds/internal/i18n"
	"github.com/naiba/bonds/internal/models"
	"github.com/naiba/bonds/internal/utils"
	"gorm.io/gorm"
)

var (
	ErrInvalidCalendarMonth = errors.New("invalid calendar month")
	ErrInvalidCalendarYear  = errors.New("invalid calendar year")
)

// CalendarViewer captures a single local clock reading for a whole
// calendar, including the reminder batches and the rolling export windows.
type CalendarViewer struct {
	User models.User
	Now  time.Time
}

func GetCalendarViewer(db *gorm.DB, userID string) (*CalendarViewer, error) {
	var viewer CalendarViewer
	err := db.Select("id", "name_order", "timezone", "updated_at").Where("id = ?", userID).Take(&viewer.User).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrUserNotFound
	}
	if err != nil {
		return nil, err
	}
	viewer.Now = time.Now().In(userLocation(&viewer.User))
	return &viewer, nil
}

type CalendarService struct {
	db *gorm.DB
}

func NewCalendarService(db *gorm.DB) *CalendarService {
	return &CalendarService{db: db}
}

// Keep the vault filter in SQL. Expanding every contact ID can exceed
// the bind limit even before the calendar loads individual schedules.
func calendarContactIDs(db *gorm.DB, vaultID string) *gorm.DB {
	return db.Model(&models.Contact{}).Select("id").Where("vault_id = ?", vaultID)
}

type vaultCalendarSnapshot struct {
	viewer    *CalendarViewer
	contacts  []models.Contact
	reminders []models.ContactReminder
	schedules map[uint]reminderSchedule
}

// Lists and editor snapshots must agree even for rows created in one batch.
const contactCalendarOrder = "created_at DESC, id DESC"

// ReadCalendarSnapshot keeps ownership and child rows on the same side of a
// contact move. PostgreSQL's default READ COMMITTED takes a new snapshot
// per statement. SQLite already pins its snapshot at the first read.
func ReadCalendarSnapshot(db *gorm.DB, read func(*gorm.DB) error) error {
	return db.Transaction(read, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
}

func readVaultCalendar(db *gorm.DB, vaultID, userID string, expandReminders bool, extra func(*gorm.DB) error) (*vaultCalendarSnapshot, error) {
	var snapshot vaultCalendarSnapshot
	err := ReadCalendarSnapshot(db, func(tx *gorm.DB) error {
		viewer, err := GetCalendarViewer(tx, userID)
		if err != nil {
			return err
		}
		snapshot.viewer = viewer
		if err := tx.Where("vault_id = ?", vaultID).
			Select("id, first_name, middle_name, last_name, nickname, maiden_name, prefix, suffix").
			Find(&snapshot.contacts).Error; err != nil {
			return err
		}
		if len(snapshot.contacts) > 0 {
			// Filtering by the stored month loses lunar dates and weekly or monthly repeats.
			if err := tx.Where("contact_id IN (?)", calendarContactIDs(tx, vaultID)).Find(&snapshot.reminders).Error; err != nil {
				return err
			}
		}
		// Definitions use only the saved fields. Personal delivery history
		// is needed only for occurrences, including the feed and dashboard.
		if expandReminders && len(snapshot.reminders) > 0 {
			snapshot.schedules, err = viewer.reminderScheduleDates(tx, snapshot.reminders)
			if err != nil {
				return err
			}
		}
		if extra != nil {
			return extra(tx)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &snapshot, nil
}

func calendarDatesQuery(tx *gorm.DB, vaultID string, month int) *gorm.DB {
	query := tx.Where("contact_id IN (?)", calendarContactIDs(tx, vaultID))
	if month > 0 {
		query = query.Where("month = ? OR (calendar_type <> ? AND original_day IS NOT NULL AND original_month IS NOT NULL)", month, string(calendarPkg.Gregorian))
	}
	return query
}

// Older lunar records can retain a civil start distinct from the computed
// anniversary. Include that day once, then keep the original recurrence.
func lunarDatesFromStart(dates []time.Time, start time.Time, year int) []time.Time {
	if year < start.Year() {
		return nil
	}
	if year > start.Year() {
		return dates
	}
	for len(dates) > 0 && !dates[0].After(start) {
		dates = dates[1:]
	}
	return append([]time.Time{start}, dates...)
}

func (s *CalendarService) GetCalendar(vaultID, userID string, month, year int, locale string) (*dto.CalendarResponse, error) {
	// Year zero means definitions only. Go's time.Date also accepts years
	// beyond 9999, so check the window before expanding any recurrence.
	if year != 0 && !ValidCalendarYear(year) {
		return nil, ErrInvalidCalendarYear
	}
	// Month zero requests the whole year. Reject other out-of-range values before
	// time.Date can normalize the recurrence window into a different year.
	if month != 0 && !isValidCalendarMonth(month) {
		return nil, ErrInvalidCalendarMonth
	}
	var dates []models.ContactImportantDate
	snapshot, err := readVaultCalendar(s.db, vaultID, userID, year != 0, func(tx *gorm.DB) error {
		return calendarDatesQuery(tx, vaultID, month).Find(&dates).Error
	})
	if err != nil {
		return nil, err
	}
	viewer, contacts := snapshot.viewer, snapshot.contacts
	contactNames := make(map[string]string, len(contacts))
	for i, c := range contacts {
		contactNames[c.ID] = utils.FormatContactName(viewer.User.NameOrder, &contacts[i], i18n.T(locale, "reminder.unknown_contact"))
	}

	resp := &dto.CalendarResponse{
		ImportantDates: []dto.CalendarDateItem{},
		Reminders:      []dto.CalendarReminderItem{},
	}

	// The stored birth year is for display, not filtering.
	importantDates := make([]dto.CalendarDateItem, 0, len(dates))
	for _, d := range dates {
		item := dto.CalendarDateItem{
			ID:            d.ID,
			ContactID:     d.ContactID,
			ContactName:   contactNames[d.ContactID],
			Label:         d.Label,
			Day:           d.Day,
			Month:         d.Month,
			Year:          importantDateYear(&d),
			CalendarType:  d.CalendarType,
			OriginalDay:   d.OriginalDay,
			OriginalMonth: d.OriginalMonth,
			OriginalYear:  d.OriginalYear,
		}
		if year > 0 && (d.Day != nil && d.Month != nil || d.OriginalDay != nil && d.OriginalMonth != nil) {
			// Clamp a valid leap day in a shorter target year, but never
			// turn an invalid source such as April 31 into an anniversary.
			if !ImportantDateHasCalendarDay(&d) {
				continue
			}
			dates := anniversariesInYear(d.CalendarType, d.Day, d.Month, d.OriginalDay, d.OriginalMonth, year)
			// The same source-year check as DTSTART excludes cached projections
			// of yearless dates. Ordinary birthdays still allow historical views.
			if d.CalendarType == "lunar" && d.OriginalYear == nil && d.OriginalMonth != nil && d.OriginalDay != nil && item.Year != nil {
				start := gregorianDay(*item.Year, time.Month(*d.Month), *d.Day)
				dates = lunarDatesFromStart(dates, start, year)
			}
			for _, date := range dates {
				if month == 0 || int(date.Month()) == month {
					item.Day, item.Month = new(date.Day()), new(int(date.Month()))
					importantDates = append(importantDates, item)
				}
			}
		} else if month == 0 || d.Month != nil && *d.Month == month {
			importantDates = append(importantDates, item)
		}
	}
	resp.ImportantDates = importantDates

	reminders, schedules := snapshot.reminders, snapshot.schedules
	reminderItems := make([]dto.CalendarReminderItem, 0, len(reminders))
	for i := range reminders {
		r := &reminders[i]
		item := dto.CalendarReminderItem{
			ID:            r.ID,
			ContactID:     r.ContactID,
			ContactName:   contactNames[r.ContactID],
			Label:         r.Label,
			CalendarType:  r.CalendarType,
			OriginalDay:   r.OriginalDay,
			OriginalMonth: r.OriginalMonth,
			OriginalYear:  r.OriginalYear,
			Type:          r.Type,
			CreatedAt:     r.CreatedAt,
		}
		// A series start may already have clamped a yearless February 29.
		// Definitions must round-trip with the original precision and anchor.
		item.Year, item.Month, item.Day = ReminderResponseDate(r)
		if year == 0 {
			if month == 0 || item.Month != nil && *item.Month == month {
				reminderItems = append(reminderItems, item)
			}
			continue
		}
		// Imported definitions may have an unknown start. Only concrete
		// occurrences require a usable schedule.
		schedule, ok := schedules[r.ID]
		if !ok {
			continue
		}
		start := schedule.start
		switch r.Type {
		case "one_time":
			if start.Year() != year {
				continue
			}
			item.Day, item.Month, item.Year = new(start.Day()), new(int(start.Month())), new(start.Year())
		case "recurring_week", "recurring_month":
			for _, date := range reminderOccurrencesInPeriod(r, start, year, month) {
				item.Day, item.Month, item.Year = new(date.Day()), new(int(date.Month())), new(date.Year())
				reminderItems = append(reminderItems, item)
			}
			continue
		case "recurring_year":
			// Keep the source year even when the anniversary falls in another month.
			if r.Day != nil && r.Month != nil || r.OriginalDay != nil && r.OriginalMonth != nil {
				dates := anniversariesInYear(r.CalendarType, r.Day, r.Month, r.OriginalDay, r.OriginalMonth, year)
				if lacksLunarSourceYear(r) && ReminderSourceYear(r) != nil {
					dates = lunarDatesFromStart(dates, start, year)
				}
				for _, date := range dates {
					if (month == 0 || int(date.Month()) == month) && matchesAnnualInterval(r, start, date) {
						item.Day, item.Month = new(date.Day()), new(int(date.Month()))
						reminderItems = append(reminderItems, item)
					}
				}
				continue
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
