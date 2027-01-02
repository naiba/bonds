import type { CreateImportantDateRequest, ImportantDate } from "@/api";
import type {
  CalendarDatePickerValue,
  ImportantDatePrecision,
} from "@/components/CalendarDatePicker";
import { getCalendarSystem, validLunarMonthDay } from "@/utils/calendar";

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

// Match firstCalendarOccurrence on the server. The same lunar month/day
// can occur twice in 2000, and only the first was a yearless reference.
function isLunarReferenceDate(
  date: ImportantDate & { original_month: number; original_day: number },
): boolean {
  if (date.year !== 2000) return false;
  // Old converters clamped invalid days. Without a source year, their
  // cached reference year must not become a year in the editor.
  if (!validLunarMonthDay(date.original_month, date.original_day)) return true;
  const lunar = getCalendarSystem("lunar");
  const { year } = lunar.fromGregorian({ year: date.year, month: 1, day: 1 });
  const source = { year, month: date.original_month, day: date.original_day };
  let reference = lunar.toGregorian(source);
  if (reference.year < date.year) {
    reference = lunar.toGregorian({ ...source, year: year + 1 });
  }
  return (
    reference.year === date.year &&
    reference.month === date.month &&
    reference.day === date.day
  );
}

export function inferImportantDatePrecision(
  date: ImportantDate,
): ImportantDatePrecision {
  const lunar = hasLunarMonthDay(date);
  // Older servers stored a reference year and full precision even when
  // the lunar date only supplied a month and day.
  if (
    lunar &&
    date.original_year == null &&
    (date.year == null ||
      date.month == null ||
      date.day == null ||
      isLunarReferenceDate(date))
  )
    return "month_day";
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
  if (date.year != null && date.month != null && date.day != null)
    return "full";
  // A partial conversion must not replace a lunar month and day with just a year.
  if (lunar) return "month_day";
  if (date.year != null && date.month != null) return "month";
  if (date.year != null) return "year";
  return "month_day";
}

export function buildImportantDateRequest(
  values: ImportantDateFormValues,
  fallbackLabel: string,
  original?: ImportantDate | null,
): CreateImportantDateRequest {
  const calendarDate = values.calendarDate;
  const precision = calendarDate.datePrecision ?? "full";
  const data: CreateImportantDateRequest = {
    label: values.label || fallbackLabel,
    date_precision: precision,
    calendar_type: "gregorian",
    contact_important_date_type_id: values.contact_important_date_type_id,
    remind_me: canScheduleImportantDateReminder(calendarDate)
      ? (values.remind_me ?? false)
      : false,
  };

  // A reminder can be deleted in another tab while this form is open.
  // Send only deliberate switch changes. Partial dates always disable it.
  if (
    original &&
    canScheduleImportantDateReminder(calendarDate) &&
    data.remind_me === (original.remind_me ?? false)
  ) {
    data.remind_me = undefined;
  }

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
  // Check before conversion can clamp an impossible source day to month end.
  if (calendarType === "lunar" && !validLunarMonthDay(month, day)) {
    throw new RangeError("Invalid lunar month or day");
  }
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

export type CalendarFields = {
  readonly label: string;
  readonly calendarDate?: CalendarDatePickerValue | null;
  readonly frequency?: string;
  readonly contact_important_date_type_id?: number;
  readonly remind_me?: boolean;
};

// Compare picker values directly. Serializing the old selection could fail
// on a historical invalid lunar day, even when the new day corrects it.
export function calendarChanges(
  original: CalendarFields,
  update: CalendarFields,
) {
  const changes: string[] = [];
  const a = original.calendarDate;
  const b = update.calendarDate;
  if (
    a?.calendarType !== b?.calendarType ||
    (a?.datePrecision ?? "full") !== (b?.datePrecision ?? "full") ||
    a?.year !== b?.year ||
    a?.month !== b?.month ||
    a?.day !== b?.day
  )
    changes.push("date");
  if (original.label !== update.label) changes.push("label");
  if (original.frequency !== update.frequency) changes.push("type");
  if (
    (original.contact_important_date_type_id ?? null) !==
    (update.contact_important_date_type_id ?? null)
  )
    changes.push("contact_important_date_type_id");
  if ((original.remind_me ?? false) !== (update.remind_me ?? false))
    changes.push("remind_me");
  return changes;
}
