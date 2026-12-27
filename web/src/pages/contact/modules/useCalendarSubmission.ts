import {
  calendarChanges,
  type CalendarFields,
} from "@/utils/importantDatePrecision";
import { useRef } from "react";
import { App } from "antd";
import { useTranslation } from "react-i18next";
import { api } from "@/api";
import {
  replaceEqualDeep,
  useQueryClient,
  type QueryClient,
  type QueryKey,
} from "@tanstack/react-query";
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

// The list and form must agree even if the save response was lost. Start
// before reading the snapshot, and publish synchronously with seeding the
// editor. A later write, refetch or navigation takes precedence.
export async function prepareCalendarSnapshot(
  client: QueryClient,
  queryKey: QueryKey,
  source: ContactQueryScope,
  isCurrent: (opening: ContactQueryScope) => boolean,
) {
  // Older background reads may predate a lost save response. A first
  // load, however, is the list's only fallback if this opening fails.
  const filter = { queryKey, exact: true };
  let previous = client.getQueryState(queryKey);
  if (previous?.data !== undefined && previous.fetchStatus !== "idle") {
    await client.cancelQueries(filter);
    previous = client.getQueryState(queryKey);
  }
  if (!isCurrent(source)) throw new Error();
  return (rows: readonly unknown[]) => {
    if (!isCurrent(source)) throw new Error();
    const latest = client.getQueryState(queryKey);
    let current;
    if (previous !== latest) {
      // A second observer can mount during the opening. A refresh in
      // progress does not invalidate an identical, current baseline.
      if (
        latest?.status !== "success" ||
        latest.isInvalidated ||
        replaceEqualDeep(latest.data, rows) !== latest.data
      )
        throw new Error();
      current = latest.data;
    } else {
      // Cancel the unchanged first load only once we have a replacement.
      // TanStack reverts the query synchronously before setQueryData.
      if (
        previous?.fetchStatus === "fetching" ||
        previous?.fetchStatus === "paused"
      )
        void client.cancelQueries(filter);
      current = client.setQueryData(queryKey, rows);
    }
    if (current === previous?.data) return;
    const { reminder, calendar } = queryKeyPrefixes;
    for (const keys of [reminder, calendar]) {
      void client.invalidateQueries({ queryKey: keys.vault(source.vaultId) });
      const sibling = keys.contact(source);
      if (sibling.at(-1) !== queryKey.at(-1))
        void client.invalidateQueries({ queryKey: sibling });
    }
  };
}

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
      const publish = await prepareCalendarSnapshot(
        client,
        queryKey,
        source,
        editor.isCurrent,
      );
      const rows = await load();
      publish(rows);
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
