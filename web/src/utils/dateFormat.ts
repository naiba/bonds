import { useSyncExternalStore } from "react";
import dayjs from "dayjs";
import utc from "dayjs/plugin/utc";
import type { Dayjs } from "dayjs";
import { useQuery } from "@tanstack/react-query";
import { api } from "@/api";

dayjs.extend(utc);

type DateInput = string | number | Date | Dayjs | null | undefined;

const DEFAULT_DATE_FORMAT = "MMM D, YYYY";
const DEFAULT_TIMEZONE = "UTC";

/**
 * Derive variant format strings from the user's base date format preference.
 *
 * User stores a "full date" format like "YYYY-MM-DD" or "MMM D, YYYY".
 * Many UI locations need shorter variants (month+year, short date, date+time).
 * This mapping keeps all variants consistent with the user's choice.
 *
 * Variant table:
 * | User preference | full          | monthYear | short  | dateTime              |
 * |-----------------|---------------|-----------|--------|-----------------------|
 * | YYYY-MM-DD      | YYYY-MM-DD    | YYYY-MM   | MM-DD  | YYYY-MM-DD HH:mm     |
 * | MM/DD/YYYY      | MM/DD/YYYY    | MM/YYYY   | MM/DD  | MM/DD/YYYY HH:mm     |
 * | DD/MM/YYYY      | DD/MM/YYYY    | MM/YYYY   | DD/MM  | DD/MM/YYYY HH:mm     |
 * | MMM D, YYYY     | MMM D, YYYY   | MMM YYYY  | MMM D  | MMM D, YYYY HH:mm    |
 * | MMM DD, YYYY    | MMM DD, YYYY  | MMM YYYY  | MMM DD | MMM DD, YYYY HH:mm   |
 */
export interface DateFormatVariants {
  /** Full date, e.g. "2026-03-12" or "Mar 12, 2026" */
  full: string;
  /** Month + year only, e.g. "2026-03" or "Mar 2026" */
  monthYear: string;
  /** Short date (no year), e.g. "03-12" or "Mar 12" */
  short: string;
  /** Full date + time, e.g. "2026-03-12 14:30" or "Mar 12, 2026 14:30" */
  dateTime: string;
  /** Full date + time with seconds, e.g. "2026-03-12 14:30:00" */
  dateTimeFull: string;
  /**
   * IANA timezone the user has saved in Preferences (e.g. "Asia/Tokyo").
   * The format helpers below pin date arithmetic to this zone — without it
   * timestamps render in the browser's tz, so a UTC server log of "09:00Z"
   * appears as "18:00" to someone in Tokyo. Optional for standalone callers;
   * missing or invalid values use the same UTC fallback as the backend.
   */
  tz?: string;
}

function buildVariants(fmt: string, tz?: string): DateFormatVariants {
  switch (fmt) {
    case "YYYY-MM-DD":
      return {
        full: "YYYY-MM-DD",
        monthYear: "YYYY-MM",
        short: "MM-DD",
        dateTime: "YYYY-MM-DD HH:mm",
        dateTimeFull: "YYYY-MM-DD HH:mm:ss",
        tz,
      };
    case "MM/DD/YYYY":
      return {
        full: "MM/DD/YYYY",
        monthYear: "MM/YYYY",
        short: "MM/DD",
        dateTime: "MM/DD/YYYY HH:mm",
        dateTimeFull: "MM/DD/YYYY HH:mm:ss",
        tz,
      };
    case "DD/MM/YYYY":
      return {
        full: "DD/MM/YYYY",
        monthYear: "MM/YYYY",
        short: "DD/MM",
        dateTime: "DD/MM/YYYY HH:mm",
        dateTimeFull: "DD/MM/YYYY HH:mm:ss",
        tz,
      };
    // "MMM D, YYYY" and legacy "MMM DD, YYYY" both map to the same variants
    default:
      return {
        full: "MMM D, YYYY",
        monthYear: "MMM YYYY",
        short: "MMM D",
        dateTime: "MMM D, YYYY HH:mm",
        dateTimeFull: "MMM D, YYYY HH:mm:ss",
        tz,
      };
  }
}

/**
 * Hook that returns the user's date format preference and pre-built variants.
 * Shares the same query cache as Preferences page (queryKey: ["settings", "preferences"]).
 */
export function useDateFormat(): DateFormatVariants & {
  isPending: boolean;
  isLoadingError: boolean;
} {
  const { data, isPending, isLoadingError } = useQuery({
    queryKey: ["settings", "preferences"],
    queryFn: async () => {
      const res = await api.preferences.preferencesList();
      return res.data!;
    },
    staleTime: 5 * 60 * 1000,
    gcTime: 30 * 60 * 1000,
  });

  // Rendering can use the defaults immediately. Wait for the first result
  // before capturing a date in a form or requesting a calendar month.
  return {
    ...buildVariants(
      data?.date_format || DEFAULT_DATE_FORMAT,
      data?.timezone || DEFAULT_TIMEZONE,
    ),
    isPending,
    isLoadingError,
  };
}

