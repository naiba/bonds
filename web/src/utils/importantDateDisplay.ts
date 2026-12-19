import dayjs from "dayjs";
import type { Dayjs } from "dayjs";
import type { ImportantDate, Reminder } from "@/api";
import { formatLunarMonthDay } from "@/utils/calendar";
import {
  calendarDateFromParts,
  formatCalendarDay,
} from "@/utils/dateOnlyInput";
import type { DateFormatVariants } from "@/utils/dateFormat";
import { inferImportantDatePrecision } from "@/utils/importantDatePrecision";

// Compact lunar reminders use the month and day shown in the editor.
// The Gregorian projection can change every year.
export function formatImportantMonthDay(
  date: ImportantDate,
  formats: DateFormatVariants,
): string {
  if (
    date.calendar_type === "lunar" &&
    date.original_month != null &&
    date.original_day != null
  ) {
    return formatLunarMonthDay(date.original_month, date.original_day);
  }
  // Old lunar records can carry only original fields without a projection.
  if (date.month == null || date.day == null) return "";
  return formatCalendarDay(null, date.month, date.day, formats);
}

export function computeImportantDateAge(
  date: ImportantDate,
  reference: Dayjs = dayjs(),
): number | null {
  if (inferImportantDatePrecision(date) !== "full") return null;
  if (date.year == null || date.month == null || date.day == null) return null;

  const birth = calendarDateFromParts(date.year, date.month, date.day);
  if (!birth.isValid()) return null;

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
  const precision = inferImportantDatePrecision(date);
  if (precision === "full") {
    const gregorianDate =
      date.year != null && date.month != null && date.day != null
        ? formatCalendarDay(date.year, date.month, date.day, formats)
        : "";
    if (
      date.calendar_type === "lunar" &&
      date.original_month != null &&
      date.original_day != null
    ) {
      const originalDate = formatLunarMonthDay(
        date.original_month,
        date.original_day,
      );
      return gregorianDate
        ? `${originalDate} (${gregorianDate})`
        : originalDate;
    }
    return gregorianDate;
  }

  if (precision === "month" && date.year != null && date.month != null) {
    return calendarDateFromParts(date.year, date.month, 1).format(
      formats.monthYear,
    );
  }

  if (precision === "year" && date.year != null) {
    return String(date.year);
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
  // Reminders require a day. An original lunar month/day is sufficient.
  if (reminder.month == null || reminder.day == null) {
    return formatImportantMonthDay(reminder, formats);
  }
  return formatImportantDateDisplay(reminder, formats);
}

export function computeAgeAtImportantDate(
  subjectDate: ImportantDate | undefined,
  referenceDate: ImportantDate | undefined,
): number | null {
  if (
    !subjectDate ||
    referenceDate?.year == null ||
    inferImportantDatePrecision(referenceDate) !== "full" ||
    referenceDate.month == null ||
    referenceDate.day == null
  )
    return null;

  const reference = calendarDateFromParts(
    referenceDate.year,
    referenceDate.month,
    referenceDate.day,
  );
  return computeImportantDateAge(subjectDate, reference);
}
