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
  const add = await screen.findAllByRole("button", { name: /add/i });
  expect(add).toHaveLength(2);
  for (const button of add) {
    // A date dialog is available only after the initial preferences read.
    await waitFor(() => expect(button).toBeEnabled());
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
  it(
    Module.name + " respects the initial layout lock after preferences load",
    async () => {
      list.mockResolvedValue({
        data: [
          {
            id: 21,
            label: "Trip",
            year: 2025,
            month: 2,
            day: 3,
            type: "one_time",
          },
        ],
      });
      const client = new QueryClient();
      const card = (pending: boolean) => (
        <QueryClientProvider client={client}>
          <ConfigProvider componentDisabled={pending}>
            <App>
              <MemoryRouter>
                <Module vaultId="garden" contactId="cedar" />
              </MemoryRouter>
            </App>
          </ConfigProvider>
        </QueryClientProvider>
      );
      // Prime the same preferences cache used by the temporary layout.
      const view = render(card(false));
      const add = () => screen.getByRole("button", { name: /add/i });
      const edit = () => screen.getByRole("button", { name: "edit" });
      await waitFor(() => expect(edit()).toBeEnabled());
      expect(add()).toBeEnabled();
      view.rerender(card(true));
      expect.soft(add()).toBeDisabled();
      expect(edit()).toBeDisabled();
      view.rerender(card(false));
      expect(add()).toBeEnabled();
      expect(edit()).toBeEnabled();
      expect(reserve).not.toHaveBeenCalled();
    },
  );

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

for (const Module of [ImportantDatesModule, RemindersModule]) {
  it.each(["failed", "abandoned"])(
    Module.name + " keeps the post-save refresh when reopening is %s",
    async (outcome) => {
      const original = {
        id: 21,
        label: "Trip",
        year: 2025,
        month: 2,
        day: 3,
        type: "one_time",
      };
      const refresh = validationGate();
      const opening = validationGate();
      const client = new QueryClient();
      list.mockResolvedValue({ data: [original] });
      const moduleView = (active: boolean) => (
        <QueryClientProvider client={client}>
          <ConfigProvider theme={{ token: { motion: false } }}>
            <App>
              <MemoryRouter>
                {active && <Module vaultId="garden" contactId="cedar" />}
              </MemoryRouter>
            </App>
          </ConfigProvider>
        </QueryClientProvider>
      );
      const { rerender } = render(moduleView(true));
      const edit = await screen.findByRole("button", { name: "edit" });
      fireEvent.click(edit);
      const input = await screen.findByDisplayValue("Trip");
      const dialog = within(screen.getByRole("dialog"));
      fireEvent.change(input, { target: { value: "Rescheduled" } });
      list.mockImplementationOnce(async () => {
        await refresh.promise;
        return { data: [{ ...original, label: "Rescheduled" }] };
      });
      fireEvent.click(dialog.getByRole("button", { name: "OK" }));
      await waitFor(() => expect(list).toHaveBeenCalledTimes(3));
      expect(update).toHaveBeenCalledTimes(1);
      // Switch sections while the mutation awaits invalidation.
      rerender(moduleView(false));
      await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

      // Reopen while the save's list read is still in flight. The independent
      // read may fail or lose ownership to an Add dialog before it completes.
      list.mockImplementationOnce(async () => {
        await opening.promise;
        if (outcome === "failed") throw new Error("read interrupted");
        return { data: [original] };
      });
      rerender(moduleView(true));
      fireEvent.click(await screen.findByRole("button", { name: "edit" }));
      await waitFor(() => expect(list).toHaveBeenCalledTimes(4));
      if (outcome === "abandoned") {
        fireEvent.click(screen.getByText("Add"));
        const create = within(await screen.findByRole("dialog"));
        fireEvent.click(create.getByRole("button", { name: "Cancel" }));
      }
      await act(async () => opening.resolve());
      await act(async () => refresh.resolve());
      await waitFor(() => expect(client.isFetching()).toBe(0));
      expect(await screen.findByText("Rescheduled")).toBeVisible();
      expect(screen.queryByText("Trip")).toBeNull();
      expect(screen.queryByRole("dialog")).toBeNull();
      expect(update).toHaveBeenCalledTimes(1);
    },
  );
}
