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
import type { APIError, CreateImportantDateRequest } from "@/api";
import {
  invalidateReminderQueries,
  queryKeyPrefixes,
  type ContactQueryScope,
  type QueryInvalidationScopes,
} from "@/utils/queryInvalidation";
import type { ImportantDateFormValues } from "@/utils/importantDatePrecision";
import {
  contactCalendarWriter,
  isCorrectableCalendarError,
  mayHaveCommitted,
  cancelCalendarReads,
} from "../useContactEditSession";
import type { ContactSaveMutationOperation } from "./contactSaveMutationOperation";

type ImportantDateMutationContext = {
  readonly source: ContactQueryScope;
  readonly listQueryKey: QueryKey;
  readonly affectedScopes: QueryInvalidationScopes;
};

export type ImportantDateSaveMutationOperation =
  ContactSaveMutationOperation<ImportantDateFormValues> &
    ImportantDateMutationContext & {
      readonly request: CreateImportantDateRequest;
      readonly baseline?: ImportantDateFormValues;
    };

type ImportantDateMutationConfig = {
  readonly scope: ContactQueryScope;
  readonly closeSaveForm: (source: ContactQueryScope) => void;
};

export function useImportantDateMutations({
  scope,
  closeSaveForm,
}: ImportantDateMutationConfig) {
  const queryClient = useQueryClient();
  const { message } = App.useApp();
  const { t } = useTranslation();

  const { current, options } = contactCalendarWriter(scope);
  const { reserve, reject, allowCorrection } = useCalendarSubmission(
    "date",
    closeSaveForm,
  );
  async function refresh(operation: ImportantDateSaveMutationOperation) {
    cancelCalendarReads(queryClient, operation.source);
    await Promise.all([
      queryClient.invalidateQueries({
        queryKey: queryKeyPrefixes.calendar.vault(operation.source.vaultId),
      }),
      queryClient.invalidateQueries({ queryKey: operation.listQueryKey }),
      invalidateReminderQueries(queryClient, operation.affectedScopes),
    ]);
  }

  const saveMutation = useMutation({
    ...options,
    mutationFn: async (operation: ImportantDateSaveMutationOperation) => {
      if (!current()) throw new Error(t("common.error"));
      const { source } = operation;
      const payload = {
        ...operation.request,
        remind_me:
          operation.request.remind_me ?? operation.values.remind_me ?? false,
      };
      const edit = await reserve(
        source,
        operation.kind === "update" ? operation.id : undefined,
        payload,
        // A cleared label can submit a different type name on each retry.
        // Compare the values sent, including the default, after a lost reply.
        {
          ...operation.values,
          label: payload.label ?? operation.values.label,
          remind_me: payload.remind_me,
        },
        operation.baseline,
      );
      if (!current()) throw new Error(t("common.error"));
      const request = {
        ...payload,
        submission_id: edit.key,
        remind_me: edit.changes?.includes("remind_me")
          ? payload.remind_me
          : operation.request.remind_me,
      };
      return edit.target === undefined
        ? api.importantDates.contactsDatesCreate(
            source.vaultId,
            source.contactId,
            request,
          )
        : api.importantDates.contactsDatesUpdate(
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
          ? t("modules.important_dates.updated")
          : t("modules.important_dates.added"),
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

  const deleteMutation = useCalendarDeletion("date", scope);

  return { saveMutation, deleteMutation };
}
