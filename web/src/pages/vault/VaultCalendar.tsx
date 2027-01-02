import { useState, useMemo, useRef } from "react";
import { useParams, useNavigate } from "react-router-dom";
import {
  Card,
  Typography,
  Button,
  Calendar,
  type CalendarProps,
  Badge,
  theme,
  Modal,
  Empty,
  Select,
  Radio,
  Space,
} from "antd";
import {
  ArrowLeftOutlined,
  CalendarOutlined,
  LeftOutlined,
  RightOutlined,
} from "@ant-design/icons";
import { useQuery } from "@tanstack/react-query";
import { api } from "@/api";
import type {
  GithubComNaibaBondsInternalDtoCalendarDateItem as CalendarDateItem,
  GithubComNaibaBondsInternalDtoCalendarReminderItem as CalendarReminderItem,
} from "@/api/generated/data-contracts";
import type { Dayjs } from "dayjs";
import dayjsConfig from "@rc-component/picker/generate/dayjs";
import { useDateFormat, viewerToday } from "@/utils/dateFormat";
import { useTranslation } from "react-i18next";
import { calendarDateFromParts } from "@/utils/dateOnlyInput";
import { queryKeyPrefixes } from "@/utils/queryInvalidation";

const { Title } = Typography;

interface CalendarItem {
  type: "date" | "reminder";
  label: string;
  contactName: string;
  contactId: string;
  dateStr: string;
  calendarType?: string;
}

// Ant Design reads "today" from its adapter independently of the selected
// date. Give each zone its own grid without changing other date pickers.
function ViewerCalendar({
  tz,
  ...props
}: CalendarProps<Dayjs> & { tz?: string }) {
  const [Grid] = useState(() =>
    Calendar.generateCalendar({
      ...dayjsConfig,
      getNow: () => viewerToday({ tz }),
    }),
  );
  return <Grid {...props} />;
}

