import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  act,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { App, ConfigProvider } from "antd";
import { MemoryRouter } from "react-router-dom";
import { afterEach, expect, it, vi } from "vitest";
import * as calendar from "@/components/calendarDatePickerValue";
import ImportantDatesModule from "@/pages/contact/modules/ImportantDatesModule";
import RemindersModule from "@/pages/contact/modules/RemindersModule";

const { reserve, update, list } = vi.hoisted(() => ({
  reserve: vi.fn(async () => ({ data: { submission_id: "approved" } })),
  update: vi.fn(async () => ({ data: {} })),
  list: vi.fn(),
}));

vi.mock("@/api", () => ({
  api: {
    contacts: { contactsProfileSubmissionsCreate: reserve },
    importantDates: { contactsDatesList: list, contactsDatesUpdate: update },
    reminders: { contactsRemindersList: list, contactsRemindersUpdate: update },
    preferences: { preferencesList: async () => ({ data: {} }) },
    vaultSettings: { settingsDateTypesList: async () => ({ data: [] }) },
  },
}));

afterEach(() => {
  vi.restoreAllMocks();
  vi.clearAllMocks();
});

function validationGate() {
  let resolve!: () => void;
  const promise = new Promise<void>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

it("mounts only the active calendar dialog and removes it after closing", async () => {
  list.mockResolvedValue({ data: [] });
  render(
    <QueryClientProvider client={new QueryClient()}>
      <ConfigProvider>
        <App>
          <MemoryRouter>
            <ImportantDatesModule vaultId="garden" contactId="cedar" />
            <RemindersModule vaultId="garden" contactId="cedar" />
          </MemoryRouter>
        </App>
      </ConfigProvider>
    </QueryClientProvider>,
  );
  const add = await screen.findAllByText("Add");
  expect(add).toHaveLength(2);
  for (const button of add) {
    fireEvent.click(button);
    const dialog = await screen.findByRole("dialog");
    // Include hidden shells, whose submit buttons still target a form ID.
    expect(screen.getAllByRole("dialog", { hidden: true })).toHaveLength(1);
    const fields = within(dialog);
    const input = fields.getByRole("textbox");
    fireEvent.click(fields.getByRole("button", { name: "Cancel" }));
    expect(input).not.toBeInTheDocument();
    // jsdom does not finish CSS animations on its own.
    await waitFor(() => expect(dialog).toHaveClass("ant-zoom-leave-active"));
    fireEvent.transitionEnd(dialog);
    await waitFor(() => expect(dialog).not.toBeInTheDocument());
  }
  expect(reserve).not.toHaveBeenCalled();
});

for (const Module of [ImportantDatesModule, RemindersModule]) {
  it.each([0, 1])(
    Module.name + " discards pending validation on reopening row %i",
    async (next) => {
      const rows = [
        {
          id: 21,
          label: "Trip",
          year: 2025,
          month: 2,
          day: 3,
          type: "one_time",
          remind_me: false,
        },
        {
          id: 34,
          label: "Visit",
          year: 2026,
          month: 3,
          day: 7,
          type: "recurring_week",
          remind_me: true,
        },
      ];
      list.mockResolvedValue({ data: rows });
      const entered = validationGate();
      const release = validationGate();
      const rule = calendar.calendarDateRule;
      vi.spyOn(calendar, "calendarDateRule").mockImplementation((...args) => {
        const { validator } = rule(...args);
        return {
          async validator(...values) {
            await validator(...values);
            entered.resolve();
            await release.promise;
          },
        };
      });

      render(
        <QueryClientProvider client={new QueryClient()}>
          <ConfigProvider theme={{ token: { motion: false } }}>
            <App>
              <MemoryRouter>
                <Module vaultId="garden" contactId="cedar" />
              </MemoryRouter>
            </App>
          </ConfigProvider>
        </QueryClientProvider>,
      );
      const edit = await screen.findAllByRole("button", { name: "edit" });
      fireEvent.click(edit[0]);
      const original = within(await screen.findByRole("dialog"));
      fireEvent.change(original.getByRole("textbox"), {
        target: { value: "Discard" },
      });
      fireEvent.click(original.getByRole("button", { name: "OK" }));
      await entered.promise;
      fireEvent.click(original.getByRole("button", { name: "Cancel" }));
      fireEvent.click(edit[next]);
      const row = rows[next];
      const label = await screen.findByDisplayValue(row.label);
      const current = within(screen.getByRole("dialog"));
      await waitFor(() =>
        expect(current.getByText(String(row.year))).toBeVisible(),
      );
      expect(current.getByText(String(row.day))).toBeVisible();
      if (Module === ImportantDatesModule) {
        expect(current.getByRole("switch")).toHaveAttribute(
          "aria-checked",
          String(row.remind_me),
        );
      } else {
        expect(current.getByText(next ? "Weekly" : "One time")).toBeVisible();
      }
      await act(async () => release.resolve());
      expect(reserve).not.toHaveBeenCalled();
      expect(update).not.toHaveBeenCalled();
      expect(label).toHaveValue(row.label);
      fireEvent.change(label, { target: { value: "Confirmed" } });
      fireEvent.click(current.getByRole("button", { name: "OK" }));
      await waitFor(() => expect(update).toHaveBeenCalledTimes(1));
      expect(reserve).toHaveBeenCalledTimes(1);
      expect(update).toHaveBeenCalledWith(
        "garden",
        "cedar",
        row.id,
        expect.objectContaining({
          label: "Confirmed",
          year: row.year,
          month: row.month,
          day: row.day,
          changed_fields: ["label"],
        }),
      );
    },
  );
}
