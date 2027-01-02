import { expect, test } from "vitest";
import { QueryClient, QueryObserver } from "@tanstack/react-query";
import { prepareCalendarSnapshot } from "@/pages/contact/modules/useCalendarSubmission";
import { queryKeyPrefixes } from "@/utils/queryInvalidation";

const source = { vaultId: "garden", contactId: "cedar" };
const key = queryKeyPrefixes.calendar.contact(source);

test("a matching list loaded during the opening can seed the same editor", async () => {
  const client = new QueryClient();
  const publish = prepareCalendarSnapshot(client, key, source, () => true);
  // A lazy module can finish mounting while the profile is being read.
  const current = await client.fetchQuery({
    queryKey: key,
    queryFn: async () => [{ id: 1, day: 2 }],
  });
  publish([{ id: 1, day: 2 }]);
  expect(client.getQueryData(key)).toBe(current);
});

test("a later removal, invalidation or navigation invalidates the older opening", async () => {
  const client = new QueryClient();
  client.setQueryData(key, [{ id: 1, day: 1 }]);
  const opening = () =>
    prepareCalendarSnapshot(client, key, source, () => true);
  const old = opening();
  client.setQueryData(key, []);
  expect(() => old([{ id: 1, day: 1 }])).toThrow();
  const stale = opening();
  await client.invalidateQueries({ queryKey: key });
  expect(() => stale([])).toThrow();
  let active = true;
  const left = prepareCalendarSnapshot(client, key, source, () => active);
  active = false;
  expect(() => left([])).toThrow();
  expect(client.getQueryData(key)).toEqual([]);
});

function pendingList() {
  type Rows = { id: number; day: number }[];
  let resolve!: (rows: Rows) => void;
  const promise = new Promise<Rows>((accept) => {
    resolve = accept;
  });
  return { promise, resolve };
}

test("a pending observer does not block an identical snapshot", async () => {
  const client = new QueryClient();
  const original = [{ id: 1, day: 1 }];
  client.setQueryData(key, original);
  const publish = prepareCalendarSnapshot(client, key, source, () => true);
  const read = pendingList();
  const mounted = client.fetchQuery({
    queryKey: key,
    queryFn: () => read.promise,
  });
  expect(client.getQueryState(key)?.fetchStatus).toBe("fetching");
  expect(() => publish([{ id: 1, day: 1 }])).not.toThrow();
  expect(() => publish([{ id: 1, day: 2 }])).toThrow();
  read.resolve([{ id: 1, day: 3 }]);
  await mounted;
  expect(() => publish(original)).toThrow();
  expect(client.getQueryData(key)).toEqual([{ id: 1, day: 3 }]);
});

test("failed opening leaves the first list read alive, success supersedes it", async () => {
  for (const success of [false, true]) {
    const client = new QueryClient();
    const read = pendingList();
    const first = client
      .fetchQuery({ queryKey: key, queryFn: () => read.promise })
      .catch((error: unknown) => error);
    const publish = prepareCalendarSnapshot(client, key, source, () => true);
    if (success) publish([{ id: 1, day: 2 }]);
    read.resolve([{ id: 1, day: 1 }]);
    await first;
    expect(client.getQueryData(key)).toEqual([{ id: 1, day: success ? 2 : 1 }]);
    expect(client.getQueryState(key)?.fetchStatus).toBe("idle");
  }
});

test("a replacement snapshot supersedes only the refresh it observed", async () => {
  const client = new QueryClient();
  client.setQueryData(key, [{ id: 1, day: 1 }]);
  const read = pendingList();
  const background = client.fetchQuery({
    queryKey: key,
    queryFn: () => read.promise,
  });
  const publish = prepareCalendarSnapshot(client, key, source, () => true);
  publish([{ id: 1, day: 2 }]);
  read.resolve([{ id: 1, day: 1 }]);
  await background;
  expect(client.getQueryData(key)).toEqual([{ id: 1, day: 2 }]);
  expect(client.getQueryState(key)?.fetchStatus).toBe("idle");

  const next = pendingList();
  const refresh = client.fetchQuery({
    queryKey: key,
    queryFn: () => next.promise,
  });
  const stale = prepareCalendarSnapshot(client, key, source, () => true);
  client.setQueryData(key, [{ id: 1, day: 3 }]);
  expect(() => stale([{ id: 1, day: 2 }])).toThrow();
  next.resolve([{ id: 1, day: 3 }]);
  await refresh;
  expect(client.getQueryData(key)).toEqual([{ id: 1, day: 3 }]);
});

const reminderKey = queryKeyPrefixes.reminder.contact(source);
const vaultCalendar = queryKeyPrefixes.calendar.vault(source.vaultId);
const oldRows = [{ id: 1, day: 1 }];
const savedRows = [{ id: 1, day: 2 }];

