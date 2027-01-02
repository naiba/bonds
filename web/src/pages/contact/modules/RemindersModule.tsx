import { useId, useState, type ComponentProps } from "react";
import { Card, Button, Form, Input, Select, ConfigProvider, theme } from "antd";
import { PlusOutlined } from "@ant-design/icons";
import { useQuery } from "@tanstack/react-query";
import { api } from "@/api";
import type { Reminder, UserPreferences } from "@/api";
import { useTranslation } from "react-i18next";
import CalendarDatePicker from "@/components/CalendarDatePicker";
import { calendarDateRule } from "@/components/calendarDatePickerValue";
import type { CalendarDatePickerValue } from "@/components/CalendarDatePicker";
import { hasLunarMonthDay } from "@/utils/importantDatePrecision";
import { buildImportantDatePickerValue } from "./importantDatesModuleHelpers";
import { useDateFormat, useViewerToday } from "@/utils/dateFormat";
import type { NormalizedFeedSource } from "@/utils/feedSourceLink";
import {
  queryKeyPrefixes,
  type ContactQueryScope,
  type QueryInvalidationScopes,
} from "@/utils/queryInvalidation";
import { useSourceRecordReveal } from "../contactSourceRecord";
import CalendarEditorModal from "./CalendarEditorModal";
import { useCalendarEditor } from "./useCalendarSubmission";
import { createContactSaveMutationOperation } from "./contactSaveMutationOperation";
import ReminderList from "./ReminderList";
import {
  useReminderMutations,
  type ReminderSaveFormValues,
} from "./useReminderMutations";
import { CONTACT_MODULE_TITLE_KEYS } from "./contactModuleTitleKeys";

const CONTACT_REMINDER_ALLOWED_DATE_PRECISIONS = ["full", "month_day"] as const;

function ReminderDatePicker({
  timeZone,
  ...props
}: ComponentProps<typeof CalendarDatePicker> & { timeZone?: string }) {
  // Keep the opening zone for this keyed draft, even if preferences refresh.
  const [draftZone] = useState(timeZone);
  const today = useViewerToday(draftZone);
  return <CalendarDatePicker {...props} today={today} />;
}

// Imported reminders without an initial date must stay empty until
// the user picks a date. January 1 would start an unintended series.
function reminderPickerDate(r: Reminder): CalendarDatePickerValue | undefined {
  if (!hasLunarMonthDay(r) && (r.day == null || r.month == null)) {
    return undefined;
  }
  return buildImportantDatePickerValue(r);
}

