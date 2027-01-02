import { useQuery } from "@tanstack/react-query";
import { api } from "@/api";

/**
 * Contact-like type that works with both full ContactResponse and partial objects.
 */
export interface ContactNameFields {
  first_name?: string | null;
  last_name?: string | null;
  middle_name?: string | null;
  nickname?: string | null;
  maiden_name?: string | null;
  prefix?: string | null;
  suffix?: string | null;
}

const CONDITIONAL_BLOCK_REGEX = /\{([a-z_]+)\?\s*(.*?)\}/g;
const VARIABLE_REGEX = /%([a-z_]+)%/g;
const EMPTY_PARENS = /\(\s*\)/g;

function nameFields(contact: ContactNameFields): Record<string, string> {
  return Object.assign(Object.create(null), {
    first_name: contact.first_name ?? "",
    last_name: contact.last_name ?? "",
    middle_name: contact.middle_name ?? "",
    nickname: contact.nickname ?? "",
    maiden_name: contact.maiden_name ?? "",
  });
}

function fallbackNameParts(fields: Record<string, string>): string[] {
  const primary = [fields.first_name, fields.last_name].filter((part) => part.trim());
  if (primary.length) return primary;
  const other = [fields.middle_name, fields.nickname, fields.maiden_name].find((part) => part.trim());
  return other ? [other] : [];
}

/**
 * Format a contact name using a Monica-style name_order template.
 * Template variables: %first_name%, %last_name%, %middle_name%, %nickname%, %maiden_name%
 * Conditional blocks: {nickname? (%nickname%)} - evaluates to the inner string if nickname is truthy (trimmed).
 * prefix is always prepended; suffix is always appended (not part of template).
 * Empty parentheses are removed. Falls back to "Unknown" if result is empty.
 */
export function formatContactName(
  nameOrder: string,
  contact: ContactNameFields,
): string {
  const fieldMap = nameFields(contact);

  let result = nameOrder.replace(CONDITIONAL_BLOCK_REGEX, (_, conditionKey: string, innerText: string) => {
    const val = fieldMap[conditionKey] ?? "";
    if (val.trim()) {
      return innerText;
    }
    return "";
  });

  let resolved = false;
  result = result.replace(VARIABLE_REGEX, (_, key: string) => {
    const value = fieldMap[key] ?? "";
    if (value.trim()) resolved = true;
    return value;
  });

  // Remove empty parentheses like "()" left when nickname is empty
  result = result.replace(EMPTY_PARENS, "");

  // Literal separators alone do not identify the contact.
  if (!resolved) result = fallbackNameParts(fieldMap).join(" ");

  // Prepend prefix if present
  const prefix = (contact.prefix ?? "").trim();
  if (prefix) {
    result = `${prefix} ${result}`;
  }

  // Append suffix if present
  const suffix = (contact.suffix ?? "").trim();
  if (suffix) {
    result = `${result} ${suffix}`;
  }

  // Collapse whitespace and trim
  result = result.replace(/\s+/g, " ").trim();

  return result || "Unknown";
}

// A visible initial can span a surrogate pair and several combining marks.
const graphemes = typeof Intl.Segmenter === "function"
  ? new Intl.Segmenter(undefined, { granularity: "grapheme" })
  : undefined;

export function nameInitial(value = ""): string {
  if (graphemes) return graphemes.segment(value).containing(0)?.segment ?? "";
  // Older browsers can still preserve the complete first code point.
  return value[Symbol.iterator]().next().value ?? "";
}

/**
 * Extract initials from the name template.
 * Takes the first character of each resolved %variable% in the template,
 * limited to 2 characters. Falls back to "?" if empty.
 */
export function formatContactInitials(
  nameOrder: string,
  contact: ContactNameFields,
): string {
  const fieldMap = nameFields(contact);

  const initials: string[] = [];
  const resolvedTemplate = nameOrder.replace(CONDITIONAL_BLOCK_REGEX, (_, conditionKey: string, innerText: string) => {
    const val = fieldMap[conditionKey] ?? "";
    return val.trim() ? innerText : "";
  });

  // Use a fresh regex for each call
  const regex = /%([a-z_]+)%/g;
  let match: RegExpExecArray | null;
  while ((match = regex.exec(resolvedTemplate)) !== null) {
    const value = fieldMap[match[1]] ?? "";
    if (value.trim()) {
      initials.push(nameInitial(value.trim()));
    }
  }

  if (!initials.length) {
    for (const value of fallbackNameParts(fieldMap)) initials.push(nameInitial(value.trim()));
  }
  return initials.slice(0, 2).join("").toUpperCase() || "?";
}

export const DEFAULT_NAME_ORDER = "%first_name% %last_name%";

/**
 * Hook to get the user's name_order preference.
 * Uses TanStack Query with a long stale time to avoid refetching.
 */
export function useNameOrder(): string {
  const { data } = useQuery({
    queryKey: ["settings", "preferences"],
    queryFn: async () => {
      const res = await api.preferences.preferencesList();
      return res.data!;
    },
    staleTime: 5 * 60 * 1000, // 5 minutes
    gcTime: 30 * 60 * 1000, // 30 minutes
  });

  return data?.name_order || DEFAULT_NAME_ORDER;
}
