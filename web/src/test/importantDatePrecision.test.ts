import { describe, expect, it } from "vitest";
import { buildImportantDateRequest, inferImportantDatePrecision } from "@/utils/importantDatePrecision";
import type { ImportantDate } from "@/api";
import type { ImportantDateFormValues } from "@/utils/importantDatePrecision";

function buildValues(calendarDate: ImportantDateFormValues["calendarDate"]): ImportantDateFormValues {
  return {
    label: "",
    calendarDate,
    contact_important_date_type_id: 7,
    remind_me: true,
  };
}

describe("important date precision helpers", () => {
  it("builds a full date request with converted gregorian fields", () => {
    const request = buildImportantDateRequest(
      buildValues({ calendarType: "gregorian", day: 15, month: 8, year: 2025, datePrecision: "full" }),
      "Fallback",
    );

    expect(request).toMatchObject({
      label: "Fallback",
      date_precision: "full",
      calendar_type: "gregorian",
      day: 15,
      month: 8,
      year: 2025,
      contact_important_date_type_id: 7,
      remind_me: true,
    });
  });

  it("builds a full lunar date request with original and converted fields", () => {
    const request = buildImportantDateRequest(
      buildValues({
        calendarType: "lunar",
        day: 15,
        month: 1,
        year: 2025,
        datePrecision: "full",
      }),
      "Fallback",
    );

    expect(request).toMatchObject({
      label: "Fallback",
      date_precision: "full",
      calendar_type: "lunar",
      original_day: 15,
      original_month: 1,
      original_year: 2025,
      day: 12,
      month: 2,
      year: 2025,
      remind_me: true,
    });
  });

  it("builds partial requests without faking omitted date fields", () => {
    expect(
      buildImportantDateRequest(
        buildValues({ calendarType: "gregorian", day: null, month: 8, year: 2025, datePrecision: "month" }),
        "Fallback",
      ),
    ).toMatchObject({ date_precision: "month", month: 8, year: 2025 });

    expect(
      buildImportantDateRequest(
        buildValues({ calendarType: "gregorian", day: null, month: null, year: 2025, datePrecision: "year" }),
        "Fallback",
      ),
    ).toMatchObject({ date_precision: "year", year: 2025 });

    expect(
      buildImportantDateRequest(
        buildValues({ calendarType: "gregorian", day: 15, month: 8, year: null, datePrecision: "month_day" }),
        "Fallback",
      ),
    ).toMatchObject({ date_precision: "month_day", day: 15, month: 8 });

    expect(
      buildImportantDateRequest(
        buildValues({ calendarType: "lunar", day: null, month: 8, year: 2025, datePrecision: "month" }),
        "Fallback",
      ),
    ).toMatchObject({ date_precision: "month", calendar_type: "gregorian", month: 8, year: 2025 });
  });

  it("builds a lunar month_day request without inventing a Gregorian reference year", () => {
    const request = buildImportantDateRequest(
      buildValues({
        calendarType: "lunar",
        day: 15,
        month: 1,
        year: null,
        datePrecision: "month_day",
      }),
      "Fallback",
    );

    expect(request).toMatchObject({
      date_precision: "month_day",
      calendar_type: "lunar",
      original_day: 15,
      original_month: 1,
      day: 15,
      month: 1,
      remind_me: true,
    });
    expect(request.original_year).toBeUndefined();
    expect(request.year).toBeUndefined();
  });

  it("preserves a yearless lunar leap month without converting through an incompatible year", () => {
    const request = buildImportantDateRequest(
      buildValues({
        calendarType: "lunar",
        day: 30,
        month: -6,
        year: null,
        datePrecision: "month_day",
      }),
      "Fallback",
    );

    expect(request).toMatchObject({
      date_precision: "month_day",
      calendar_type: "lunar",
      original_day: 30,
      original_month: -6,
      day: 30,
      month: -6,
    });
    expect(request.year).toBeUndefined();
  });

  it("keeps gregorian month_day requests unconverted", () => {
    const request = buildImportantDateRequest(
      buildValues({
        calendarType: "gregorian",
        day: 15,
        month: 8,
        year: null,
        datePrecision: "month_day",
      }),
      "Fallback",
    );

    expect(request).toMatchObject({
      date_precision: "month_day",
      calendar_type: "gregorian",
      day: 15,
      month: 8,
    });
    expect(request.original_day).toBeUndefined();
    expect(request.original_month).toBeUndefined();
    expect(request.year).toBeUndefined();
  });

  it("forces remind_me false when precision cannot schedule reminders", () => {
    const request = buildImportantDateRequest(
      buildValues({ calendarType: "gregorian", day: null, month: null, year: 2025, datePrecision: "year" }),
      "Fallback",
    );

    expect(request.remind_me).toBe(false);
  });

  it("infers backend precision when older responses omit date_precision", () => {
    expect(inferImportantDatePrecision({ day: 15, month: 8, year: 2025 } as ImportantDate)).toBe("full");
    expect(inferImportantDatePrecision({ day: undefined, month: 8, year: 2025 } as ImportantDate)).toBe("month");
    expect(inferImportantDatePrecision({ day: undefined, month: undefined, year: 2025 } as ImportantDate)).toBe("year");
    expect(inferImportantDatePrecision({ day: 15, month: 8, year: undefined } as ImportantDate)).toBe("month_day");
  });
});

it("only clamps a valid lunar thirtieth in a short leap month", () => {
  const lunar = {
    calendarType: "lunar" as const,
    year: 2025,
    month: -6,
    day: 30,
  };
  expect(buildImportantDateRequest(buildValues(lunar), "")).toMatchObject({
    year: 2025,
    month: 8,
    day: 22,
    original_month: -6,
    original_day: 30,
  });
  expect(() =>
    buildImportantDateRequest(buildValues({ ...lunar, day: 31 }), ""),
  ).toThrow();
});

it.each([
  [0, 1],
  [-13, 1],
  [13, 1],
  [11, 0],
  [11, 31],
])("rejects yearless lunar month %i day %i before saving", (month, day) => {
  const values = buildValues({
    calendarType: "lunar",
    year: null,
    datePrecision: "month_day",
    month,
    day,
  });
  expect(() => buildImportantDateRequest(values, "")).toThrow(RangeError);
});
