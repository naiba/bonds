import type { Dayjs } from "dayjs";
import type { ImportantDate } from "@/api";
import type { CalendarDatePickerValue } from "@/components/CalendarDatePicker";
import { tryConvertCalendarDate } from "@/utils/calendar";
import {
  hasLunarMonthDay,
  inferImportantDatePrecision,
} from "@/utils/importantDatePrecision";

export function buildImportantDatePickerValue(
  date: ImportantDate,
): CalendarDatePickerValue {
  const datePrecision = inferImportantDatePrecision(date);
  if (
    hasLunarMonthDay(date) &&
    (datePrecision === "full" || datePrecision === "month_day")
  ) {
    // Older records kept the Gregorian conversion but omitted the lunar
    // year. January and February can still belong to the previous lunar year.
    let year = datePrecision === "full" ? (date.original_year ?? null) : null;
    if (
      datePrecision === "full" &&
      year == null &&
      date.year != null &&
      date.month != null &&
      date.day != null
    ) {
      year =
        tryConvertCalendarDate("gregorian", "lunar", {
          year: date.year,
          month: date.month,
          day: date.day,
        })?.year ?? null;
    }
    return {
      calendarType: "lunar",
      day: date.original_day,
      month: date.original_month,
      year,
      datePrecision,
    };
  }

  return {
    calendarType: "gregorian",
    day: date.day ?? null,
    month: date.month ?? null,
    year: date.year ?? null,
    datePrecision,
  };
}

export function buildDefaultImportantDatePickerValue(
  referenceDate: Dayjs,
): CalendarDatePickerValue {
  return {
    calendarType: "gregorian",
    day: referenceDate.date(),
    month: referenceDate.month() + 1,
    year: referenceDate.year(),
    datePrecision: "full",
  };
}
