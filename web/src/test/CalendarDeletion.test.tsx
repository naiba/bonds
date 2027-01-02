import {
  QueryClient,
  QueryClientProvider,
  QueryObserver,
} from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, expect, it, vi } from "vitest";
import { prepareCalendarSnapshot } from "@/pages/contact/modules/useCalendarSubmission";
import { useCalendarDeletion } from "@/pages/contact/modules/useCalendarDeletion";
import { advanceAuthenticationSubjectRevision } from "@/utils/authenticationSubjectRevision";
import { queryKeyPrefixes } from "@/utils/queryInvalidation";

const { reserve, remove, message } = vi.hoisted(() => ({
  reserve: vi.fn(),
  remove: vi.fn(),
  message: { success: vi.fn(), error: vi.fn() },
}));
vi.mock("@/api", () => ({
  api: {
    contacts: { contactsProfileSubmissionsCreate: reserve },
    importantDates: { contactsDatesDelete: remove },
    reminders: { contactsRemindersDelete: remove },
  },
}));
vi.mock("antd", () => ({ App: { useApp: () => ({ message }) } }));

afterEach(() => {
  vi.restoreAllMocks();
  vi.resetAllMocks();
});

function setup(kind: "date" | "reminder" = "date") {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const source = { vaultId: "garden", contactId: "oak" };
  const listQueryKey = (
    kind === "date" ? queryKeyPrefixes.calendar : queryKeyPrefixes.reminder
  ).contact(source);
  const current = () => client.getQueryData(listQueryKey);
  const rows = [
    { id: 1, day: 1 },
    { id: 2, day: 2 },
  ];
  client.setQueryData(listQueryKey, rows);
  reserve
    .mockResolvedValueOnce({ data: { submission_id: "first" } })
    .mockResolvedValue({ data: { submission_id: "second" } });
  const { result, rerender } = renderHook(
    () => useCalendarDeletion(kind, { ...source }),
    {
      wrapper: ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      ),
    },
  );
  const send = () =>
    act(() =>
      result.current.mutate({
        id: 1,
        kind: "delete",
        source: { ...source },
        listQueryKey,
        affectedScopes: { vaultIds: ["garden"], contacts: [source] },
      }),
    );
  const failed = async (n = 1) =>
    waitFor(() => expect(message.error).toHaveBeenCalledTimes(n));
  const success = async () =>
    waitFor(() => expect(message.success).toHaveBeenCalledOnce());
  const keys = () =>
    remove.mock.calls.map((call) => call[3].headers["Idempotency-Key"]);
  return {
    send,
    failed,
    success,
    keys,
    current,
    client,
    rows,
    listQueryKey,
    rerender,
    source,
  };
}

it("recovers a lost DELETE without letting an old read revive the removed row", async () => {
  const {
    send,
    failed,
    success,
    keys,
    current,
    client,
    rows,
    listQueryKey,
    rerender,
  } = setup();
  remove.mockRejectedValueOnce({ code: "NETWORK_ERROR", message: "lost" });
  send();
  await failed();
  expect(current()).toEqual(rows);
  rerender();
  let finish!: () => void;
  const read = client
    .fetchQuery({
      queryKey: listQueryKey,
      queryFn: () =>
        new Promise((resolve) => {
          finish = () => resolve(rows);
        }),
    })
    .catch((error) => error);
  send();
  await success();
  finish();
  await read;
  expect(keys()).toEqual(["first", "first"]);
  expect(reserve).toHaveBeenCalledOnce();
  expect(current()).toEqual([rows[1]]);
});

it("keeps a failed reservation out of the retry and ignores a late response for a signed-out subject", async () => {
  const { send, failed, keys, current, rows } = setup();
  reserve
    .mockReset()
    .mockRejectedValueOnce(new Error("no reservation"))
    .mockResolvedValue({ data: { submission_id: "new" } });
  send();
  await failed();
  expect(remove).not.toHaveBeenCalled();
  let finish!: () => void;
  remove.mockImplementationOnce(
    () =>
      new Promise<void>((resolve) => {
        finish = resolve;
      }),
  );
  send();
  await waitFor(() => expect(keys()).toEqual(["new"]));
  advanceAuthenticationSubjectRevision();
  await act(async () => finish());
  expect(current()).toEqual(rows);
  expect(message.success).not.toHaveBeenCalled();
});

it("does not send a reserved delete after a change of subject", async () => {
  const { send, client } = setup();
  reserve.mockReset().mockImplementationOnce(async () => {
    advanceAuthenticationSubjectRevision();
    return { data: { submission_id: "old" } };
  });
  send();
  await waitFor(() => expect(reserve).toHaveBeenCalledOnce());
  await waitFor(() => expect(client.isMutating()).toBe(0));
  expect(remove).not.toHaveBeenCalled();
  expect(message.success).not.toHaveBeenCalled();
});

