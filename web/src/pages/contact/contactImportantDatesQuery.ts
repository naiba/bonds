import { api, type ImportantDate } from "@/api";
import {
  queryKeyPrefixes,
  type ContactQueryScope,
} from "@/utils/queryInvalidation";

export function contactImportantDatesQuery(scope: ContactQueryScope) {
  return {
    queryKey: queryKeyPrefixes.calendar.contact(scope),
    queryFn: async (): Promise<ImportantDate[]> => {
      const response = await api.importantDates.contactsDatesList(
        scope.vaultId,
        scope.contactId,
      );
      return response.data ?? [];
    },
  };
}
