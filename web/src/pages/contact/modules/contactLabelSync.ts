import type { ContactLabel } from "@/api";

// This belongs to one open editor. A refetched list describes the server,
// not the changes the editor made (or has already saved successfully).
export type ContactLabelSelection = {
  readonly accepted: Set<number>;
  readonly uncertain: Map<
    number,
    { key: string; selected: boolean; last: boolean }
  >;
};

export function acceptLabelSelection(
  selection: ContactLabelSelection,
  labelId: number,
  selected: boolean,
) {
  if (selected) selection.accepted.add(labelId);
  else selection.accepted.delete(labelId);
}

export function changedContactLabels(
  selection: ContactLabelSelection,
  requestedLabelIds: readonly number[],
) {
  const requested = new Set(
    requestedLabelIds.filter((id) => Number.isInteger(id) && id > 0),
  );
  const candidates = new Set([
    ...selection.accepted,
    ...requested,
    ...selection.uncertain.keys(),
  ]);
  return [...candidates]
    .filter(
      (id) =>
        selection.uncertain.has(id) ||
        selection.accepted.has(id) !== requested.has(id),
    )
    .map((labelId) => ({ labelId, selected: requested.has(labelId) }));
}

export function buildContactLabelSyncPlan(
  currentAssignments: readonly ContactLabel[],
  changes: ReturnType<typeof changedContactLabels>,
) {
  return changes.map(({ labelId, selected }) => {
    const assignments = currentAssignments.filter(
      (assignment) => assignment.label_id === labelId,
    );
    return {
      labelId,
      selected,
      add: selected && assignments.length === 0,
      removeAssignmentIds: selected
        ? []
        : assignments.flatMap(({ id }) => (id === undefined ? [] : [id])),
    };
  });
}
