import {
  supportedCalendarTypes,
  tryConvertCalendarDate,
  validLunarMonthDay,
} from "@/utils/calendar";
import type { CalendarType } from "@/utils/calendar";

export type ImportantDatePrecision = "full" | "month" | "year" | "month_day";

const importantDatePrecisionValues = [
  "full",
  "month",
  "year",
  "month_day",
] as const;

export interface CalendarDatePickerValue {
  calendarType: CalendarType;
  day: number | null;
  month: number | null;
  year: number | null;
  datePrecision?: ImportantDatePrecision;
}

// Legacy values may lie outside the picker's options. Keep them editable,
// but reject them before the request builder attempts a conversion.
export function hasValidLunarSelection(value: CalendarDatePickerValue) {
  if (value.calendarType !== "lunar") return true;
  const { year, month, day } = value;
  if (month == null || day == null || !validLunarMonthDay(month, day)) return false;
  // Only dated lunar values need a storable Gregorian projection.
  return (
    year == null ||
    value.datePrecision === "month_day" ||
    tryConvertCalendarDate("lunar", "gregorian", { year, month, day }) != null
  );
}

// A full date can be waiting for a year. A month/day anniversary is complete
// without one, and an undated imported reminder may have no value at all.
export function calendarDateRule(
  yearRequired: string,
  invalidLunarDay: string,
  incompleteDate = yearRequired,
) {
  return {
    async validator(_: unknown, value?: CalendarDatePickerValue | null) {
      if (value?.datePrecision === "full" && value.year == null) {
        throw new Error(yearRequired);
      }
      if (
        (value?.datePrecision === "month" && (value.year == null || value.month == null)) ||
        (value?.datePrecision === "year" && value.year == null)
      ) {
        throw new Error(incompleteDate);
      }
      if (value && !hasValidLunarSelection(value)) {
        throw new Error(invalidLunarDay);
      }
    },
  };
}

export function isCalendarType(value: string | number): value is CalendarType {
  return typeof value === "string"
    && supportedCalendarTypes.some((supportedType) => supportedType === value);
}

export function isImportantDatePrecision(
  value: string | number,
): value is ImportantDatePrecision {
  return typeof value === "string"
    && importantDatePrecisionValues.some((precision) => precision === value);
}

export function inferPrecisionFromValue(
  value: CalendarDatePickerValue | undefined,
): ImportantDatePrecision {
  if (value?.datePrecision) {
    return value.datePrecision;
  }

  if (value?.day != null && value.month != null && value.year == null) {
    return "month_day";
  }

  if (value?.day == null && value?.month != null && value.year != null) {
    return "month";
  }

  if (value?.day == null && value?.month == null && value?.year != null) {
    return "year";
  }

  return "full";
}
