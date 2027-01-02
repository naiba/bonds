import { expect, type Mock } from "vitest";

// Opening and saving have different refresh scopes. Verify the opening
// before counting the mutation's own invalidations, including on rejection.
export function expectSnapshotRefresh(
  invalidate: Mock,
  linked: "reminders" | "important-dates",
  vaultId = "101",
  contactId = "202",
) {
  const vault = ["vaults", vaultId];
  expect(invalidate).toHaveBeenCalledTimes(3);
  for (const queryKey of [
    [...vault, "reminders"],
    [...vault, "calendar"],
    [...vault, "contacts", contactId, linked],
  ]) {
    expect(invalidate).toHaveBeenCalledWith({ queryKey });
  }
  invalidate.mockClear();
}
