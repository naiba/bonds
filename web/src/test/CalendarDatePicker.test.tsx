import { tryConvertCalendarDate } from "@/utils/calendar";
import { calendarDateRule } from "@/components/calendarDatePickerValue";
import { useState } from "react";
import type { CalendarDatePickerValue } from "@/components/CalendarDatePicker";
import { describe, it, expect, beforeAll, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { App as AntApp, Button, ConfigProvider, Form } from "antd";
import userEvent from "@testing-library/user-event";
import CalendarDatePicker from "@/components/CalendarDatePicker";
import CalendarAwareDatePicker from "@/components/CalendarAwareDatePicker";
import dayjs from "dayjs";

beforeAll(() => {
  globalThis.ResizeObserver = class {
    observe() {}
    unobserve() {}
    disconnect() {}
  };
});

function renderPicker(props: Parameters<typeof CalendarDatePicker>[0] = {}) {
  return render(
    <ConfigProvider>
      <AntApp>
        <CalendarDatePicker {...props} />
      </AntApp>
    </ConfigProvider>,
  );
}

describe("CalendarDatePicker", () => {
  it("previews the regular month without dropping a saved leap month", () => {
    renderPicker({
      enableAlternativeCalendar: true,
      enableDatePrecision: true,
      value: { calendarType: "lunar", year: 2026, month: -6, day: 15 },
    });
    expect(screen.getByText("Leap month 6")).toBeVisible();
    expect(screen.getByText(/2026-07-28/)).toBeVisible();
  });

  it("uses the same regular month when changing to a year without the leap month", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    renderPicker({
      enableAlternativeCalendar: true,
      enableDatePrecision: true,
      value: { calendarType: "lunar", year: 2025, month: -6, day: 15 },
      onChange,
    });
    await user.click(document.querySelectorAll(".ant-select")[0]);
    fireEvent.change(screen.getAllByRole("combobox")[0], {
      target: { value: "2026" },
    });
    await user.click(await screen.findByTitle("2026"));
    expect(onChange).toHaveBeenCalledWith({
      calendarType: "lunar",
      year: 2026,
      month: 6,
      day: 15,
      datePrecision: "full",
    });
  });

  it("keeps a leap month when the year is removed through the precision selector", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    renderPicker({
      enableAlternativeCalendar: true,
      enableDatePrecision: true,
      value: { calendarType: "lunar", year: 2025, month: -6, day: 15 },
      onChange,
    });
    await user.click(screen.getByText("Month & day"));
    expect(onChange).toHaveBeenCalledWith({
      calendarType: "lunar",
      year: null,
      month: -6,
      day: 15,
      datePrecision: "month_day",
    });
  });

  function YearlessPicker({
    initial,
    onChange,
    maxDate,
  }: {
    initial: CalendarDatePickerValue;
    onChange: (value: CalendarDatePickerValue | null) => void;
    maxDate?: dayjs.Dayjs;
  }) {
    const [value, setValue] = useState<CalendarDatePickerValue | null>(initial);
    return (
      <CalendarDatePicker
        enableAlternativeCalendar
        enableDatePrecision
        maxDate={maxDate}
        value={value}
        onChange={(next) => {
          setValue(next);
          onChange(next);
        }}
      />
    );
  }

  it.each([
    {
      month: 12,
      action: "Month & year",
      precision: "month",
      maximum: "2026-06-01",
    },
    {
      month: 2,
      action: "Month & year",
      precision: "month",
      maximum: undefined,
    },
    {
      month: 12,
      action: "Year only",
      precision: "year",
      maximum: "2026-06-01",
    },
  ])(
    "keeps Gregorian month $month where applicable and awaits a year for $action",
    async ({ month, action, precision, maximum }) => {
      const user = userEvent.setup();
      const change = vi.fn();
      render(
        <YearlessPicker
          initial={{ calendarType: "gregorian", year: null, month, day: 15 }}
          maxDate={maximum ? dayjs(maximum) : undefined}
          onChange={change}
        />,
      );
      const read = () => change.mock.lastCall?.[0];
      const validate = () =>
        calendarDateRule("missing", "invalid").validator(null, read());
      const expected = {
        calendarType: "gregorian",
        datePrecision: precision,
        year: null,
        month: precision === "month" ? month : null,
        day: null,
      };
      await user.click(screen.getByText(action));
      expect(read()).toEqual(expected);
      await expect(validate()).rejects.toThrow("missing");
      const input = screen.getAllByRole("combobox")[0];
      fireEvent.mouseDown(input);
      fireEvent.change(input, { target: { value: "2020" } });
      await user.click(await screen.findByTitle("2020"));
      expect(read()).toEqual({ ...expected, year: 2020 });
      await expect(validate()).resolves.toBeUndefined();
    },
  );

  it.each([
    { month: 12, day: 15, action: "Month & year", precision: "month" },
    { month: -6, day: 30, action: "Month & year", precision: "month" },
    { month: 12, day: 15, action: "Year only", precision: "year" },
    { month: -6, day: 30, action: "Year only", precision: "year" },
  ])(
    "requires explicit Gregorian fields for lunar $month/$day → $action",
    async ({ month, day, action, precision }) => {
      const user = userEvent.setup();
      const change = vi.fn();
      render(
        <YearlessPicker
          initial={{ calendarType: "lunar", year: null, month, day }}
          onChange={change}
        />,
      );
      const read = () => change.mock.lastCall?.[0];
      const validate = () =>
        calendarDateRule("missing", "invalid").validator(null, read());
      await user.click(screen.getByText(action));
      expect(read()).toEqual({
        calendarType: "gregorian",
        datePrecision: precision,
        year: null,
        month: null,
        day: null,
      });
      await expect(validate()).rejects.toThrow();
      if (precision === "month" && month > 0) {
        await user.click(screen.getByText("Year only"));
        await user.click(screen.getByText("Month & year"));
        expect(read()).toMatchObject({ year: null, month: null });
      }
      const choose = async (index: number, name: string) => {
        const input = screen.getAllByRole("combobox")[index];
        fireEvent.mouseDown(input);
        if (!index) fireEvent.change(input, { target: { value: name } });
        await user.click(await screen.findByTitle(name));
      };
      if (precision === "month" && month < 0) {
        await choose(1, "March");
        expect(read().year).toBeNull();
        await expect(validate()).rejects.toThrow();
      }
      await choose(0, "2020");
      if (precision === "month" && month > 0) {
        expect(read().month).toBeNull();
        await expect(validate()).rejects.toThrow();
        await choose(1, "March");
      }
      await expect(validate()).resolves.toBeUndefined();
      expect(read()).toMatchObject({
        year: 2020,
        month: precision === "month" ? 3 : null,
      });
    },
  );

  it.for([
    ["lunar", 12, 15, "Lunar month 12"],
    ["lunar", -6, 30, "Leap month 6"],
    ["lunar", 7, 30, "Lunar month 7"],
    ["gregorian", 2, 29, "February"],
  ] as const)(
    "preserves %s month %i day %i while waiting for an explicit year",
    async ([calendarType, month, day, name], { onTestFinished }) => {
      vi.setSystemTime(new Date("2026-06-01T12:00:00Z"));
      onTestFinished(() => {
        vi.useRealTimers();
      });
      const user = userEvent.setup();
      const onChange = vi.fn();
      const initial = { calendarType, year: null, month, day };
      render(<YearlessPicker initial={initial} onChange={onChange} />);
      await user.click(screen.getByText("Full date"));
      expect(onChange).toHaveBeenLastCalledWith({
        ...initial,
        datePrecision: "full",
      });
      expect(screen.getByText(name)).toBeVisible();
      expect(screen.getByText(String(day))).toBeVisible();
      expect(screen.getByText("Year")).toBeVisible();
      await user.click(screen.getByText("Month & day"));
      expect(onChange).toHaveBeenLastCalledWith({
        ...initial,
        datePrecision: "month_day",
      });
    },
  );

  it("uses the default year only if the maximum date permits the original month and day", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    for (const day of [10, 11]) {
      const initial = {
        calendarType: "gregorian",
        year: null,
        month: 5,
        day,
      } as const;
      const { unmount } = render(
        <YearlessPicker
          initial={initial}
          onChange={onChange}
          maxDate={dayjs("2025-05-10")}
        />,
      );
      await user.click(screen.getByText("Full date"));
      expect(onChange).toHaveBeenLastCalledWith({
        ...initial,
        datePrecision: "full",
        year: day === 10 ? 2025 : null,
      });
      unmount();
    }
  });

  it("applies leap-month and day limits only after choosing the year", async ({
    onTestFinished,
  }) => {
    vi.setSystemTime(new Date("2026-06-01T12:00:00Z"));
    onTestFinished(() => {
      vi.useRealTimers();
    });
    const user = userEvent.setup();
    for (const year of [2025, 2026]) {
      const onChange = vi.fn();
      const initial = {
        calendarType: "lunar",
        year: null,
        month: -6,
        day: 30,
      } as const;
      const { unmount } = render(
        <YearlessPicker initial={initial} onChange={onChange} />,
      );
      await user.click(screen.getByText("Full date"));
      await user.click(document.querySelectorAll(".ant-select")[0]);
      fireEvent.change(screen.getAllByRole("combobox")[0], {
        target: { value: String(year) },
      });
      await user.click(await screen.findByTitle(String(year)));
      expect(onChange).toHaveBeenLastCalledWith({
        calendarType: "lunar",
        year,
        month: year === 2025 ? -6 : 6,
        day: year === 2025 ? 29 : 30,
        datePrecision: "full",
      });
      unmount();
    }
  });

  it("keeps an explicit regular month when returning to month and day", async ({
    onTestFinished,
  }) => {
    vi.setSystemTime(new Date("2026-06-01T12:00:00Z"));
    onTestFinished(() => {
      vi.useRealTimers();
    });
    const user = userEvent.setup();
    const onChange = vi.fn();
    const initial = {
      calendarType: "lunar",
      year: null,
      month: -6,
      day: 15,
    } as const;
    render(
      <ConfigProvider virtual={false}>
        <YearlessPicker initial={initial} onChange={onChange} />
      </ConfigProvider>,
    );
    await user.click(screen.getByText("Full date"));
    const month = document.querySelectorAll(".ant-select")[1];
    await user.click(month);
    await user.click(await screen.findByTitle("Lunar month 6"));
    expect(month).toHaveTextContent(/^Lunar month 6$/);
    expect(onChange).toHaveBeenLastCalledWith({
      ...initial,
      month: 6,
      datePrecision: "full",
    });
    await user.click(screen.getByText("Month & day"));
    expect(onChange).toHaveBeenLastCalledWith({
      ...initial,
      month: 6,
      datePrecision: "month_day",
    });
  });

  it("adds a year directly from Not set in the layout without a precision switch", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    renderPicker({
      enableNoYear: true,
      enableAlternativeCalendar: true,
      value: { calendarType: "lunar", year: null, month: -6, day: 15 },
      onChange,
    });
    await user.click(screen.getByText("Not set"));
    fireEvent.change(screen.getAllByRole("combobox")[0], {
      target: { value: "2025" },
    });
    await user.click(await screen.findByTitle("2025"));
    expect(onChange).toHaveBeenCalledWith({
      calendarType: "lunar",
      year: 2025,
      month: -6,
      day: 15,
      datePrecision: "full",
    });
  });

  it("emits backend precision values when precision selector changes", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    renderPicker({
      enableNoYear: true,
      enableDatePrecision: true,
      value: {
        calendarType: "gregorian",
        day: 15,
        month: 8,
        year: 2025,
        datePrecision: "full",
      },
      onChange,
    });

    await user.click(screen.getByText("Month & year"));
    await waitFor(() => {
      expect(onChange).toHaveBeenCalledWith(
        expect.objectContaining({
          day: null,
          month: 8,
          year: 2025,
          datePrecision: "month",
        }),
      );
    });

    await user.click(screen.getByText("Year only"));
    await waitFor(() => {
      expect(onChange).toHaveBeenCalledWith(
        expect.objectContaining({
          day: null,
          month: null,
          year: 2025,
          datePrecision: "year",
        }),
      );
    });

    await user.click(screen.getByText("Month & day"));
    await waitFor(() => {
      expect(onChange).toHaveBeenCalledWith(
        expect.objectContaining({
          day: 15,
          month: 8,
          year: null,
          datePrecision: "month_day",
        }),
      );
    });
  });

  it("can hide unsupported precision options for narrower consumers", () => {
    renderPicker({
      enableDatePrecision: true,
      allowedDatePrecisions: ["full", "month", "year"],
      value: {
        calendarType: "gregorian",
        day: 15,
        month: 8,
        year: 2025,
        datePrecision: "full",
      },
    });

    expect(screen.queryByText("Month & day")).not.toBeInTheDocument();
    expect(screen.getByText("Full date")).toBeInTheDocument();
    expect(screen.getByText("Month & year")).toBeInTheDocument();
    expect(screen.getByText("Year only")).toBeInTheDocument();
  });

  it("renders plain date picker when alternative calendar disabled", () => {
    renderPicker();
    expect(document.querySelector(".ant-picker")).toBeInTheDocument();
    expect(screen.queryByText("Gregorian")).not.toBeInTheDocument();
    expect(screen.queryByText("Chinese Lunar")).not.toBeInTheDocument();
  });

  it("shows an empty input instead of today's date when value is missing", () => {
    renderPicker();
    const input = document.querySelector(
      ".ant-picker-input input",
    ) as HTMLInputElement;
    expect(input).toBeInTheDocument();
    expect(input.value).toBe("");
  });

  it("shows placeholders instead of today's date in the precision layout", () => {
    renderPicker({
      enableDatePrecision: true,
      allowedDatePrecisions: ["full", "month_day"],
    });

    const placeholders = Array.from(
      document.querySelectorAll(".ant-select-placeholder"),
    ).map((element) => element.textContent);
    expect(placeholders).toEqual(["Year", "Month", "Day"]);
  });

  it("offers an opt-in Today action in the precision layout", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    const today = dayjs();
    renderPicker({
      enableDatePrecision: true,
      allowedDatePrecisions: ["full", "month", "year"],
      showToday: true,
      maxDate: today,
      onChange,
    });

    await user.click(screen.getByRole("button", { name: "Today" }));

    expect(onChange).toHaveBeenCalledWith({
      calendarType: "gregorian",
      day: today.date(),
      month: today.month() + 1,
      year: today.year(),
      datePrecision: "full",
    });
  });

  it("removes future year, month, and day options at a maximum date", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    renderPicker({
      enableDatePrecision: true,
      allowedDatePrecisions: ["full", "month", "year"],
      maxDate: dayjs("2025-05-10"),
      onChange,
    });
    const selects = document.querySelectorAll(".ant-select");

    for (const [select, boundary, future] of [
      [selects[0], "2025", "2026"],
      [selects[1], "May", "June"],
      [selects[2], "10", "11"],
    ] as const) {
      await user.click(select);
      const option = screen.getByRole("option", { name: boundary });
      expect(screen.queryByText(future)).not.toBeInTheDocument();
      await user.click(option);
      expect(onChange).toHaveBeenCalledExactlyOnceWith({
        calendarType: "gregorian",
        datePrecision: "full",
        year: 2025,
        month: 5,
        day: 10,
      });
      onChange.mockClear();
    }
  });

  it("clears the value when the clear button is clicked", async () => {
    const onChange = vi.fn();
    renderPicker({
      value: { calendarType: "gregorian", day: 15, month: 8, year: 2025 },
      onChange,
    });

    const clearButton = document.querySelector(".ant-picker-clear");
    expect(clearButton).not.toBeNull();
    fireEvent.click(clearButton as Element);

    await waitFor(() => {
      expect(onChange).toHaveBeenCalledWith(null);
    });
  });

  it("keeps a cleared picker empty for required Form validation", async () => {
    const user = userEvent.setup();
    const onFinish = vi.fn();
    const onFinishFailed = vi.fn();
    render(
      <ConfigProvider>
        <AntApp>
          <Form
            initialValues={{
              calendarDate: {
                calendarType: "gregorian",
                day: 15,
                month: 8,
                year: 2025,
              },
            }}
            onFinish={onFinish}
            onFinishFailed={onFinishFailed}
          >
            <Form.Item name="calendarDate" rules={[{ required: true }]}>
              <CalendarDatePicker />
            </Form.Item>
            <Button htmlType="submit">Submit</Button>
          </Form>
        </AntApp>
      </ConfigProvider>,
    );

    const clearButton = document.querySelector(".ant-picker-clear");
    expect(clearButton).not.toBeNull();
    fireEvent.click(clearButton as Element);
    await user.click(screen.getByRole("button", { name: "Submit" }));

    await waitFor(() => expect(onFinishFailed).toHaveBeenCalledOnce());
    expect(onFinish).not.toHaveBeenCalled();
  });

  it("renders with segmented calendar switcher when enabled", () => {
    renderPicker({ enableAlternativeCalendar: true });
    expect(screen.getByText("Gregorian")).toBeInTheDocument();
    expect(screen.getByText("Chinese Lunar")).toBeInTheDocument();
    expect(document.querySelector(".ant-picker")).toBeInTheDocument();
  });

  it("renders with lunar mode when enabled", () => {
    renderPicker({
      enableAlternativeCalendar: true,
      value: { calendarType: "lunar", day: 15, month: 1, year: 2025 },
    });
    expect(screen.getByText("Chinese Lunar")).toBeInTheDocument();
    expect(document.querySelector(".ant-picker")).not.toBeInTheDocument();
    const selects = document.querySelectorAll(".ant-select");
    expect(selects.length).toBe(3);
  });

  it("falls back to gregorian when switching a lunar full date to partial precision", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    renderPicker({
      enableAlternativeCalendar: true,
      enableDatePrecision: true,
      value: {
        calendarType: "lunar",
        day: 15,
        month: 1,
        year: 2025,
        datePrecision: "full",
      },
      onChange,
    });

    await user.click(screen.getByText("Month & year"));
    await waitFor(() => {
      expect(onChange).toHaveBeenCalledWith(
        expect.objectContaining({
          calendarType: "gregorian",
          datePrecision: "month",
          day: null,
          month: 2,
          year: 2025,
        }),
      );
    });
  });

  it("shows preview text when alternative calendar enabled", () => {
    const { unmount } = renderPicker({
      enableAlternativeCalendar: true,
      value: { calendarType: "gregorian", day: 15, month: 3, year: 2025 },
    });
    expect(screen.getByText(/Chinese Lunar:/)).toBeInTheDocument();
    unmount();

    renderPicker({
      enableAlternativeCalendar: true,
      value: { calendarType: "lunar", day: 15, month: 1, year: 2025 },
    });
    expect(screen.getByText(/Gregorian:/)).toBeInTheDocument();
  });

  it("shows 'Not set' year option when enableNoYear is true (lunar mode)", async () => {
    const user = userEvent.setup();
    renderPicker({
      enableAlternativeCalendar: true,
      enableNoYear: true,
      value: { calendarType: "lunar", day: 15, month: 1, year: 2025 },
    });
    expect(screen.getByText("Chinese Lunar")).toBeInTheDocument();
    const selects = document.querySelectorAll(".ant-select");
    await user.click(selects[0]);
    await waitFor(() => {
      expect(screen.getByText("Not set")).toBeInTheDocument();
    });
  });

  it("shows 'Not set' as year value when value.year is null", () => {
    renderPicker({
      enableAlternativeCalendar: true,
      enableNoYear: true,
      value: {
        calendarType: "lunar",
        day: 15,
        month: 1,
        year: null,
        datePrecision: "month_day",
      },
    });
    const yearSelect = document.querySelector(".ant-select");
    expect(yearSelect).toBeTruthy();
    const notSetElements = screen.getAllByText("Not set");
    expect(notSetElements.length).toBeGreaterThanOrEqual(1);
  });

  it("Bug #76: renders year/month/day selects with 'Not set' option when enableNoYear without alt calendar", () => {
    renderPicker({
      enableAlternativeCalendar: false,
      enableNoYear: true,
      value: { calendarType: "gregorian", day: 15, month: 6, year: 2025 },
    });
    const selects = document.querySelectorAll(".ant-select");
    expect(selects.length).toBe(3);
  });

  it("Bug #76: renders year/month/day selects with 'Not set' option for gregorian when alt calendar enabled", () => {
    renderPicker({
      enableAlternativeCalendar: true,
      enableNoYear: true,
      value: { calendarType: "gregorian", day: 15, month: 6, year: 2025 },
    });
    const selects = document.querySelectorAll(".ant-select");
    expect(selects.length).toBe(3);
  });

  it("Bug #76: calls onChange with year=null when 'Not set' selected in gregorian mode", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    renderPicker({
      enableAlternativeCalendar: false,
      enableNoYear: true,
      value: { calendarType: "gregorian", day: 15, month: 6, year: 2025 },
      onChange,
    });
    const selects = document.querySelectorAll(".ant-select");
    await user.click(selects[0]);
    await waitFor(() => {
      expect(screen.getByText("Not set")).toBeInTheDocument();
    });
    await user.click(screen.getByText("Not set"));
    await waitFor(() => {
      expect(onChange).toHaveBeenCalledWith(
        expect.objectContaining({ year: null, datePrecision: "month_day" }),
      );
    });
  });
});

