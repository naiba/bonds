import type { QueryClient } from "@tanstack/react-query";
import type { APIError } from "@/api";
import {
  captureAuthenticationSubjectRevision,
  isAuthenticationSubjectRevisionCurrent,
} from "@/utils/authenticationSubjectRevision";
import { useLayoutEffect, useRef, useState } from "react";
import {
  queryKeyPrefixes,
  type ContactQueryScope,
} from "@/utils/queryInvalidation";

// These responses reject the write before commit. Correct the payload
// under the same reservation so a later edit cannot be overwritten.
// An unqualified conflict may instead mean the reservation has expired.
export function isCorrectableCalendarError(error: APIError | undefined) {
  return (
    error?.code === "VALIDATION_ERROR" ||
    error?.code === "BAD_REQUEST" ||
    (error?.code === "CONFLICT" &&
      error.details?.reason === "IMPORTANT_DATE_SINGLETON")
  );
}

// The HTTP interceptor returns plain failures for network errors and
// unstructured gateway replies. Local validation and explicit denials
// cannot hide a committed write.
export function mayHaveCommitted(error: unknown) {
  if (!error || typeof error !== "object" || error instanceof Error)
    return false;
  const { code } = error as APIError;
  return !code || code === "NETWORK_ERROR" || code === "INTERNAL_ERROR";
}

// Invalidation alone can reuse an initial read that started before a
// write. An unmounted list can also finish its old fetch and clear the
// stale flag. Cancel both before refreshing the submitted contact.
export function cancelCalendarReads(
  client: QueryClient,
  source: ContactQueryScope,
) {
  const { calendar, reminder } = queryKeyPrefixes;
  for (const keys of [calendar, reminder]) {
    void client.cancelQueries({ queryKey: keys.contact(source) });
    void client.cancelQueries({ queryKey: keys.vault(source.vaultId) });
  }
}

// Profile, date and reminder writes can all change the same schedule.
// The QueryClient outlives the editor. A distinct key also detaches its
// observer on navigation so a pending write keeps its original scope.
export function contactCalendarWriter(contact: ContactQueryScope) {
  const mutationKey = queryKeyPrefixes.calendar.contact(contact);
  const subject = captureAuthenticationSubjectRevision();
  // Keep serialization per contact, but detach observers on account change.
  // Otherwise an old queued request can acquire the new writer's callbacks.
  return {
    subject,
    current: () => isAuthenticationSubjectRevisionCurrent(subject),
    options: {
      mutationKey: [...mutationKey, subject.value],
      scope: { id: JSON.stringify(mutationKey) },
    },
  };
}

export function useContactEditSession<T>(scope: ContactQueryScope) {
  const { vaultId, contactId } = scope;
  const subject = captureAuthenticationSubjectRevision();
  const [session, setSession] = useState<{
    key: number;
    subject: typeof subject;
    contact: ContactQueryScope;
    value: T;
  }>();
  const opening = useRef(0);
  const current = useRef<ContactQueryScope | undefined>(undefined);

  // Hiding the draft would revive it on Back. Discard it before rendering
  // the new contact and remount the modal to avoid a stale exit animation.
  if (
    session &&
    (session.subject !== subject ||
      session.contact.vaultId !== vaultId ||
      session.contact.contactId !== contactId)
  ) {
    setSession(undefined);
  }
  useLayoutEffect(() => {
    return () => {
      current.current = undefined;
    };
  }, [vaultId, contactId, subject]);

  function begin() {
    // Each opening owns a distinct scope, even when reopening the same contact.
    const source = Object.freeze({ vaultId, contactId });
    // resetFields cannot revoke an in-flight validation. Give each opening
    // its own form, keeping the same key when a save updates its baseline.
    opening.current++;
    current.current = source;
    return source;
  }

  function isCurrent(source: ContactQueryScope) {
    return (
      current.current === source &&
      isAuthenticationSubjectRevisionCurrent(subject)
    );
  }

  function open(value: T, source = begin()) {
    if (isCurrent(source))
      setSession({ key: opening.current, subject, contact: source, value });
  }

  function close() {
    current.current = undefined;
    setSession(undefined);
  }

  function closeSaved(source: ContactQueryScope) {
    // Original writes and cache refreshes still finish after cancel or navigation.
    if (isCurrent(source)) close();
  }

  return {
    session,
    modalKey: subject.value + "/" + `${vaultId}/${contactId}`,
    begin,
    isCurrent,
    open,
    close,
    closeSaved,
  };
}
