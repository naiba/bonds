import type { Reminder } from "@/api";
import { formatImportantDateDisplay } from "@/utils/importantDateDisplay";
import type { DateFormatVariants } from "@/utils/dateFormat";

export function formatReminderDate(
  reminder: Reminder,
  dateFormats: DateFormatVariants,
): string {
  if (reminder.month == null || reminder.day == null) return "";
  // Linked reminders carry the same calendar fields as the important date.
  return formatImportantDateDisplay(reminder, dateFormats);
}