describe("CalendarAwareDatePicker", () => {
  it("renders an empty alternative-calendar picker when the form value is empty", () => {
    render(
      <ConfigProvider>
        <AntApp>
          <CalendarAwareDatePicker enableAlternativeCalendar value={null} />
        </AntApp>
      </ConfigProvider>,
    );

    const input = document.querySelector(
      ".ant-picker-input input",
    ) as HTMLInputElement;
    expect(input.value).toBe("");
    expect(screen.queryByText(/Chinese Lunar:/)).not.toBeInTheDocument();
  });

  it("forwards clear as null in the alternative-calendar path", async () => {
    const onChange = vi.fn();
    render(
      <ConfigProvider>
        <AntApp>
          <CalendarAwareDatePicker
            enableAlternativeCalendar
            allowClear
            value={{
              date: dayjs("2025-08-15"),
              calendarType: "gregorian",
              originalDay: null,
              originalMonth: null,
              originalYear: null,
            }}
            onChange={onChange}
          />
        </AntApp>
      </ConfigProvider>,
    );

    const clearButton = document.querySelector(".ant-picker-clear");
    expect(clearButton).not.toBeNull();
    fireEvent.click(clearButton as Element);

    await waitFor(() => expect(onChange).toHaveBeenCalledWith(null));
  });
});