// Lists usually format many instants for one viewer. Keep just that formatter.
let viewerClock: { zone: string; format: Intl.DateTimeFormat } | undefined;

export function viewerTime(instant: Dayjs, zone = DEFAULT_TIMEZONE): Dayjs {
  if (!instant.isValid() || !zone || zone === DEFAULT_TIMEZONE)
    return instant.utc();
  if (viewerClock?.zone !== zone) {
    try {
      const format = new Intl.DateTimeFormat("en-US", {
        timeZone: zone,
        calendar: "gregory",
        numberingSystem: "latn",
        hourCycle: "h23",
        era: "short",
        year: "numeric",
        month: "numeric",
        day: "numeric",
        hour: "numeric",
        minute: "numeric",
        second: "numeric",
      });
      viewerClock = { zone, format };
    } catch {
      // Legacy preferences may contain an unsupported zone.
      return instant.utc();
    }
  }

  // A viewer's hour can fall in a gap on the browser's clock. Never parse
  // those fields in local time. Use UTC solely to format the wall clock,
  // with setUTCFullYear to preserve years below 100.
  const wall = instant.toDate();
  const fields = Object.fromEntries(
    viewerClock.format
      .formatToParts(wall)
      .map(({ type, value }) => [type, value]),
  );
  // Intl numbers years within each era. In Date, 1 BC is year zero.
  const year = Number(fields.year);
  wall.setUTCFullYear(
    fields.era === "BC" ? 1 - year : year,
    Number(fields.month) - 1,
    Number(fields.day),
  );
  wall.setUTCHours(
    Number(fields.hour),
    Number(fields.minute),
    Number(fields.second),
  );
  return dayjs.utc(wall).locale(instant.locale());
}

// Only the reference day for age changes with the viewer's zone. The
// birthday itself stays a calendar date, including in zones west of UTC.
export function viewerToday(variants: Pick<DateFormatVariants, "tz">): Dayjs {
  return viewerTime(dayjs(), variants.tz);
}

// A form may stay open past midnight. Recheck at minute boundaries (including
// offset changes) and on focus, but only re-render when the calendar day changes.
function subscribeToClock(check: () => void) {
  let timer: number;
  function schedule() {
    timer = window.setTimeout(
      () => {
        check();
        schedule();
      },
      60_000 - (Date.now() % 60_000),
    );
  }
  schedule();
  window.addEventListener("focus", check);
  return () => {
    window.clearTimeout(timer);
    window.removeEventListener("focus", check);
  };
}

export function useViewerToday(tz?: string): Dayjs {
  const day = useSyncExternalStore(subscribeToClock, () =>
    viewerToday({ tz }).startOf("day").valueOf(),
  );
  return dayjs.utc(day);
}

/**
 * Format a value that is a pure calendar date — stored as its date at UTC
 * midnight, with no instant attached. Converting one into the reader's
 * timezone would move everyone west of UTC to the previous day, so unlike
 * formatDate this applies the reader's format but never their timezone.
 */
export function formatCalendarDate(
  date: DateInput,
  variants: DateFormatVariants,
): string {
  if (!date) return "";
  return dayjs(date).utc().format(variants.full);
}

/** Format a date using the full date format (e.g. "Mar 12, 2026" or "2026-03-12"). */
export function formatDate(
  date: DateInput,
  variants: DateFormatVariants,
): string {
  if (!date) return "";
  return viewerTime(dayjs(date), variants.tz).format(variants.full);
}

/** Format a date with time (e.g. "Mar 12, 2026 14:30" or "2026-03-12 14:30"). */
export function formatDateTime(
  date: DateInput,
  variants: DateFormatVariants,
): string {
  if (!date) return "";
  return viewerTime(dayjs(date), variants.tz).format(variants.dateTime);
}

/** Format a date with full time including seconds. */
export function formatDateTimeFull(
  date: DateInput,
  variants: DateFormatVariants,
): string {
  if (!date) return "";
  return viewerTime(dayjs(date), variants.tz).format(variants.dateTimeFull);
}

/** Format month + year only (e.g. "Mar 2026" or "2026-03"). */
export function formatMonthYear(
  date: DateInput,
  variants: DateFormatVariants,
): string {
  if (!date) return "";
  return viewerTime(dayjs(date), variants.tz).format(variants.monthYear);
}

/** Format short date without year (e.g. "Mar 12" or "03-12"). Used for task due dates etc. */
export function formatShortDate(
  date: DateInput,
  variants: DateFormatVariants,
): string {
  if (!date) return "";
  return viewerTime(dayjs(date), variants.tz).format(variants.short);
}
