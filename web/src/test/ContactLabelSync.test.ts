import { describe, expect, it } from "vitest";

import {
  buildContactLabelSyncPlan,
  changedContactLabels,
} from "@/pages/contact/modules/contactLabelSync";

describe("contact label synchronization", () => {
  it("builds add and remove operations from changed label selections", () => {
    const changes = changedContactLabels(
      { accepted: new Set([1, 2]), uncertain: new Map() },
      [2, 3, 3],
    );
    expect(
      buildContactLabelSyncPlan(
        [
          { id: 101, label_id: 1, name: "Family" },
          { id: 202, label_id: 2, name: "Friends" },
        ],
        changes,
      ),
    ).toEqual([
      { labelId: 1, selected: false, add: false, removeAssignmentIds: [101] },
      { labelId: 3, selected: true, add: true, removeAssignmentIds: [] },
    ]);
  });

  it("keeps independent additions and removals and accepts converged changes", () => {
    const selection = {
      accepted: new Set([1, 2]),
      uncertain: new Map(),
    };
    expect(changedContactLabels(selection, [1, 2, 0, -1, 2])).toEqual([]);
    expect(
      buildContactLabelSyncPlan(
        [
          { id: 301, label_id: 3 },
          { id: 401, label_id: 4 },
        ],
        changedContactLabels(selection, [2, 3]),
      ),
    ).toEqual([
      { labelId: 1, selected: false, add: false, removeAssignmentIds: [] },
      { labelId: 3, selected: true, add: false, removeAssignmentIds: [] },
    ]);
  });

  it("resolves only uncertain selections after undo, including duplicate old assignments", () => {
    const changes = changedContactLabels(
      {
        accepted: new Set([2, 4]),
        uncertain: new Map([
          [1, { key: "adding", selected: true, last: true }],
          [2, { key: "removing", selected: false, last: true }],
        ]),
      },
      [2, 4],
    );
    expect(
      buildContactLabelSyncPlan(
        [
          { id: 5, label_id: 1 },
          { id: 7, label_id: 1 },
          { id: 8, label_id: 3 },
        ],
        changes,
      ),
    ).toEqual([
      { labelId: 2, selected: true, add: true, removeAssignmentIds: [] },
      { labelId: 1, selected: false, add: false, removeAssignmentIds: [5, 7] },
    ]);
  });
});