describe("dates without a lunar preview", () => {
  it("does not show a clamped Gregorian day for an impossible lunar date", async () => {
    const onChange = vi.fn();
    const user = userEvent.setup();
    const { container } = renderPicker({
      enableAlternativeCalendar: true,
      enableDatePrecision: true,
      value: { calendarType: "lunar", year: 2026, month: 4, day: 31 },
      onChange,
    });
    const fields = container.querySelectorAll(".ant-select");
    expect(fields[2]).toHaveTextContent("31");
    expect(screen.queryByText(/Gregorian:/)).not.toBeInTheDocument();
    await user.click(screen.getByText("Gregorian"));
    expect(onChange).not.toHaveBeenCalled();
    await user.click(fields[2]);
    await user.click(await screen.findByTitle("1"));
    expect(onChange).toHaveBeenCalledWith({
      calendarType: "lunar",
      year: 2026,
      month: 4,
      day: 1,
      datePrecision: "full",
    });
  });

  it.each([
    { year: 1, month: 1, day: 10, alternative: true },
    { year: 1582, month: 10, day: 10, alternative: true },
    { year: 1999, month: 4, day: 31, alternative: true },
    { year: 1582, month: 10, day: 10, alternative: false },
    { year: 1999, month: 4, day: 31, alternative: false },
  ])(
    "keeps the entered fields editable for %o",
    async ({ year, month, day, alternative }) => {
      const onChange = vi.fn();
      const user = userEvent.setup();
      const { container } = renderPicker({
        enableAlternativeCalendar: alternative,
        enableDatePrecision: true,
        value: { calendarType: "gregorian", year, month, day },
        onChange,
      });
      const fields = container.querySelectorAll(".ant-select");
      expect(fields[0]).toHaveTextContent(String(year));
      expect(fields[2]).toHaveTextContent(String(day));
      expect(screen.queryByText(/Chinese Lunar:/)).not.toBeInTheDocument();
      if (alternative) {
        await user.click(screen.getByText("Chinese Lunar"));
      }
      expect(onChange).not.toHaveBeenCalled();
      await user.click(fields[2]);
      await user.click(await screen.findByRole("option", { name: "1" }));
      expect(onChange).toHaveBeenCalledWith({
        calendarType: "gregorian",
        year,
        month,
        day: 1,
        datePrecision: "full",
      });
    },
  );
});

