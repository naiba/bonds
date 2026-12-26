import { useRef } from "react";
import { useTranslation } from "react-i18next";
import { api } from "@/api";
import type { ContactQueryScope } from "@/utils/queryInvalidation";

type PendingCalendarEdit = {
  readonly key: string;
  readonly target?: number;
  readonly payload: string;
  resolving: boolean;
};

// Mutation scopes serialize sends, but a gateway can lose the response
// after commit. Only the server can decide whether to POST or edit that row.
export function useCalendarSubmission(kind: "date" | "reminder") {
  const { t } = useTranslation();
  const pending = useRef(new WeakMap<ContactQueryScope, PendingCalendarEdit>());
  return async (
    source: ContactQueryScope,
    id: number | undefined,
    request: object,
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
    const edit = {
      key: data.submission_id,
      payload,
      target: data.target_id ?? target,
      resolving: false,
    };
    pending.current.set(source, edit);
    return edit;
  };
}