it.each(["CONFLICT", "NOT_FOUND", "expired"])(
  "rereads after %s and requires fresh confirmation even when the read fails",
  async (reason) => {
    const { send, failed, success, keys, current, client, rows, listQueryKey } =
      setup();
    const load = vi.fn();
    // A missing receipt also reconciles the list, before the retry expires.
    if (reason === "expired") load.mockResolvedValueOnce(rows);
    load
      .mockRejectedValueOnce(new Error("offline"))
      .mockResolvedValue([{ id: 1, day: 3 }, rows[1]]);
    const observer = new QueryObserver(client, {
      queryKey: listQueryKey,
      queryFn: load,
      staleTime: Infinity,
    });
    const unsubscribe = observer.subscribe(() => {});
    remove.mockRejectedValueOnce({
      code: reason === "expired" ? "NETWORK_ERROR" : reason,
      message: reason,
    });
    send();
    await failed();
    let failures = 1;
    if (reason === "expired") {
      expect(load).toHaveBeenCalledOnce();
      expect(current()).toEqual(rows);
      const now = Date.now();
      vi.spyOn(Date, "now").mockReturnValue(now + 7 * 86400000);
      send();
      await failed(++failures);
    }
    await waitFor(() => expect(load).toHaveBeenCalledTimes(failures));
    expect(current()).toEqual(rows);
    send();
    await failed(failures + 1);
    await waitFor(() =>
      expect(current()).toEqual([{ id: 1, day: 3 }, rows[1]]),
    );
    expect(keys()).toEqual(["first"]);
    expect(message.success).not.toHaveBeenCalled();
    load.mockResolvedValue([rows[1]]);
    send();
    await success();
    expect(current()).toEqual([rows[1]]);
    expect(keys()).toEqual(["first", "second"]);
    unsubscribe();
  },
);

it("keeps an unmounted list stale when its pre-delete read arrives after a lost reply", async () => {
  const { send, failed, keys, current, client, rows, listQueryKey } = setup();
  let release!: () => void;
  const old = client
    .fetchQuery({
      queryKey: listQueryKey,
      queryFn: () =>
        new Promise((resolve) => {
          release = () => resolve(rows);
        }),
    })
    .catch((error) => error);
  remove.mockRejectedValueOnce({ code: "NETWORK_ERROR", message: "lost" });
  send();
  await failed();
  release();
  await old;
  expect(client.getQueryState(listQueryKey)?.isInvalidated).toBe(true);
  expect(current()).toEqual(rows);
  const refreshed = vi.fn().mockResolvedValue([rows[1]]);
  await client.fetchQuery({
    queryKey: listQueryKey,
    queryFn: refreshed,
    staleTime: Infinity,
  });
  expect(refreshed).toHaveBeenCalledOnce();
  expect(current()).toEqual([rows[1]]);
  expect(keys()).toEqual(["first"]);
});

it.each(["date", "reminder"] as const)(
  "accepts a new %s deletion after the editor recovers a failed conflict refresh",
  async (kind) => {
    const {
      client,
      listQueryKey,
      source,
      rows,
      send,
      failed,
      current,
      keys,
      success,
    } = setup(kind);
    const load = vi.fn().mockRejectedValue(new Error("offline"));
    const observer = new QueryObserver(client, {
      queryKey: listQueryKey,
      queryFn: load,
      staleTime: Infinity,
    });
    const unsubscribe = observer.subscribe(() => {});
    remove.mockRejectedValueOnce({ code: "CONFLICT", message: "changed" });
    send();
    await failed();
    expect(load).toHaveBeenCalledOnce();
    expect(current()).toEqual(rows);

    // A later invalidation cancels the authority of an intervening snapshot.
    const latest = [{ id: 1, day: 3 }, rows[1]];
    const publish = () =>
      prepareCalendarSnapshot(client, listQueryKey, source, () => true)(latest);
    publish();
    await client.invalidateQueries({
      queryKey: listQueryKey,
      refetchType: "none",
    });
    send();
    await failed(2);
    expect(keys()).toEqual(["first"]);

    // A fresh read may be structurally equal to the last cached rows.
    publish();
    expect(current()).toEqual(latest);
    load.mockResolvedValue([rows[1]]);
    send();
    await waitFor(() =>
      expect(
        message.success.mock.calls.length + message.error.mock.calls.length,
      ).toBe(3),
    );
    expect(keys()).toEqual(["first", "second"]);
    await success();
    expect(current()).toEqual([rows[1]]);
    unsubscribe();
  },
);
