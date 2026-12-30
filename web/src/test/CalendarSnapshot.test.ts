import { expect, test } from "vitest";
import { QueryClient } from "@tanstack/react-query";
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
