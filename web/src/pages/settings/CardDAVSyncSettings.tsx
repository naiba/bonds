import {
  Alert,
  App,
  Button,
  Card,
  Form,
  Select,
  Space,
  Spin,
  Typography,
} from "antd";
import { DeleteOutlined, PlusOutlined } from "@ant-design/icons";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import { api } from "@/api";
import type {
  APIError,
  CardDAVMemberSync,
  CardDAVSyncCondition,
  Vault,
} from "@/api";

const { Text } = Typography;

const CARDDAV_SYNC_FIELDS = [
  "nickname",
  "organization",
  "birthday",
  "anniversary",
  "phone",
  "email",
  "address",
  "social",
  "note",
  "photo",
] as const;

// Contact fields a "field is filled" condition can test (server: CardDAVPresenceFields).
const CARDDAV_CONDITION_FIELDS = [
  "phone",
  "email",
  "first_name",
  "last_name",
  "nickname",
  "organization",
  "job_title",
  "address",
] as const;

type CardDAVSyncFormValues = {
  match: "all" | "any";
  conditions?: CardDAVSyncCondition[];
  sync_fields?: string[];
};

function labelIDs(conditions: CardDAVSyncCondition[] | undefined): number[] {
  return (conditions ?? [])
    .filter((condition) => condition.type === "has_label")
    .map((condition) => condition.label_id)
    .filter((id): id is number => id !== undefined && id !== null);
}