describe("calendar changes at a maximum date", () => {
  it.each([
    { action: "Gregorian", precision: "full", day: 17 },
    { action: "Month & year", precision: "month", day: null },
  ])(
    "keeps the converted month when choosing $action",
    async ({ action, precision, day }) => {
      const user = userEvent.setup();
      const onChange = vi.fn();
      renderPicker({
        enableAlternativeCalendar: true,
        enableDatePrecision: true,
        value: { calendarType: "lunar", year: 2026, month: 1, day: 1 },
        maxDate: dayjs("2026-02-17"),
        onChange,
      });
      await user.click(screen.getByText(action));
      expect(onChange).toHaveBeenCalledExactlyOnceWith({
        calendarType: "gregorian",
        datePrecision: precision,
        year: 2026,
        month: 2,
        day,
      });
    },
  );

  it("clips a future Gregorian value to the lunar maximum when switching calendars", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    renderPicker({
      enableAlternativeCalendar: true,
      enableDatePrecision: true,
      value: { calendarType: "gregorian", year: 2026, month: 2, day: 18 },
      maxDate: dayjs("2026-02-17"),
      onChange,
    });
    await user.click(screen.getByText("Chinese Lunar"));
    expect(onChange).toHaveBeenCalledExactlyOnceWith({
      calendarType: "lunar",
      datePrecision: "full",
      year: 2026,
      month: 1,
      day: 1,
    });
  });
});

