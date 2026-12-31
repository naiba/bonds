import type { Dayjs } from "dayjs";
import type { ImportantDate, Reminder, VaultReminderItem } from "@/api";
import {
  formatLunarDate,
  tryConvertCalendarDate,
  validLunarMonthDay,
} from "@/utils/calendar";
import {
  calendarDateFromParts,
  formatCalendarDay,
  timestampToDateInput,
  validCalendarYear,
} from "@/utils/dateOnlyInput";
import type { DateFormatVariants } from "@/utils/dateFormat";
import {
  hasLunarMonthDay,
  inferImportantDatePrecision,
} from "@/utils/importantDatePrecision";

// Compact lunar reminders use the month and day shown in the editor.
// The Gregorian projection can change every year.
export function formatImportantMonthDay(
  date: ImportantDate,
  formats: DateFormatVariants,
): string {
  if (hasLunarMonthDay(date)) {
    return formatLunarDate(date.original_month, date.original_day);
  }
  // Old lunar records can carry only original fields without a projection.
  if (date.month == null || date.day == null) return "";
  return formatCalendarDay(null, date.month, date.day, formats);
}

function dateForAgeCalculation(date: ImportantDate) {
  if (date.calendar_type === "lunar") {
    // Legacy records may omit the source year. An explicitly invalid year
    // rules out an age even when the Gregorian projection looks valid.
    if (date.original_year != null && !validCalendarYear(date.original_year))
      return null;
    if (
      (date.original_month != null || date.original_day != null) &&
      (!hasLunarMonthDay(date) ||
        !validLunarMonthDay(date.original_month, date.original_day))
    )
      return null;
  }
  if (inferImportantDatePrecision(date) !== "full") return null;
  if (date.year == null || date.month == null || date.day == null) return null;
  return calendarDateFromParts(date.year, date.month, date.day);
}

export function computeImportantDateAge(
  date: ImportantDate,
  reference: Dayjs,
): number | null {
  const birth = dateForAgeCalculation(date);
  if (!birth || !reference.isValid()) return null;

  let age = reference.year() - birth.year();
  if (
    reference.month() < birth.month() ||
    (reference.month() === birth.month() && reference.date() < birth.date())
  ) {
    age -= 1;
  }

  return age >= 0 ? age : null;
}

export function formatImportantDateDisplay(
  date: ImportantDate,
  formats: DateFormatVariants,
): string {
  // Reports can include just a Gregorian month. It is neither a
  // month/day pair nor a projected lunar anniversary.
  if (
    !date.date_precision &&
    (!date.calendar_type || date.calendar_type === "gregorian") &&
    date.year == null &&
    date.day == null &&
    date.month != null &&
    Number.isInteger(date.month) &&
    date.month >= 1 &&
    date.month <= 12
  ) {
    return String(date.month).padStart(2, "0");
  }
  const precision = inferImportantDatePrecision(date);
  if (precision === "full") {
    const gregorianDate =
      date.year != null && date.month != null && date.day != null
        ? formatCalendarDay(date.year, date.month, date.day, formats)
        : "";
    if (hasLunarMonthDay(date)) {
      // Keep the original year when no Gregorian projection is available.
      const originalDate = formatLunarDate(
        date.original_month,
        date.original_day,
        gregorianDate ? undefined : date.original_year,
      );
      if (!gregorianDate) return originalDate;
      if (originalDate) return `${originalDate} (${gregorianDate})`;
    }
    return gregorianDate;
  }

  if (precision === "month" && date.year != null && date.month != null) {
    const first = calendarDateFromParts(date.year, date.month, 1);
    return first?.format(formats.monthYear) ?? "";
  }

  if (precision === "year" && date.year != null) {
    return validCalendarYear(date.year) ? String(date.year) : "";
  }

  if (precision === "month_day") {
    return formatImportantMonthDay(date, formats);
  }

  return "";
}

export function formatReminderDate(
  reminder: Reminder,
  formats: DateFormatVariants,
): string {
  // A reminder can have a complete lunar date even without a Gregorian day.
  if (
    (reminder.month == null || reminder.day == null) &&
    !hasLunarMonthDay(reminder)
  ) {
    return "";
  }
  return formatImportantDateDisplay(reminder, formats);
}

export function formatUpcomingReminderDate(
  reminder: VaultReminderItem,
  formats: DateFormatVariants,
): string {
  // Both labels describe the same occurrence. The saved anniversary can
  // fall on day 29 or in a regular month when its leap month is absent.
  const value = reminder.next_occurrence;
  if (!value || timestampToDateInput(value) !== value) return "";
  const [year, month, day] = value.split("-").map(Number);
  const date = calendarDateFromParts(year, month, day);
  if (!date) return "";

  const short = date.format(formats.short);
  if (
    (reminder.type !== "recurring_year" && reminder.type !== "one_time") ||
    !hasLunarMonthDay(reminder) ||
    !validLunarMonthDay(reminder.original_month, reminder.original_day)
  ) {
    return short;
  }
  const lunar = tryConvertCalendarDate("gregorian", "lunar", {
    year,
    month,
    day,
  });
  return lunar
    ? `${short} (${formatLunarDate(lunar.month, lunar.day)})`
    : short;
}

function reminderSortDate(reminder: Reminder) {
  const { year, month, day } = reminder;
  if (hasLunarMonthDay(reminder)) {
    // A yearless projection is hidden in the table and can even fall in
    // January for a late lunar month. Sort by the displayed source instead.
    const full = inferImportantDatePrecision(reminder) === "full";
    if (!full || year == null || month == null || day == null) {
      if (!validLunarMonthDay(reminder.original_month, reminder.original_day))
        return null;
      const sourceYear = reminder.original_year;
      return {
        year:
          full && sourceYear != null && validCalendarYear(sourceYear)
            ? sourceYear
            : undefined,
        month: reminder.original_month,
        day: reminder.original_day,
      };
    }
  }
  if (month == null || day == null) return null;
  return { year, month, day };
}

export function compareReminderDates(a: Reminder, b: Reminder): number {
  const left = reminderSortDate(a);
  const right = reminderSortDate(b);
  if (!left) return right ? -1 : 0;
  if (!right) return 1;
  return (
    (left.year ?? 0) - (right.year ?? 0) ||
    Math.abs(left.month) - Math.abs(right.month) ||
    // A negative month denotes the leap month following its regular month.
    Number(left.month < 0) - Number(right.month < 0) ||
    left.day - right.day
  );
}

export function computeAgeAtImportantDate(
  subjectDate: ImportantDate | undefined,
  referenceDate: ImportantDate | undefined,
): number | null {
  if (!subjectDate || !referenceDate) return null;
  const reference = dateForAgeCalculation(referenceDate);
  return reference ? computeImportantDateAge(subjectDate, reference) : null;
}
