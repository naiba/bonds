import { describe, expect, it } from "vitest";
import type { ImportantDate } from "@/api";
import { buildImportantDatePickerValue } from "@/pages/contact/modules/importantDatesModuleHelpers";
import { buildImportantDateRequest } from "@/utils/importantDatePrecision";

describe("editing a yearless lunar important date", () => {
  // What the server returns for "lunar 8th month, 15th day, no year": month/day
  // hold a Gregorian storage projection, original_* hold what the user chose.
  const yearlessLunarDate: ImportantDate = {
    id: 7,
    label: "Mid-Autumn birthday",
    date_precision: "month_day",
    calendar_type: "lunar",
    day: 6,
    month: 10,
    original_day: 15,
    original_month: 8,
  };

  it("opens the edit form on the lunar month and day the user entered", () => {
    expect(buildImportantDatePickerValue(yearlessLunarDate)).toEqual({
      calendarType: "lunar",
      day: 15,
      month: 8,
      year: null,
      datePrecision: "month_day",
    });
  });

  it("stays a lunar date when saved again without changes", () => {
    const request = buildImportantDateRequest(
      {
        label: "Mid-Autumn birthday",
        calendarDate: buildImportantDatePickerValue(yearlessLunarDate),
      },
      "Mid-Autumn birthday",
    );

    expect(request.calendar_type).toBe("lunar");
    expect(request.original_month).toBe(8);
    expect(request.original_day).toBe(15);
    expect(request.date_precision).toBe("month_day");
  });

  it("keeps yearless Gregorian dates Gregorian", () => {
    expect(
      buildImportantDatePickerValue({
        id: 8,
        date_precision: "month_day",
        calendar_type: "gregorian",
        day: 6,
        month: 10,
      }),
    ).toEqual({
      calendarType: "gregorian",
      day: 6,
      month: 10,
      year: null,
      datePrecision: "month_day",
    });
  });
});

it("edits the legacy lunar reference year as an unknown year only when original_year is missing", () => {
  const legacy: ImportantDate = {
    calendar_type: "lunar",
    date_precision: "full",
    year: 2000,
    month: 9,
    day: 12,
    original_month: 8,
    original_day: 15,
  };
  const calendarDate = buildImportantDatePickerValue(legacy);
  expect(calendarDate).toEqual({
    calendarType: "lunar",
    datePrecision: "month_day",
    year: null,
    month: 8,
    day: 15,
  });
  const saved = buildImportantDateRequest({ label: "Birthday", calendarDate }, "");
  expect(saved).toMatchObject({
    calendar_type: "lunar",
    date_precision: "month_day",
    original_month: 8,
    original_day: 15,
  });
  expect(saved.year).toBeUndefined();
  expect(saved.original_year).toBeUndefined();
  expect(buildImportantDatePickerValue({ ...legacy, original_year: 2000 })).toMatchObject({
    calendarType: "lunar",
    datePrecision: "full",
    year: 2000,
  });
});

describe("lunar dates occurring twice in the reference year", () => {
  it.each([
    { month: 1, day: 2, original_year: undefined, year: null },
    { month: 12, day: 21, original_year: undefined, year: 2000 },
    { month: 1, day: 2, original_year: 1999, year: 1999 },
  ])("edits the source year for %o", ({ month, day, original_year, year }) => {
    const calendarDate = buildImportantDatePickerValue({
      calendar_type: "lunar",
      date_precision: "full",
      year: 2000,
      month,
      day,
      original_year,
      original_month: 11,
      original_day: 26,
    });
    expect(calendarDate).toEqual({
      calendarType: "lunar",
      datePrecision: year == null ? "month_day" : "full",
      year,
      month: 11,
      day: 26,
    });
    const saved = buildImportantDateRequest({ label: "Festival", calendarDate }, "");
    expect(saved.year).toBe(year == null ? undefined : 2000);
    expect(saved.original_year).toBe(year ?? undefined);
    expect(saved).toMatchObject({ original_month: 11, original_day: 26 });
    if (year != null) expect(saved).toMatchObject({ month, day });
  });
});

it("keeps original lunar fields when the stored Gregorian day cannot supply a lunar year", () => {
  expect(
    buildImportantDatePickerValue({
      calendar_type: "lunar",
      date_precision: "full",
      year: 1582,
      month: 10,
      day: 10,
      original_month: 9,
      original_day: 14,
    }),
  ).toEqual({
    calendarType: "lunar",
    datePrecision: "full",
    year: null,
    month: 9,
    day: 14,
  });
});
