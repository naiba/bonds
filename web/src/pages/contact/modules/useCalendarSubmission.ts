import {
  calendarChanges,
  type CalendarFields,
} from "@/utils/importantDatePrecision";
import { useRef } from "react";
import { App } from "antd";
import { useTranslation } from "react-i18next";
import { api } from "@/api";
import { useQueryClient, type QueryKey } from "@tanstack/react-query";
import {
  queryKeyPrefixes,
  type ContactQueryScope,
} from "@/utils/queryInvalidation";
import { useContactEditSession } from "../useContactEditSession";

type CalendarKind = "date" | "reminder";

type PendingCalendarEdit = {
  readonly key: string;
  readonly target?: number;
  readonly payload: string;
  readonly baseline?: CalendarFields;
  readonly fields: CalendarFields;
  readonly changes?: string[];
  resolving: boolean;
};

// A cached row (or an older in-flight query) cannot tell us whether the
// last submit committed. Only this opening's own read can seed its form.
export function useCalendarEditor<Row extends { id?: number }>(
  scope: ContactQueryScope,
  reset: () => void,
  queryKey: QueryKey,
  load: () => Promise<Row[]>,
  populate: (row: Row) => void,
) {
  const client = useQueryClient();
  const editor = useContactEditSession<Row | null>(scope, reset);
  const { message } = App.useApp();
  const { t } = useTranslation();
  async function openEdit({ id }: Row) {
    const source = editor.begin();
    try {
      // The list and the form must agree even if a successful PUT lost
      // its response. Detach older list reads before obtaining this snapshot.
      await client.cancelQueries({ queryKey, exact: true });
      if (!editor.isCurrent(source)) return;
      const previous = client.getQueryState<Row[]>(queryKey);
      const rows = await load();
      if (!editor.isCurrent(source)) return;
      // An intervening write or refetch owns the newer list. Never revive
      // a removed row with the result of an earlier opening.
      if (previous !== client.getQueryState(queryKey)) throw new Error();
      const current = client.setQueryData(queryKey, rows);
      if (current !== previous?.data) {
        const { reminder, calendar } = queryKeyPrefixes;
        for (const keys of [reminder, calendar]) {
          void client.invalidateQueries({
            queryKey: keys.vault(source.vaultId),
          });
          const sibling = keys.contact(source);
          if (sibling.at(-1) !== queryKey.at(-1))
            void client.invalidateQueries({ queryKey: sibling });
        }
      }
      const row = rows.find((item) => item.id === id);
      if (!row || !id) throw new Error();
      reset();
      editor.open(row, source);
      populate(row);
    } catch {
      if (editor.isCurrent(source)) {
        editor.close();
        message.error(t("common.error"));
      }
    }
  }
  return { ...editor, openEdit };
}

export async function reserveDeletion(
  kind: CalendarKind,
  source: ContactQueryScope,
  id: number,
  errorMessage: string,
) {
  const { data } = await api.contacts.contactsProfileSubmissionsCreate(
    source.vaultId,
    source.contactId,
    { kind: kind === "date" ? "del_date" : "del_reminder", target_id: id },
  );
  if (!data?.submission_id) throw new Error(errorMessage);
  return { headers: { "Idempotency-Key": data.submission_id } };
}

// Mutation scopes serialize sends, but a gateway can lose the response
// after commit. Only the server can decide whether to POST or edit that row.
export function useCalendarSubmission(kind: CalendarKind) {
  const { t } = useTranslation();
  const pending = useRef(new WeakMap<ContactQueryScope, PendingCalendarEdit>());
  return async (
    source: ContactQueryScope,
    id: number | undefined,
    request: object,
    fields: CalendarFields,
    initial?: CalendarFields,
  ) => {
    const previous = pending.current.get(source);
    const payload = JSON.stringify(request);
    if (previous && !previous.resolving && previous.payload === payload)
      return previous;
    // A lost resolution reply may already have closed the original key.
    // Repeat the resolution even if the user changes back to the first draft.
    if (previous) previous.resolving = true;
    const target = previous?.target ?? id;
    const { data } = await api.contacts.contactsProfileSubmissionsCreate(
      source.vaultId,
      source.contactId,
      {
        kind,
        target_id: target,
        previous_submission_id: previous?.key,
      },
    );
    if (!data?.submission_id || (data.previous_committed && !data.target_id)) {
      throw new Error(t("common.error"));
    }
    // Changing back to the original date after a lost acknowledgment is
    // an explicit edit if the previous request actually committed.
    const baseline = data.previous_committed
      ? previous?.fields
      : (previous?.baseline ?? initial);
    const edit = {
      key: data.submission_id,
      payload,
      fields,
      baseline,
      changes: baseline ? calendarChanges(baseline, fields) : undefined,
      target: data.target_id ?? target,
      resolving: false,
    };
    pending.current.set(source, edit);
    return edit;
  };
}