describe("persistable calendar conversions", () => {
  it("checks both ends of a conversion without rejecting yearless dates", async () => {
    const first = { year: 1, month: 1, day: 10 };
    expect
      .soft(tryConvertCalendarDate("gregorian", "lunar", first))
      .toBeUndefined();
    const lunar = { year: 1, month: 1, day: 1 };
    const solar = tryConvertCalendarDate("lunar", "gregorian", lunar);
    expect(solar).toBeDefined();
    expect(tryConvertCalendarDate("gregorian", "lunar", solar!)).toEqual(lunar);
    const rule = calendarDateRule("year", "lunar");
    for (const year of [0, 10000]) {
      const date = { ...lunar, year, calendarType: "lunar" } as const;
      expect
        .soft(tryConvertCalendarDate("lunar", "gregorian", date))
        .toBeUndefined();
      await expect.soft(rule.validator(null, date)).rejects.toThrow();
    }
    await expect(
      rule.validator(null, {
        calendarType: "lunar",
        year: 9999,
        month: 12,
        day: 30,
      }),
    ).rejects.toThrow();
    await expect(
      rule.validator(null, {
        ...lunar,
        calendarType: "lunar",
        year: null,
        datePrecision: "month_day",
      }),
    ).resolves.toBeUndefined();
  });
});
