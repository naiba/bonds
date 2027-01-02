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
  correctable?: boolean;
};

// Creation times can tie. A refresh may return the same rows in a
// different order. Match by unique ID without reordering the live cache.
function sameCalendarRows<Row extends { id?: number }>(
  current: readonly Row[] | undefined,
  snapshot: readonly Row[],
) {
  if (!current || current.length !== snapshot.length) return false;
  if (replaceEqualDeep(current, snapshot) === current) return true;
  const byId = new Map(snapshot.map((row) => [row.id, row]));
  if (byId.size !== snapshot.length || byId.has(undefined)) return false;
  return current.every((row) => {
    const match = byId.get(row.id);
    return byId.delete(row.id) && replaceEqualDeep(row, match) === row;
  });
}

// The list and form must agree even if the save response was lost. Start
// before reading the snapshot, and publish synchronously with seeding the
// editor. A later write, refetch or navigation takes precedence.
export function prepareCalendarSnapshot(
  client: QueryClient,
  queryKey: QueryKey,
  source: ContactQueryScope,
  isCurrent: (opening: ContactQueryScope) => boolean,
) {
  // A refresh may be the only way the list learns of a committed save
  // if this opening fails or is abandoned. Leave it running until publish.
  const previous = client.getQueryState(queryKey);
  if (!isCurrent(source)) throw new Error();
  return <Row extends { id?: number }>(rows: readonly Row[]) => {
    if (!isCurrent(source)) throw new Error();
    const latest = client.getQueryState<Row[]>(queryKey);
    if (previous !== latest) {
      // A second observer can mount during the opening. A refresh in
      // progress does not invalidate an identical, current baseline.
      if (
        latest?.status !== "success" ||
        latest.isInvalidated ||
        !sameCalendarRows(latest.data, rows)
      )
        throw new Error();
    } else {
      // TanStack reverts the query synchronously before setQueryData.
      if (previous && previous.fetchStatus !== "idle")
        void client.cancelQueries({ queryKey, exact: true });
      client.setQueryData(queryKey, rows);
    }
    // A linked reminder can change even when the birthday is identical.
    // Only after accepting the snapshot, cancel each linked read before
    // invalidating it. Otherwise an initial fetch can be reused and mark
    // its pre-save result fresh, even if the list has since unmounted.
    function refreshLinked(queryKey: QueryKey) {
      void client.cancelQueries({ queryKey });
      void client.invalidateQueries({ queryKey });
    }
    const { reminder, calendar } = queryKeyPrefixes;
    for (const keys of [reminder, calendar]) {
      refreshLinked(keys.vault(source.vaultId));
      const sibling = keys.contact(source);
      if (sibling.at(-1) !== queryKey.at(-1)) refreshLinked(sibling);
    }
  };
}

// A cached row (or an older in-flight query) cannot tell us whether the
// last submit committed. Only this opening's own read can seed its form.
export function useCalendarEditor<Row extends { id?: number }>(
  scope: ContactQueryScope,
  queryKey: QueryKey,
  load: () => Promise<Row[]>,
) {
  const client = useQueryClient();
  const editor = useContactEditSession<Row | null>(scope);
  const { message } = App.useApp();
  const { t } = useTranslation();
  async function openEdit({ id }: Row) {
    const source = editor.begin();
    try {
      const publish = prepareCalendarSnapshot(
        client,
        queryKey,
        source,
        editor.isCurrent,
      );
      const rows = await load();
      publish(rows);
      const row = rows.find((item) => item.id === id);
      if (!row || !id) throw new Error();
      editor.open(row, source);
    } catch {
      if (editor.isCurrent(source)) {
        editor.close();
        message.error(t("common.error"));
      }
    }
  }
  return { ...editor, openEdit };
}

// Mutation scopes serialize sends, but a gateway can lose the response
// after commit. Only the server can decide whether to POST or edit that row.
export function useCalendarSubmission(
  kind: CalendarKind,
  closeSaveForm: (source: ContactQueryScope) => void,
) {
  const { t } = useTranslation();
  const pending = useRef(
    new WeakMap<ContactQueryScope, PendingCalendarEdit | "reload">(),
  );
  function allowCorrection(source: ContactQueryScope) {
    const edit = pending.current.get(source);
    if (edit && edit !== "reload" && !edit.resolving) edit.correctable = true;
  }
  function reject(source: ContactQueryScope) {
    // A stale submission is final for this opening. Even an already queued save
    // must not reserve a later sequence using the rejected baseline.
    pending.current.set(source, "reload");
    closeSaveForm(source);
  }
  async function reserve(
    source: ContactQueryScope,
    id: number | undefined,
    request: object,
    fields: CalendarFields,
    initial?: CalendarFields,
  ) {
    const previous = pending.current.get(source);
    if (previous === "reload") throw new Error(t("common.error"));
    const payload = JSON.stringify(request);
    function remember(key: string, target?: number, baseline?: CalendarFields) {
      const edit = {
        key,
        target,
        baseline,
        fields,
        payload,
        changes: baseline ? calendarChanges(baseline, fields) : undefined,
        resolving: false,
      };
      pending.current.set(source, edit);
      return edit;
    }
    // Keep the order and baseline checked before the rejection. Consume
    // this permission even on a same-payload retry: its reply may be lost.
    if (previous?.correctable)
      return remember(previous.key, previous.target, previous.baseline);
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
    return remember(data.submission_id, data.target_id ?? target, baseline);
  }
  return { reserve, reject, allowCorrection };
}
