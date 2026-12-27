import type {
  CreateContactRequest,
  Contact,
  UpdateContactRequest,
} from "@/api";
import type { CalendarDatePickerValue } from "@/components/CalendarDatePicker";
import dayjs from "dayjs";
import { viewerTime, type DateFormatVariants } from "@/utils/dateFormat";
import {
  calendarDateFromParts,
  formatCalendarDay,
  validCalendarYear,
} from "@/utils/dateOnlyInput";

type ContactFirstMetPrecision = "full" | "month" | "year";

export type ContactFirstMetFormValue = CalendarDatePickerValue;

type ContactRequestWithFirstMet = CreateContactRequest | UpdateContactRequest;

type FirstMetFields = Pick<
  Contact,
  | "first_met_at"
  | "first_met_is_instant"
  | "first_met_date_precision"
  | "first_met_year"
  | "first_met_month"
  | "first_met_day"
>;

function inferContactFirstMetPrecision(
  contact: FirstMetFields,
): ContactFirstMetPrecision | null {
  if (
    contact.first_met_date_precision === "full" ||
    contact.first_met_date_precision === "month" ||
    contact.first_met_date_precision === "year"
  ) {
    return contact.first_met_date_precision;
  }
  if (contact.first_met_at) {
    return "full";
  }
  if (contact.first_met_year != null && contact.first_met_month != null) {
    return "month";
  }
  if (contact.first_met_year != null) {
    return "year";
  }
  return null;
}

export function buildContactFirstMetRequest(
  calendarDate: ContactFirstMetFormValue | undefined,
): Pick<
  ContactRequestWithFirstMet,
  | "first_met_at"
  | "first_met_date_precision"
  | "first_met_year"
  | "first_met_month"
  | "first_met_day"
> {
  if (!calendarDate) {
    return {};
  }

  const precision = calendarDate.datePrecision ?? "full";
  if (precision === "year") {
    return {
      first_met_date_precision: "year",
      first_met_year: calendarDate.year ?? undefined,
    };
  }
  if (precision === "month") {
    return {
      first_met_date_precision: "month",
      first_met_year: calendarDate.year ?? undefined,
      first_met_month: calendarDate.month ?? undefined,
    };
  }

  if (
    calendarDate.year == null ||
    calendarDate.month == null ||
    calendarDate.day == null
  ) {
    return {};
  }

  const fullDate = `${String(calendarDate.year).padStart(4, "0")}-${String(calendarDate.month).padStart(2, "0")}-${String(calendarDate.day).padStart(2, "0")}T00:00:00Z`;
  return {
    first_met_at: fullDate,
  };
}

export function contactFirstMetToCalendarDate(
  contact: FirstMetFields,
  zone?: string,
): ContactFirstMetFormValue | undefined {
  const precision = inferContactFirstMetPrecision(contact);
  if (!precision) {
    return undefined;
  }

  if (precision === "year") {
    return {
      calendarType: "gregorian",
      year: contact.first_met_year ?? null,
      month: null,
      day: null,
      datePrecision: "year",
    };
  }

  if (precision === "month") {
    return {
      calendarType: "gregorian",
      year: contact.first_met_year ?? null,
      month: contact.first_met_month ?? null,
      day: null,
      datePrecision: "month",
    };
  }

  const timestamp = contact.first_met_at;
  if (!timestamp) {
    return undefined;
  }
  const instant = firstMeetingInstant(
    timestamp,
    contact.first_met_is_instant,
    zone,
  );
  if (instant) {
    return {
      calendarType: "gregorian",
      year: instant.year(),
      month: instant.month() + 1,
      day: instant.date(),
      datePrecision: "full",
    };
  }
  const match = /^(\d{4})-(\d{2})-(\d{2})/.exec(timestamp);
  if (!match) {
    return undefined;
  }

  return {
    calendarType: "gregorian",
    year: Number(match[1]),
    month: Number(match[2]),
    day: Number(match[3]),
    datePrecision: "full",
  };
}

function firstMeetingInstant(
  timestamp: string,
  isInstant?: boolean,
  zone?: string,
) {
  // Only historical values rely on the UTC midnight convention.
  if (
    !timestamp.includes("T") ||
    isInstant === false ||
    (isInstant == null && /T00:00:00(?:\.0+)?(?:Z|[+-]00:00)$/.test(timestamp))
  ) {
    return undefined;
  }
  const instant = dayjs(timestamp);
  return instant.isValid() ? viewerTime(instant, zone) : undefined;
}

export function formatContactFirstMetDisplay(
  contact: FirstMetFields,
  formats: DateFormatVariants,
): string {
  // Use the editor's calendar fields. Parsing a local midnight can skip a day.
  if (
    contact.first_met_at &&
    inferContactFirstMetPrecision(contact) === "full"
  ) {
    const instant = firstMeetingInstant(
      contact.first_met_at,
      contact.first_met_is_instant,
      formats.tz,
    );
    if (instant) return instant.format(formats.full);
  }
  const value = contactFirstMetToCalendarDate(contact, formats.tz);
  if (value?.year == null || !validCalendarYear(value.year)) return "";
  if (value.datePrecision === "year") return String(value.year);
  if (value.month == null) return "";
  if (value.datePrecision === "month") {
    const first = calendarDateFromParts(value.year, value.month, 1);
    return first?.format(formats.monthYear) ?? "";
  }
  if (value.day != null) {
    return formatCalendarDay(value.year, value.month, value.day, formats);
  }

  return "";
}

export function hasContactFirstMetValue(contact: FirstMetFields): boolean {
  return inferContactFirstMetPrecision(contact) !== null;
}
