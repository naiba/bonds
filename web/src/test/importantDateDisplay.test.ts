import dayjs from "dayjs";
import { describe, expect, it, vi } from "vitest";
import {
  computeAgeAtImportantDate,
  computeImportantDateAge,
  formatImportantMonthDay,
} from "@/utils/importantDateDisplay";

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
        {
          full: "YYYY-MM-DD",
          monthYear: "YYYY-MM",
          short: "MM-DD",
          dateTime: "YYYY-MM-DD HH:mm",
          dateTimeFull: "YYYY-MM-DD HH:mm:ss",
        },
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
