import { useRef } from "react";
import { App } from "antd";
import { useTranslation } from "react-i18next";
import {
  useMutation,
  useQueryClient,
  type QueryKey,
} from "@tanstack/react-query";
import { api, type APIError } from "@/api";
import {
  invalidateCalendarQueries,
  invalidateFeedQueries,
  invalidateReminderQueries,
  type ContactQueryScope,
  type QueryInvalidationScopes,
} from "@/utils/queryInvalidation";
import {
  contactCalendarWriter,
  mayHaveCommitted,
  cancelCalendarReads,
} from "../useContactEditSession";

type CalendarDeletion = {
  readonly kind: "delete";
  readonly source: ContactQueryScope;
  readonly id: number;
  readonly listQueryKey: QueryKey;
  readonly affectedScopes: QueryInvalidationScopes;
};

type Reservation = { key: string; expiresAt: number };

// The server owns the seven-day receipt. Stop sending an old key even
// earlier if the original reservation spent time in transit.
const receiptLifetime = 7 * 24 * 60 * 60 * 1000;

export function useCalendarDeletion(
  kind: "date" | "reminder",
  scope: ContactQueryScope,
) {
  const client = useQueryClient();
  const { message } = App.useApp();
  const { t } = useTranslation();
  const { subject, current, options } = contactCalendarWriter(scope);
  const pending = useRef(
    new Map<string, Reservation | { rejectedAt: number }>(),
  );
  const active = useRef(new Set<string>());
  function identity({ source, id }: CalendarDeletion) {
    return JSON.stringify([
      subject.value,
      source.vaultId,
      source.contactId,
      kind,
      id,
    ]);
  }
  async function refresh({ affectedScopes, source }: CalendarDeletion) {
    cancelCalendarReads(client, source);
    const invalidate =
      kind === "date"
        ? [invalidateCalendarQueries, invalidateReminderQueries]
        : [
            invalidateReminderQueries,
            invalidateCalendarQueries,
            invalidateFeedQueries,
          ];
    await Promise.all(invalidate.map((fn) => fn(client, affectedScopes)));
  }

  const deletion = useMutation({
    ...options,
    mutationFn: async (operation: CalendarDeletion) => {
      if (!current()) throw new Error(t("common.error"));
      const {
        source: { vaultId, contactId },
        id,
      } = operation;
      const target = identity(operation);
      let receipt = pending.current.get(target);
      if (
        receipt &&
        ("rejectedAt" in receipt || receipt.expiresAt <= Date.now())
      ) {
        throw Object.assign(new Error(t("common.error")), { code: "CONFLICT" });
      }
      if (!receipt) {
        const expiresAt = Date.now() + receiptLifetime;
        const { data } = await api.contacts.contactsProfileSubmissionsCreate(
          vaultId,
          contactId,
          {
            kind: kind === "date" ? "del_date" : "del_reminder",
            target_id: id,
          },
        );
        if (!current() || !data?.submission_id)
          throw new Error(t("common.error"));
        receipt = { key: data.submission_id, expiresAt };
        pending.current.set(target, receipt);
      }
      // A lost reply may hide a committed deletion. Reserving again
      // would also put a delayed retry ahead of somebody else's edit.
      const params = { headers: { "Idempotency-Key": receipt.key } };
      return kind === "date"
        ? api.importantDates.contactsDatesDelete(vaultId, contactId, id, params)
        : api.reminders.contactsRemindersDelete(vaultId, contactId, id, params);
    },
    onSuccess: async (_data, operation) => {
      pending.current.delete(identity(operation));
      if (!current()) return;
      const { listQueryKey: queryKey, id } = operation;
      // Stop a pre-commit read from repopulating the list, even if the
      // next refresh fails. Only the acknowledged row can be removed.
      void client.cancelQueries({ queryKey, exact: true });
      client.setQueryData<{ id?: number }[]>(queryKey, (rows) =>
        rows?.filter((row) => row.id !== id),
      );
      await refresh(operation);
      if (current())
        message.success(
          t(
            kind === "date"
              ? "modules.important_dates.deleted"
              : "modules.reminders.deleted",
          ),
        );
    },
    onError: async (error: APIError, operation) => {
      if (!current()) return;
      if (error.code === "CONFLICT" || error.code === "NOT_FOUND") {
        // A rejected or expired operation cannot be promoted to a new
        // deletion until the user can see the authoritative list.
        pending.current.set(identity(operation), {
          rejectedAt:
            client.getQueryState(operation.listQueryKey)?.dataUpdateCount ?? 0,
        });
        await refresh(operation);
      } else if (
        error.code === "FORBIDDEN" ||
        error.code === "UNAUTHORIZED" ||
        error.code === "BAD_REQUEST"
      ) {
        pending.current.delete(identity(operation));
      } else if (mayHaveCommitted(error)) {
        await refresh(operation);
      }
      if (current()) message.error(error.message);
    },
    onSettled: (_data, _error, operation) => {
      active.current.delete(identity(operation));
    },
  });
  return {
    mutate(operation: CalendarDeletion) {
      const target = identity(operation);
      if (!current() || active.current.has(target)) return;
      // An editor can republish the list after a failed refresh. Only a
      // confirmation made after that read may reserve a new deletion.
      // A queued confirmation must not benefit from a later refresh.
      const prior = pending.current.get(target);
      if (prior && "rejectedAt" in prior) {
        const state = client.getQueryState(operation.listQueryKey);
        if (
          state?.status === "success" &&
          !state.isInvalidated &&
          state.dataUpdateCount > prior.rejectedAt
        )
          pending.current.delete(target);
      }
      active.current.add(target);
      deletion.mutate(operation);
    },
  };
}
