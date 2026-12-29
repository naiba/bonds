import type {
  CreateImportantDateRequest,
  ImportantDate,
  UpdateContactRequest,
} from "@/api";
import type { CalendarDatePickerValue } from "@/components/CalendarDatePicker";
import { hasValidLunarSelection } from "@/components/calendarDatePickerValue";
import {
  buildImportantDateRequest,
  calendarChanges,
} from "@/utils/importantDatePrecision";
import { buildImportantDatePickerValue } from "./modules/importantDatesModuleHelpers";

export type ContactImportantDateDraft = {
  readonly key: string;
  readonly id?: number;
  readonly contact_important_date_type_id?: number;
  readonly label: string;
  readonly calendarDate?: CalendarDatePickerValue;
  readonly remind_me: boolean;
};

type ImportantDateChanges = NonNullable<
  UpdateContactRequest["important_date_changes"]
>;

let nextDraftNumber = 1;

export function createEmptyImportantDateDraft(): ContactImportantDateDraft {
  const key = `new-important-date-${nextDraftNumber}`;
  nextDraftNumber += 1;
  return {
    key,
    label: "",
    remind_me: false,
  };
}

export function importantDatesToDrafts(
  dates: readonly ImportantDate[] | undefined,
): ContactImportantDateDraft[] {
  return (dates ?? []).map((date, index) => ({
    key: `important-date-${date.id ?? index}`,
    id: date.id,
    contact_important_date_type_id: date.contact_important_date_type_id,
    label: date.label ?? "",
    calendarDate: buildImportantDatePickerValue(date),
    remind_me: date.remind_me ?? false,
  }));
}

// Only the submitted rows belong to this save. A detail refetch may
// already include a different editor's additions, even with identical values.
export function committedImportantDateDrafts(
  submitted: readonly ContactImportantDateDraft[],
  createdIDs: readonly number[],
): ContactImportantDateDraft[] {
  let index = 0;
  return submitted.map((draft) =>
    draft.id === undefined ? { ...draft, id: createdIDs[index++] } : draft,
  );
}

// Merge by client row identity. Equal dates can be independently created,
// reordered, removed or rescheduled before the receipt becomes available.
export function restoreImportantDateIDs(
  committed: readonly ContactImportantDateDraft[],
  drafts: readonly ContactImportantDateDraft[],
): ContactImportantDateDraft[] {
  const byKey = new Map(committed.map(({ key, id }) => [key, id]));
  return drafts.map((draft) =>
    draft.id === undefined && byKey.has(draft.key)
      ? { ...draft, id: byKey.get(draft.key) }
      : draft,
  );
}

function hasValidCalendarDate(
  value: CalendarDatePickerValue | undefined,
): value is CalendarDatePickerValue {
  if (!value || !hasValidLunarSelection(value)) return false;
  switch (value.datePrecision ?? "full") {
    case "full":
      return value.year != null && value.month != null && value.day != null;
    case "month":
      return value.year != null && value.month != null;
    case "year":
      return value.year != null;
    case "month_day":
      return value.month != null && value.day != null;
  }
}

export function areImportantDateDraftsValid(
  drafts: readonly ContactImportantDateDraft[] | undefined,
  originalDates?: readonly ContactImportantDateDraft[],
): boolean {
  // A legacy lunar year may be impossible to recover. Only validate
  // dates that will actually be written with the profile.
  return changedImportantDateDrafts(originalDates ?? [], drafts ?? []).every(
    ({ draft }) =>
      draft.label.trim() !== "" && hasValidCalendarDate(draft.calendarDate),
  );
}

function draftToRequest(
  draft: ContactImportantDateDraft,
  original?: ContactImportantDateDraft,
): CreateImportantDateRequest {
  if (!draft.calendarDate) {
    throw new Error("important date draft is missing its date");
  }
  return buildImportantDateRequest(
    {
      label: draft.label.trim(),
      calendarDate: draft.calendarDate,
      contact_important_date_type_id: draft.contact_important_date_type_id,
      remind_me: draft.remind_me,
    },
    draft.label.trim(),
    original,
  );
}

export function buildImportantDateCreates(
  drafts: readonly ContactImportantDateDraft[] | undefined,
): CreateImportantDateRequest[] {
  return (drafts ?? []).map((draft) => draftToRequest(draft));
}

function profileDateDrafts(
  originals: readonly ContactImportantDateDraft[],
  drafts: readonly ContactImportantDateDraft[],
) {
  const originalByID = new Map(
    originals.flatMap((date) =>
      date.id === undefined ? [] : ([[date.id, date]] as const),
    ),
  );
  return drafts.map((draft) => {
    const original =
      draft.id === undefined ? undefined : originalByID.get(draft.id);
    // Compare and acknowledge the submitted label. Trimming untouched
    // historical labels would turn an unrelated edit into a rename.
    return {
      original,
      draft:
        draft.label === original?.label
          ? draft
          : { ...draft, label: draft.label.trim() },
    };
  });
}

export function submittedImportantDateDrafts(
  originals: readonly ContactImportantDateDraft[],
  drafts: readonly ContactImportantDateDraft[],
): ContactImportantDateDraft[] {
  return profileDateDrafts(originals, drafts).map(({ draft }) => draft);
}

function changedImportantDateDrafts(
  originals: readonly ContactImportantDateDraft[],
  drafts: readonly ContactImportantDateDraft[],
) {
  return profileDateDrafts(originals, drafts).flatMap(({ original, draft }) => {
    const changes = original ? calendarChanges(original, draft) : undefined;
    return original?.calendarDate && changes?.length === 0
      ? []
      : [{ draft, original, changes }];
  });
}

export function buildImportantDateChanges(
  originalDates: readonly ContactImportantDateDraft[] | undefined,
  drafts: readonly ContactImportantDateDraft[] | undefined,
): ImportantDateChanges {
  const originals = originalDates ?? [];
  const currentDrafts = drafts ?? [];
  const retainedIDs = new Set(
    currentDrafts.flatMap((draft) =>
      draft.id === undefined ? [] : [draft.id],
    ),
  );

  const create: CreateImportantDateRequest[] = [];
  const update: ImportantDateChanges["update"] = [];
  for (const { draft, original, changes } of changedImportantDateDrafts(
    originals,
    currentDrafts,
  )) {
    if (draft.id === undefined) {
      create.push(draftToRequest(draft));
    } else {
      const request = draftToRequest(draft, original);
      update.push({
        id: draft.id,
        important_date: {
          ...request,
          changed_fields: changes,
        },
      });
    }
  }

  return {
    create,
    update,
    delete: originals.flatMap((date) =>
      date.id !== undefined && !retainedIDs.has(date.id) ? [date.id] : [],
    ),
  };
}
