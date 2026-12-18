import { useParams, useNavigate } from "react-router-dom";
import { formatCalendarDay } from "@/utils/dateOnlyInput";
import { formatImportantMonthDay } from "@/utils/importantDateDisplay";
import { formatContactName, useNameOrder } from "@/utils/nameFormat";
import { useTranslation } from "react-i18next";
import { useQuery } from "@tanstack/react-query";
import { Typography, Button, Table, theme, Tag } from "antd";
import { BellOutlined, ArrowLeftOutlined } from "@ant-design/icons";
import { api } from "@/api";
import type { Reminder } from "@/api";
import { useDateFormat } from "@/utils/dateFormat";
import { queryKeyPrefixes } from "@/utils/queryInvalidation";

const { Title, Text } = Typography;

type VaultReminderItem = Reminder & {
  first_name?: string | null;
  last_name?: string | null;
  contact_first_name?: string | null;
  contact_last_name?: string | null;
  contact_name?: string | null;
};

function getReminderContactName(
  nameOrder: string,
  record: VaultReminderItem,
): string {
  const formattedName = record.contact_name?.trim();
  if (formattedName) return formattedName;

  const contactNameFromRecord = formatContactName(nameOrder, record);
  if (contactNameFromRecord !== "Unknown") return contactNameFromRecord;

  return [record.contact_first_name, record.contact_last_name]
    .filter(Boolean)
    .join(" ")
    .trim();
}

export default function VaultReminders() {
  const { id } = useParams<{ id: string }>();
  const vaultId = id!;
  const navigate = useNavigate();
  const { t } = useTranslation();
  const { token } = theme.useToken();
  const nameOrder = useNameOrder();
  const dateFormats = useDateFormat();

  const frequencyLabels: Record<string, string> = {
    one_time: t("modules.reminders.freq_one_time"),
    recurring_week: t("modules.reminders.freq_weekly"),
    recurring_month: t("modules.reminders.freq_monthly"),
    recurring_year: t("modules.reminders.freq_yearly"),
  };

  const { data: reminders = [], isLoading } = useQuery<VaultReminderItem[]>({
    queryKey: [...queryKeyPrefixes.reminder.vault(vaultId)],
    queryFn: async () => {
      const res = await api.reminders.remindersList(String(vaultId));
      return res.data ?? [];
    },
    enabled: !!vaultId,
  });

  return (
    <div style={{ maxWidth: 1000, margin: "0 auto" }}>
      <div
        style={{
          display: "flex",
          alignItems: "center",
          gap: 8,
          marginBottom: 24,
        }}
      >
        <Button
          type="text"
          icon={<ArrowLeftOutlined />}
          onClick={() => navigate(`/vaults/${vaultId}`)}
          style={{ color: token.colorTextSecondary }}
        />
        <BellOutlined style={{ fontSize: 20, color: token.colorPrimary }} />
        <Title level={4} style={{ margin: 0 }}>
          {t("vault.reminders.title")}
        </Title>
      </div>

      <Table<VaultReminderItem>
        dataSource={reminders}
        rowKey="id"
        loading={isLoading}
        pagination={{ pageSize: 20 }}
        locale={{
          emptyText: (
            <div className="bonds-empty-hero">
              <div
                className="bonds-empty-hero-icon"
                style={{ background: token.colorPrimaryBg }}
              >
                <BellOutlined
                  style={{ fontSize: 32, color: token.colorPrimary }}
                />
              </div>
              <div className="bonds-empty-hero-title">
                {t("vault.reminders.title")}
              </div>
              <div
                className="bonds-empty-hero-desc"
                style={{ color: token.colorTextSecondary }}
              >
                {t("empty.reminders")}
              </div>
            </div>
          ),
        }}
        columns={[
          {
            title: t("vault.reminders.label"),
            dataIndex: "label",
            key: "label",
            render: (text) => <Text strong>{text}</Text>,
          },
          {
            title: t("common.contact"),
            key: "contact",
            render: (_, record) => (
              <a
                onClick={(e) => {
                  e.preventDefault();
                  navigate(`/vaults/${vaultId}/contacts/${record.contact_id}`);
                }}
              >
                {getReminderContactName(nameOrder, record)}
              </a>
            ),
          },
          {
            title: t("vault.reminders.date"),
            key: "date",
            render: (_, record) => {
              if (record.month == null || record.day == null) return "-";
              return record.year == null
                ? formatImportantMonthDay(record, dateFormats)
                : formatCalendarDay(
                    record.year,
                    record.month,
                    record.day,
                    dateFormats,
                  );
            },
            sorter: (a, b) => {
              if (!a.year) return b.year ? -1 : 0;
              if (!b.year) return 1;
              return (
                a.year - b.year ||
                (a.month || 1) - (b.month || 1) ||
                (a.day || 1) - (b.day || 1)
              );
            },
          },
          {
            title: t("vault.reminders.type"),
            dataIndex: "type",
            key: "type",
            render: (text) => <Tag>{frequencyLabels[text] ?? text}</Tag>,
          },
        ]}
      />
    </div>
  );
}
