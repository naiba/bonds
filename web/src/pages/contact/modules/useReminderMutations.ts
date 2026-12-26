import {
  reserveDeletion,
  useCalendarSubmission,
} from "./useCalendarSubmission";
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
import { contactCalendarMutationOptions } from "../useContactEditSession";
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

export type ReminderDeleteMutationOperation = ReminderMutationContext & {
  readonly kind: "delete";
  readonly id: number;
};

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

  const reserve = useCalendarSubmission("reminder");
  const saveMutation = useMutation({
    ...contactCalendarMutationOptions(scope),
    mutationFn: async (operation: ReminderSaveMutationOperation) => {
      const { source } = operation;
      const payload = buildReminderRequest(operation);
      const edit = await reserve(
        source,
        operation.kind === "update" ? operation.id : undefined,
        payload,
        operation.values,
        operation.baseline,
      );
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
      closeSaveForm(operation.source);
      message.success(
        operation.kind === "update"
          ? t("modules.reminders.updated")
          : t("modules.reminders.added"),
      );
    },
    onError: (error: APIError) => message.error(error.message),
  });

  const deleteMutation = useMutation({
    ...contactCalendarMutationOptions(scope),
    mutationFn: async (operation: ReminderDeleteMutationOperation) =>
      api.reminders.contactsRemindersDelete(
        operation.source.vaultId,
        operation.source.contactId,
        operation.id,
        await reserveDeletion(
          "reminder",
          operation.source,
          operation.id,
          t("common.error"),
        ),
      ),
    onSuccess: async (_data, operation) => {
      await Promise.all([
        queryClient.invalidateQueries({
          queryKey: queryKeyPrefixes.reminder.vault(operation.source.vaultId),
        }),
        queryClient.invalidateQueries({ queryKey: operation.listQueryKey }),
        invalidateCalendarQueries(queryClient, operation.affectedScopes),
        invalidateFeedQueries(queryClient, operation.affectedScopes),
      ]);
      message.success(t("modules.reminders.deleted"));
    },
    onError: (error: APIError) => message.error(error.message),
  });

  return { saveMutation, deleteMutation };
}
