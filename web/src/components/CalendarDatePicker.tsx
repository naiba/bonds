import { DatePicker, Segmented, Typography } from "antd";
import { useTranslation } from "react-i18next";
import dayjs from "dayjs";
import type { Dayjs } from "dayjs";
import type { CalendarDate, CalendarType } from "@/utils/calendar";
import {
  getCalendarSystem,
  supportedCalendarTypes,
  tryConvertCalendarDate,
} from "@/utils/calendar";
import CalendarDatePickerControls from "./CalendarDatePickerControls";
import { createCalendarDatePickerHandlers } from "./calendarDatePickerHandlers";
import { formatCalendarDatePickerPreview } from "./calendarDatePickerPreview";
import { inferPrecisionFromValue } from "./calendarDatePickerValue";
import type {
  CalendarDatePickerValue,
  ImportantDatePrecision,
} from "./calendarDatePickerValue";

export type {
  CalendarDatePickerValue,
  ImportantDatePrecision,
} from "./calendarDatePickerValue";

const { Text } = Typography;

const NO_YEAR_VALUE = -1;
interface CalendarDatePickerProps {
  value?: CalendarDatePickerValue | null;
  onChange?: (value: CalendarDatePickerValue | null) => void;
  enableAlternativeCalendar?: boolean;
  enableNoYear?: boolean;
  enableDatePrecision?: boolean;
  allowedDatePrecisions?: readonly ImportantDatePrecision[];
  allowClear?: boolean;
  showToday?: boolean;
  /** Reference calendar day for precision controls, including the Today action. */
  today?: Dayjs;
  maxDate?: Dayjs;
}

function buildDayOptions(
  totalDays: number,
): Array<{ value: number; label: string }> {
  const options = [];
  for (let day = 1; day <= totalDays; day += 1) {
    options.push({ value: day, label: String(day) });
  }
  return options;
}

function buildGregorianMonthOptions(): Array<{ value: number; label: string }> {
  const options = [];
  for (let month = 1; month <= 12; month += 1) {
    options.push({
      value: month,
      label: dayjs()
        .month(month - 1)
        .format("MMMM"),
    });
  }
  return options;
}

function optionsThroughValue(
  options: Array<{ value: number; label: string }>,
  maximumValue: number,
) {
  const maximumIndex = options.findIndex(
    (option) => option.value === maximumValue,
  );
  return maximumIndex < 0 ? options : options.slice(0, maximumIndex + 1);
}

function calendarMaximum(maxDate: Dayjs | undefined, type: CalendarType) {
  if (!maxDate) return null;
  const date = {
    year: maxDate.year(),
    month: maxDate.month() + 1,
    day: maxDate.date(),
  };
  return type === "gregorian"
    ? date
    : (tryConvertCalendarDate("gregorian", type, date) ?? null);
}

function exceedsMaximum(
  value: CalendarDatePickerValue | null,
  maximum: CalendarDate | null,
): boolean {
  if (
    value == null ||
    maximum == null ||
    value.year == null ||
    value.datePrecision === "month_day"
  ) {
    return false;
  }
  const { year: maximumYear, month: maximumMonth, day: maximumDay } = maximum;
  let afterMaximum = value.year > maximumYear;
  if (!afterMaximum && value.year === maximumYear && value.month != null) {
    const months = getCalendarSystem(value.calendarType).getMonths(value.year);
    const valueMonthIndex = months.findIndex(
      (month) => month.value === value.month,
    );
    const maximumMonthIndex = months.findIndex(
      (month) => month.value === maximumMonth,
    );
    afterMaximum = valueMonthIndex > maximumMonthIndex;
    if (
      !afterMaximum &&
      valueMonthIndex === maximumMonthIndex &&
      value.day != null
    ) {
      afterMaximum = value.day > maximumDay;
    }
  }
  return afterMaximum;
}

function clampValueToMaximum(
  value: CalendarDatePickerValue | null,
  maximum: CalendarDate | null,
): CalendarDatePickerValue | null {
  if (!value || !maximum || !exceedsMaximum(value, maximum)) return value;
  const { year: maximumYear, month: maximumMonth, day: maximumDay } = maximum;
  if (value.datePrecision === "year") {
    return { ...value, year: maximumYear, month: null, day: null };
  }
  if (value.datePrecision === "month") {
    return { ...value, year: maximumYear, month: maximumMonth, day: null };
  }
  return {
    ...value,
    year: maximumYear,
    month: maximumMonth,
    day: maximumDay,
    datePrecision: "full",
  };
}

