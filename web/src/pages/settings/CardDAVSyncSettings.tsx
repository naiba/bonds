import { Alert, App, Button, Card, Form, Select, Spin, Typography } from "antd";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import { api } from "@/api";
import type { APIError, CardDAVMemberSync, Vault } from "@/api";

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

type CardDAVSyncFormValues = {
  label_id?: number | null;
  sync_fields?: string[];
};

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
        label_id: values.label_id ?? undefined,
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

  function handleFinish(values: CardDAVSyncFormValues) {
    const labelID = values.label_id ?? null;
    // Enabling or switching a label hides every contact without it from this
    // member's devices; confirm before the next sync removes them there.
    if (labelID !== null && labelID !== (data?.label_id ?? null)) {
      const labelName =
        data?.labels?.find((label) => label.id === labelID)?.name ?? "";
      modal.confirm({
        title: t("settings.carddav_sync.label_warning_title"),
        content: t("settings.carddav_sync.label_warning", { label: labelName }),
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
        label_id: data.label_id ?? null,
        sync_fields: data.sync_fields ?? [],
      }}
      onFinish={handleFinish}
      data-testid={`carddav-sync-form-${vaultId}`}
    >
      <Form.Item
        name="label_id"
        label={t("settings.carddav_sync.label")}
        extra={t("settings.carddav_sync.label_help")}
      >
        <Select
          allowClear
          placeholder={t("settings.carddav_sync.label_placeholder")}
          options={(data.labels ?? []).map((label) => ({
            value: label.id,
            label: label.name,
          }))}
          notFoundContent={t("settings.carddav_sync.no_labels")}
        />
      </Form.Item>
      <Form.Item
        name="sync_fields"
        label={t("settings.carddav_sync.sync_fields")}
        extra={t("settings.carddav_sync.sync_fields_help")}
      >
        <Select
          mode="multiple"
          allowClear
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
