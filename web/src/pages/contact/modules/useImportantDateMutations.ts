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
import { contactCalendarMutationOptions } from "../useContactEditSession";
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
    };

export type ImportantDateDeleteMutationOperation =
  ImportantDateMutationContext & {
    readonly kind: "delete";
    readonly id: number;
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

  const reserve = useCalendarSubmission("date");
  const saveMutation = useMutation({
    ...contactCalendarMutationOptions(scope),
    mutationFn: async (operation: ImportantDateSaveMutationOperation) => {
      const { source } = operation;
      const payload = operation.request;
      const edit = await reserve(
        source,
        operation.kind === "update" ? operation.id : undefined,
        payload,
      );
      const request = { ...payload, submission_id: edit.key };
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
            request,
          );
    },
    onSuccess: async (_data, operation) => {
      await Promise.all([
        queryClient.invalidateQueries({
          queryKey: queryKeyPrefixes.calendar.vault(operation.source.vaultId),
        }),
        queryClient.invalidateQueries({ queryKey: operation.listQueryKey }),
        invalidateReminderQueries(queryClient, operation.affectedScopes),
      ]);
      closeSaveForm(operation.source);
      message.success(
        operation.kind === "update"
          ? t("modules.important_dates.updated")
          : t("modules.important_dates.added"),
      );
    },
    onError: (error: APIError) => message.error(error.message),
  });

  const deleteMutation = useMutation({
    ...contactCalendarMutationOptions(scope),
    mutationFn: (operation: ImportantDateDeleteMutationOperation) =>
      api.importantDates.contactsDatesDelete(
        operation.source.vaultId,
        operation.source.contactId,
        operation.id,
      ),
    onSuccess: async (_data, operation) => {
      await Promise.all([
        queryClient.invalidateQueries({
          queryKey: queryKeyPrefixes.calendar.vault(operation.source.vaultId),
        }),
        queryClient.invalidateQueries({ queryKey: operation.listQueryKey }),
        invalidateReminderQueries(queryClient, operation.affectedScopes),
      ]);
      message.success(t("modules.important_dates.deleted"));
    },
    onError: (error: APIError) => message.error(error.message),
  });

  return { saveMutation, deleteMutation };
}
