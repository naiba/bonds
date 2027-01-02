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
	// The original converter received zero for an absent lunar year.
	// Late months can project into Gregorian year 1, which is also a
	// valid known year. Require the exact projection, never just the year.
	if *year == 0 || *year == 1 {
		converter, _ := calendarPkg.Get(calendarPkg.Lunar)
		legacy, err := converter.ToGregorian(calendarPkg.DateInfo{Year: 0, Month: *originalMonth, Day: *originalDay})
		if err == nil && legacy.Year == *year && legacy.Month == *month && legacy.Day == *day {
			return nil
		}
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

// Validate a full historical fallback before any recurrence code can
// clamp it to month end. A complete lunar source takes precedence over
// stale cache fields. An explicit zero source year is never yearless.
func validLunarCalendarDay(year, month, day, originalYear, originalMonth, originalDay *int) bool {
	if !calendarPkg.ValidLunarMonthDay(*originalMonth, *originalDay) {
		return false
	}
	if originalYear != nil {
		if !ValidCalendarYear(*originalYear) {
			return false
		}
		converter, _ := calendarPkg.Get(calendarPkg.Lunar)
		projected, err := converter.ToGregorian(calendarPkg.DateInfo{Year: *originalYear, Month: *originalMonth, Day: *originalDay})
		return err == nil && validCalendarParts(&projected.Year, &projected.Month, &projected.Day)
	}
	source := calendarSourceYear(year, month, day, "lunar", nil, originalMonth, originalDay)
	return source == nil || validCalendarParts(source, month, day)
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
		return validLunarCalendarDay(date.Year, date.Month, date.Day, date.OriginalYear, date.OriginalMonth, date.OriginalDay)
	}
	return date.Day != nil && date.Month != nil && validCalendarParts(date.Year, date.Month, date.Day)
}

// A card has no occurrence year. Use the same reference as a new
// yearless date, even when an older writer cached a year-zero conversion.
// Never change the stored source or the year used for scheduling.
func vCardCalendarDay(date *models.ContactImportantDate) (year, month, day *int) {
	year, month, day = importantDateYear(date), date.Month, date.Day
	if year == nil && date.CalendarType == "lunar" && date.OriginalYear == nil &&
		date.OriginalMonth != nil && date.OriginalDay != nil && ImportantDateHasCalendarDay(date) {
		converter, _ := calendarPkg.Get(calendarPkg.Lunar)
		projected, err := firstCalendarOccurrence(converter, calendarPkg.DateInfo{Month: *date.OriginalMonth, Day: *date.OriginalDay}, calendarProjectionReferenceYear)
		if err == nil {
			return nil, &projected.Month, &projected.Day
		}
	}
	return year, month, day
}
