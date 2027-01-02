import dayjs from "dayjs";
import i18n from "@/i18n";
import { getCalendarSystem } from "@/utils/calendar";
import { viewerToday } from "@/utils/dateFormat";
import { beforeAll, describe, expect, it, vi } from "vitest";
import {
  compareReminderDates,
  computeAgeAtImportantDate,
  computeImportantDateAge,
  formatImportantDateDisplay,
  formatImportantMonthDay,
  formatReminderDate,
  formatUpcomingReminderDate,
} from "@/utils/importantDateDisplay";

// Keep the traditional month and day names under the Chinese locale.
beforeAll(async () => {
  const previous = i18n.language;
  await i18n.changeLanguage("zh");
  return async () => {
    await i18n.changeLanguage(previous);
  };
});

const formats = {
  full: "YYYY-MM-DD",
  monthYear: "YYYY-MM",
  short: "MM-DD",
  dateTime: "YYYY-MM-DD HH:mm",
  dateTimeFull: "YYYY-MM-DD HH:mm:ss",
};

it("preserves only a valid standalone Gregorian month", () => {
  for (const month of [1, 6, 12]) {
    expect(
      formatImportantDateDisplay(
        { calendar_type: "gregorian", month },
        formats,
      ),
    ).toBe(String(month).padStart(2, "0"));
  }
  for (const date of [
    { month: 0 },
    { month: 13 },
    { month: 1.5 },
    { month: 6, calendar_type: "lunar" },
    { month: 6, date_precision: "full" },
  ]) {
    expect(formatImportantDateDisplay(date, formats)).toBe("");
  }
});

describe("lunar date precision", () => {
  it.each([
    { year: 2025, month: 7 },
    { year: 2025, day: 9 },
  ])(
    "preserves the source year only in full views with projection %o",
    (projection) => {
      const date = {
        ...projection,
        calendar_type: "lunar",
        original_year: 2025,
        original_month: -6,
        original_day: 15,
      };
      expect(formatImportantDateDisplay(date, formats)).toBe(
        "2025年闰六月十五",
      );
      expect(formatReminderDate(date, formats)).toBe("2025年闰六月十五");
      expect(formatImportantMonthDay(date, formats)).toBe("闰六月十五");
    },
  );

  it("distinguishes a known lunar year from the legacy reference year", () => {
    const date = {
      calendar_type: "lunar",
      original_month: 8,
      original_day: 15,
    };
    const known = { ...date, original_year: 2000 };
    const yearless = { ...date, year: 2000, month: 9, day: 12 };
    for (const display of [formatImportantDateDisplay, formatReminderDate]) {
      expect(display(known, formats)).toBe("2000年八月十五");
      expect(display(yearless, formats)).toBe("八月十五");
    }
    expect(formatImportantMonthDay(known, formats)).toBe("八月十五");
  });

  it.each([
    { year: 2026, month: 9 },
    { year: 2026, day: 25 },
  ])(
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
    expect(formatImportantDateDisplay({ year: 1, month: 1 }, formats)).toBe(
      "0001-01",
    );
    expect(formatImportantDateDisplay({ year: 9999 }, formats)).toBe("9999");
    expect(formatImportantDateDisplay({ month: 2, day: 29 }, formats)).toBe(
      "02-29",
    );
  });
});

describe("upcoming reminder dates", () => {
  const birthday = {
    type: "recurring_year",
    calendar_type: "lunar",
    original_month: -6,
    original_day: 15,
  };

  it.each([
    ["2025-08-08", "08-08 (闰六月十五)"],
    ["2027-07-18", "07-18 (六月十五)"],
    ["1582-10-10", "10-10"],
  ])("annotates only the occurrence on %s", (next_occurrence, expected) => {
    const reminder = { ...birthday, next_occurrence };
    expect(formatUpcomingReminderDate(reminder, formats)).toBe(expected);
    expect(formatReminderDate(reminder, formats)).toBe("闰六月十五");
  });

  it("keeps the original day 30 separate from the shorter occurrence", () => {
    const reminder = {
      ...birthday,
      type: "one_time",
      original_month: 3,
      original_day: 30,
      next_occurrence: "2027-05-05",
    };
    expect(formatUpcomingReminderDate(reminder, formats)).toBe(
      "05-05 (三月廿九)",
    );
    expect(formatReminderDate(reminder, formats)).toBe("三月三十");
  });

  it.each([undefined, "0000-01-01", "10000-01-01", "2027-02-29", "2027-0"])(
    "does not roll an unusable occurrence %s into another day",
    (next_occurrence) => {
      expect(
        formatUpcomingReminderDate({ ...birthday, next_occurrence }, formats),
      ).toBe("");
    },
  );

  it("retains the compact Gregorian display for interval reminders and leap birthdays", () => {
    for (const type of ["recurring_month", "recurring_week"]) {
      expect(
        formatUpcomingReminderDate(
          { ...birthday, type, next_occurrence: "2011-12-30" },
          formats,
        ),
      ).toBe("12-30");
    }
    expect(
      formatUpcomingReminderDate(
        {
          type: "recurring_year",
          month: 2,
          day: 29,
          next_occurrence: "2027-02-28",
        },
        formats,
      ),
    ).toBe("02-28");
  });
});

