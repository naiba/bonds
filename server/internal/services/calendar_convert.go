package services

import (
	"log"
	"time"

	calendarPkg "github.com/naiba/bonds/internal/calendar"
)

const (
	calendarProjectionReferenceYear = 2000
	lastCalendarYear                = 9999
)

// ValidCalendarYear is the common year range for calendar dates, reminder
// start dates and iCalendar DATE values. Year zero is not a missing year.
func ValidCalendarYear(year int) bool {
	return year >= 1 && year <= lastCalendarYear
}

func isValidCalendarMonth(month int) bool {
	return month >= 1 && month <= 12
}

// Check each supplied part before constructing a date. A year or month
// without a day is still bounded, and time.Date normalizes month 0 or 13.
func validCalendarParts(year, month, day *int) bool {
	if year != nil && !ValidCalendarYear(*year) || month != nil && !isValidCalendarMonth(*month) {
		return false
	}
	if day == nil {
		return true
	}
	if month == nil || *day < 1 {
		return false
	}
	// A yearless February 29 recurs even in a non-leap reference year.
	y := calendarProjectionReferenceYear
	if year != nil {
		y = *year
	}
	return *day <= time.Date(y, time.Month(*month)+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// A lunar anniversary may fall twice in a Gregorian year or skip it.
// For storage and DTSTART we want the first occurrence on or after Jan 1,
// even if that is in the following Gregorian year.
func firstCalendarOccurrence(converter calendarPkg.Converter, original calendarPkg.DateInfo, year int) (calendarPkg.GregorianDate, error) {
	return converter.NextOccurrence(original, time.Date(year-1, time.December, 31, 0, 0, 0, 0, time.UTC))
}

func gregorianDay(year int, month time.Month, day int) time.Time {
	// Preserve the requested day separately so Feb 29 returns in leap years.
	lastDay := time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
	return time.Date(year, month, min(day, lastDay), 0, 0, 0, 0, time.UTC)
}

func calendarDay(gd calendarPkg.GregorianDate) time.Time {
	return time.Date(gd.Year, time.Month(gd.Month), gd.Day, 0, 0, 0, 0, time.UTC)
}

// Enumerate in the source calendar, retaining only real dates in the
// requested window. An empty year must not fall back to a stored projection.
func anniversariesInYear(kind string, day, month, originalDay, originalMonth *int, year int) []time.Time {
	if kind != "" && kind != string(calendarPkg.Gregorian) && originalDay != nil && originalMonth != nil {
		if converter, ok := calendarPkg.Get(calendarPkg.CalendarType(kind)); ok {
			var dates []time.Time
			first := calendarYearForGregorianDate(converter, gregorianDay(year, time.January, 1))
			last := calendarYearForGregorianDate(converter, gregorianDay(year, time.December, 31))
			for y := first; y <= last; y++ {
				gd, err := converter.ToGregorian(calendarPkg.DateInfo{Year: y, Month: *originalMonth, Day: *originalDay})
				if err == nil && gd.Year == year {
					dates = append(dates, calendarDay(gd))
				}
			}
			return dates
		}
	}
	if month == nil || day == nil {
		return nil
	}
	return []time.Time{gregorianDay(year, time.Month(*month), *day)}
}

// Older clients may send only Gregorian fields. When source fields are
// supplied, reject an invalid year before converting or preserving a cached
// projection. The converter itself also needs year zero for internal lookups.
func validCalendarSource(kind string, year, month, day *int) bool {
	if kind != "lunar" {
		return true
	}
	if year != nil && !ValidCalendarYear(*year) {
		return false
	}
	if month == nil && day == nil {
		return true
	}
	return month != nil && day != nil && calendarPkg.ValidLunarMonthDay(*month, *day)
}

func applyCalendarFields(
	modelCalType *string, modelOrigDay, modelOrigMonth, modelOrigYear **int,
	modelDay, modelMonth, modelYear **int,
	reqCalType string, reqOrigDay, reqOrigMonth, reqOrigYear *int,
) bool {
	if reqCalType == "" || reqCalType == string(calendarPkg.Gregorian) {
		*modelCalType = string(calendarPkg.Gregorian)
		*modelOrigDay = nil
		*modelOrigMonth = nil
		*modelOrigYear = nil
		return true
	}

	converter, ok := calendarPkg.Get(calendarPkg.CalendarType(reqCalType))
	if !ok {
		log.Printf("[calendar] unsupported calendar type %q, falling back to gregorian", reqCalType)
		*modelCalType = string(calendarPkg.Gregorian)
		return true
	}

	*modelCalType = reqCalType
	*modelOrigDay = reqOrigDay
	*modelOrigMonth = reqOrigMonth
	*modelOrigYear = reqOrigYear

	if reqOrigDay == nil || reqOrigMonth == nil {
		return true
	}

	original := calendarPkg.DateInfo{
		Day:   *reqOrigDay,
		Month: *reqOrigMonth,
	}
	var gd calendarPkg.GregorianDate
	var err error
	if reqOrigYear == nil {
		// Partial alternative-calendar dates recur yearly. Converting them
		// through an arbitrary year with ToGregorian is unsafe: leap months
		// can be absent and a day 30 can fall in a 29-day month. NextOccurrence
		// applies the converter's recurrence/clamping rules and gives us a
		// deterministic projection for storage.
		gd, err = firstCalendarOccurrence(converter, original, calendarProjectionReferenceYear)
	} else {
		original.Year = *reqOrigYear
		gd, err = converter.ToGregorian(original)
	}
	if err != nil || !validCalendarParts(&gd.Year, &gd.Month, &gd.Day) {
		// A failed source conversion cannot be masked by a valid Gregorian cache.
		return false
	}
	*modelDay = &gd.Day
	*modelMonth = &gd.Month
	// The reference year only projects a month/day for storage. Persisting it
	// turns yearless important dates and their reminders into full dates.
	if reqOrigYear == nil {
		*modelYear = nil
	} else {
		*modelYear = &gd.Year
	}
	return true
}

// applyTimeCalendarFields is the time.Time-shaped sibling of
// applyCalendarFields for models whose date column is a single time.Time
// (Activity.HappenedAt, ContactTask.DueAt, Post.WrittenAt) rather than a
// Day/Month/Year triple. Same contract:
//   - empty / "gregorian" calendar type ⇒ clear Original* and pin model
//     calendar type to "gregorian"; the time.Time column is left as supplied
//     by the request
//   - unsupported calendar type ⇒ same fallback, logged
//   - "lunar" (or any registered converter): persist Original* verbatim, then
//     overwrite the Gregorian projection by running the converter, so that
//     downstream queries (sorting, kanban filtering, calendar view) operate
//     on a date guaranteed consistent with the lunar anchor — the frontend's
//     own projection is treated as advisory, not authoritative
//
// Clock fields (hour/minute/second/nanosecond/location) are preserved from
// modelTime so timezone-bound rows do not silently shift to midnight UTC on
// edit. The converter only emits Y/M/D.
func applyTimeCalendarFields(
	modelCalType *string,
	modelOrigDay, modelOrigMonth, modelOrigYear **int,
	modelTime *time.Time,
	reqCalType string,
	reqOrigDay, reqOrigMonth, reqOrigYear *int,
) {
	if reqCalType == "" || reqCalType == string(calendarPkg.Gregorian) {
		*modelCalType = string(calendarPkg.Gregorian)
		*modelOrigDay = nil
		*modelOrigMonth = nil
		*modelOrigYear = nil
		return
	}

	converter, ok := calendarPkg.Get(calendarPkg.CalendarType(reqCalType))
	if !ok {
		log.Printf("[calendar] unsupported calendar type %q, falling back to gregorian", reqCalType)
		*modelCalType = string(calendarPkg.Gregorian)
		*modelOrigDay = nil
		*modelOrigMonth = nil
		*modelOrigYear = nil
		return
	}

	*modelCalType = reqCalType
	*modelOrigDay = reqOrigDay
	*modelOrigMonth = reqOrigMonth
	*modelOrigYear = reqOrigYear

	if reqOrigDay == nil || reqOrigMonth == nil || modelTime == nil || modelTime.IsZero() {
		return
	}

	year := modelTime.Year()
	if reqOrigYear != nil {
		year = *reqOrigYear
	}

	gd, err := converter.ToGregorian(calendarPkg.DateInfo{
		Day:   *reqOrigDay,
		Month: *reqOrigMonth,
		Year:  year,
	})
	if err != nil {
		log.Printf("[calendar] conversion failed for %s date %d/%d/%d: %v", reqCalType, year, *reqOrigMonth, *reqOrigDay, err)
		return
	}

	*modelTime = time.Date(
		gd.Year, time.Month(gd.Month), gd.Day,
		modelTime.Hour(), modelTime.Minute(), modelTime.Second(), modelTime.Nanosecond(),
		modelTime.Location(),
	)
}

func calendarYearForGregorianDate(converter calendarPkg.Converter, date time.Time) int {
	converted, err := converter.FromGregorian(calendarPkg.GregorianDate{
		Day:   date.Day(),
		Month: int(date.Month()),
		Year:  date.Year(),
	})
	// Gregorian January of year 1 can still belong to lunar year 0.
	// A successful source year is not subject to Gregorian input bounds.
	if err == nil {
		return converted.Year
	}
	return date.Year()
}
