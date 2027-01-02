import { describe, expect, it, vi } from "vitest";
import { screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import {
  mockDateTypesReturn,
  mockDates,
  mockDatesReturn,
  mockPrefsReturn,
  renderImportantDatesModule,
} from "./importantDatesModuleTestHarness";

describe("ImportantDatesModule display", () => {
  it.each([
    { year: null, month: null, day: null },
    { year: null, month: 9, day: 25 },
  ])("keeps the original lunar year with projection %o", (projection) => {
    const date = {
      ...mockDates[1],
      ...projection,
      date_precision: "full",
      original_year: 2026,
      original_month: 8,
      original_day: 15,
    };
    renderImportantDatesModule({
      datesReturn: { data: [date], isLoading: false },
    });
    expect(screen.getByText("Lunar month 8, day 15, 2026")).toBeVisible();
  });

  it("shows the original yearless lunar leap month without assuming a year", () => {
    const date = {
      ...mockDates[1],
      year: null,
      original_year: null,
      original_month: -6,
      original_day: 15,
    };
    renderImportantDatesModule({
      datesReturn: { data: [date], isLoading: false },
    });
    expect(screen.getByText("Leap month 6, day 15")).toBeInTheDocument();
  });

  it("shows the lunar day without a Gregorian projection", () => {
    const date = {
      ...mockDates[1],
      year: null,
      month: null,
      day: null,
      original_year: null,
      original_month: -6,
      original_day: 15,
    };
    renderImportantDatesModule({
      datesReturn: { data: [date], isLoading: false },
    });
    expect(screen.getByText("Leap month 6, day 15")).toBeInTheDocument();
  });

  it("renders title and add button", () => {
    renderImportantDatesModule();
    expect(screen.getByText("Important Dates")).toBeInTheDocument();
    expect(screen.getByText("Add")).toBeInTheDocument();
  });

  it("renders empty state", () => {
    renderImportantDatesModule();
    expect(screen.getByText("No important dates")).toBeInTheDocument();
  });

  it("renders important dates list", () => {
    Object.assign(mockDatesReturn as object, {
      data: mockDates,
      isLoading: false,
    });
    renderImportantDatesModule();
    expect(screen.getByText("Birthday")).toBeInTheDocument();
    expect(screen.getByText("Lunar NY")).toBeInTheDocument();
  });

  it("renders lunar date with tag when alternative calendar enabled", () => {
    Object.assign(mockDatesReturn as object, {
      data: mockDates,
      isLoading: false,
    });
    Object.assign(mockPrefsReturn as object, {
      data: { enable_alternative_calendar: true },
    });
    renderImportantDatesModule();
    expect(screen.getByText("lunar")).toBeInTheDocument();
  });

  it("renders gregorian date without tag", () => {
    Object.assign(mockDatesReturn as object, {
      data: [mockDates[0]],
      isLoading: false,
    });
    renderImportantDatesModule();
    expect(screen.getByText("Birthday")).toBeInTheDocument();
    expect(screen.queryByText("gregorian")).not.toBeInTheDocument();
  });

  it("keeps the saved day even when the browser skipped that local date", async ({
    onTestFinished,
  }) => {
    // Samoa crossed the date line on Dec 30, 2011. Local midnight rolled to Dec 31.
    vi.stubEnv("TZ", "Pacific/Apia");
    onTestFinished(() => {
      vi.unstubAllEnvs();
    });
    expect(new Date(2011, 11, 30).getDate()).toBe(31);
    Object.assign(mockPrefsReturn as object, {
      data: { date_format: "DD/MM/YYYY", timezone: "America/New_York" },
    });
    const user = userEvent.setup();
    renderImportantDatesModule({
      datesReturn: {
        data: [{ ...mockDates[0], year: 2011, month: 12, day: 30 }],
        isLoading: false,
      },
    });
    expect(screen.getByText("30/12/2011")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "edit" }));
    expect(
      JSON.parse(screen.getByTestId("calendar-picker-value").textContent ?? ""),
    ).toMatchObject({
      year: 2011,
      month: 12,
      day: 30,
    });
  });

  it("keeps a legacy birthday visible without inferring age from lunar year zero", () => {
    Object.assign(mockDateTypesReturn as object, {
      data: [{ id: 10, label: "Birthdate", internal_type: "birthdate" }],
    });
    renderImportantDatesModule({
      datesReturn: {
        data: [
          {
            ...mockDates[1],
            contact_important_date_type_id: 10,
            original_year: 0,
            year: 2000,
            day: 19,
          },
        ],
        isLoading: false,
      },
    });
    expect(screen.getByText("Lunar month 1, day 15 (Feb 19, 2000)")).toBeVisible();
    expect(screen.queryByText(/years? old/)).not.toBeInTheDocument();
  });

  it("shows age next to birthdate when contact is alive", () => {
    Object.assign(mockDateTypesReturn as object, {
      data: [
        {
          id: 10,
          label: "Birthdate",
          internal_type: "birthdate",
          can_be_deleted: false,
        },
        {
          id: 11,
          label: "Deceased date",
          internal_type: "deceased_date",
          can_be_deleted: false,
        },
      ],
    });
    Object.assign(mockDatesReturn as object, {
      data: [
        {
          id: 1,
          contact_id: "c1",
          label: "Birthdate",
          day: 15,
          month: 3,
          year: 1990,
          calendar_type: "gregorian",
          contact_important_date_type_id: 10,
        },
      ],
      isLoading: false,
    });
    renderImportantDatesModule();
    expect(screen.getByText(/years old|year old/)).toBeInTheDocument();
  });

  it("shows age-at-death next to deceased date, not birthdate", () => {
    Object.assign(mockDateTypesReturn as object, {
      data: [
        {
          id: 10,
          label: "Birthdate",
          internal_type: "birthdate",
          can_be_deleted: false,
        },
        {
          id: 11,
          label: "Deceased date",
          internal_type: "deceased_date",
          can_be_deleted: false,
        },
      ],
    });
    Object.assign(mockDatesReturn as object, {
      data: [
        {
          id: 1,
          contact_id: "c1",
          label: "Birthdate",
          day: 15,
          month: 3,
          year: 1950,
          calendar_type: "gregorian",
          contact_important_date_type_id: 10,
        },
        {
          id: 2,
          contact_id: "c1",
          label: "Deceased date",
          day: 14,
          month: 3,
          year: 2020,
          calendar_type: "gregorian",
          contact_important_date_type_id: 11,
        },
      ],
      isLoading: false,
    });
    renderImportantDatesModule();
    expect(screen.getByText(/69 years old/)).toBeInTheDocument();
    expect(screen.getAllByText(/years old|year old/).length).toBe(1);
  });

  it("displays date without year using short format", () => {
    Object.assign(mockDatesReturn as object, {
      data: [
        {
          id: 3,
          contact_id: "c1",
          label: "Nameday",
          day: 15,
          month: 6,
          year: null,
          date_precision: "month_day",
          calendar_type: "gregorian",
          original_day: null,
          original_month: null,
          original_year: null,
          contact_important_date_type_id: null,
          created_at: "2025-01-01",
          updated_at: "2025-01-01",
        },
      ],
      isLoading: false,
    });
    renderImportantDatesModule();
    expect(screen.getByText("Nameday")).toBeInTheDocument();
    expect(screen.getByText(/Jun 15/)).toBeInTheDocument();
  });

  it("displays month-year dates", () => {
    Object.assign(mockDatesReturn as object, {
      data: [
        {
          id: 4,
          contact_id: "c1",
          label: "Graduation",
          day: null,
          month: 8,
          year: 2025,
          date_precision: "month",
          calendar_type: "gregorian",
          original_day: null,
          original_month: null,
          original_year: null,
          contact_important_date_type_id: null,
          created_at: "2025-01-01",
          updated_at: "2025-01-01",
        },
      ],
      isLoading: false,
    });
    renderImportantDatesModule();
    expect(screen.getByText("Graduation")).toBeInTheDocument();
    expect(screen.getByText(/Aug 2025/)).toBeInTheDocument();
  });

  it("displays year-only dates", () => {
    Object.assign(mockDatesReturn as object, {
      data: [
        {
          id: 5,
          contact_id: "c1",
          label: "Founded",
          day: null,
          month: null,
          year: 2025,
          date_precision: "year",
          calendar_type: "gregorian",
          original_day: null,
          original_month: null,
          original_year: null,
          contact_important_date_type_id: null,
          created_at: "2025-01-01",
          updated_at: "2025-01-01",
        },
      ],
      isLoading: false,
    });
    renderImportantDatesModule();
    expect(screen.getByText("Founded")).toBeInTheDocument();
    expect(screen.getByText("2025")).toBeInTheDocument();
  });

  it("restores lunar full-date edits using original calendar fields", async () => {
    const user = userEvent.setup();
    Object.assign(mockDatesReturn as object, {
      data: [mockDates[1]],
      isLoading: false,
    });
    Object.assign(mockPrefsReturn as object, {
      data: { enable_alternative_calendar: true },
    });
    renderImportantDatesModule();

    await user.click(screen.getByRole("button", { name: "edit" }));

    expect(screen.getByTestId("calendar-picker-value")).toHaveTextContent(
      '"calendarType":"lunar"',
    );
    expect(screen.getByTestId("calendar-picker-value")).toHaveTextContent(
      '"day":15',
    );
    expect(screen.getByTestId("calendar-picker-value")).toHaveTextContent(
      '"month":1',
    );
    expect(screen.getByTestId("calendar-picker-value")).toHaveTextContent(
      '"year":2025',
    );
  });
});
