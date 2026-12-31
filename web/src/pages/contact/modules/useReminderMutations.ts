import { useCalendarDeletion } from "./useCalendarDeletion";
import { useCalendarSubmission } from "./useCalendarSubmission";
import { App } from "antd";
import {
  useMutation,
  useQueryClient,
  type QueryKey,
} from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import { api } from "@/api";
import type { APIError, CreateReminderRequest } from "@/api";
import type { CalendarDatePickerValue } from "@/components/CalendarDatePicker";
import { buildCalendarDateFields } from "@/utils/importantDatePrecision";
import {
  invalidateCalendarQueries,
  invalidateFeedQueries,
  queryKeyPrefixes,
  type ContactQueryScope,
  type QueryInvalidationScopes,
} from "@/utils/queryInvalidation";
import {
  contactCalendarWriter,
  isCorrectableCalendarError,
  mayHaveCommitted,
  cancelCalendarReads,
} from "../useContactEditSession";
import type { ContactSaveMutationOperation } from "./contactSaveMutationOperation";

export type ReminderSaveFormValues = {
  readonly label: string;
  readonly calendarDate?: CalendarDatePickerValue | null;
  readonly frequency: string;
};

type ReminderMutationContext = {
  readonly source: ContactQueryScope;
  readonly listQueryKey: QueryKey;
  readonly affectedScopes: QueryInvalidationScopes;
};

export type ReminderSaveMutationOperation =
  ContactSaveMutationOperation<ReminderSaveFormValues> &
    ReminderMutationContext & { readonly baseline?: ReminderSaveFormValues };

type ReminderMutationConfig = {
  readonly scope: ContactQueryScope;
  readonly closeSaveForm: (source: ContactQueryScope) => void;
};

export function buildReminderRequest(
  operation: Pick<ReminderSaveMutationOperation, "kind" | "values">,
): CreateReminderRequest {
  const { label, calendarDate, frequency } = operation.values;
  if (calendarDate == null && operation.kind === "update") {
    return { label, type: frequency };
  }
  if (calendarDate?.day == null || calendarDate.month == null) {
    throw new Error("reminder date requires month and day");
  }

  if (calendarDate.datePrecision !== "month_day" && calendarDate.year == null) {
    throw new Error("full reminder date requires year");
  }

  return {
    label,
    type: frequency,
    ...buildCalendarDateFields(calendarDate),
  };
}

export function useReminderMutations({
  scope,
  closeSaveForm,
}: ReminderMutationConfig) {
  const queryClient = useQueryClient();
  const { message } = App.useApp();
  const { t } = useTranslation();

  const { current, options } = contactCalendarWriter(scope);
  const { reserve, reject, allowCorrection } = useCalendarSubmission(
    "reminder",
    closeSaveForm,
  );
  async function refresh(operation: ReminderSaveMutationOperation) {
    cancelCalendarReads(queryClient, operation.source);
    const invalidations = [
      queryClient.invalidateQueries({
        queryKey: queryKeyPrefixes.reminder.vault(operation.source.vaultId),
      }),
      queryClient.invalidateQueries({ queryKey: operation.listQueryKey }),
      invalidateCalendarQueries(queryClient, operation.affectedScopes),
    ];
    if (operation.kind === "create") {
      invalidations.push(
        invalidateFeedQueries(queryClient, operation.affectedScopes),
      );
    }
    await Promise.all(invalidations);
  }

  const saveMutation = useMutation({
    ...options,
    mutationFn: async (operation: ReminderSaveMutationOperation) => {
      if (!current()) throw new Error(t("common.error"));
      const { source } = operation;
      const payload = buildReminderRequest(operation);
      const edit = await reserve(
        source,
        operation.kind === "update" ? operation.id : undefined,
        payload,
        operation.values,
        operation.baseline,
      );
      if (!current()) throw new Error(t("common.error"));
      const request = { ...payload, submission_id: edit.key };
      return edit.target === undefined
        ? api.reminders.contactsRemindersCreate(
            source.vaultId,
            source.contactId,
            request,
          )
        : api.reminders.contactsRemindersUpdate(
            source.vaultId,
            source.contactId,
            edit.target,
            { ...request, changed_fields: edit.changes },
          );
    },
    onSuccess: async (_data, operation) => {
      if (!current()) return;
      await refresh(operation);
      if (!current()) return;
      closeSaveForm(operation.source);
      message.success(
        operation.kind === "update"
          ? t("modules.reminders.updated")
          : t("modules.reminders.added"),
      );
    },
    onError: async (error: APIError, operation) => {
      if (!current()) return;
      if (isCorrectableCalendarError(error)) {
        allowCorrection(operation.source);
        await refresh(operation);
      } else if (error.code === "CONFLICT" || error.code === "NOT_FOUND") {
        // Both editors can be rejected by a change to the same linked date.
        reject(operation.source);
        await refresh(operation);
      } else if (mayHaveCommitted(error)) {
        await refresh(operation);
      }
      if (current()) message.error(error.message);
    },
  });

  const deleteMutation = useCalendarDeletion("reminder", scope);

  return { saveMutation, deleteMutation };
}
