package services

import (
	"errors"

	"github.com/naiba/bonds/internal/models"
)

const (
	importantDatePrecisionFull     = "full"
	importantDatePrecisionMonth    = "month"
	importantDatePrecisionYear     = "year"
	importantDatePrecisionMonthDay = "month_day"
)

var ErrImportantDateInvalidPrecision = errors.New("invalid important date precision")

func applyImportantDatePrecision(date *models.ContactImportantDate, requestedPrecision string) error {
	precision := requestedPrecision
	if precision == "" {
		precision = inferImportantDatePrecision(date)
	}

	switch precision {
	case "":
		date.DatePrecision = ""
		date.IsYearUnknown = false
		return nil
	case importantDatePrecisionFull:
		if date.Day == nil || date.Month == nil || date.Year == nil {
			return ErrImportantDateInvalidPrecision
		}
		date.IsYearUnknown = false
	case importantDatePrecisionMonth:
		if date.Day != nil || date.Month == nil || date.Year == nil {
			return ErrImportantDateInvalidPrecision
		}
		date.IsYearUnknown = false
	case importantDatePrecisionYear:
		if date.Day != nil || date.Month != nil || date.Year == nil {
			return ErrImportantDateInvalidPrecision
		}
		date.IsYearUnknown = false
	case importantDatePrecisionMonthDay:
		if date.Day == nil || date.Month == nil || date.Year != nil {
			return ErrImportantDateInvalidPrecision
		}
		date.IsYearUnknown = true
	default:
		return ErrImportantDateInvalidPrecision
	}

	date.DatePrecision = precision
	clearFieldsOutsideImportantDatePrecision(date)
	return nil
}

func inferImportantDatePrecision(date *models.ContactImportantDate) string {
	if date.Day != nil && date.Month != nil && date.Year != nil {
		return importantDatePrecisionFull
	}
	if date.Day == nil && date.Month != nil && date.Year != nil {
		return importantDatePrecisionMonth
	}
	if date.Day == nil && date.Month == nil && date.Year != nil {
		return importantDatePrecisionYear
	}
	if date.Day != nil && date.Month != nil && date.Year == nil {
		return importantDatePrecisionMonthDay
	}
	return ""
}

func clearFieldsOutsideImportantDatePrecision(date *models.ContactImportantDate) {
	switch date.DatePrecision {
	case importantDatePrecisionFull:
		return
	case importantDatePrecisionMonth:
		date.Day = nil
	case importantDatePrecisionYear:
		date.Day = nil
		date.Month = nil
	case importantDatePrecisionMonthDay:
		date.Year = nil
	}
}

// Older rows may claim full precision because the reference year was
// persisted. A real lunar birthday in 2000 also has an original year.
func calendarSourceYear(year *int, kind string, originalYear, originalMonth, originalDay *int) *int {
	if kind == "lunar" && originalYear == nil && originalMonth != nil && originalDay != nil && year != nil && *year == calendarProjectionReferenceYear {
		return nil
	}
	return year
}

// NormalizeImportantDateResponse restores the source precision of a model
// exposed directly to clients. Only call it on a response copy.
func NormalizeImportantDateResponse(date *models.ContactImportantDate) {
	date.DatePrecision = responseImportantDatePrecision(date)
	date.Year = importantDateYear(date)
	date.IsYearUnknown = date.DatePrecision == importantDatePrecisionMonthDay
}

func ReminderSourceYear(r *models.ContactReminder) *int {
	return calendarSourceYear(r.Year, r.CalendarType, r.OriginalYear, r.OriginalMonth, r.OriginalDay)
}

func importantDateYear(date *models.ContactImportantDate) *int {
	return calendarSourceYear(date.Year, date.CalendarType, date.OriginalYear, date.OriginalMonth, date.OriginalDay)
}

func responseImportantDatePrecision(date *models.ContactImportantDate) string {
	if importantDateYear(date) == nil && date.Day != nil && date.Month != nil {
		return importantDatePrecisionMonthDay
	}
	if date.DatePrecision != "" {
		return date.DatePrecision
	}
	if date.IsYearUnknown {
		return importantDatePrecisionMonthDay
	}
	return inferImportantDatePrecision(date)
}

func importantDateCanScheduleReminder(date *models.ContactImportantDate) bool {
	return date.Day != nil && date.Month != nil
}

// ImportantDateHasCalendarDay reports whether an anniversary can be
// published as a VEVENT. An unknown year is fine, an unknown day is not.
func ImportantDateHasCalendarDay(date *models.ContactImportantDate) bool {
	switch responseImportantDatePrecision(date) {
	case importantDatePrecisionMonth, importantDatePrecisionYear:
		return false
	}
	// Older lunar rows can have just the original month and day.
	if date.CalendarType == "lunar" && date.OriginalMonth != nil && date.OriginalDay != nil {
		return true
	}
	return importantDateCanScheduleReminder(date) && validateImportantDateCalendarDay(date) == nil
}
