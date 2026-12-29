package calendar

import (
	"fmt"
	"time"

	lunarCalendar "github.com/6tail/lunar-go/calendar"
)

type lunarConverter struct{}

func init() {
	Register(&lunarConverter{})
}

func (l *lunarConverter) Type() CalendarType {
	return Lunar
}

// ValidLunarMonthDay checks the source before projecting a recurring day.
// A negative month denotes a leap month. Only day 30 can need clamping.
func ValidLunarMonthDay(month, day int) bool {
	return month != 0 && month >= -12 && month <= 12 && day >= 1 && day <= 30
}

func (l *lunarConverter) ToGregorian(date DateInfo) (result GregorianDate, err error) {
	// lunar-go 对不存在的农历日期（比如当年没有的闰月）直接 panic。
	// 日历导出会把同一个日期按之后几十年逐年投影，这里必须把它变成普通错误，
	// 否则一个闰月生日就能让整份日历导出失败。
	defer func() {
		if recovered := recover(); recovered != nil {
			result, err = GregorianDate{}, fmt.Errorf("invalid lunar date %d-%d-%d: %v", date.Year, date.Month, date.Day, recovered)
		}
	}()

	if !ValidLunarMonthDay(date.Month, date.Day) {
		return GregorianDate{}, fmt.Errorf("invalid lunar month/day %d/%d", date.Month, date.Day)
	}
	month := date.Month
	if date.IsLeapMonth() && lunarCalendar.NewLunarYear(date.Year).GetLeapMonth() != date.AbsMonth() {
		// 这一年没有对应的闰月：按习惯落在同名的平月。
		month = date.AbsMonth()
	}
	day := date.Day
	lunarMonthObj := lunarCalendar.NewLunarMonthFromYm(date.Year, month)
	if lunarMonthObj != nil {
		dayCount := lunarMonthObj.GetDayCount()
		if day > dayCount {
			day = dayCount
		}
	}
	lunar := lunarCalendar.NewLunarFromYmd(date.Year, month, day)
	solar := lunar.GetSolar()
	result = GregorianDate{
		Day:   solar.GetDay(),
		Month: solar.GetMonth(),
		Year:  solar.GetYear(),
	}
	// Before the Gregorian reform lunar-go can return Julian leap days.
	// Neither time.Date nor an exported RDATE can represent those as-is.
	if !ValidGregorianDay(result.Year, result.Month, result.Day) {
		return GregorianDate{}, fmt.Errorf("invalid Gregorian projection %d-%02d-%02d", result.Year, result.Month, result.Day)
	}
	return result, nil
}

func lunarFromGregorian(date GregorianDate) (result *lunarCalendar.Lunar, err error) {
	// lunar-go rejects October 5–14, 1582 even though they are valid
	// proleptic Gregorian dates. Let callers retain the stored date.
	defer func() {
		if recovered := recover(); recovered != nil {
			result, err = nil, fmt.Errorf("cannot convert Gregorian date %d-%d-%d: %v", date.Year, date.Month, date.Day, recovered)
		}
	}()

	solar := lunarCalendar.NewSolarFromYmd(date.Year, date.Month, date.Day)
	return solar.GetLunar(), nil
}

// FormatLunarMonthDay gives notifications the same conversion as calendar views.
func FormatLunarMonthDay(date GregorianDate) (string, error) {
	lunar, err := lunarFromGregorian(date)
	if err != nil {
		return "", err
	}
	return lunar.GetMonthInChinese() + "月" + lunar.GetDayInChinese(), nil
}

func (l *lunarConverter) FromGregorian(date GregorianDate) (DateInfo, error) {
	lunar, err := lunarFromGregorian(date)
	if err != nil {
		return DateInfo{}, err
	}
	return DateInfo{
		Day:   lunar.GetDay(),
		Month: lunar.GetMonth(),
		Year:  lunar.GetYear(),
	}, nil
}

func (l *lunarConverter) NextOccurrence(originalDate DateInfo, after time.Time) (GregorianDate, error) {
	// The lunar year containing after starts in this Gregorian year or
	// the previous one. Compare the candidate days directly so even a
	// cutoff in the Gregorian reform gap can be used.
	// Allow one more year when the next anniversary is a Julian-only leap day.
	for lunarYear := max(0, after.Year()-1); lunarYear <= after.Year()+2; lunarYear++ {
		originalDate.Year = lunarYear
		gd, err := l.ToGregorian(originalDate)
		if err != nil {
			continue
		}
		candidate := time.Date(gd.Year, time.Month(gd.Month), gd.Day, 0, 0, 0, 0, after.Location())
		if candidate.After(after) {
			return gd, nil
		}
	}

	return GregorianDate{}, fmt.Errorf("cannot find next occurrence for lunar date %d/%d after %v", originalDate.Month, originalDate.Day, after)
}
