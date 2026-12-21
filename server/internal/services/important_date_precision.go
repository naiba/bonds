package services

import (
	"errors"

	calendarPkg "github.com/naiba/bonds/internal/calendar"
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
	if !validCalendarParts(date.Year, date.Month, date.Day) {
		return ErrImportantDateInvalidPrecision
	}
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

// A lunar anniversary can occur twice in the reference year. Only the
// first occurrence is indistinguishable from the old yearless projection.
func calendarSourceYear(year, month, day *int, kind string, originalYear, originalMonth, originalDay *int) *int {
	if kind != "lunar" || originalYear != nil || originalMonth == nil || originalDay == nil {
		return year
	}
	if year == nil || month == nil || day == nil {
		return nil
	}
	if *year == calendarProjectionReferenceYear {
		converter, _ := calendarPkg.Get(calendarPkg.Lunar)
		reference, err := firstCalendarOccurrence(converter, calendarPkg.DateInfo{Month: *originalMonth, Day: *originalDay}, calendarProjectionReferenceYear)
		// Legacy converters could clamp an impossible lunar day (e.g. 31).
		// A failed projection cannot establish a real year from that cache.
		if err != nil || reference.Year == *year && reference.Month == *month && reference.Day == *day {
			return nil
		}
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
	return calendarSourceYear(r.Year, r.Month, r.Day, r.CalendarType, r.OriginalYear, r.OriginalMonth, r.OriginalDay)
}

func importantDateYear(date *models.ContactImportantDate) *int {
	return calendarSourceYear(date.Year, date.Month, date.Day, date.CalendarType, date.OriginalYear, date.OriginalMonth, date.OriginalDay)
}

func responseImportantDatePrecision(date *models.ContactImportantDate) string {
	// Inferring year/month precision from a partial conversion makes the
	// editor discard the lunar day and its linked reminder on a label edit.
	year := importantDateYear(date)
	if (date.DatePrecision == "" || date.DatePrecision == importantDatePrecisionFull) &&
		date.CalendarType == "lunar" && date.OriginalMonth != nil && date.OriginalDay != nil {
		if date.OriginalYear != nil {
			return importantDatePrecisionFull
		}
		if year == nil {
			return importantDatePrecisionMonthDay
		}
	}
	if year == nil && date.Day != nil && date.Month != nil {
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

// ImportantDateHasCalendarDay keeps calendar events and linked reminders
// on the same source date. Older lunar rows can lack a Gregorian projection.
func ImportantDateHasCalendarDay(date *models.ContactImportantDate) bool {
	switch responseImportantDatePrecision(date) {
	case importantDatePrecisionMonth, importantDatePrecisionYear:
		return false
	}
	if date.CalendarType == "lunar" && date.OriginalMonth != nil && date.OriginalDay != nil {
		return calendarPkg.ValidLunarMonthDay(*date.OriginalMonth, *date.OriginalDay)
	}
	return date.Day != nil && date.Month != nil && validCalendarParts(date.Year, date.Month, date.Day)
}