function VaultCardDAVSyncForm({ vault }: { vault: Vault }) {
  const { t } = useTranslation();
  const { message, modal } = App.useApp();
  const queryClient = useQueryClient();
  const vaultId = String(vault.id);
  const queryKey = ["vaults", vaultId, "carddav-sync"];
  const { data, isLoading } = useQuery({
    queryKey,
    queryFn: async (): Promise<CardDAVMemberSync> =>
      (await api.carddavSync.carddavSyncGet(vaultId)).data ?? {},
  });
  const saveMutation = useMutation({
    mutationFn: (values: CardDAVSyncFormValues) =>
      api.carddavSync.carddavSyncUpdate(vaultId, {
        match: values.match,
        // Only the fields of each condition's type are sent.
        conditions: (values.conditions ?? []).map((condition) =>
          condition.type === "has_label"
            ? { type: condition.type, label_id: condition.label_id }
            : { type: condition.type, field: condition.field },
        ),
        sync_fields: values.sync_fields ?? [],
      }),
    onSuccess: (res) => {
      queryClient.setQueryData(queryKey, res.data);
      message.success(t("settings.carddav_sync.saved"));
    },
    onError: (error: APIError) => message.error(error.message),
  });

  if (isLoading || !data) {
    return <Spin size="small" />;
  }

  const labelOptions = (data.labels ?? []).map((label) => ({
    value: label.id,
    label: label.name,
  }));

  function handleFinish(values: CardDAVSyncFormValues) {
    // A newly used label hides every contact without it from this member's
    // devices; confirm before the next sync removes them there.
    const savedLabels = labelIDs(data?.conditions);
    const addedLabels = labelIDs(values.conditions).filter(
      (id) => !savedLabels.includes(id),
    );
    if (addedLabels.length > 0) {
      const names = addedLabels
        .map((id) => data?.labels?.find((label) => label.id === id)?.name)
        .filter(Boolean)
        .join(", ");
      modal.confirm({
        title: t("settings.carddav_sync.label_warning_title"),
        content: t("settings.carddav_sync.label_warning", { labels: names }),
        okText: t("common.save"),
        cancelText: t("common.cancel"),
        onOk: () => saveMutation.mutateAsync(values),
      });
      return;
    }
    saveMutation.mutate(values);
  }

  return (
    <Form<CardDAVSyncFormValues>
      // Unique form names keep field ids distinct across vault forms.
      name={`carddav-sync-${vaultId}`}
      layout="vertical"
      initialValues={{
        match: data.match === "any" ? "any" : "all",
        conditions: data.conditions ?? [],
        sync_fields: data.sync_fields ?? [],
      }}
      onFinish={handleFinish}
      data-testid={`carddav-sync-form-${vaultId}`}
    >
      <Form.Item
        label={t("settings.carddav_sync.conditions")}
        extra={t("settings.carddav_sync.conditions_help")}
      >
        <Form.Item name="match" noStyle>
          <Select
            aria-label={t("settings.carddav_sync.match")}
            style={{ width: 200, marginBottom: 8 }}
            options={[
              { value: "all", label: t("settings.carddav_sync.match_all") },
              { value: "any", label: t("settings.carddav_sync.match_any") },
            ]}
          />
        </Form.Item>
        <Form.List name="conditions">
          {(rows, { add, remove }) => (
            <>
              {rows.map((row) => (
                <Space key={row.key} align="start" wrap>
                  <Form.Item name={[row.name, "type"]} noStyle>
                    <Select
                      aria-label={t(
                        "settings.carddav_sync.condition_type_label",
                      )}
                      style={{ width: 160, marginBottom: 8 }}
                      options={[
                        {
                          value: "field_filled",
                          label: t(
                            "settings.carddav_sync.condition_type.field_filled",
                          ),
                        },
                        {
                          value: "has_label",
                          label: t(
                            "settings.carddav_sync.condition_type.has_label",
                          ),
                        },
                      ]}
                    />
                  </Form.Item>
                  <Form.Item
                    noStyle
                    shouldUpdate={(previous, current) =>
                      previous.conditions?.[row.name]?.type !==
                      current.conditions?.[row.name]?.type
                    }
                  >
                    {({ getFieldValue }) =>
                      getFieldValue(["conditions", row.name, "type"]) ===
                      "has_label" ? (
                        <Form.Item
                          name={[row.name, "label_id"]}
                          rules={[
                            { required: true, message: t("common.required") },
                          ]}
                          style={{ marginBottom: 8 }}
                        >
                          <Select
                            aria-label={t(
                              "settings.carddav_sync.label_placeholder",
                            )}
                            style={{ width: 200 }}
                            placeholder={t(
                              "settings.carddav_sync.label_placeholder",
                            )}
                            options={labelOptions}
                            notFoundContent={t(
                              "settings.carddav_sync.no_labels",
                            )}
                          />
                        </Form.Item>
                      ) : (
                        <Form.Item
                          name={[row.name, "field"]}
                          rules={[
                            { required: true, message: t("common.required") },
                          ]}
                          style={{ marginBottom: 8 }}
                        >
                          <Select
                            aria-label={t(
                              "settings.carddav_sync.field_placeholder",
                            )}
                            style={{ width: 200 }}
                            placeholder={t(
                              "settings.carddav_sync.field_placeholder",
                            )}
                            options={CARDDAV_CONDITION_FIELDS.map((field) => ({
                              value: field,
                              label: t(
                                `settings.carddav_sync.condition_field.${field}`,
                              ),
                            }))}
                          />
                        </Form.Item>
                      )
                    }
                  </Form.Item>
                  <Button
                    type="text"
                    icon={<DeleteOutlined />}
                    aria-label={t("settings.carddav_sync.remove_condition")}
                    onClick={() => remove(row.name)}
                  />
                </Space>
              ))}
              <div>
                <Button
                  icon={<PlusOutlined />}
                  onClick={() => add({ type: "has_label" })}
                >
                  {t("settings.carddav_sync.add_condition")}
                </Button>
              </div>
            </>
          )}
        </Form.List>
      </Form.Item>
      <Form.Item
        name="sync_fields"
        label={t("settings.carddav_sync.sync_fields")}
        extra={t("settings.carddav_sync.sync_fields_help")}
      >
        <Select
          mode="multiple"
          allowClear
          aria-label={t("settings.carddav_sync.sync_fields")}
          placeholder={t("settings.carddav_sync.sync_fields_placeholder")}
          options={CARDDAV_SYNC_FIELDS.map((field) => ({
            value: field,
            label: t(`settings.carddav_sync.sync_field.${field}`),
          }))}
        />
      </Form.Item>
      <Button type="primary" htmlType="submit" loading={saveMutation.isPending}>
        {t("common.save")}
      </Button>
    </Form>
  );
}

export default function CardDAVSyncSettings() {
  const { t } = useTranslation();
  const { data: vaults = [] } = useQuery({
    queryKey: ["vaults"],
    queryFn: async (): Promise<Vault[]> =>
      (await api.vaults.vaultsList()).data ?? [],
  });

  return (
    <Card title={t("settings.carddav_sync.title")} style={{ marginTop: 24 }}>
      <Alert
        type="info"
        showIcon
        message={t("settings.carddav_sync.own_devices_only")}
        style={{ marginBottom: 16 }}
      />
      {vaults.map((vault) => (
        <Card
          key={vault.id}
          type="inner"
          size="small"
          title={vault.name}
          style={{ marginBottom: 16 }}
        >
          <VaultCardDAVSyncForm vault={vault} />
        </Card>
      ))}
      {vaults.length === 0 && (
        <Text type="secondary">{t("settings.carddav_sync.no_vaults")}</Text>
      )}
    </Card>
  );
}