export default function VaultCalendar() {
  const { id } = useParams<{ id: string }>();
  const vaultId = id!;
  const navigate = useNavigate();
  const { t } = useTranslation();
  const { token } = theme.useToken();
  const [selectedDate, setSelectedDate] = useState<string | null>(null);
  const { tz, isPending } = useDateFormat();
  const [navigatedDate, setPanelDate] = useState<Dayjs>();
  // UTC-backed calendar fields keep skipped local days (Apia, 2011-12-30).
  const panelDate = navigatedDate ?? viewerToday({ tz }).startOf("day");
  const [calendarMode, setCalendarMode] = useState<"month" | "year">("month");
  const panelChangingRef = useRef(0);

  const panelYear = panelDate.year();
  const panelMonth = panelDate.month() + 1;

  type CalendarPayload =
    | {
        important_dates?: CalendarDateItem[];
        reminders?: CalendarReminderItem[];
      }
    | undefined;

  const { data: monthData } = useQuery({
    queryKey: [
      ...queryKeyPrefixes.calendar.vault(vaultId),
      "month",
      panelYear,
      panelMonth,
    ],
    queryFn: async () => {
      const res = await api.calendar.calendarYearsMonthsDetail(
        String(vaultId),
        panelYear,
        panelMonth,
      );
      return res.data as CalendarPayload;
    },
    enabled: !isPending && !!vaultId && calendarMode === "month",
  });

  const { data: yearData } = useQuery({
    queryKey: [...queryKeyPrefixes.calendar.vault(vaultId), "year", panelYear],
    queryFn: async () => {
      // Read all occurrences from one snapshot. A cross-month edit can
      // otherwise appear twice or disappear between monthly requests.
      const res = await api.calendar.calendarList(vaultId, { year: panelYear });
      return res.data as CalendarPayload;
    },
    enabled: !isPending && !!vaultId && calendarMode === "year",
  });

  const { data: dayDetail } = useQuery({
    queryKey: [
      ...queryKeyPrefixes.calendar.vault(vaultId),
      "day",
      selectedDate,
    ],
    queryFn: async () => {
      const [y, m, d] = selectedDate!.split("-").map(Number);
      const res = await api.calendar.calendarYearsMonthsDaysDetail(
        String(vaultId),
        y,
        m,
        d,
      );
      return res.data as CalendarPayload;
    },
    enabled: selectedDate !== null,
  });

  const itemsByDate = useMemo(() => {
    const map = new Map<string, CalendarItem[]>();

    function dateKey(
      year: number | null,
      month: number | null,
      day: number | null,
    ): string | null {
      if (!month || !day) return null;
      return (
        calendarDateFromParts(year ?? panelYear, month, day)?.format(
          "YYYY-MM-DD",
        ) ?? null
      );
    }

    const src = calendarMode === "year" ? yearData : monthData;
    const dates = src?.important_dates ?? [];
    const reminders = src?.reminders ?? [];
    for (const d of dates) {
      const key = dateKey(null, d.month ?? null, d.day ?? null);
      if (!key) continue;
      if (!map.has(key)) map.set(key, []);
      map.get(key)!.push({
        type: "date",
        label: d.label ?? "",
        contactName: d.contact_name ?? "",
        contactId: d.contact_id ?? "",
        dateStr: key,
        calendarType: d.calendar_type,
      });
    }
    for (const r of reminders) {
      const key = dateKey(
        r.type === "recurring_year" ? null : (r.year ?? null),
        r.month ?? null,
        r.day ?? null,
      );
      if (!key) continue;
      if (!map.has(key)) map.set(key, []);
      map.get(key)!.push({
        type: "reminder",
        label: r.label ?? "",
        contactName: r.contact_name ?? "",
        contactId: r.contact_id ?? "",
        dateStr: key,
        calendarType: r.calendar_type,
      });
    }
    return map;
  }, [calendarMode, monthData, yearData, panelYear]);

  const itemsByMonth = useMemo(() => {
    const map = new Map<number, CalendarItem[]>();
    for (const [, items] of itemsByDate) {
      for (const item of items) {
        const m = parseInt(item.dateStr.split("-")[1], 10);
        if (!map.has(m)) map.set(m, []);
        map.get(m)!.push(item);
      }
    }
    return map;
  }, [itemsByDate]);

  function cellRender(date: Dayjs, info: { type: "date" | "month" }) {
    if (info.type === "month") {
      const month = date.month() + 1;
      const items = itemsByMonth.get(month);
      if (!items?.length) return null;
      const dateCount = items.filter((i) => i.type === "date").length;
      const reminderCount = items.filter((i) => i.type === "reminder").length;
      return (
        <div>
          {dateCount > 0 && (
            <Badge
              status="success"
              text={`${dateCount} ${t("vault.calendar.important_dates")}`}
            />
          )}
          {reminderCount > 0 && (
            <Badge
              status="warning"
              text={`${reminderCount} ${t("vault.calendar.reminders")}`}
            />
          )}
        </div>
      );
    }

    const key = date.format("YYYY-MM-DD");
    const items = itemsByDate.get(key);
    if (!items?.length) return null;

    return (
      <div onClick={() => setSelectedDate(key)} style={{ cursor: "pointer" }}>
        <ul style={{ listStyle: "none", padding: 0, margin: 0 }}>
          {items.map((item, i) => (
            <li key={i}>
              <Badge
                status={item.type === "date" ? "success" : "warning"}
                text={
                  <span style={{ fontSize: 11 }}>
                    {item.contactName
                      ? `${item.contactName} - ${item.label}`
                      : item.label}
                  </span>
                }
              />
            </li>
          ))}
        </ul>
      </div>
    );
  }

  return (
    <div style={{ maxWidth: 960, margin: "0 auto" }}>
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
        <CalendarOutlined style={{ fontSize: 20, color: token.colorPrimary }} />
        <Title level={4} style={{ margin: 0 }}>
          {t("vault.calendar.title")}
        </Title>
      </div>

      <Card
        loading={isPending}
        style={{
          boxShadow: token.boxShadowTertiary,
          borderRadius: token.borderRadiusLG,
          padding: 8,
        }}
      >
        <ViewerCalendar
          key={tz}
          tz={tz}
          value={panelDate}
          mode={calendarMode}
          headerRender={({ value, type, onChange, onTypeChange }) => {
            const current = value as Dayjs;
            const year = current.year();
            const month = current.month();
            const yearOptions: { label: string; value: number }[] = [];
            for (let i = year - 10; i <= year + 10; i += 1) {
              yearOptions.push({ label: String(i), value: i });
            }
            const monthOptions = Array.from({ length: 12 }, (_, i) => ({
              label: current.month(i).format("MMM"),
              value: i,
            }));
            const goPrev = () => {
              const next =
                type === "year"
                  ? current.year(year - 1)
                  : current.month(month - 1);
              onChange(next);
            };
            const goNext = () => {
              const next =
                type === "year"
                  ? current.year(year + 1)
                  : current.month(month + 1);
              onChange(next);
            };
            return (
              <div
                style={{
                  display: "flex",
                  flexWrap: "wrap",
                  alignItems: "center",
                  justifyContent: "flex-end",
                  gap: 8,
                  padding: "8px 0",
                }}
              >
                <Space.Compact>
                  <Button
                    aria-label={t("vault.calendar.prev")}
                    icon={<LeftOutlined />}
                    onClick={goPrev}
                  />
                  <Button
                    aria-label={t("vault.calendar.next")}
                    icon={<RightOutlined />}
                    onClick={goNext}
                  />
                </Space.Compact>
                <Select
                  size="middle"
                  value={year}
                  options={yearOptions}
                  onChange={(v) => onChange(current.year(v))}
                  style={{ width: 96 }}
                />
                {type === "month" && (
                  <Select
                    size="middle"
                    value={month}
                    options={monthOptions}
                    onChange={(v) => onChange(current.month(v))}
                    style={{ width: 110 }}
                  />
                )}
                <Radio.Group
                  value={type}
                  onChange={(e) => onTypeChange(e.target.value)}
                  optionType="button"
                  buttonStyle="solid"
                >
                  <Radio.Button value="month">
                    {t("vault.calendar.view_month")}
                  </Radio.Button>
                  <Radio.Button value="year">
                    {t("vault.calendar.view_year")}
                  </Radio.Button>
                </Radio.Group>
              </div>
            );
          }}
          cellRender={(date, info) =>
            cellRender(date as Dayjs, info as { type: "date" | "month" })
          }
          onSelect={(date) => {
            if (Date.now() - panelChangingRef.current < 300) {
              return;
            }
            if (calendarMode === "month") {
              setSelectedDate((date as Dayjs).format("YYYY-MM-DD"));
            }
          }}
          onPanelChange={(date, mode) => {
            panelChangingRef.current = Date.now();
            setPanelDate(date as Dayjs);
            setCalendarMode(mode);
          }}
        />
      </Card>

      <Modal
        title={
          selectedDate
            ? `${t("vault.calendar.day_detail")} — ${selectedDate}`
            : ""
        }
        open={selectedDate !== null}
        onCancel={() => setSelectedDate(null)}
        footer={null}
      >
        {dayDetail ? (
          <div>
            {(dayDetail.important_dates ?? []).map(
              (d: CalendarDateItem, i: number) => (
                <div
                  key={`d-${i}`}
                  style={{
                    marginBottom: 8,
                    cursor: d.contact_id ? "pointer" : undefined,
                  }}
                  onClick={() =>
                    d.contact_id &&
                    navigate(`/vaults/${vaultId}/contacts/${d.contact_id}`)
                  }
                >
                  <Badge
                    status="success"
                    text={
                      d.contact_name
                        ? `${d.contact_name} - ${d.label ?? ""}`
                        : (d.label ?? "")
                    }
                  />
                </div>
              ),
            )}
            {(dayDetail.reminders ?? []).map(
              (r: CalendarReminderItem, i: number) => (
                <div
                  key={`r-${i}`}
                  style={{
                    marginBottom: 8,
                    cursor: r.contact_id ? "pointer" : undefined,
                  }}
                  onClick={() =>
                    r.contact_id &&
                    navigate(`/vaults/${vaultId}/contacts/${r.contact_id}`)
                  }
                >
                  <Badge
                    status="warning"
                    text={
                      r.contact_name
                        ? `${r.contact_name} - ${r.label ?? ""}`
                        : (r.label ?? "")
                    }
                  />
                </div>
              ),
            )}
            {!(
              dayDetail.important_dates?.length || dayDetail.reminders?.length
            ) && <Empty description={t("vault.calendar.no_events")} />}
          </div>
        ) : (
          <Empty description={t("vault.calendar.no_events")} />
        )}
      </Modal>
    </div>
  );
}
