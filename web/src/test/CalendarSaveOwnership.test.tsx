import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, expect, it, vi } from "vitest";
import { useImportantDateMutations } from "@/pages/contact/modules/useImportantDateMutations";
import { useReminderMutations } from "@/pages/contact/modules/useReminderMutations";
import { advanceAuthenticationSubjectRevision } from "@/utils/authenticationSubjectRevision";

const { reserve, send, message } = vi.hoisted(() => ({
  reserve: vi.fn(),
  send: vi.fn(),
  message: { success: vi.fn(), error: vi.fn() },
}));
vi.mock("@/api", () => ({
  api: {
    contacts: { contactsProfileSubmissionsCreate: reserve },
    importantDates: { contactsDatesCreate: send },
    reminders: { contactsRemindersCreate: send },
  },
}));
vi.mock("antd", () => ({ App: { useApp: () => ({ message }) } }));
afterEach(() => {
  vi.resetAllMocks();
});

function editor() {
  const client = new QueryClient();
  const scope = { vaultId: "garden", contactId: "river" };
  const closeSaveForm = vi.fn();
  const config = { scope, closeSaveForm };
  const { result, rerender } = renderHook(
    () => ({
      date: useImportantDateMutations(config),
      reminder: useReminderMutations(config),
    }),
    {
      wrapper: ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      ),
    },
  );
  function submit(
    kind: "date" | "reminder",
    day: number,
    source = { ...scope },
  ) {
    const date = { year: 2027, month: 4, day };
    return result.current[kind].saveMutation.mutateAsync({
      kind: "create",
      source,
      values: {
        label: "Annual",
        frequency: "recurring_year",
        calendarDate: {
          ...date,
          calendarType: "gregorian",
          datePrecision: "full",
        },
      },
      request: {
        ...date,
        label: "Annual",
        date_precision: "full",
        calendar_type: "gregorian",
      },
      affectedScopes: { vaultIds: [scope.vaultId], contacts: [scope] },
      listQueryKey: [
        "vaults",
        scope.vaultId,
        "contacts",
        scope.contactId,
        kind === "date" ? "important-dates" : "reminders",
      ],
    });
  }
  return { client, submit, rerender, closeSaveForm };
}

function gate() {
  let release!: () => void;
  const blocked = new Promise<void>((resolve) => {
    release = resolve;
  });
  return { blocked, release };
}

for (const kind of ["date", "reminder"] as const) {
  it.each([true, false])(
    `keeps a pre-save vault read stale after ${kind} creation, acknowledged=%s`,
    async (acknowledged) => {
      const { client, submit, closeSaveForm } = editor();
      const queryKey = ["vaults", "garden", "calendar", "2027"];
      const prior = gate();
      client.setQueryData(queryKey, [{ day: 1 }]);
      const old = client
        .fetchQuery({
          queryKey,
          queryFn: async () => {
            await prior.blocked;
            return [{ day: 1 }];
          },
        })
        .catch((error) => error);
      reserve.mockResolvedValue({ data: { submission_id: "reserved" } });
      if (!acknowledged)
        send.mockRejectedValueOnce({ code: "NETWORK_ERROR", message: "lost" });
      await act(async () => {
        const saved = submit(kind, 12);
        if (acknowledged) await saved;
        else
          await expect(saved).rejects.toMatchObject({ code: "NETWORK_ERROR" });
      });
      prior.release();
      await old;
      expect(client.getQueryState(queryKey)?.isInvalidated).toBe(true);
      expect(closeSaveForm).toHaveBeenCalledTimes(acknowledged ? 1 : 0);
      expect(send).toHaveBeenCalledOnce();
    },
  );

  for (const changed of [false, true]) {
    it(`keeps queued ${kind} with the submitting editor (changed=${changed})`, async () => {
      const { submit, rerender, closeSaveForm } = editor();
      const first = gate(),
        finish = gate();
      reserve.mockResolvedValue({ data: { submission_id: "reserved" } });
      send.mockImplementationOnce(() => {
        first.release();
        return finish.blocked;
      });
      await act(async () => {
        const original = submit("date", 11);
        await first.blocked;
        const queued = submit(kind, 12);
        if (changed) {
          advanceAuthenticationSubjectRevision();
          rerender();
        }
        finish.release();
        await Promise.allSettled([original, queued]);
      });
      expect(send.mock.calls.map((call) => call[2].day)).toEqual(
        changed ? [11] : [11, 12],
      );
      expect(reserve).toHaveBeenCalledTimes(changed ? 1 : 2);
      expect(closeSaveForm).toHaveBeenCalledTimes(changed ? 0 : 2);
      expect(message.success).toHaveBeenCalledTimes(changed ? 0 : 2);
      expect(message.error).not.toHaveBeenCalled();
    });
  }

  it(`does not use a late ${kind} reservation after changing editor`, async () => {
    const { submit, closeSaveForm } = editor();
    const first = gate(),
      finish = gate();
    reserve.mockImplementationOnce(async () => {
      first.release();
      await finish.blocked;
      return { data: { submission_id: "previous" } };
    });
    await act(async () => {
      const original = submit(kind, 12);
      await first.blocked;
      advanceAuthenticationSubjectRevision();
      finish.release();
      await Promise.allSettled([original]);
    });
    expect(send).not.toHaveBeenCalled();
    expect(closeSaveForm).not.toHaveBeenCalled();
    expect(message.success).not.toHaveBeenCalled();
    expect(message.error).not.toHaveBeenCalled();
  });
}

