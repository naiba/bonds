import dayjs from "dayjs";
import { describe, expect, it, vi } from "vitest";
import {
  computeAgeAtImportantDate,
  computeImportantDateAge,
} from "@/utils/importantDateDisplay";

describe("birthday boundaries", () => {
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
