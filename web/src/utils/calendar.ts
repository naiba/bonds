import { Solar, Lunar, LunarYear, LunarMonth, LunarUtil } from "lunar-javascript";
import i18n from "@/i18n";
import { calendarDateFromParts, validCalendarYear } from "@/utils/dateOnlyInput";

export type CalendarType = "gregorian" | "lunar";

export interface CalendarDate {
  day: number;
  month: number;
  year: number;
}

interface MonthOption {
  value: number;
  label: string;
}

export interface CalendarSystem {
  type: CalendarType;
  labelKey: string;
  toGregorian: (date: CalendarDate) => CalendarDate;
  fromGregorian: (date: CalendarDate) => CalendarDate;
  formatDate: (date: CalendarDate) => string;
  getMonths: (year: number | null) => MonthOption[];
  getDaysInMonth: (year: number | null, month: number) => number;
  getYearRange: () => [number, number];
}

const LUNAR_MONTH_NAMES = [
  "\u6b63", "\u4e8c", "\u4e09", "\u56db", "\u4e94", "\u516d",
  "\u4e03", "\u516b", "\u4e5d", "\u5341", "\u5341\u4e00", "\u814a",
];

// A lunar leap month may not exist in an arbitrary year. Its name and
// the day label need no year or Gregorian conversion.
function formatLunarMonth(month: number): string {
  const number = Math.abs(month);
  return i18n.t(
    month < 0 ? "calendar.lunar_leap_month" : "calendar.lunar_month",
    {
      month: number,
      monthName: LUNAR_MONTH_NAMES[number - 1],
    },
  );
}

export function formatLunarDate(
  month: number,
  day: number,
  year?: number,
): string {
  // Historical sources may be out of range. Do not invent labels for them.
  if (!validLunarMonthDay(month, day)) return "";
  const date = i18n.t("calendar.lunar_month_day", {
    month: formatLunarMonth(month),
    day,
    dayName: LunarUtil.DAY[day],
  });
  return year != null && validCalendarYear(year)
    ? i18n.t("calendar.lunar_date", { date, year })
    : date;
}

const gregorianSystem: CalendarSystem = {
  type: "gregorian",
  labelKey: "calendar.gregorian",
  toGregorian: (date) => date,
  fromGregorian: (date) => date,
  formatDate: (date) => `${date.year}-${String(date.month).padStart(2, "0")}-${String(date.day).padStart(2, "0")}`,
  getMonths: () =>
    Array.from({ length: 12 }, (_, i) => ({
      value: i + 1,
      label: String(i + 1),
    })),
  getDaysInMonth: (year, month) =>
    new Date(Date.UTC(year ?? 2000, month, 0)).getUTCDate(),
  getYearRange: () => [1900, 2100],
};

const lunarSystem: CalendarSystem = {
  type: "lunar",
  labelKey: "calendar.lunar",

  toGregorian: (date) => {
    // Match the server's anniversary conversion without changing the saved
    // leap month or day 30 when this year has a shorter, regular month.
    const month =
      date.month < 0 && !LunarMonth.fromYm(date.year, date.month)
        ? -date.month
        : date.month;
    const days = lunarSystem.getDaysInMonth(date.year, month);
    const lunar = Lunar.fromYmd(date.year, month, Math.min(date.day, days));
    const solar = lunar.getSolar();
    return { day: solar.getDay(), month: solar.getMonth(), year: solar.getYear() };
  },

  fromGregorian: (date) => {
    const solar = Solar.fromYmd(date.year, date.month, date.day);
    const lunar = solar.getLunar();
    return { day: lunar.getDay(), month: lunar.getMonth(), year: lunar.getYear() };
  },

  formatDate: (date) => formatLunarDate(date.month, date.day),

  getMonths: (year) => {
    // A yearless anniversary can include a leap month absent from this year.
    // Always supply its label so Select never renders the signed month number.
    const leapMonth =
      year == null ? null : LunarYear.fromYear(year).getLeapMonth();
    const months: MonthOption[] = [];
    for (let m = 1; m <= 12; m++) {
      months.push({ value: m, label: formatLunarMonth(m) });
      if (leapMonth == null || m === leapMonth) {
        months.push({ value: -m, label: formatLunarMonth(-m) });
      }
    }
    return months;
  },

  getDaysInMonth: (year, month) => {
    if (year == null) return 30;
    const lm = LunarMonth.fromYm(year, month);
    return lm ? lm.getDayCount() : 30;
  },

  getYearRange: () => [1900, 2100],
};

const systems: Record<CalendarType, CalendarSystem> = {
  gregorian: gregorianSystem,
  lunar: lunarSystem,
};

export const supportedCalendarTypes: CalendarType[] = Object.keys(systems) as CalendarType[];

export function getCalendarSystem(type: CalendarType): CalendarSystem {
  return systems[type] ?? gregorianSystem;
}

export function validLunarMonthDay(month: number, day: number): boolean {
  return (
    Number.isInteger(month) &&
    month !== 0 &&
    Math.abs(month) <= 12 &&
    Number.isInteger(day) &&
    day >= 1 &&
    day <= 30
  );
}

// A Gregorian date can be valid even when the lunar library cannot map it
// (e.g. October 1582). Optional projections must never prevent editing the
// source, and invalid legacy dates must not be normalized into other days.
export function tryConvertCalendarDate(
  from: CalendarType,
  to: CalendarType,
  date: CalendarDate,
): CalendarDate | undefined {
  if (
    !validCalendarYear(date.year) ||
    (from === "lunar" && !validLunarMonthDay(date.month, date.day))
  ) {
    return undefined;
  }
  try {
    const solar = getCalendarSystem(from).toGregorian(date);
    if (!calendarDateFromParts(solar.year, solar.month, solar.day)) {
      return undefined;
    }
    const result = getCalendarSystem(to).fromGregorian(solar);
    // Early Gregorian year 1 can map to lunar year 0, which cannot be saved.
    if (
      to === "lunar" &&
      (!validCalendarYear(result.year) || !validLunarMonthDay(result.month, result.day))
    ) {
      return undefined;
    }
    return result;
  } catch {
    return undefined;
  }
}