export default function CalendarDatePicker({
  value,
  onChange,
  enableAlternativeCalendar = false,
  enableNoYear = false,
  enableDatePrecision = false,
  allowedDatePrecisions = ["full", "month", "year", "month_day"],
  allowClear,
  showToday = false,
  today: now = dayjs(),
  maxDate,
}: CalendarDatePickerProps) {
  const { t } = useTranslation();
  const effectiveDefaultDate = maxDate?.isBefore(now, "day") ? maxDate : now;

  const calendarType = value?.calendarType ?? "gregorian";
  const inferredPrecision = inferPrecisionFromValue(value ?? undefined);
  const datePrecision = allowedDatePrecisions.includes(inferredPrecision)
    ? inferredPrecision
    : (allowedDatePrecisions[0] ?? "full");
  const usesPrecisionLayout = enableDatePrecision;
  const selectedYear = value?.year ?? effectiveDefaultDate.year();
  const selectedMonth = value?.month ?? effectiveDefaultDate.month() + 1;
  const selectedDay = value?.day ?? effectiveDefaultDate.date();
  const awaitingYear = datePrecision !== "month_day" && value?.year === null;
  const displayYear =
    datePrecision === "month_day" || awaitingYear ? null : selectedYear;
  const controlYear =
    value == null
      ? undefined
      : datePrecision === "month_day"
        ? null
        : (value.year ?? undefined);
  const controlMonth = value?.month ?? undefined;
  const controlDay = value?.day ?? undefined;
  const hasCompleteSelection =
    value?.day != null && value.month != null && value.year != null;

  const calendarSystem = getCalendarSystem(calendarType);
  const maximumCalendarDate = calendarMaximum(maxDate, calendarType);
  // Unknown years must not inherit this year's leap months or day limits.
  const allSelectableMonths =
    calendarType === "gregorian"
      ? buildGregorianMonthOptions()
      : calendarSystem.getMonths(displayYear);
  // A saved leap month may have been projected to a regular month. Keep
  // its name visible without offering other leap months absent this year.
  if (
    selectedMonth < 0 &&
    !allSelectableMonths.some((m) => m.value === selectedMonth)
  ) {
    const saved = calendarSystem
      .getMonths(null)
      .find((m) => m.value === selectedMonth);
    if (saved) allSelectableMonths.push(saved);
  }
  const selectableMonths =
    maximumCalendarDate?.year === displayYear
      ? optionsThroughValue(allSelectableMonths, maximumCalendarDate.month)
      : allSelectableMonths;
  const allSelectableDays = buildDayOptions(
    calendarSystem.getDaysInMonth(displayYear, selectedMonth),
  );
  const selectableDays =
    maximumCalendarDate?.year === displayYear &&
    maximumCalendarDate.month === selectedMonth
      ? optionsThroughValue(allSelectableDays, maximumCalendarDate.day)
      : allSelectableDays;
  const [minYear, maxYear] = calendarSystem.getYearRange();

  const yearOptions = (() => {
    const options: Array<{ value: number; label: string }> = [];
    if (enableNoYear) {
      options.push({ value: NO_YEAR_VALUE, label: t("calendar.no_year") });
    }
    const lastYear = Math.min(maxYear, maximumCalendarDate?.year ?? maxYear);
    for (let year = minYear; year <= lastYear; year += 1) {
      options.push({ value: year, label: String(year) });
    }
    return options;
  })();

  const constrainedOnChange = (nextValue: CalendarDatePickerValue | null) => {
    // An annual lunar occurrence is not a source date. Even a regular
    // month can cross into another Gregorian year when converted.
    if (
      calendarType === "gregorian" &&
      datePrecision === "month_day" &&
      nextValue?.datePrecision === "full" &&
      nextValue.year == null
    ) {
      const candidate = { ...nextValue, year: selectedYear };
      const hasMonth = calendarSystem
        .getMonths(selectedYear)
        .some(({ value }) => value === selectedMonth);
      if (
        hasMonth &&
        selectedDay <=
          calendarSystem.getDaysInMonth(selectedYear, selectedMonth) &&
        !exceedsMaximum(candidate, maximumCalendarDate)
      ) {
        onChange?.(candidate);
        return;
      }
    }
    // Type and precision changes can emit a different calendar before the
    // controlled value re-renders. Compare both dates in the emitted calendar.
    const maximum =
      nextValue && nextValue.calendarType !== calendarType
        ? calendarMaximum(maxDate, nextValue.calendarType)
        : maximumCalendarDate;
    onChange?.(clampValueToMaximum(nextValue, maximum));
  };

  const handlers = createCalendarDatePickerHandlers({
    calendarType,
    datePrecision,
    displayYear,
    displayMonth: value?.month,
    selectedYear,
    selectedMonth,
    selectedDay,
    noYearValue: NO_YEAR_VALUE,
    onChange: constrainedOnChange,
  });

  const previewText =
    enableAlternativeCalendar && hasCompleteSelection
      ? formatCalendarDatePickerPreview({
          calendarType,
          datePrecision,
          selectedDay,
          selectedMonth,
          selectedYear,
          gregorianLabel: t("calendar.gregorian"),
          lunarLabel: t("calendar.lunar"),
        })
      : "";

  const calendarTypeOptions = supportedCalendarTypes.map((type) => ({
    value: type,
    label: t(getCalendarSystem(type).labelKey),
  }));

  const fieldControls = (
    <CalendarDatePickerControls
      showPrecisionSelector={enableDatePrecision}
      availablePrecisions={allowedDatePrecisions}
      usesPrecisionLayout={usesPrecisionLayout}
      datePrecision={datePrecision}
      displayYear={controlYear}
      selectedMonth={controlMonth}
      selectedDay={controlDay}
      yearOptions={yearOptions}
      monthOptions={selectableMonths}
      dayOptions={selectableDays}
      noYearValue={NO_YEAR_VALUE}
      yearPlaceholder={t("calendar.year")}
      monthPlaceholder={t("calendar.month")}
      dayPlaceholder={t("calendar.day")}
      showToday={showToday}
      todayLabel={t("calendar.today")}
      precisionLabels={{
        full: t("calendar.date_precision.full"),
        month: t("calendar.date_precision.month"),
        year: t("calendar.date_precision.year"),
        monthDay: t("calendar.date_precision.month_day"),
      }}
      onPrecisionChange={handlers.handlePrecisionChange}
      onYearChange={handlers.handleYearChange}
      onMonthChange={handlers.handleMonthChange}
      onDayChange={handlers.handleDayChange}
      onToday={() => {
        const today = calendarSystem.fromGregorian({
          year: now.year(),
          month: now.month() + 1,
          day: now.date(),
        });
        handlers.handleToday(today.year, today.month, today.day);
      }}
    />
  );

  const handleDatePickerChange = (nextDate: Dayjs | null) => {
    if (!nextDate) {
      handlers.handleClear();
      return;
    }
    handlers.handleGregorianChange(
      nextDate.year(),
      nextDate.month() + 1,
      nextDate.date(),
    );
  };

  const pickerValue = hasCompleteSelection
    ? dayjs(
        `${selectedYear}-${String(selectedMonth).padStart(2, "0")}-${String(selectedDay).padStart(2, "0")}`,
      )
    : null;

  if (!enableAlternativeCalendar) {
    if (enableNoYear || enableDatePrecision) {
      return fieldControls;
    }

    return (
      <DatePicker
        value={pickerValue}
        onChange={handleDatePickerChange}
        allowClear={allowClear}
        showNow={showToday}
        maxDate={maxDate}
        style={{ width: "100%" }}
      />
    );
  }

  return (
    <div>
      <Segmented
        options={calendarTypeOptions}
        value={calendarType}
        onChange={handlers.handleTypeChange}
        style={{ marginBottom: 8 }}
        disabled={
          awaitingYear ||
          (usesPrecisionLayout && datePrecision !== "full") ||
          (hasCompleteSelection && !previewText)
        }
        block
      />

      {calendarType === "gregorian" && !enableNoYear && !enableDatePrecision ? (
        <DatePicker
          value={pickerValue}
          onChange={handleDatePickerChange}
          allowClear={allowClear}
          showNow={showToday}
          maxDate={maxDate}
          style={{ width: "100%" }}
        />
      ) : (
        fieldControls
      )}

      {previewText && (
        <Text
          type="secondary"
          style={{ fontSize: 12, marginTop: 4, display: "block" }}
        >
          {previewText}
        </Text>
      )}
    </div>
  );
}
