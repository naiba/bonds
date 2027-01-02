import { describe, expect, it, vi } from "vitest";
import { fireEvent, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import {
  apiMock,
  mockDateTypesReturn,
  mockDatesReturn,
  mockPrefsReturn,
  renderImportantDatesModule,
} from "./importantDatesModuleTestHarness";

describe("ImportantDatesModule payloads", () => {
  it("does not offer singleton types that already exist when adding", async () => {
    const user = userEvent.setup();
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
        {
          id: 12,
          label: "Anniversary",
          internal_type: null,
          can_be_deleted: true,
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

    await user.click(screen.getByText("Add"));
    await user.click(screen.getByRole("combobox"));

    expect(screen.queryByTitle("Birthdate")).not.toBeInTheDocument();
    expect(await screen.findByTitle("Deceased date")).toBeInTheDocument();
    expect(screen.getByTitle("Anniversary")).toBeInTheDocument();
  });

  it("submits month-year payload without faking day", async () => {
    const user = userEvent.setup();
    renderImportantDatesModule();

    await user.click(screen.getByText("Add"));
    await user.click(screen.getByTestId("mock-calendar-change-month"));
    await user.type(
      screen.getByRole("textbox", { name: /Label|label/i }),
      "Partial Test",
    );
    await user.click(screen.getByRole("button", { name: /Save|OK/i }));

    await waitFor(() => {
      expect(apiMock.contactsDatesCreate).toHaveBeenCalled();
    });

    const payload = apiMock.contactsDatesCreate.mock.calls[0][2];
    expect(payload).toMatchObject({
      label: "Partial Test",
      date_precision: "month",
      month: 8,
      year: 2025,
      calendar_type: "gregorian",
      remind_me: false,
    });
    expect(payload.day).toBeUndefined();
  }, 15000);

  it("submits year-only payload without faking month or day", async () => {
    const user = userEvent.setup();
    renderImportantDatesModule();

    await user.click(screen.getByText("Add"));
    await user.click(screen.getByTestId("mock-calendar-change-year"));
    await user.type(
      screen.getByRole("textbox", { name: /Label|label/i }),
      "Founding Year",
    );
    await user.click(screen.getByRole("button", { name: /Save|OK/i }));

    await waitFor(() => {
      expect(apiMock.contactsDatesCreate).toHaveBeenCalled();
    });

    const payload = apiMock.contactsDatesCreate.mock.calls[0][2];
    expect(payload).toMatchObject({
      label: "Founding Year",
      date_precision: "year",
      year: 2025,
      calendar_type: "gregorian",
      remind_me: false,
    });
    expect(payload.month).toBeUndefined();
    expect(payload.day).toBeUndefined();
  }, 15000);

  it("submits month-day payload without faking year", async () => {
    const user = userEvent.setup();
    renderImportantDatesModule();

    await user.click(screen.getByText("Add"));
    await user.click(screen.getByTestId("mock-calendar-change-month-day"));
    await user.type(
      screen.getByRole("textbox", { name: /Label|label/i }),
      "Nameday",
    );
    await user.click(screen.getByRole("button", { name: /Save|OK/i }));

    await waitFor(() => {
      expect(apiMock.contactsDatesCreate).toHaveBeenCalled();
    });

    const payload = apiMock.contactsDatesCreate.mock.calls[0][2];
    expect(payload).toMatchObject({
      label: "Nameday",
      date_precision: "month_day",
      month: 8,
      day: 15,
      calendar_type: "gregorian",
    });
    expect(payload.year).toBeUndefined();
  }, 15000);

  it("waits for the first usable preference result after an error", async () => {
    const user = userEvent.setup();
    Object.assign(mockPrefsReturn as object, {
      isError: true,
      isLoadingError: true,
    });
    const { rerenderModule } = renderImportantDatesModule();
    const add = screen.getByRole("button", { name: /add/i });
    await user.click(add);
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    expect(apiMock.contactsDatesCreate).not.toHaveBeenCalled();
    Object.assign(mockPrefsReturn as object, {
      isError: false,
      isLoadingError: false,
      data: { timezone: "UTC" },
    });
    rerenderModule({});
    await user.click(add);
    const dialog = await screen.findByRole("dialog");
    // jsdom never sends the transition end that reveals the dialog.
    await waitFor(() => expect(dialog).toHaveClass("ant-zoom-appear-active"));
    fireEvent.transitionEnd(dialog);
    await waitFor(() => expect(dialog).toBeVisible());
  });

  it("submits a new date with the default calendar date when fields are unchanged", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      vi.setSystemTime(new Date("2026-12-31T16:00:00Z"));
      Object.assign(mockPrefsReturn as object, {
        data: { timezone: "Asia/Tokyo" },
      });
      const user = userEvent.setup();
      const { rerenderModule } = renderImportantDatesModule();
      await user.click(screen.getByRole("button", { name: /add/i }));
      // A background preference refresh must not replace an open draft.
      Object.assign(mockPrefsReturn as object, {
        data: { timezone: "America/Los_Angeles" },
      });
      rerenderModule({});
      await user.type(
        screen.getByRole("textbox", { name: /label/i }),
        "Graduation Day",
      );
      await user.click(screen.getByRole("button", { name: /ok/i }));
      await waitFor(() =>
        expect(apiMock.contactsDatesCreate).toHaveBeenCalledTimes(1),
      );
      expect(apiMock.contactsDatesCreate.mock.calls[0][2]).toMatchObject({
        label: "Graduation Day",
        date_precision: "full",
        calendar_type: "gregorian",
        year: 2027,
        month: 1,
        day: 1,
      });
    } finally {
      vi.useRealTimers();
    }
  }, 15000);

  it("submits full lunar dates with converted gregorian fields and original fields", async () => {
    const user = userEvent.setup();
    Object.assign(mockPrefsReturn as object, {
      data: { enable_alternative_calendar: true },
    });
    renderImportantDatesModule();

    await user.click(screen.getByText("Add"));
    await user.click(screen.getByTestId("mock-calendar-change-lunar-full"));
    await user.type(
      screen.getByRole("textbox", { name: /Label|label/i }),
      "Lunar Birthday",
    );
    await user.click(screen.getByRole("button", { name: /Save|OK/i }));

    await waitFor(() => {
      expect(apiMock.contactsDatesCreate).toHaveBeenCalled();
    });

    const payload = apiMock.contactsDatesCreate.mock.calls.at(-1)?.[2];
    expect(payload).toMatchObject({
      label: "Lunar Birthday",
      date_precision: "full",
      calendar_type: "lunar",
      original_day: 15,
      original_month: 1,
      original_year: 2025,
      day: 12,
      month: 2,
      year: 2025,
    });
  }, 15000);

  it("clears remind_me when switching to year-only precision", async () => {
    const user = userEvent.setup();
    Object.assign(mockDateTypesReturn as object, {
      data: [
        {
          id: 10,
          label: "Birthdate",
          internal_type: "birthdate",
          can_be_deleted: false,
        },
      ],
    });
    renderImportantDatesModule();

    await user.click(screen.getByText("Add"));
    await user.click(screen.getByTestId("mock-calendar-change-full"));

    const typeSelect = screen.getByRole("combobox");
    await user.click(typeSelect);
    await user.click(await screen.findByTitle("Birthdate"));

    const remindToggle = screen.getByRole("switch");
    expect(remindToggle).toBeEnabled();

    await user.click(screen.getByTestId("mock-calendar-change-year"));
    expect(remindToggle).toBeDisabled();
    expect(remindToggle).toHaveAttribute("aria-checked", "false");

    await user.click(screen.getByRole("button", { name: /Save|OK/i }));
    await waitFor(() => {
      expect(apiMock.contactsDatesCreate).toHaveBeenCalled();
    });

    const payload = apiMock.contactsDatesCreate.mock.calls.at(-1)?.[2];
    expect(payload.remind_me).toBe(false);
  }, 15000);

  it("keeps both calendars when renaming a legacy full lunar date", async () => {
    const user = userEvent.setup();
    const date = {
      label: "Festival",
      date_precision: "full",
      calendar_type: "lunar",
      year: 2026,
      month: 9,
      day: 25,
      original_month: 8,
      original_day: 15,
      remind_me: true,
    };
    renderImportantDatesModule({
      datesReturn: {
        data: [{ ...date, id: 77, original_year: null }],
        isLoading: false,
      },
    });
    await user.click(screen.getByRole("button", { name: "edit" }));
    const input = await screen.findByDisplayValue("Festival");
    await user.clear(input);
    await user.type(input, "Celebration");
    await user.click(screen.getByRole("button", { name: /Save|OK/i }));
    await waitFor(() =>
      expect(apiMock.contactsDatesUpdate.mock.calls.at(-1)?.[3]).toMatchObject({
        ...date,
        remind_me: undefined,
        label: "Celebration",
        original_year: 2026,
      }),
    );
  });

  it("restores existing year-only dates and keeps sparse update payload", async () => {
    const user = userEvent.setup();
    Object.assign(mockDatesReturn as object, {
      data: [
        {
          id: 77,
          contact_id: "c1",
          label: "Founding Year",
          day: null,
          month: null,
          year: 2025,
          date_precision: "year",
          calendar_type: "gregorian",
          original_day: null,
          original_month: null,
          original_year: null,
          contact_important_date_type_id: null,
        },
      ],
      isLoading: false,
    });
    renderImportantDatesModule();

    await user.click(screen.getByRole("button", { name: "edit" }));
    expect(screen.getByTestId("calendar-picker-value")).toHaveTextContent(
      '"datePrecision":"year"',
    );

    await user.click(screen.getByRole("button", { name: /Save|OK/i }));
    await waitFor(() => {
      expect(apiMock.contactsDatesUpdate).toHaveBeenCalled();
    });

    const payload = apiMock.contactsDatesUpdate.mock.calls.at(-1)?.[3];
    expect(payload).toMatchObject({
      label: "Founding Year",
      date_precision: "year",
      year: 2025,
      calendar_type: "gregorian",
      remind_me: false,
    });
    expect(payload.month).toBeUndefined();
    expect(payload.day).toBeUndefined();
  }, 15000);
});
