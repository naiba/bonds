import { getCalendarSystem, tryConvertCalendarDate } from "@/utils/calendar";
import type { CalendarType } from "@/utils/calendar";
import type { ImportantDatePrecision } from "./calendarDatePickerValue";

type CalendarDatePickerPreviewArgs = {
  readonly calendarType: CalendarType;
  readonly datePrecision: ImportantDatePrecision;
  readonly selectedDay: number;
  readonly selectedMonth: number;
  readonly selectedYear: number;
  readonly gregorianLabel: string;
  readonly lunarLabel: string;
};

export function formatCalendarDatePickerPreview({
  calendarType,
  datePrecision,
  selectedDay,
  selectedMonth,
  selectedYear,
  gregorianLabel,
  lunarLabel,
}: CalendarDatePickerPreviewArgs): string {
  if (datePrecision !== "full") {
    return "";
  }

  const target = calendarType === "gregorian" ? "lunar" : "gregorian";
  const converted = tryConvertCalendarDate(calendarType, target, {
    day: selectedDay,
    month: selectedMonth,
    year: selectedYear,
  });
  if (!converted) return "";

  const label = target === "lunar" ? lunarLabel : gregorianLabel;
  return `${label}: ${getCalendarSystem(target).formatDate(converted)}`;
}