export default function RemindersModule({
  vaultId,
  contactId,
  target,
}: {
  vaultId: string | number;
  contactId: string | number;
  target?: Extract<NormalizedFeedSource, { readonly module: "reminders" }>;
}) {
  const formId = useId();
  const { t } = useTranslation();
  const { token } = theme.useToken();
  const dateFormats = useDateFormat();
  // An explicit disabled={false} overrides the temporary layout's lock.
  const { componentDisabled } = ConfigProvider.useConfig();
  const editorDisabled =
    componentDisabled || dateFormats.isPending || dateFormats.isLoadingError;
  const scope = {
    vaultId: String(vaultId),
    contactId: String(contactId),
  } as const satisfies ContactQueryScope;
  const qk = queryKeyPrefixes.reminder.contact(scope);
  async function load(): Promise<Reminder[]> {
    const res = await api.reminders.contactsRemindersList(
      scope.vaultId,
      scope.contactId,
    );
    return res.data ?? [];
  }
  function formValues(r: Reminder) {
    return {
      label: r.label ?? "",
      calendarDate: reminderPickerDate(r),
      frequency: r.type ?? "",
    };
  }
  const editor = useCalendarEditor<Reminder>(scope, qk, load);
  const editing = editor.session?.value;
  const { session, openEdit } = editor;
  const editingId = session?.value?.id ?? null;
  const affectedScopes = {
    vaultIds: [scope.vaultId],
    contacts: [scope],
  } as const satisfies QueryInvalidationScopes;

  const { data: prefs } = useQuery({
    queryKey: ["settings", "preferences"],
    queryFn: async () => {
      const res = await api.preferences.preferencesList();
      return res.data as UserPreferences | undefined;
    },
  });
  const altCalendar = prefs?.enable_alternative_calendar ?? false;

  const frequencyOptions = [
    { value: "one_time", label: t("modules.reminders.freq_one_time") },
    { value: "recurring_week", label: t("modules.reminders.freq_weekly") },
    { value: "recurring_month", label: t("modules.reminders.freq_monthly") },
    { value: "recurring_year", label: t("modules.reminders.freq_yearly") },
  ];

  const { data: reminders = [], isLoading } = useQuery({
    queryKey: qk,
    queryFn: load,
  });
  const targetAvailable =
    target !== undefined &&
    reminders.some((reminder: Reminder) => reminder.id === target.id);

  useSourceRecordReveal(target, targetAvailable);

  const { saveMutation, deleteMutation } = useReminderMutations({
    scope,
    closeSaveForm: editor.closeSaved,
  });

  return (
    <Card
      title={
        <span style={{ fontWeight: 500 }}>
          {t(CONTACT_MODULE_TITLE_KEYS.reminders)}
        </span>
      }
      styles={{
        header: { borderBottom: `1px solid ${token.colorBorderSecondary}` },
        body: { padding: "16px 24px" },
      }}
      extra={
        <Button
          type="text"
          icon={<PlusOutlined />}
          disabled={editorDisabled}
          onClick={() => editor.open(null)}
          style={{ color: token.colorPrimary }}
        >
          {t("modules.reminders.add")}
        </Button>
      }
    >
      <ReminderList
        reminders={reminders}
        isLoading={isLoading}
        alternativeCalendarEnabled={altCalendar}
        dateFormats={dateFormats}
        frequencyOptions={frequencyOptions}
        onEdit={editorDisabled ? undefined : openEdit}
        onDelete={(id) => {
          deleteMutation.mutate({
            kind: "delete",
            source: scope,
            listQueryKey: qk,
            affectedScopes,
            id,
          });
        }}
      />

      <CalendarEditorModal
        key={editor.modalKey}
        title={
          editingId
            ? t("modules.reminders.modal_edit")
            : t("modules.reminders.modal_add")
        }
        open={session !== undefined}
        onCancel={editor.close}
        okButtonProps={{ htmlType: "submit", form: formId }}
        confirmLoading={
          saveMutation.isPending &&
          saveMutation.variables?.source === session?.contact
        }
      >
        {session && (
          <Form<ReminderSaveFormValues>
            key={session.key}
            id={formId}
            initialValues={editing ? formValues(editing) : undefined}
            layout="vertical"
            onFinish={(values) => {
              if (!editor.isCurrent(session.contact)) return;
              // The interval is not editable here. Sending the original
              // value would overwrite another client's newer interval.
              saveMutation.mutate({
                ...createContactSaveMutationOperation(editingId, values),
                source: session.contact,
                baseline: session.value ? formValues(session.value) : undefined,
                listQueryKey: qk,
                affectedScopes,
              });
            }}
          >
            <Form.Item
              name="label"
              label={t("modules.reminders.label")}
              rules={[{ required: true }]}
            >
              <Input />
            </Form.Item>
            <Form.Item
              name="calendarDate"
              label={t("modules.reminders.date")}
              rules={[
                { required: !editing || !!reminderPickerDate(editing) },
                calendarDateRule(
                  t("calendar.year_required"),
                  t("calendar.invalid_lunar_day"),
                ),
              ]}
            >
              <ReminderDatePicker
                timeZone={dateFormats.tz}
                enableAlternativeCalendar={altCalendar}
                enableDatePrecision
                allowedDatePrecisions={CONTACT_REMINDER_ALLOWED_DATE_PRECISIONS}
              />
            </Form.Item>
            <Form.Item
              name="frequency"
              label={t("modules.reminders.frequency")}
              rules={[{ required: true }]}
            >
              <Select options={frequencyOptions} />
            </Form.Item>
          </Form>
        )}
      </CalendarEditorModal>
    </Card>
  );
}
