import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";
import {
  buildContactFirstMetRequest,
  contactFirstMetToCalendarDate,
  formatContactFirstMetDisplay,
} from "@/utils/contactFirstMet";

// "First met" is a calendar date stored as midnight UTC. Reading it back as a
// local instant lands on the previous day anywhere west of UTC, and because
// the edit form re-submits what it read, every save moved the date one more
// day into the past.
describe("first met date west of UTC", () => {
  beforeAll(() => {
    vi.stubEnv("TZ", "America/Los_Angeles");
  });

  afterAll(() => {
    vi.unstubAllEnvs();
  });

  it("reads the stored calendar date unchanged", () => {
    expect(new Date("2024-03-10T00:00:00Z").getDate()).toBe(9);

    expect(
      contactFirstMetToCalendarDate({ first_met_at: "2024-03-10T00:00:00Z" }),
    ).toEqual({
      calendarType: "gregorian",
      year: 2024,
      month: 3,
      day: 10,
      datePrecision: "full",
    });
  });

  it("survives an edit round trip without moving", () => {
    const loaded = contactFirstMetToCalendarDate({
      first_met_at: "2024-03-10T00:00:00Z",
    });

    expect(buildContactFirstMetRequest(loaded)).toEqual({
      first_met_at: "2024-03-10T00:00:00Z",
    });
  });
});

it("keeps first met on the stored day even if local midnight did not exist", ({
  onTestFinished,
}) => {
  vi.stubEnv("TZ", "Pacific/Apia");
  onTestFinished(() => {
    vi.unstubAllEnvs();
  });
  const formats = {
    full: "YYYY-MM-DD",
    short: "MM-DD",
    monthYear: "YYYY-MM",
    dateTime: "YYYY-MM-DD HH:mm",
    dateTimeFull: "YYYY-MM-DD HH:mm:ss",
  };
  expect(
    formatContactFirstMetDisplay(
      { first_met_at: "2011-12-30T00:00:00Z" },
      formats,
    ),
  ).toBe("2011-12-30");
});

it("does not roll a legacy first meeting into another year", () => {
  const formats = {
    full: "YYYY-MM-DD",
    short: "MM-DD",
    monthYear: "YYYY-MM",
    dateTime: "YYYY-MM-DD HH:mm",
    dateTimeFull: "YYYY-MM-DD HH:mm:ss",
  };
  for (const contact of [
    { first_met_year: 0 },
    { first_met_year: 2025, first_met_month: 13 },
    { first_met_at: "2025-02-29T00:00:00Z" },
  ]) {
    expect(formatContactFirstMetDisplay(contact, formats)).toBe("");
  }
});

it("shows historical meeting instants on the user's day and leaves civil days alone", () => {
  const formats = {
    full: "YYYY-MM-DD",
    short: "MM-DD",
    monthYear: "YYYY-MM",
    dateTime: "YYYY-MM-DD HH:mm",
    dateTimeFull: "YYYY-MM-DD HH:mm:ss",
    tz: "America/New_York",
  };
  const contact = { first_met_at: "2025-01-01T02:00:00.123456Z" };
  expect(formatContactFirstMetDisplay(contact, formats)).toBe("2024-12-31");
  expect(contactFirstMetToCalendarDate(contact, formats.tz)).toMatchObject({
    year: 2024,
    month: 12,
    day: 31,
  });
  expect(
    formatContactFirstMetDisplay(
      { first_met_at: "9999-12-31T02:01:00.123456-23:59" },
      formats,
    ),
  ).toBe("9999-12-31");
  expect(
    formatContactFirstMetDisplay(
      { first_met_at: "2025-01-01T00:00:00Z" },
      formats,
    ),
  ).toBe("2025-01-01");
});

it("uses the recorded meaning when two first meetings share UTC midnight", () => {
  const formats = {
    full: "YYYY-MM-DD",
    short: "MM-DD",
    monthYear: "YYYY-MM",
    dateTime: "YYYY-MM-DD HH:mm",
    dateTimeFull: "YYYY-MM-DD HH:mm:ss",
    tz: "America/New_York",
  };
  for (const instant of [true, false]) {
    const contact = {
      first_met_at: "2025-01-01T00:00:00Z",
      first_met_is_instant: instant,
    };
    expect(formatContactFirstMetDisplay(contact, formats)).toBe(
      instant ? "2024-12-31" : "2025-01-01",
    );
    expect(contactFirstMetToCalendarDate(contact, formats.tz)).toMatchObject(
      instant
        ? { year: 2024, month: 12, day: 31 }
        : { year: 2025, month: 1, day: 1 },
    );
  }
});