describe("legacy lunar birthday projections", () => {
  it.each([
    { original_month: 1, original_day: 30, original_year: 0 },
    { original_month: 1, original_day: 30, original_year: 10000 },
    { original_year: -1 },
    { original_month: 1, original_day: 31 },
    { original_month: 0, original_day: 1 },
    { original_month: -13, original_day: 1 },
    { original_month: 1, original_day: 0 },
    { original_month: 1, original_day: 31, original_year: 2000 },
    { original_month: 1 },
  ])("rejects %o on either side of an age calculation", (source) => {
    const invalid = {
      calendar_type: "lunar",
      date_precision: "full",
      year: 2000,
      month: 3,
      day: 5,
      ...source,
    };
    expect(computeImportantDateAge(invalid, dayjs("2026-03-05"))).toBeNull();
    expect(
      computeAgeAtImportantDate(invalid, { year: 2026, month: 3, day: 5 }),
    ).toBeNull();
    expect(
      computeAgeAtImportantDate({ year: 1990, month: 1, day: 1 }, invalid),
    ).toBeNull();
  });

  it("preserves legitimate dates including fallback days and leap months", () => {
    const birthday = { calendar_type: "lunar", year: 2000, month: 3, day: 5 };
    const now = dayjs("2026-03-05");
    expect(computeImportantDateAge(birthday, now)).toBe(26);
    expect(
      computeImportantDateAge(
        {
          ...birthday,
          original_year: 2000,
          original_month: 1,
          original_day: 30,
        },
        now,
      ),
    ).toBe(26);
    expect(
      computeImportantDateAge(
        {
          calendar_type: "lunar",
          year: 2025,
          month: 8,
          day: 8,
          original_year: 2025,
          original_month: -6,
          original_day: 15,
        },
        now,
      ),
    ).toBe(0);
  });
});

it("uses the viewer day for current age without moving the birth or death date", () => {
  const birthday = { year: 2001, month: 12, day: 24 };
  vi.useFakeTimers();
  try {
    vi.setSystemTime(new Date("2026-12-23T16:00:00Z"));
    for (const [tz, age] of [
      ["Asia/Shanghai", 25],
      ["America/New_York", 24],
      ["UTC", 24],
      ["Invalid/Zone", 24],
    ] as const) {
      const today = viewerToday({ ...formats, tz });
      expect(computeImportantDateAge(birthday, today)).toBe(age);
      expect(computeImportantDateAge({ month: 12, day: 24 }, today)).toBeNull();
      expect(formatImportantDateDisplay(birthday, { ...formats, tz })).toBe(
        "2001-12-24",
      );
    }
    expect(
      computeAgeAtImportantDate(birthday, { year: 2021, month: 12, day: 23 }),
    ).toBe(19);
  } finally {
    vi.useRealTimers();
  }
});

describe("lunar display boundaries", () => {
  it.each([
    [13, 1],
    [-13, 1],
    [0, 1],
    [1, 0],
    [1, 31],
    [1.5, 3],
    [4, 2.5],
  ])(
    "rejects invalid lunar month %s and day %s",
    (original_month, original_day) => {
      const source = { calendar_type: "lunar", original_month, original_day };
      const reference = { ...source, year: 2000, month: 3, day: 5 };
      const full = {
        ...source,
        original_year: 2025,
        year: 2025,
        month: 3,
        day: 5,
      };
      for (const display of [formatImportantDateDisplay, formatReminderDate]) {
        expect.soft(display(source, formats)).toBe("");
        expect.soft(display(reference, formats)).toBe("");
        expect.soft(display(full, formats)).toBe("2025-03-05");
      }
      expect.soft(formatImportantMonthDay(reference, formats)).toBe("");
      expect.soft(compareReminderDates(reference, {})).toBe(0);
      expect
        .soft(
          formatUpcomingReminderDate(
            {
              ...source,
              type: "recurring_year",
              next_occurrence: "2025-03-05",
            },
            formats,
          ),
        )
        .toBe("03-05");
    },
  );

  it.each([
    [
      "en",
      "Lunar month 8",
      "Leap month 6",
      "Leap month 6, day 15",
      "Leap month 6, day 15, 2025",
    ],
    [
      "fr",
      "Mois lunaire 8",
      "Mois intercalaire 6",
      "Mois intercalaire 6, jour 15",
      "Mois intercalaire 6, jour 15, 2025",
    ],
    ["zh", "八月", "闰六月", "闰六月十五", "2025年闰六月十五"],
  ])(
    "localizes lunar labels in %s",
    async (language, regular, leap, day, full) => {
      const previous = i18n.language;
      try {
        await i18n.changeLanguage(language);
        const calendar = getCalendarSystem("lunar");
        const months = calendar.getMonths(null);
        expect.soft(months.find((m) => m.value === 8)?.label).toBe(regular);
        expect.soft(months.find((m) => m.value === -6)?.label).toBe(leap);
        expect
          .soft(calendar.formatDate({ year: 2025, month: -6, day: 15 }))
          .toBe(day);
        const source = {
          calendar_type: "lunar",
          original_month: -6,
          original_day: 15,
        };
        expect.soft(formatImportantDateDisplay(source, formats)).toBe(day);
        expect
          .soft(formatReminderDate({ ...source, original_year: 2025 }, formats))
          .toBe(full);
        expect
          .soft(formatReminderDate({ ...source, original_year: 0 }, formats))
          .toBe(day);
        expect
          .soft(
            formatUpcomingReminderDate(
              {
                ...source,
                type: "recurring_year",
                next_occurrence: "2025-08-08",
              },
              formats,
            ),
          )
          .toBe(`08-08 (${day})`);
      } finally {
        await i18n.changeLanguage(previous);
      }
    },
  );
});
