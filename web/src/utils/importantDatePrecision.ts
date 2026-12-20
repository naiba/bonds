import type { CreateImportantDateRequest, ImportantDate } from "@/api";
import type { CalendarDatePickerValue, ImportantDatePrecision } from "@/components/CalendarDatePicker";
import { getCalendarSystem } from "@/utils/calendar";

export type ImportantDateFormValues = {
  label: string;
  calendarDate: CalendarDatePickerValue;
  contact_important_date_type_id?: number;
  remind_me?: boolean;
};

export function canScheduleImportantDateReminder(
  calendarDate: CalendarDatePickerValue | undefined,
): boolean {
  if (!calendarDate) {
    return false;
  }

  return calendarDate.day != null && calendarDate.month != null;
}

export function hasLunarMonthDay(
  date: ImportantDate,
): date is ImportantDate & { original_month: number; original_day: number } {
  return (
    date.calendar_type === "lunar" &&
    date.original_month != null &&
    date.original_day != null
  );
}

export function inferImportantDatePrecision(date: ImportantDate): ImportantDatePrecision {
  const lunar = hasLunarMonthDay(date);
  // Older servers stored a reference year and full precision even when
  // the lunar date only supplied a month and day.
  if (
    lunar &&
    date.original_year == null &&
    (date.year == null || date.year === 2000 || date.month == null || date.day == null)
  ) return "month_day";
  switch (date.date_precision) {
    case "full":
    case "month":
    case "year":
    case "month_day":
      return date.date_precision;
    default:
      break;
  }
  // Older responses can have a complete lunar date without a projection.
  if (lunar && date.original_year != null) return "full";
  if (date.year != null && date.month != null && date.day != null) return "full";
  // A partial conversion must not replace a lunar month and day with just a year.
  if (lunar) return "month_day";
  if (date.year != null && date.month != null) return "month";
  if (date.year != null) return "year";
  return "month_day";
}

export function buildImportantDateRequest(values: ImportantDateFormValues, fallbackLabel: string): CreateImportantDateRequest {
  const calendarDate = values.calendarDate;
  const precision = calendarDate.datePrecision ?? "full";
  const data: CreateImportantDateRequest = {
    label: values.label || fallbackLabel,
    date_precision: precision,
    calendar_type: "gregorian",
    contact_important_date_type_id: values.contact_important_date_type_id,
    remind_me: canScheduleImportantDateReminder(calendarDate)
      ? values.remind_me ?? false
      : false,
  };

  if (precision === "year") {
    data.year = calendarDate.year ?? undefined;
    return data;
  }
  if (precision === "month") {
    data.year = calendarDate.year ?? undefined;
    data.month = calendarDate.month ?? undefined;
    return data;
  }
  return { ...data, ...buildCalendarDateFields(calendarDate) };
}

// Reminders and important dates use the same date fields. A yearless lunar
// month (including a leap month) needs its original values for scheduling.
// Only the server can choose a safe Gregorian storage projection for it.
export function buildCalendarDateFields({
  calendarType,
  datePrecision,
  day,
  month,
  year,
}: CalendarDatePickerValue) {
  if (month == null || day == null) return {};
  const original =
    calendarType === "gregorian"
      ? {}
      : {
          original_month: month,
          original_day: day,
        };
  if (datePrecision === "month_day") {
    return { calendar_type: calendarType, month, day, ...original };
  }
  if (year == null) return {};

  return {
    calendar_type: calendarType,
    ...getCalendarSystem(calendarType).toGregorian({ day, month, year }),
    ...original,
    ...(calendarType === "gregorian" ? {} : { original_year: year }),
  };
}
