import { describe, expect, it } from "vitest";
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expectSnapshotRefresh } from "./calendarSnapshotTestSupport";
import { mockReminders } from "./remindersModuleTestFixtures";
import {
  apiMock,
  appMessageMock,
  completePendingSave,
  expectInvalidatedKeys,
  mutationMock,
  reminderAndCalendarKeys,
  reminderCreateKeys,
  renderRemindersModule,
  setReminderQueryResult,
} from "./remindersModuleTestHarness";

async function submitReminder(label: string): Promise<void> {
  const user = userEvent.setup();
  await user.click(screen.getByText("Add"));
  await user.type(
    await screen.findByRole("textbox", { name: /label/i }),
    label,
  );
  await user.click(screen.getByTestId("reminder-full-date"));
  await user.click(screen.getByRole("combobox", { name: /frequency/i }));
  await user.click(await screen.findByTitle("Yearly"));
  await user.click(screen.getByRole("button", { name: /ok|save/i }));
  await waitFor(() =>
    expect(apiMock.reminders.contactsRemindersCreate).toHaveBeenCalled(),
  );
}

describe("RemindersModule save mutations", () => {
  it.each(["recurring_year", "recurring_month", "recurring_week"])(
    "leaves the latest interval to the server when editing a %s reminder",
    async (type) => {
      const user = userEvent.setup();
      const reminder = { ...mockReminders[0], type, frequency_number: 2 };
      setReminderQueryResult({ data: [reminder], isLoading: false });
      renderRemindersModule();
      await user.click(screen.getByRole("button", { name: "edit" }));
      await user.click(screen.getByRole("button", { name: /ok|save/i }));
      await waitFor(() =>
        expect(apiMock.reminders.contactsRemindersUpdate).toHaveBeenCalledWith(
          "v1",
          "c1",
          reminder.id,
          {
            submission_id: "calendar-save",
            changed_fields: [],
            type,
            label: reminder.label,
            calendar_type: "gregorian",
            year: 2025,
            month: 3,
            day: 15,
          },
        ),
      );
    },
  );

  it.each([false, true])(
    "adds a date to an undated import only when picked (picked=%s)",
    async (picked) => {
      const user = userEvent.setup();
      const reminder = {
        ...mockReminders[0],
        day: null,
        month: null,
        year: null,
        type: "recurring_week",
      };
      setReminderQueryResult({ data: [reminder], isLoading: false });
      renderRemindersModule();
      await user.click(screen.getByRole("button", { name: "edit" }));
      const label = await screen.findByRole("textbox", { name: /label/i });
      await user.clear(label);
      await user.type(label, "Visit");
      if (picked) await user.click(screen.getByTestId("reminder-full-date"));
      await user.click(screen.getByRole("button", { name: /ok|save/i }));
      await waitFor(() =>
        expect(apiMock.reminders.contactsRemindersUpdate).toHaveBeenCalledWith(
          "v1",
          "c1",
          reminder.id,
          {
            submission_id: "calendar-save",
            changed_fields: picked ? ["date", "label"] : ["label"],
            label: "Visit",
            type: "recurring_week",
            ...(picked && {
              calendar_type: "gregorian",
              year: 2026,
              month: 3,
              day: 15,
            }),
          },
        ),
      );
    },
  );

  it("keeps a full lunar reminder projected into the next Gregorian year", async () => {
    const user = userEvent.setup();
    const reminder = {
      ...mockReminders[1],
      year: 2026,
      month: 2,
      day: 2,
      original_month: 12,
      original_year: null,
    };
    setReminderQueryResult({ data: [reminder], isLoading: false });
    renderRemindersModule();
    await user.click(screen.getByRole("button", { name: "edit" }));
    await user.click(screen.getByRole("button", { name: /ok|save/i }));
    await waitFor(() =>
      expect(apiMock.reminders.contactsRemindersUpdate).toHaveBeenCalledWith(
        "v1",
        "c1",
        reminder.id,
        {
          submission_id: "calendar-save",
          changed_fields: [],
          calendar_type: "lunar",
          original_year: 2025,
          original_month: 12,
          original_day: 15,
          year: 2026,
          month: 2,
          day: 2,
          label: reminder.label,
          type: "recurring_year",
        },
      ),
    );
  });

  it.each([8, -6])(
    "preserves yearless lunar month %i on an unchanged edit",
    async (month) => {
      const user = userEvent.setup();
      const reminder = {
        ...mockReminders[1],
        year: null,
        month: month === 8 ? 9 : 7,
        day: month === 8 ? 12 : 16,
        original_year: null,
        original_month: month,
      };
      setReminderQueryResult({ data: [reminder], isLoading: false });
      renderRemindersModule();
      await user.click(screen.getByRole("button", { name: "edit" }));
      await user.click(screen.getByRole("button", { name: /ok|save/i }));
      await waitFor(() =>
        expect(apiMock.reminders.contactsRemindersUpdate).toHaveBeenCalledWith(
          "v1",
          "c1",
          reminder.id,
          {
            submission_id: "calendar-save",
            changed_fields: [],
            calendar_type: "lunar",
            original_month: month,
            original_day: 15,
            month,
            day: 15,
            label: reminder.label,
            type: "recurring_year",
          },
        ),
      );
    },
  );

  it("invalidates Reminder, Calendar, and Feed prefixes when create succeeds", async () => {
    const expectedKey = [
      "vaults",
      "101",
      "contacts",
      "202",
      "reminders",
    ] as const;
    renderRemindersModule({ vaultId: 101, contactId: 202 });

    expect(mutationMock.queryKey).toHaveBeenCalledWith(expectedKey);
    await submitReminder("New Reminder");
    await completePendingSave();

    expect(mutationMock.saveExecution).toHaveBeenCalledWith(
      expect.objectContaining({ kind: "create" }),
    );
    expectInvalidatedKeys(reminderCreateKeys);
    expect(appMessageMock.success).toHaveBeenCalledWith("Reminder added");
  });

  it("keeps create routing and invalidation scoped to the submitted contact after rerender", async () => {
    const { rerenderModule } = renderRemindersModule({
      vaultId: 101,
      contactId: 202,
    });

    await submitReminder("Original Contact Reminder");
    rerenderModule({ vaultId: 404, contactId: 505 });
    await completePendingSave();

    expect(apiMock.reminders.contactsRemindersCreate).toHaveBeenCalledWith(
      "101",
      "202",
      expect.objectContaining({ label: "Original Contact Reminder" }),
    );
    expect(mutationMock.saveExecution).toHaveBeenCalledWith(
      expect.objectContaining({
        source: { vaultId: "101", contactId: "202" },
        listQueryKey: ["vaults", "101", "contacts", "202", "reminders"],
        affectedScopes: {
          vaultIds: ["101"],
          contacts: [{ vaultId: "101", contactId: "202" }],
        },
      }),
    );
    expectInvalidatedKeys(reminderCreateKeys);
  });

  it("discards an unsaved draft when the contact changes", async () => {
    const user = userEvent.setup();
    const { rerenderModule } = renderRemindersModule({
      vaultId: 101,
      contactId: 202,
    });
    await user.click(screen.getByText("Add"));
    await user.type(
      await screen.findByRole("textbox", { name: /label/i }),
      "Previous contact",
    );
    rerenderModule({ vaultId: 101, contactId: 303 });
    expect(screen.queryByRole("dialog")).toBeNull();
    await user.click(screen.getByText("Add"));
    expect(await screen.findByRole("textbox", { name: /label/i })).toHaveValue(
      "",
    );
    expect(apiMock.reminders.contactsRemindersCreate).not.toHaveBeenCalled();
  });

  it("keeps an update operation after cancellation rerenders pending save options", async () => {
    const user = userEvent.setup();
    let resolveUpdate: (() => void) | undefined;
    setReminderQueryResult({ data: [mockReminders[0]], isLoading: false });
    apiMock.reminders.contactsRemindersUpdate.mockImplementation(
      () =>
        new Promise((resolve) => {
          resolveUpdate = () => resolve({ data: {} });
        }),
    );
    renderRemindersModule({ vaultId: 101, contactId: 202 });

    await user.click(screen.getByRole("button", { name: "edit" }));
    expectSnapshotRefresh(mutationMock.invalidateQueries, "important-dates");
    await user.click(screen.getByRole("button", { name: /ok|save/i }));
    await waitFor(() =>
      expect(apiMock.reminders.contactsRemindersUpdate).toHaveBeenCalled(),
    );
    await user.click(screen.getByRole("button", { name: /cancel/i }));

    await user.click(screen.getByText("Add"));
    await user.type(
      await screen.findByRole("textbox", { name: /label/i }),
      "Reopened draft",
    );

    if (resolveUpdate === undefined) {
      throw new Error("expected the reminder update request to be pending");
    }
    resolveUpdate();
    await completePendingSave();
    expect(screen.getByDisplayValue("Reopened draft")).toBeInTheDocument();

    expectInvalidatedKeys(reminderAndCalendarKeys);
    expect(appMessageMock.success).toHaveBeenCalledWith("Reminder updated");
    expect(mutationMock.saveExecution).toHaveBeenCalledWith(
      expect.objectContaining({ kind: "update", id: 1 }),
    );
  });

  it("keeps update routing and invalidation scoped to the submitted contact after rerender", async () => {
    const user = userEvent.setup();
    let resolveUpdate: (() => void) | undefined;
    setReminderQueryResult({ data: [mockReminders[0]], isLoading: false });
    apiMock.reminders.contactsRemindersUpdate.mockImplementation(
      () =>
        new Promise((resolve) => {
          resolveUpdate = () => resolve({ data: {} });
        }),
    );
    const { rerenderModule } = renderRemindersModule({
      vaultId: 101,
      contactId: 202,
    });

    await user.click(screen.getByRole("button", { name: "edit" }));
    expectSnapshotRefresh(mutationMock.invalidateQueries, "important-dates");
    await user.click(screen.getByRole("button", { name: /ok|save/i }));
    await waitFor(() =>
      expect(apiMock.reminders.contactsRemindersUpdate).toHaveBeenCalled(),
    );
    rerenderModule({ vaultId: 404, contactId: 505 });

    if (resolveUpdate === undefined) {
      throw new Error("expected the reminder update request to be pending");
    }
    resolveUpdate();
    await completePendingSave();

    expect(apiMock.reminders.contactsRemindersUpdate).toHaveBeenCalledWith(
      "101",
      "202",
      1,
      expect.any(Object),
    );
    expectInvalidatedKeys(reminderAndCalendarKeys);
  });
});
