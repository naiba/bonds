import { MutationObserver, QueryClient } from "@tanstack/react-query";
import { contactCalendarMutationOptions } from "@/pages/contact/useContactEditSession";
import { describe, expect, it } from "vitest";
import { createContactSaveMutationOperation } from "@/pages/contact/modules/contactSaveMutationOperation";

describe("createContactSaveMutationOperation", () => {
  it("keeps create identity with its submitted form values when no edit id exists", () => {
    const values = { label: "New record" };

    const operation = createContactSaveMutationOperation(null, values);

    expect(operation).toEqual({ kind: "create", values });
  });

  it("keeps update identity and id with its submitted form values when an edit id exists", () => {
    const values = { label: "Updated record" };

    const operation = createContactSaveMutationOperation(7, values);

    expect(operation).toEqual({ kind: "update", id: 7, values });
  });
});

it("continues queued contact saves after a failed write and observer replacement", async () => {
  const client = new QueryClient();
  let rejectFirst!: (error: Error) => void;
  const first = new Promise<void>((_, reject) => {
    rejectFirst = reject;
  });
  const contact = { vaultId: "home", contactId: "orchid" };
  const writes: string[] = [];
  const options = (target: typeof contact) => ({
    ...contactCalendarMutationOptions(target),
    mutationFn: async (value: string) => {
      writes.push(value);
      if (value === "earlier") await first;
    },
  });
  const original = new MutationObserver(client, options(contact));
  const earlier = original.mutate("earlier");
  original.setOptions(options({ ...contact, contactId: "juniper" }));
  const reopened = new MutationObserver(client, options(contact));
  const latest = reopened.mutate("latest");
  await original.mutate("juniper");
  const moved = new MutationObserver(
    client,
    options({ ...contact, vaultId: "work" }),
  );
  await moved.mutate("work");
  expect(writes).toEqual(["earlier", "juniper", "work"]);
  expect(reopened.getCurrentResult().isPaused).toBe(true);
  rejectFirst(new Error("write rejected"));
  await expect(earlier).rejects.toThrow("write rejected");
  await latest;
  expect(writes).toEqual(["earlier", "juniper", "work", "latest"]);
  client.clear();
});
