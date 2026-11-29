import { useState } from "react";
import { useParams, useNavigate, useSearchParams } from "react-router-dom";
import {
  Table,
  Button,
  Typography,
  Input,
  Tag,
  Space,
  App,
  Upload,
  theme,
  Select,
  Checkbox,
  Popover,
  Modal,
  Form,
} from "antd";
import {
  PlusOutlined,
  SearchOutlined,
  StarFilled,
  DownloadOutlined,
  UploadOutlined,
  TeamOutlined,
  SettingOutlined,
  ExportOutlined,
  DeleteOutlined,
  TagOutlined,
} from "@ant-design/icons";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "@/api";
import type {
  APIError,
  Company,
  Contact,
  Group,
  PaginationMeta,
  LabelResponse,
  Vault,
  UserPreferences,
} from "@/api";
import { formatContactName, useNameOrder } from "@/utils/nameFormat";
import { useDateFormat, formatDate } from "@/utils/dateFormat";
import { formatContactFirstMetDisplay } from "@/utils/contactFirstMet";
import { formatImportantDateDisplay } from "@/utils/importantDateDisplay";
import type { ColumnsType } from "antd/es/table";
import type { Breakpoint } from "antd";
import { useTranslation } from "react-i18next";
import dayjs from "dayjs";
import ContactMergeModal from "@/pages/contact/ContactMergeModal";
import ContactAvatar from "@/components/ContactAvatar";
import {
  invalidateCalendarQueries,
  invalidateContactQueries,
  invalidateFeedQueries,
  invalidateReminderQueries,
  type QueryInvalidationScopes,
  contactListQueryKey,
} from "@/utils/queryInvalidation";
import { invalidateVaultTaskImpactQueries } from "@/utils/taskQueryInvalidation";
import { refreshMostConsultedProjections } from "@/utils/mostConsultedProjection";
import { sortLabelsByName } from "@/utils/labelSort";
import { contactSearchParam } from "@/utils/contactSearchTerm";

const { Title, Text } = Typography;
const { Option } = Select;

const SORT_MAP: Record<string, string> = {
  name: "first_name",
  first_met_at: "first_met_at",
  updated_at: "updated_at",
};

const DEFAULT_VISIBLE_COLUMNS = [
  "name",
  "nickname",
  "first_met_at",
  "status",
  "updated_at",
];
const DEFAULT_PAGE = 1;
const DEFAULT_PAGE_SIZE = 20;
const PAGE_SIZE_OPTIONS = ["10", "20", "50", "100"];

type ContactGroupSummary = {
  id: number;
  name: string;
};

type BulkMoveVariables = {
  readonly sourceVaultId: string;
  readonly targetVaultId: string;
  readonly selectedContactIds: readonly string[];
};

type BulkDeleteVariables = {
  readonly vaultId: string;
  readonly selectedContactIds: readonly string[];
};

type BulkLabelVariables = {
  readonly vaultId: string;
  readonly labelId: number;
  readonly selectedContactIds: readonly string[];
};

function parsePositiveInteger(value: string | null): number | null {
  if (!value) return null;
  const parsed = Number(value);
  return Number.isInteger(parsed) && parsed > 0 ? parsed : null;
}

function parsePage(value: string | null): number {
  return parsePositiveInteger(value) ?? DEFAULT_PAGE;
}

function parsePageSize(value: string | null): number {
  const parsed = parsePositiveInteger(value);
  return parsed && PAGE_SIZE_OPTIONS.includes(String(parsed))
    ? parsed
    : DEFAULT_PAGE_SIZE;
}

function buildPaginationSearch(
  params: URLSearchParams,
  page: number,
  pageSize: number,
): string {
  const next = new URLSearchParams(params);
  next.set("page", String(page));
  next.set("per_page", String(pageSize));
  return `?${next.toString()}`;
}

