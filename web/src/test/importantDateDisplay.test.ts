import dayjs from "dayjs";
import { describe, expect, it, vi } from "vitest";
import {
  computeAgeAtImportantDate,
  computeImportantDateAge,
  formatImportantDateDisplay,
  formatImportantMonthDay,
  formatReminderDate,
} from "@/utils/importantDateDisplay";

const formats = {
  full: "YYYY-MM-DD",
  monthYear: "YYYY-MM",
  short: "MM-DD",
  dateTime: "YYYY-MM-DD HH:mm",
  dateTimeFull: "YYYY-MM-DD HH:mm:ss",
};

describe("lunar date precision", () => {
  it.each([{ year: 2025, month: 7 }, { year: 2025, day: 9 }])(
    "preserves the source year only in full views with projection %o",
    (projection) => {
      const date = {
        ...projection,
        calendar_type: "lunar",
        original_year: 2025,
        original_month: -6,
        original_day: 15,
      };
      expect(formatImportantDateDisplay(date, formats)).toBe("2025年闰六月十五");
      expect(formatReminderDate(date, formats)).toBe("2025年闰六月十五");
      expect(formatImportantMonthDay(date, formats)).toBe("闰六月十五");
    },
  );

  it("distinguishes a known lunar year from the legacy reference year", () => {
    const date = { calendar_type: "lunar", original_month: 8, original_day: 15 };
    const known = { ...date, original_year: 2000 };
    const yearless = { ...date, year: 2000, month: 9, day: 12 };
    for (const display of [formatImportantDateDisplay, formatReminderDate]) {
      expect(display(known, formats)).toBe("2000年八月十五");
      expect(display(yearless, formats)).toBe("八月十五");
    }
    expect(formatImportantMonthDay(known, formats)).toBe("八月十五");
  });

  it.each([{ year: 2026, month: 9 }, { year: 2026, day: 25 }])(
    "keeps a yearless lunar day with incomplete projection %o",
    (projection) => {
      const date = {
        ...projection,
        calendar_type: "lunar",
        original_month: 8,
        original_day: 15,
      };
      expect(formatReminderDate(date, formats)).toBe("八月十五");
      expect(formatImportantDateDisplay(date, formats)).toBe("八月十五");
    },
  );

  it("does not display a reminder without a source or projected day", () => {
    expect(formatReminderDate({ year: 2026, month: 9 }, formats)).toBe("");
  });
});

describe("birthday boundaries", () => {
  it("does not use the legacy lunar reference year to calculate age", () => {
    expect(
      computeAgeAtImportantDate(
        { year: 1990, month: 1, day: 1 },
        {
          calendar_type: "lunar",
          date_precision: "full",
          year: 2000,
          month: 9,
          day: 12,
          original_month: 8,
          original_day: 15,
        },
      ),
    ).toBeNull();
  });

  it("keeps the original lunar month and day in compact reminders", () => {
    expect(
      formatImportantMonthDay(
        {
          calendar_type: "lunar",
          year: 2025,
          month: 2,
          day: 12,
          original_year: 2025,
          original_month: 1,
          original_day: 15,
        },
        formats,
      ),
    ).toBe("正月十五");
  });

  it("compares calendar fields even before UTC midnight", ({
    onTestFinished,
  }) => {
    vi.stubEnv("TZ", "Asia/Shanghai");
    onTestFinished(() => {
      vi.unstubAllEnvs();
    });
    const morning = dayjs("2025-01-01T01:00:00");
    expect(
      computeImportantDateAge({ year: 2025, month: 1, day: 1 }, morning),
    ).toBe(0);
    expect(
      computeImportantDateAge({ year: 2025, month: 1, day: 2 }, morning),
    ).toBeNull();
    expect(computeImportantDateAge({ month: 1, day: 1 }, morning)).toBeNull();
  });

  it("uses the saved birthday even across a skipped local date", ({
    onTestFinished,
  }) => {
    vi.stubEnv("TZ", "Pacific/Apia");
    onTestFinished(() => {
      vi.unstubAllEnvs();
    });
    const birthday = { year: 2011, month: 12, day: 30 };
    expect(
      computeAgeAtImportantDate(birthday, { year: 2012, month: 12, day: 29 }),
    ).toBe(0);
    expect(
      computeAgeAtImportantDate(birthday, { year: 2012, month: 12, day: 30 }),
    ).toBe(1);
  });
});

it("distinguishes the first and second lunar occurrence in 2000", () => {
  const date = {
    calendar_type: "lunar",
    year: 2000,
    original_month: 11,
    original_day: 26,
  };
  for (const display of [formatImportantDateDisplay, formatReminderDate]) {
    expect(display({ ...date, month: 1, day: 2 }, formats)).toBe("十一月廿六");
    expect(display({ ...date, month: 12, day: 21 }, formats)).toBe(
      "十一月廿六 (2000-12-21)",
    );
    expect(
      display({ ...date, month: 1, day: 2, original_year: 1999 }, formats),
    ).toBe("十一月廿六 (2000-01-02)");
  }
});

describe("Gregorian calendar bounds", () => {
  it.each([
    { year: -1 },
    { year: 0 },
    { year: 10000 },
    { year: 2025, month: 0 },
    { year: 2025, month: 13 },
    { month: 4, day: 31 },
    { year: 2025, month: 2, day: 29 },
  ])("does not normalize historical fields %o", (invalid) => {
    expect(formatImportantDateDisplay(invalid, formats)).toBe("");
  });

  it("does not derive ages from rolled dates", () => {
    const invalid = { year: 2025, month: 2, day: 29 };
    expect(computeImportantDateAge(invalid, dayjs("2026-03-01"))).toBeNull();
    expect(
      computeAgeAtImportantDate({ year: 1990, month: 1, day: 1 }, invalid),
    ).toBeNull();
  });

  it("preserves valid boundary years and yearless leap days", () => {
    expect(formatImportantDateDisplay({ year: 1, month: 1 }, formats)).toBe("0001-01");
    expect(formatImportantDateDisplay({ year: 9999 }, formats)).toBe("9999");
    expect(formatImportantDateDisplay({ month: 2, day: 29 }, formats)).toBe("02-29");
  });
});
