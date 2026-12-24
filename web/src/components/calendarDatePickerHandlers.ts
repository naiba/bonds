import { getCalendarSystem, tryConvertCalendarDate } from "@/utils/calendar";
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
  readonly displayMonth?: number | null;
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
  displayMonth,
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
      selectedMonth,
      selectedDay,
      onChange,
    });
  }

  // Only an explicit year selection can replace a missing leap month.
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

      const converted = tryConvertCalendarDate(calendarType, valueToApply, {
        day: selectedDay,
        month: selectedMonth,
        year: selectedYear,
      });
      if (!converted) return;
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

      if (valueToApply !== "full" && calendarType !== "gregorian") {
        // Without a source year no Gregorian month or year is known.
        // Leave both target fields open for explicit selection in either order.
        if (displayYear == null) {
          emit("gregorian", null, null, null, valueToApply);
          return;
        }
        const gregorianDate = tryConvertCalendarDate(calendarType, "gregorian", {
          day: selectedDay,
          month: selectedMonth,
          year: displayYear,
        });
        if (!gregorianDate) return;
        emit(
          "gregorian",
          gregorianDate.year,
          gregorianDate.month,
          gregorianDate.day,
          valueToApply,
        );
        return;
      }

      const year =
        datePrecision === "month_day" && valueToApply !== "full"
          ? selectedYear
          : displayYear;
      // Switching between unfinished Gregorian year and month drafts
      // must not turn the current month into a user selection.
      const month =
        valueToApply === "month" && displayYear == null && displayMonth === null
          ? null
          : selectedMonth;
      emit(calendarType, year, month, selectedDay, valueToApply);
    },

    handleYearChange(nextYear: number) {
      if (nextYear === noYearValue) {
        emit(calendarType, null, selectedMonth, selectedDay, "month_day");
        return;
      }

      emit(
        calendarType,
        nextYear,
        datePrecision === "month" && displayMonth === null
          ? null
          : monthInYear(nextYear),
        selectedDay,
        datePrecision === "month_day" ? "full" : datePrecision,
      );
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