for (const kind of ["date", "reminder"] as const) {
  it.each(["CONFLICT", "NOT_FOUND"])(
    `protects linked reads and closes the stale ${kind} on %s`,
    async (code) => {
      const { client, submit, closeSaveForm } = editor();
      const contact = ["vaults", "garden", "contacts", "river"];
      const keys = [
        [...contact, "important-dates"],
        [...contact, "reminders"],
        ["vaults", "garden", "calendar", "2027"],
        ["vaults", "garden", "reminders"],
      ];
      const other = [
        "vaults",
        "garden",
        "contacts",
        "other",
        "important-dates",
      ];
      client.setQueryData(other, []);
      const prior = gate();
      const reads = keys.map((queryKey) => {
        client.setQueryData(queryKey, [{ day: 1 }]);
        return client
          .fetchQuery({
            queryKey,
            queryFn: async () => {
              await prior.blocked;
              return [{ day: 2 }];
            },
          })
          .catch((error) => error);
      });
      reserve.mockResolvedValue({ data: { submission_id: "reserved" } });
      send.mockRejectedValue({ code });
      const source = { vaultId: "garden", contactId: "river" };
      await act(async () => {
        const first = submit(kind, 3, source);
        const queued = submit(kind, 4, source);
        await expect(first).rejects.toMatchObject({ code });
        await expect(queued).rejects.toBeDefined();
      });
      prior.release();
      await Promise.all(reads);
      expect(
        keys.map((key) => client.getQueryState(key)?.isInvalidated),
      ).toEqual([true, true, true, true]);
      for (const key of keys)
        expect(client.getQueryData(key)).toEqual([{ day: 1 }]);
      expect(client.getQueryState(other)?.isInvalidated).toBe(false);
      expect(closeSaveForm).toHaveBeenCalledOnce();
      expect(send).toHaveBeenCalledOnce();
      expect(reserve).toHaveBeenCalledOnce();
    },
  );
}

it.each([false, true])(
  "resolves a lost birthday correction before another edit, changed=%s",
  async (changed) => {
    const { submit, closeSaveForm } = editor();
    const source = { vaultId: "garden", contactId: "river" };
    const duplicate = {
      code: "CONFLICT",
      details: { reason: "IMPORTANT_DATE_SINGLETON" },
    };
    reserve
      .mockResolvedValueOnce({ data: { submission_id: "original" } })
      .mockResolvedValueOnce({
        data: { submission_id: "resolved", previous_committed: false },
      });
    send
      .mockRejectedValueOnce(duplicate)
      .mockRejectedValueOnce({ code: "NETWORK_ERROR" })
      .mockResolvedValueOnce({});
    await act(async () => {
      await expect(submit("date", 1, source)).rejects.toEqual(duplicate);
      await expect(submit("date", 2, source)).rejects.toMatchObject({
        code: "NETWORK_ERROR",
      });
      expect(closeSaveForm).not.toHaveBeenCalled();
      expect(reserve).toHaveBeenCalledOnce();
      await submit("date", changed ? 3 : 2, source);
    });
    expect(reserve).toHaveBeenCalledTimes(changed ? 2 : 1);
    if (changed)
      expect(reserve).toHaveBeenLastCalledWith(
        "garden",
        "river",
        expect.objectContaining({ previous_submission_id: "original" }),
      );
    expect(
      send.mock.calls.map(([, , request]) => [
        request.day,
        request.submission_id,
      ]),
    ).toEqual([
      [1, "original"],
      [2, "original"],
      changed ? [3, "resolved"] : [2, "original"],
    ]);
    expect(closeSaveForm).toHaveBeenCalledExactlyOnceWith(source);
  },
);

for (const kind of ["date", "reminder"] as const) {
  it.each(["VALIDATION_ERROR", "BAD_REQUEST"])(
    `preserves the ${kind} order after %s and resolves a lost correction`,
    async (code) => {
      const { submit, closeSaveForm } = editor();
      const source = { vaultId: "garden", contactId: "river" };
      reserve
        .mockResolvedValueOnce({ data: { submission_id: "original" } })
        .mockResolvedValue({ data: { submission_id: "resolved" } });
      send
        .mockRejectedValueOnce({ code })
        .mockRejectedValueOnce({ code: "NETWORK_ERROR" })
        .mockResolvedValueOnce({});
      await act(async () => {
        await expect(submit(kind, 1, source)).rejects.toMatchObject({ code });
        await expect(submit(kind, 2, source)).rejects.toMatchObject({
          code: "NETWORK_ERROR",
        });
        expect(closeSaveForm).not.toHaveBeenCalled();
        expect(reserve).toHaveBeenCalledOnce();
        await submit(kind, 3, source);
      });
      expect(reserve).toHaveBeenCalledTimes(2);
      expect(reserve).toHaveBeenLastCalledWith(
        "garden",
        "river",
        expect.objectContaining({ previous_submission_id: "original" }),
      );
      expect(
        send.mock.calls.map(([, , request]) => [
          request.day,
          request.submission_id,
        ]),
      ).toEqual([
        [1, "original"],
        [2, "original"],
        [3, "resolved"],
      ]);
      expect(closeSaveForm).toHaveBeenCalledExactlyOnceWith(source);
    },
  );
}
