import dayjs from "dayjs";
import utc from "dayjs/plugin/utc";
import type { Dayjs } from "dayjs";
import type { DateFormatVariants } from "@/utils/dateFormat";

dayjs.extend(utc);

export function validCalendarYear(year: number): boolean {
  return Number.isInteger(year) && year >= 1 && year <= 9999;
}

// Calendar fields have no offset. Converting local midnight can lose a day,
// and even constructing it can skip a date (Apia, 2011-12-30).
export function calendarDateFromParts(
  year: number,
  month: number,
  day: number,
): Dayjs | undefined {
  if (!validCalendarYear(year)) return undefined;
  const date = new Date(0);
  date.setUTCFullYear(year, month - 1, day);
  // Date normalizes invalid fields, including month 0 into last December.
  // A legacy value must never be shown or used for age as a different day.
  if (
    date.getUTCFullYear() !== year ||
    date.getUTCMonth() + 1 !== month ||
    date.getUTCDate() !== day
  ) {
    return undefined;
  }
  return dayjs.utc(date);
}

export function formatCalendarDay(
  year: number | null | undefined,
  month: number,
  day: number,
  variants: DateFormatVariants,
): string {
  // A leap year keeps February 29 valid when only the month and day are known.
  const date = calendarDateFromParts(year ?? 2000, month, day);
  return date?.format(year == null ? variants.short : variants.full) ?? "";
}

const dateInputPattern = /^\d{4}-\d{2}-\d{2}$/;

export function dateInputToTimestamp(value?: string): string | undefined {
  if (!value) return undefined;
  if (!dateInputPattern.test(value)) return undefined;
  return `${value}T00:00:00Z`;
}

export function timestampToDateInput(value?: string): string | undefined {
  if (!value) return undefined;
  const datePrefix = value.slice(0, 10);
  return dateInputPattern.test(datePrefix) ? datePrefix : undefined;
}

export function parseDateOnly(value?: string): Dayjs | undefined {
  const dateInput = timestampToDateInput(value);
  return dateInput ? dayjs(dateInput) : undefined;
}

export function formatDateOnly(
  value: string | undefined,
  variants: DateFormatVariants,
): string {
  return parseDateOnly(value)?.format(variants.full) ?? "";
}

export function formatMonthYearOnly(
  value: string | undefined,
  variants: DateFormatVariants,
): string {
  return parseDateOnly(value)?.format(variants.monthYear) ?? "";
}

export function formatYearOnly(value?: string): string {
  return parseDateOnly(value)?.format("YYYY") ?? "";
}

export function formatShortDateOnly(
  value: string | undefined,
  variants: DateFormatVariants,
): string {
  return parseDateOnly(value)?.format(variants.short) ?? "";
}

/**
 * Whether a stored timestamp is a calendar date (exactly midnight UTC) rather
 * than an instant. Fields that used to save the picker's value as an instant
 * keep rows with a time of day; those must go on being shown as instants.
 */
export function isDateOnlyTimestamp(value?: string): boolean {
  if (!value) return false;
  const milliseconds = Date.parse(value);
  return !Number.isNaN(milliseconds) && milliseconds % 86_400_000 === 0;
}