export default function ContactList() {
  const { id } = useParams<{ id: string }>();
  const navigate = useNavigate();
  const [searchParams, setSearchParams] = useSearchParams();
  const vaultId = id!;
  const companyFilter = parsePositiveInteger(searchParams.get("company"));
  const [search, setSearch] = useState("");
  const [sortOverride, setSortOverride] = useState<string | null>(null);
  const [labelFilter, setLabelFilter] = useState<number | null>(
    parsePositiveInteger(searchParams.get("label")),
  );
  const [groupFilter, setGroupFilter] = useState<number | null>(
    parsePositiveInteger(searchParams.get("group")),
  );
  const [statusFilter, setStatusFilter] = useState<string>("active");
  const [columnsOverride, setColumnsOverride] = useState<string[] | null>(null);
  const [selectedContactIds, setSelectedContactIds] = useState<string[]>([]);
  const [mergeContactIds, setMergeContactIds] = useState<string[] | null>(null);
  const { data: currentVault } = useQuery({
    queryKey: ["vaults", vaultId],
    queryFn: async () => (await api.vaults.vaultsDetail(vaultId)).data,
  });
  const [bulkMoveOpen, setBulkMoveOpen] = useState(false);
  const [bulkMoveForm] = Form.useForm<{ target_vault_id: string }>();
  const [bulkLabelOpen, setBulkLabelOpen] = useState(false);
  const [bulkLabelForm] = Form.useForm<{ label_id: number }>();
  const currentPage = parsePage(searchParams.get("page"));
  const pageSize = parsePageSize(searchParams.get("per_page"));
  const contactListSearch = buildPaginationSearch(
    searchParams,
    currentPage,
    pageSize,
  );
  const { message } = App.useApp();
  const queryClient = useQueryClient();
  const { t, i18n } = useTranslation();
  const { token } = theme.useToken();
  const nameOrder = useNameOrder();
  const dateFormats = useDateFormat();
  const { data: preferences } = useQuery<UserPreferences>({
    queryKey: ["settings", "preferences"],
    queryFn: async () => (await api.preferences.preferencesList()).data!,
  });
  const sortBy = sortOverride ?? preferences?.contact_sort_order ?? "name";
  const visibleColumns =
    columnsOverride ??
    preferences?.contact_list_columns ??
    DEFAULT_VISIBLE_COLUMNS;
  const { data: labels = [] } = useQuery<LabelResponse[]>({
    queryKey: ["vault", vaultId, "labels"],
    queryFn: async () =>
      (await api.vaultSettings.settingsLabelsList(String(vaultId))).data ?? [],
  });
  const sortedLabels = sortLabelsByName(
    labels,
    i18n.resolvedLanguage ?? i18n.language,
  );

  const { data: groups = [] } = useQuery<Group[]>({
    queryKey: ["vault", vaultId, "groups"],
    queryFn: async () =>
      (await api.groups.groupsList(String(vaultId))).data ?? [],
  });
  const { data: companies = [] } = useQuery({
    queryKey: ["vaults", vaultId, "companies"],
    queryFn: async (): Promise<Company[]> =>
      (await api.companies.companiesList(String(vaultId))).data ?? [],
  });

  const { data: vaults = [] } = useQuery<Vault[]>({
    queryKey: ["vaults", "bulkMoveTargets"],
    queryFn: async () => (await api.vaults.vaultsList()).data ?? [],
    enabled: bulkMoveOpen,
  });

  const { data: contactsResponse, isLoading } = useQuery({
    queryKey: contactListQueryKey(vaultId, [
      labelFilter,
      groupFilter,
      companyFilter,
      currentPage,
      pageSize,
      sortBy,
      search,
      statusFilter,
    ]),
    queryFn: async () => {
      if (labelFilter && !companyFilter) {
        const res = await api.contacts.contactsLabelsDetail(
          String(vaultId),
          labelFilter,
          {
            page: currentPage,
            per_page: pageSize,
            sort: SORT_MAP[sortBy] ?? "updated_at",
            filter: statusFilter,
          },
        );
        return {
          contacts: res.data ?? [],
          meta: res.meta as PaginationMeta | undefined,
        };
      }
      if (groupFilter && !companyFilter) {
        const res = await api.contacts.contactsList(String(vaultId), {
          per_page: 9999,
          sort: SORT_MAP[sortBy] ?? "updated_at",
          filter: statusFilter,
          ...contactSearchParam(search),
        });
        const filtered = (
          (res.data ?? []) as (Contact & { groups?: ContactGroupSummary[] })[]
        ).filter((c) => c.groups?.some((g) => g.id === groupFilter));
        const start = (currentPage - 1) * pageSize;
        return {
          contacts: filtered.slice(start, start + pageSize),
          meta: {
            ...(res.meta as PaginationMeta),
            total: filtered.length,
          } as PaginationMeta,
        };
      }
      const res = await api.contacts.contactsList(String(vaultId), {
        page: currentPage,
        per_page: pageSize,
        sort: SORT_MAP[sortBy] ?? "updated_at",
        filter: statusFilter,
        ...(companyFilter ? { company_id: companyFilter } : {}),
        ...contactSearchParam(search),
      });
      return {
        contacts: res.data ?? [],
        meta: res.meta as PaginationMeta | undefined,
      };
    },
    enabled: !!vaultId,
    meta: {
      onError: () => message.error(t("contact.list.load_failed")),
    },
  });

  const contacts = contactsResponse?.contacts ?? [];
  const paginationMeta = contactsResponse?.meta;
  const targetVaultOptions = (vaults as Vault[])
    .filter((vault) => vault.id && String(vault.id) !== String(vaultId))
    .map((vault) => ({
      label: vault.name ?? vault.id!,
      value: String(vault.id),
    }));

  const updatePaginationParams = (
    page: number,
    size: number,
    replace = false,
  ) => {
    const nextPage = Number.isInteger(page) && page > 0 ? page : DEFAULT_PAGE;
    const nextPageSize = PAGE_SIZE_OPTIONS.includes(String(size))
      ? size
      : DEFAULT_PAGE_SIZE;
    const nextParams = new URLSearchParams(searchParams);
    nextParams.set("page", String(nextPage));
    nextParams.set("per_page", String(nextPageSize));
    setSearchParams(nextParams, { replace });
  };

  const resetToFirstPage = () =>
    updatePaginationParams(DEFAULT_PAGE, pageSize, true);

  const applyTagFilter = (kind: "label" | "group", value: number | null) => {
    const nextParams = new URLSearchParams(searchParams);
    nextParams.delete("company");
    nextParams.delete("label");
    nextParams.delete("group");
    if (kind === "label") {
      setLabelFilter(value);
      setGroupFilter(null);
      if (value) nextParams.set("label", String(value));
    } else {
      setGroupFilter(value);
      setLabelFilter(null);
      if (value) nextParams.set("group", String(value));
    }
    nextParams.set("page", String(DEFAULT_PAGE));
    nextParams.set("per_page", String(pageSize));
    setSearchParams(nextParams, { replace: true });
  };

  const viewPreferenceMutation = useMutation({
    mutationFn: (data: Partial<UserPreferences>) =>
      api.preferences.preferencesUpdate(data),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["settings", "preferences"] });
    },
    onError: (error: APIError) => message.error(error.message),
  });

  const bulkMoveMutation = useMutation({
    mutationFn: (variables: BulkMoveVariables) =>
      api.contacts.contactsBulkMoveCreate(variables.sourceVaultId, {
        contact_ids: [...variables.selectedContactIds],
        target_vault_id: variables.targetVaultId,
      }),
    onSuccess: async (res, variables) => {
      const result: unknown = res.data;
      const movedCount =
        typeof result === "object" &&
        result !== null &&
        "moved_count" in result &&
        typeof result.moved_count === "number"
          ? result.moved_count
          : variables.selectedContactIds.length;
      const vaultIds = [variables.sourceVaultId, variables.targetVaultId];
      const contacts = variables.selectedContactIds.flatMap((contactId) => [
        { vaultId: variables.sourceVaultId, contactId },
        { vaultId: variables.targetVaultId, contactId },
      ]);
      const affectedScopes = {
        vaultIds,
        contacts,
      } satisfies QueryInvalidationScopes;
      const sourceFeedScopes = {
        vaultIds: [variables.sourceVaultId],
        contacts: variables.selectedContactIds.map((contactId) => ({
          vaultId: variables.sourceVaultId,
          contactId,
        })),
      } satisfies QueryInvalidationScopes;

      await Promise.all([
        invalidateContactQueries(queryClient, affectedScopes.vaultIds),
        invalidateVaultTaskImpactQueries(queryClient, affectedScopes.vaultIds),
        invalidateFeedQueries(queryClient, sourceFeedScopes),
        invalidateCalendarQueries(queryClient, affectedScopes),
        invalidateReminderQueries(queryClient, affectedScopes),
        refreshMostConsultedProjections(queryClient, [
          {
            vaultId: variables.sourceVaultId,
            evictContactIds: variables.selectedContactIds,
          },
          { vaultId: variables.targetVaultId },
        ]),
      ]);
      setSelectedContactIds((currentSelection) =>
        currentSelection.filter(
          (contactId) => !variables.selectedContactIds.includes(contactId),
        ),
      );
      setBulkMoveOpen(false);
      bulkMoveForm.resetFields();
      message.success(
        t("contact.list.bulk_move_success", { count: movedCount }),
      );
    },
    onError: (err: APIError) => {
      message.error(err.message || t("common.error"));
    },
  });

  const bulkLabelMutation = useMutation({
    mutationFn: (variables: BulkLabelVariables) =>
      api.contactLabels.contactsBulkLabelCreate(
        variables.vaultId,
        variables.labelId,
        { contact_ids: [...variables.selectedContactIds] },
      ),
    onSuccess: async (res, variables) => {
      await invalidateContactQueries(queryClient, [variables.vaultId]);
      setBulkLabelOpen(false);
      bulkLabelForm.resetFields();
      message.success(
        t("contact.list.bulk_label_success", {
          count: res.data?.labeled_count ?? 0,
        }),
      );
    },
    onError: (error: APIError) => message.error(error.message),
  });

  const bulkDeleteMutation = useMutation({
    mutationFn: (variables: BulkDeleteVariables) =>
      api.contacts.contactsBulkDelete(variables.vaultId, {
        contact_ids: [...variables.selectedContactIds],
      }),
    onSuccess: async (res, variables) => {
      const deletedCount =
        res.data?.deleted_count ?? variables.selectedContactIds.length;
      const affectedScopes = {
        vaultIds: [variables.vaultId],
        contacts: variables.selectedContactIds.map((contactId) => ({
          vaultId: variables.vaultId,
          contactId,
        })),
      } satisfies QueryInvalidationScopes;
      await Promise.all([
        invalidateContactQueries(queryClient, affectedScopes.vaultIds),
        invalidateVaultTaskImpactQueries(queryClient, affectedScopes.vaultIds),
        invalidateFeedQueries(queryClient, affectedScopes),
        invalidateCalendarQueries(queryClient, affectedScopes),
        invalidateReminderQueries(queryClient, affectedScopes),
        refreshMostConsultedProjections(queryClient, [
          {
            vaultId: variables.vaultId,
            evictContactIds: variables.selectedContactIds,
          },
        ]),
      ]);
      setSelectedContactIds((currentSelection) =>
        currentSelection.filter(
          (contactId) => !variables.selectedContactIds.includes(contactId),
        ),
      );
      message.success(
        t("contact.list.bulk_delete_success", { count: deletedCount }),
      );
    },
    onError: (err: APIError) => {
      message.error(err.message || t("common.error"));
    },
  });

  const handleSortChange = (value: string) => {
    setSortOverride(value);
    resetToFirstPage();
    viewPreferenceMutation.mutate({ contact_sort_order: value });
  };

  const handleSearch = (val: string) => {
    setSearch(val);
    resetToFirstPage();
  };

  const handleColumnToggle = (key: string, checked: boolean) => {
    const next = checked
      ? [...visibleColumns, key]
      : visibleColumns.filter((k) => k !== key);
    setColumnsOverride(next);
    viewPreferenceMutation.mutate({ contact_list_columns: next });
  };

  const allColumns: (ColumnsType<Contact>[number] & {
    key: string;
    alwaysVisible?: boolean;
    responsive?: Breakpoint[];
  })[] = [
    {
      title: t("contact.list.col_name"),
      key: "name",
      alwaysVisible: true,
      render: (_, record) => (
        <div style={{ display: "flex", alignItems: "center", gap: 12 }}>
          <ContactAvatar
            vaultId={String(id)}
            contactId={record.id ?? ""}
            firstName={record.first_name}
            lastName={record.last_name}
            size={34}
            updatedAt={record.updated_at}
          />
          <span style={{ fontWeight: 500 }}>
            {formatContactName(nameOrder, record)}
          </span>
          {record.is_favorite && (
            <StarFilled style={{ color: token.colorWarning, fontSize: 13 }} />
          )}
          {record.needs_verification && (
            <Tag color="warning" style={{ marginInlineEnd: 0 }}>
              {t("contact.needs_verification.badge")}
            </Tag>
          )}
        </div>
      ),
      sorter: (a, b) => (a.first_name ?? "").localeCompare(b.first_name ?? ""),
    },
    {
      title: t("contact.list.col_nickname"),
      dataIndex: "nickname",
      key: "nickname",
      responsive: ["md"] as Breakpoint[],
      render: (val: string) =>
        val ? (
          <Text type="secondary" style={{ fontStyle: "italic" }}>
            {val}
          </Text>
        ) : (
          <Text type="secondary">—</Text>
        ),
    },
    {
      title: t("contact.list.col_birthday"),
      key: "birthday",
      responsive: ["md"] as Breakpoint[],
      render: (_, record) => {
        const birthdate = record.birthdate;
        return birthdate ? (
          <Text type="secondary">
            {formatImportantDateDisplay(birthdate, dateFormats)}
          </Text>
        ) : (
          <Text type="secondary">—</Text>
        );
      },
    },
    {
      title: t("contact.list.col_age"),
      key: "age",
      responsive: ["lg"] as Breakpoint[],
      render: (_, record) => {
        const age = (record as Contact & { age?: number }).age;
        return age != null ? (
          <Text type="secondary">{age}</Text>
        ) : (
          <Text type="secondary">—</Text>
        );
      },
    },
    {
      title: t("contact.list.col_groups"),
      key: "groups",
      responsive: ["lg"] as Breakpoint[],
      render: (_, record) => {
        const groups = (
          record as Contact & { groups?: { id: number; name: string }[] }
        ).groups;
        return groups && groups.length > 0 ? (
          <Space size={4} wrap>
            {groups.map((g) => (
              <Tag key={g.id} color="blue">
                {g.name}
              </Tag>
            ))}
          </Space>
        ) : (
          <Text type="secondary">—</Text>
        );
      },
    },
    {
      title: t("contact.list.col_status"),
      key: "status",
      responsive: ["lg"] as Breakpoint[],
      render: (_, record) =>
        record.is_archived ? (
          <Tag color="default">{t("common.archived")}</Tag>
        ) : (
          <Tag color="green">{t("common.active")}</Tag>
        ),
    },
    {
      title: t("contact.list.col_first_met"),
      dataIndex: "first_met_at",
      key: "first_met_at",
      responsive: ["md"] as Breakpoint[],
      render: (_val: string | undefined, record) =>
        formatContactFirstMetDisplay(record, dateFormats) ? (
          <Text type="secondary">
            {formatContactFirstMetDisplay(record, dateFormats)}
          </Text>
        ) : (
          <Text type="secondary">—</Text>
        ),
      sorter: (a, b) =>
        dayjs(a.first_met_at ?? 0).unix() - dayjs(b.first_met_at ?? 0).unix(),
    },
    {
      title: t("contact.list.col_updated"),
      dataIndex: "updated_at",
      key: "updated_at",
      responsive: ["md"] as Breakpoint[],
      render: (val: string) => (
        <Text type="secondary">{formatDate(val, dateFormats)}</Text>
      ),
      sorter: (a, b) => dayjs(a.updated_at).unix() - dayjs(b.updated_at).unix(),
    },
  ];

  const filteredColumns = allColumns.filter(
    (col) => col.alwaysVisible || visibleColumns.includes(col.key),
  );

  const toggleableColumns = allColumns.filter((col) => !col.alwaysVisible);

  return (
    <div style={{ maxWidth: 960, margin: "0 auto" }}>
      <div
        style={{
          marginBottom: 24,
          paddingBottom: 20,
          borderBottom: `1px solid ${token.colorBorderSecondary}`,
        }}
      >
        <div
          style={{
            display: "flex",
            justifyContent: "space-between",
            alignItems: "center",
            flexWrap: "wrap",
            gap: 12,
          }}
        >
          <div style={{ display: "flex", alignItems: "center", gap: 12 }}>
            <div
              style={{
                width: 40,
                height: 40,
                borderRadius: 12,
                backgroundColor: token.colorPrimaryBg,
                boxShadow: `inset 0 0 0 1px ${token.colorPrimary}20`,
                display: "flex",
                alignItems: "center",
                justifyContent: "center",
              }}
            >
              <TeamOutlined
                style={{ fontSize: 20, color: token.colorPrimary }}
              />
            </div>
            <div>
              <Title level={4} style={{ margin: 0 }}>
                {t("contact.list.title")}
              </Title>
              {!isLoading && (
                <Text type="secondary" style={{ fontSize: 13 }}>
                  {t("contact.list.total", {
                    count: paginationMeta?.total ?? contacts.length,
                  })}
                </Text>
              )}
            </div>
          </div>
          <Space size={8} wrap>
            {selectedContactIds.length >= 2 &&
              (currentVault?.current_user_permission ?? 300) <= 200 && (
                <Button
                  disabled={selectedContactIds.length > 50}
                  onClick={() => setMergeContactIds([...selectedContactIds])}
                >
                  {t("contact.merge.action")}
                </Button>
              )}
            {selectedContactIds.length > 0 && (
              <>
                {(currentVault?.current_user_permission ?? 300) <= 200 && (
                  <Button
                    icon={<TagOutlined />}
                    onClick={() => setBulkLabelOpen(true)}
                  >
                    {t("contact.list.bulk_label_selected", {
                      count: selectedContactIds.length,
                    })}
                  </Button>
                )}
                <Button
                  icon={<ExportOutlined />}
                  onClick={() => setBulkMoveOpen(true)}
                >
                  {t("contact.list.bulk_move_selected", {
                    count: selectedContactIds.length,
                  })}
                </Button>
                <Button
                  danger
                  icon={<DeleteOutlined />}
                  loading={bulkDeleteMutation.isPending}
                  onClick={() => {
                    const selectedSnapshot = Object.freeze([
                      ...selectedContactIds,
                    ]);
                    Modal.confirm({
                      title: t("contact.list.bulk_delete_title", {
                        count: selectedSnapshot.length,
                      }),
                      content: t("contact.list.bulk_delete_warning", {
                        count: selectedSnapshot.length,
                      }),
                      okText: t("common.delete"),
                      okType: "danger",
                      cancelText: t("common.cancel"),
                      onOk: () =>
                        bulkDeleteMutation.mutate(
                          Object.freeze({
                            vaultId,
                            selectedContactIds: selectedSnapshot,
                          }),
                        ),
                    });
                  }}
                >
                  {t("contact.list.bulk_delete_selected", {
                    count: selectedContactIds.length,
                  })}
                </Button>
              </>
            )}
            <Upload
              accept=".vcf"
              showUploadList={false}
              customRequest={async ({ file }) => {
                const sourceVaultId = vaultId;
                try {
                  const res = await api.vcard.contactsImportCreate(
                    sourceVaultId,
                    { file: file as File },
                  );
                  const count = res.data?.imported_count ?? 0;
                  await Promise.all([
                    queryClient.invalidateQueries({
                      queryKey: ["vaults", sourceVaultId, "contacts"],
                    }),
                    invalidateCalendarQueries(queryClient, {
                      vaultIds: [sourceVaultId],
                      contacts: [],
                    }),
                  ]);
                  message.success(t("vcard.importSuccess", { count }));
                } catch {
                  message.error(t("contact.list.load_failed"));
                }
              }}
            >
              <Button icon={<UploadOutlined />}>{t("vcard.import")}</Button>
            </Upload>
            <Button
              icon={<DownloadOutlined />}
              onClick={async () => {
                try {
                  const res = await api.vcard.contactsExportList(
                    String(vaultId),
                  );
                  const blob = new Blob([res as BlobPart]);
                  const url = URL.createObjectURL(blob);
                  const a = document.createElement("a");
                  a.href = url;
                  a.download = "contacts.vcf";
                  a.click();
                  URL.revokeObjectURL(url);
                } catch {
                  message.error(t("contact.list.load_failed"));
                }
              }}
            >
              {t("vcard.exportAll")}
            </Button>
            <Button
              type="primary"
              icon={<PlusOutlined />}
              onClick={() => navigate(`/vaults/${vaultId}/contacts/create`)}
            >
              {t("contact.list.add_contact")}
            </Button>
          </Space>
        </div>
      </div>

      <div
        style={{ marginBottom: 16, display: "flex", gap: 16, flexWrap: "wrap" }}
      >
        <Input
          prefix={
            <SearchOutlined style={{ color: token.colorTextQuaternary }} />
          }
          placeholder={t("contact.list.quick_search")}
          value={search}
          onChange={(e) => handleSearch(e.target.value)}
          allowClear
          style={{ maxWidth: 300 }}
        />
        <Select
          data-testid="contact-sort-select"
          placeholder={t("contact.list.sort_by")}
          value={sortBy}
          onChange={handleSortChange}
          style={{ width: 160 }}
        >
          <Option value="name">{t("contact.list.sort_name")}</Option>
          <Option value="first_met_at">
            {t("contact.list.sort_first_met")}
          </Option>
          <Option value="updated_at">{t("contact.list.sort_updated")}</Option>
        </Select>
        <Popover
          trigger="click"
          placement="bottomRight"
          content={
            <div
              style={{
                display: "flex",
                flexDirection: "column",
                gap: 8,
                minWidth: 160,
              }}
            >
              {toggleableColumns.map((col) => (
                <Checkbox
                  key={col.key}
                  checked={visibleColumns.includes(col.key)}
                  onChange={(e) =>
                    handleColumnToggle(col.key, e.target.checked)
                  }
                >
                  {String(col.title)}
                </Checkbox>
              ))}
            </div>
          }
        >
          <Button icon={<SettingOutlined />}>
            {t("contact.list.columns")}
          </Button>
        </Popover>
        <Select
          data-testid="contact-company-filter"
          placeholder={t("contact.list.filter_company")}
          value={companyFilter}
          options={companies.map((company) => ({
            label: company.name,
            value: company.id,
          }))}
          onChange={(value) => {
            const next = new URLSearchParams(searchParams);
            next.delete("label");
            next.delete("group");
            setLabelFilter(null);
            setGroupFilter(null);
            if (value) next.set("company", String(value));
            else next.delete("company");
            next.delete("page");
            setSearchParams(next);
          }}
          style={{ width: 200 }}
          allowClear
          showSearch
          optionFilterProp="label"
        />
        <Select
          data-testid="contact-label-filter"
          placeholder={t("contact.list.filter_label")}
          value={labelFilter}
          onChange={(v) => applyTagFilter("label", v ?? null)}
          style={{ width: 200 }}
          allowClear
        >
          <Option value={null}>{t("contact.list.all_labels")}</Option>
          {sortedLabels.map((l: LabelResponse) => (
            <Option key={l.id} value={l.id}>
              {l.name}
            </Option>
          ))}
        </Select>
        <Select
          data-testid="contact-group-filter"
          placeholder={t("contact.list.filter_group")}
          value={groupFilter}
          onChange={(v) => applyTagFilter("group", v ?? null)}
          style={{ width: 200 }}
          allowClear
        >
          <Option value={null}>{t("contact.list.all_groups")}</Option>
          {groups.map((g) => (
            <Option key={g.id} value={g.id}>
              {g.name}
            </Option>
          ))}
        </Select>
        <Select
          data-testid="status-filter"
          placeholder={t("contact.list.filter_status")}
          value={statusFilter}
          onChange={(v) => {
            setStatusFilter(v);
            resetToFirstPage();
          }}
          style={{ width: 160 }}
        >
          <Option value="active">{t("contact.list.filter_active")}</Option>
          <Option value="favorites">
            {t("contact.list.filter_favorites")}
          </Option>
          <Option value="needs_verification">
            {t("contact.list.filter_needs_verification")}
          </Option>
          <Option value="archived">{t("contact.list.filter_archived")}</Option>
          <Option value="all">{t("contact.list.filter_all")}</Option>
        </Select>
      </div>

      {mergeContactIds && (
        <ContactMergeModal
          key={vaultId}
          vaultId={vaultId}
          contactIds={mergeContactIds}
          onClose={() => setMergeContactIds(null)}
          onMerged={(contactId) => {
            setMergeContactIds(null);
            setSelectedContactIds([]);
            navigate(`/vaults/${vaultId}/contacts/${contactId}`);
          }}
        />
      )}
      <Table<Contact>
        columns={filteredColumns}
        dataSource={contacts}
        rowKey="id"
        rowSelection={{
          selectedRowKeys: selectedContactIds,
          preserveSelectedRowKeys: true,
          onChange: (keys) => setSelectedContactIds(keys.map(String)),
        }}
        loading={isLoading}
        onRow={(record) => ({
          onClick: (event) => {
            const target = event.target as HTMLElement;
            if (target.closest(".ant-checkbox")) return;
            navigate(
              `/vaults/${vaultId}/contacts/${record.id}${contactListSearch}`,
            );
          },
          style: { cursor: "pointer" },
        })}
        style={{ borderRadius: token.borderRadius }}
        pagination={{
          current: currentPage,
          pageSize: pageSize,
          total: paginationMeta?.total ?? contacts.length,
          pageSizeOptions: PAGE_SIZE_OPTIONS,
          onChange: (page, size) => updatePaginationParams(page, size),
          showSizeChanger: true,
          showTotal: (total) => t("contact.list.total", { count: total }),
        }}
        locale={{
          emptyText: search
            ? t("contact.list.no_match")
            : t("contact.list.no_contacts"),
        }}
      />

      <Modal
        title={t("contact.list.bulk_label_title")}
        open={bulkLabelOpen}
        onCancel={() => {
          setBulkLabelOpen(false);
          bulkLabelForm.resetFields();
        }}
        footer={null}
        destroyOnHidden
      >
        <Form
          form={bulkLabelForm}
          layout="vertical"
          onFinish={(values) => {
            // Snapshot route and selection because both can change before the mutation resolves.
            bulkLabelMutation.mutate(
              Object.freeze({
                vaultId,
                labelId: values.label_id,
                selectedContactIds: Object.freeze([...selectedContactIds]),
              }),
            );
          }}
        >
          <Text type="secondary" style={{ display: "block", marginBottom: 16 }}>
            {t("contact.list.bulk_label_count", {
              count: selectedContactIds.length,
            })}
          </Text>
          <Form.Item
            name="label_id"
            label={t("contact.list.bulk_label_select")}
            rules={[{ required: true, message: t("common.required") }]}
          >
            <Select
              data-testid="bulk-label-select"
              options={sortedLabels.map((label) => ({
                value: label.id,
                label: label.name,
              }))}
              placeholder={t("contact.list.bulk_label_select")}
            />
          </Form.Item>
          <div style={{ display: "flex", justifyContent: "flex-end", gap: 8 }}>
            <Button
              onClick={() => {
                setBulkLabelOpen(false);
                bulkLabelForm.resetFields();
              }}
            >
              {t("common.cancel")}
            </Button>
            <Button
              type="primary"
              htmlType="submit"
              loading={bulkLabelMutation.isPending}
              disabled={selectedContactIds.length === 0}
            >
              {t("contact.list.bulk_label")}
            </Button>
          </div>
        </Form>
      </Modal>

      <Modal
        title={t("contact.list.bulk_move_title")}
        open={bulkMoveOpen}
        onCancel={() => {
          setBulkMoveOpen(false);
          bulkMoveForm.resetFields();
        }}
        footer={null}
        destroyOnHidden
      >
        <Form
          form={bulkMoveForm}
          layout="vertical"
          onFinish={(values) => {
            // Snapshot route and selection because both can change before the mutation resolves.
            bulkMoveMutation.mutate(
              Object.freeze({
                sourceVaultId: vaultId,
                targetVaultId: values.target_vault_id,
                selectedContactIds: Object.freeze([...selectedContactIds]),
              }),
            );
          }}
        >
          <Text type="secondary" style={{ display: "block", marginBottom: 16 }}>
            {t("contact.list.bulk_move_count", {
              count: selectedContactIds.length,
            })}
          </Text>
          <Form.Item
            name="target_vault_id"
            label={t("contact.list.bulk_move_select_vault")}
            rules={[{ required: true, message: t("common.required") }]}
          >
            <Select
              data-testid="bulk-move-vault-select"
              loading={bulkMoveOpen && !vaults.length}
              options={targetVaultOptions}
              placeholder={t("contact.list.bulk_move_select_vault")}
              notFoundContent={t("contact.list.bulk_move_no_targets")}
            />
          </Form.Item>
          <div style={{ display: "flex", justifyContent: "flex-end", gap: 8 }}>
            <Button
              onClick={() => {
                setBulkMoveOpen(false);
                bulkMoveForm.resetFields();
              }}
            >
              {t("common.cancel")}
            </Button>
            <Button
              type="primary"
              htmlType="submit"
              loading={bulkMoveMutation.isPending}
              disabled={selectedContactIds.length === 0}
            >
              {t("contact.list.bulk_move")}
            </Button>
          </div>
        </Form>
      </Modal>
    </div>
  );
}
