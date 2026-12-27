import { expect, test } from "vitest";
import { QueryClient } from "@tanstack/react-query";
import { prepareCalendarSnapshot } from "@/pages/contact/modules/useCalendarSubmission";
import { queryKeyPrefixes } from "@/utils/queryInvalidation";

const source = { vaultId: "garden", contactId: "cedar" };
const key = queryKeyPrefixes.calendar.contact(source);

test("a matching list loaded during the opening can seed the same editor", async () => {
  const client = new QueryClient();
  const publish = await prepareCalendarSnapshot(
    client,
    key,
    source,
    () => true,
  );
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
  const old = await opening();
  client.setQueryData(key, []);
  expect(() => old([{ id: 1, day: 1 }])).toThrow();
  const stale = await opening();
  await client.invalidateQueries({ queryKey: key });
  expect(() => stale([])).toThrow();
  let active = true;
  const left = await prepareCalendarSnapshot(client, key, source, () => active);
  active = false;
  expect(() => left([])).toThrow();
  expect(client.getQueryData(key)).toEqual([]);
});