test.each([
  ["linked reminders", key, reminderKey],
  ["linked dates", reminderKey, key],
  ["upcoming reminders", key, queryKeyPrefixes.reminder.vault(source.vaultId)],
  ["calendar year", key, [...vaultCalendar, "year", 2025]],
  ["calendar month", reminderKey, [...vaultCalendar, "month", 2025, 1]],
  ["calendar day", key, [...vaultCalendar, "day", "2025-01-01"]],
] as const)(
  "a fresh snapshot replaces the initial read of %s",
  async (_, primary, linked) => {
    const client = new QueryClient();
    client.setQueryData(primary, oldRows);
    const late = pendingList();
    let reads = 0;
    const observer = new QueryObserver(client, {
      queryKey: linked,
      queryFn: async () => (++reads === 1 ? late.promise : savedRows),
    });
    const unsubscribe = observer.subscribe(() => {});
    try {
      expect(reads).toBe(1);
      const publish = prepareCalendarSnapshot(
        client,
        primary,
        source,
        () => true,
      );
      publish(savedRows);
      late.resolve(oldRows);
      await client.getQueryCache().find({ queryKey: linked })?.promise;
      expect(client.getQueryData(primary)).toEqual(savedRows);
      expect(observer.getCurrentResult().data).toEqual(savedRows);
      expect(reads).toBe(2);
    } finally {
      unsubscribe();
    }
  },
);

test("a late unmounted calendar read cannot make the old month fresh again", async () => {
  const client = new QueryClient();
  const month = [...vaultCalendar, "month", 2025, 1];
  client.setQueryData(month, oldRows);
  const late = pendingList();
  const pending = client.fetchQuery({
    queryKey: month,
    queryFn: () => late.promise,
  });
  const publish = prepareCalendarSnapshot(client, key, source, () => true);
  publish(savedRows);
  late.resolve(oldRows);
  await pending;
  expect(client.getQueryState(month)?.isInvalidated).toBe(true);
  expect(
    await client.fetchQuery({
      queryKey: month,
      queryFn: async () => savedRows,
      staleTime: Infinity,
    }),
  ).toEqual(savedRows);
});

test("a reminder can change while the birthday stays the same", async () => {
  const client = new QueryClient();
  client.setQueryData(key, oldRows);
  const late = pendingList();
  let reads = 0;
  const observer = new QueryObserver(client, {
    queryKey: reminderKey,
    queryFn: async () => (++reads === 1 ? late.promise : savedRows),
  });
  const unsubscribe = observer.subscribe(() => {});
  try {
    const publish = prepareCalendarSnapshot(client, key, source, () => true);
    publish([...oldRows]);
    late.resolve(oldRows);
    await client.getQueryCache().find({ queryKey: reminderKey })?.promise;
    expect(client.getQueryData(key)).toEqual(oldRows);
    expect(observer.getCurrentResult().data).toEqual(savedRows);
    expect(reads).toBe(2);
  } finally {
    unsubscribe();
  }
});

test.each(["failed", "abandoned", "superseded", "unrelated"])(
  "a %s opening leaves the linked refresh alive",
  async (scenario) => {
    const client = new QueryClient();
    const late = pendingList();
    const linked =
      scenario === "unrelated"
        ? queryKeyPrefixes.reminder.contact({ ...source, contactId: "pine" })
        : reminderKey;
    client.setQueryData(linked, oldRows);
    const read = client.fetchQuery({
      queryKey: linked,
      queryFn: () => late.promise,
    });
    let active = true;
    const publish = prepareCalendarSnapshot(client, key, source, () => active);
    if (scenario === "abandoned") active = false;
    if (scenario === "superseded")
      client.setQueryData(key, [{ id: 1, day: 3 }]);
    if (scenario === "unrelated") publish(savedRows);
    else if (scenario !== "failed") expect(() => publish(savedRows)).toThrow();
    late.resolve(savedRows);
    await read;
    expect(client.getQueryData(linked)).toEqual(savedRows);
    expect(client.getQueryState(linked)?.isInvalidated).toBe(false);
  },
);

for (const kind of ["calendar", "reminder"] as const) {
  test(`${kind} accepts reordered equivalent rows without rewriting the refreshed list`, async () => {
    const client = new QueryClient();
    const listKey = queryKeyPrefixes[kind].contact(source);
    const first = { id: 1, day: 1, label: "First" };
    const second = { id: 2, day: 2, label: "Second" };
    const publish = prepareCalendarSnapshot(
      client,
      listKey,
      source,
      () => true,
    );
    const refreshed = await client.fetchQuery({
      queryKey: listKey,
      queryFn: async () => [first, second],
    });
    publish([{ ...second }, { ...first }]);
    expect(client.getQueryData(listKey)).toBe(refreshed);
    expect(refreshed).toEqual([first, second]);
  });
}

test("reordering must not mask concurrent edits, replacements or ambiguous IDs", () => {
  const first = { id: 1, day: 1, label: "First" };
  const second = { id: 2, day: 2, label: "Second" };
  for (const changed of [
    [first, { ...second, day: 3 }],
    [{ ...first, label: "Changed" }, second],
    [first, { ...second, id: 3 }],
    [first, first],
    [first],
    [first, second, { ...second, id: 3 }],
  ]) {
    const client = new QueryClient();
    const publish = prepareCalendarSnapshot(client, key, source, () => true);
    client.setQueryData(key, changed);
    expect(() => publish([second, first])).toThrow();
    expect(client.getQueryData(key)).toEqual(changed);
  }
});
