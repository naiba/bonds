package services

import (
	"errors"
	"time"

	calendarPkg "github.com/naiba/bonds/internal/calendar"
	"github.com/naiba/bonds/internal/models"
)

var ErrReminderInvalidDate = errors.New("invalid reminder date")

// Older clients saved a full Gregorian conversion and the lunar month/day,
// but no lunar year. Echoing the row or filling that year in the picker must
// not replace the recipient's existing start date with a new series anchor.
func keepsLunarProjection(stored *models.ContactReminder, kind string, year, month, day, originalYear, originalMonth, originalDay *int) bool {
	if !validCalendarSource(kind, originalMonth, originalDay) ||
		!isYearlessLunarReminder(stored) || ReminderSourceYear(stored) == nil || kind != stored.CalendarType ||
		originalMonth == nil || *originalMonth != *stored.OriginalMonth ||
		originalDay == nil || *originalDay != *stored.OriginalDay {
		return false
	}
	if originalYear == nil {
		return year != nil && *year == *stored.Year && month != nil && *month == *stored.Month && day != nil && *day == *stored.Day
	}
	// The lunar year can precede the Gregorian year. Verify the conversion
	// from the source fields even when the client sends an old projection.
	converter, _ := calendarPkg.Get(calendarPkg.Lunar)
	gd, err := converter.ToGregorian(calendarPkg.DateInfo{Year: *originalYear, Month: *originalMonth, Day: *originalDay})
	return err == nil && gd.Year == *stored.Year && gd.Month == *stored.Month && gd.Day == *stored.Day
}

func validateAndApplyReminderDate(day **int, month **int, year **int, calendarType *string, originalDay **int, originalMonth **int, originalYear **int,
	requestedCalendarType string, requestedOriginalDay *int, requestedOriginalMonth *int, requestedOriginalYear *int) error {
	if !validCalendarSource(requestedCalendarType, requestedOriginalMonth, requestedOriginalDay) {
		return ErrReminderInvalidDate
	}
	applyCalendarFields(calendarType, originalDay, originalMonth, originalYear, day, month, year,
		requestedCalendarType, requestedOriginalDay, requestedOriginalMonth, requestedOriginalYear)

	if *day == nil || *month == nil {
		return ErrReminderInvalidDate
	}
	if !isValidCalendarMonth(**month) {
		return ErrReminderInvalidDate
	}

	if *year == nil {
		if !isValidReminderMonthDay(**month, **day) {
			return ErrReminderInvalidDate
		}
		return nil
	}

	if !isValidReminderDay(**year, **month, **day) {
		return ErrReminderInvalidDate
	}
	return nil
}

func isValidCalendarMonth(month int) bool {
	return month >= 1 && month <= 12
}

func isValidReminderDay(year, month, day int) bool {
	if day < 1 {
		return false
	}
	lastDayOfMonth := time.Date(year, time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC).Day()
	return day <= lastDayOfMonth
}

func isValidReminderMonthDay(month, day int) bool {
	return isValidReminderDay(2000, month, day)
}
