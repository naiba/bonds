import { getCalendarSystem } from "@/utils/calendar";
import type { CalendarType } from "@/utils/calendar";
import { emitCalendarDatePickerValue } from "./calendarDatePickerEmit";
import {
  isCalendarType,
  isImportantDatePrecision,
} from "./calendarDatePickerValue";
import type {
  CalendarDatePickerValue,
  ImportantDatePrecision,
} from "./calendarDatePickerValue";

type CalendarDatePickerHandlersArgs = {
  readonly calendarType: CalendarType;
  readonly datePrecision: ImportantDatePrecision;
  readonly displayYear: number | null;
  readonly selectedYear: number;
  readonly selectedMonth: number;
  readonly selectedDay: number;
  readonly noYearValue: number;
  readonly onChange?: (value: CalendarDatePickerValue | null) => void;
};

export function createCalendarDatePickerHandlers({
  calendarType,
  datePrecision,
  displayYear,
  selectedYear,
  selectedMonth,
  selectedDay,
  noYearValue,
  onChange,
}: CalendarDatePickerHandlersArgs) {
  function emit(
    nextCalendarType: CalendarType,
    nextYear: number | null,
    nextMonth: number | null,
    nextDay: number | null,
    precision: ImportantDatePrecision = datePrecision,
  ) {
    emitCalendarDatePickerValue({
      nextCalendarType,
      nextYear,
      nextMonth,
      nextDay,
      precision,
      selectedYear,
      selectedMonth,
      selectedDay,
      onChange,
    });
  }

  // As in the server's lunar recurrence rules, use the regular month if
  // the year being added or changed to has no corresponding leap month.
  function monthInYear(year: number): number {
    if (selectedMonth >= 0) return selectedMonth;
    const months = getCalendarSystem(calendarType).getMonths(year);
    return months.some((option) => option.value === selectedMonth)
      ? selectedMonth
      : -selectedMonth;
  }

  return {
    handleTypeChange(valueToApply: string | number) {
      if (!isCalendarType(valueToApply) || datePrecision !== "full") {
        return;
      }

      const nextSystem = getCalendarSystem(valueToApply);
      const converted = nextSystem.fromGregorian(
        getCalendarSystem(calendarType).toGregorian({
          day: selectedDay,
          month: selectedMonth,
          year: selectedYear,
        }),
      );
      emit(valueToApply, converted.year, converted.month, converted.day);
    },

    handleGregorianChange(
      nextYear: number,
      nextMonth: number,
      nextDay: number,
    ) {
      emit("gregorian", nextYear, nextMonth, nextDay, "full");
    },

    handlePrecisionChange(valueToApply: string | number) {
      if (!isImportantDatePrecision(valueToApply)) {
        return;
      }

      if (valueToApply === "month_day") {
        // Removing a year must preserve the lunar anchor, just like "Not set".
        emit(calendarType, null, selectedMonth, selectedDay, valueToApply);
        return;
      }

      const month = monthInYear(selectedYear);
      if (valueToApply !== "full" && calendarType !== "gregorian") {
        const system = getCalendarSystem(calendarType);
        const day = Math.min(
          selectedDay,
          system.getDaysInMonth(selectedYear, month),
        );
        const gregorianDate = system.toGregorian({
          day,
          month,
          year: selectedYear,
        });
        emit(
          "gregorian",
          gregorianDate.year,
          gregorianDate.month,
          gregorianDate.day,
          valueToApply,
        );
        return;
      }

      emit(calendarType, displayYear, month, selectedDay, valueToApply);
    },

    handleYearChange(nextYear: number) {
      if (nextYear === noYearValue) {
        emit(calendarType, null, selectedMonth, selectedDay, "month_day");
        return;
      }

      emit(calendarType, nextYear, monthInYear(nextYear), selectedDay);
    },

    handleMonthChange(nextMonth: number) {
      emit(calendarType, displayYear, nextMonth, selectedDay);
    },

    handleDayChange(nextDay: number) {
      emit(calendarType, displayYear, selectedMonth, nextDay);
    },

    handleToday(nextYear: number, nextMonth: number, nextDay: number) {
      emit(calendarType, nextYear, nextMonth, nextDay, "full");
    },

    handleClear() {
      onChange?.(null);
    },
  };
}
