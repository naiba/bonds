import { useState } from "react";
import {
  Card,
  Button,
  Typography,
  Space,
  Tag,
  App,
  Select,
  Form,
  Modal,
  Spin
} from "antd";
import { PlusOutlined, DeleteOutlined, EditOutlined } from "@ant-design/icons";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "@/api";
import { useTranslation } from "react-i18next";
import type { APIError, Vault } from "@/api";
import { Link } from "react-router-dom";
import { getReadableLabelTagColors } from "@/utils/labelColor";
import { sortLabelsByName } from "@/utils/labelSort";
import { CONTACT_MODULE_TITLE_KEYS } from "./contactModuleTitleKeys";

const { Title, Text } = Typography;

// Select values for existing labels are numeric ids; the "create" option
// carries the typed name so it survives Select clearing its search text.
const CREATE_LABEL_VALUE_PREFIX = "create-label:";
const MANAGER_PERMISSION = 100;

interface LabelsModuleProps {
  vaultId: string;
  contactId: string;
}

export default function LabelsModule({ vaultId, contactId }: LabelsModuleProps) {
  const { t, i18n } = useTranslation();
  const { message } = App.useApp();
  const queryClient = useQueryClient();
  const [isModalOpen, setIsModalOpen] = useState(false);
  const [editingLabel, setEditingLabel] = useState<{ id: number; label_id: number } | null>(null);
  const [labelSearch, setLabelSearch] = useState("");
  const [form] = Form.useForm();

  const { data: labels = [], isLoading } = useQuery({
    queryKey: ["vaults", vaultId, "contacts", contactId, "labels"],
    queryFn: async () => {
      const res = await api.contactLabels.contactsLabelsList(String(vaultId), String(contactId));
      return res.data ?? [];
    },
  });

  const { data: allLabels = [] } = useQuery({
    queryKey: ["vaults", vaultId, "labels"],
    queryFn: async () => {
      const res = await api.vaultSettings.settingsLabelsList(String(vaultId));
      return res.data ?? [];
    },
    enabled: isModalOpen || editingLabel !== null,
  });

  const { data: currentVault } = useQuery<Vault>({
    queryKey: ["vaults", vaultId],
    queryFn: async () => (await api.vaults.vaultsDetail(String(vaultId))).data!,
  });
  // Creating vault labels is Manager-only (same as Vault Settings).
  const canCreateLabels = currentVault?.current_user_permission === MANAGER_PERMISSION;

  const closeAddModal = () => {
    setIsModalOpen(false);
    setLabelSearch("");
    form.resetFields();
  };

  const addMutation = useMutation({
    // Resolves to the server's by-name outcome, or undefined when an existing
    // label was picked by id.
    mutationFn: async ({ label_id }: { label_id: number | string }) => {
      if (typeof label_id === "string") {
        const res = await api.contactLabels.contactsLabelsByNameCreate(String(vaultId), String(contactId), {
          name: label_id.slice(CREATE_LABEL_VALUE_PREFIX.length),
        });
        return res.data;
      }
      await api.contactLabels.contactsLabelsCreate(String(vaultId), String(contactId), { label_id });
      return undefined;
    },
    onSuccess: (byNameOutcome) => {
      queryClient.invalidateQueries({
        queryKey: ["vaults", vaultId, "contacts", contactId, "labels"],
      });
      queryClient.invalidateQueries({ queryKey: ["vaults", vaultId, "labels"] });
      // The server alone decides whether a typed name matches an existing
      // label (by slug, with Go's Unicode case mapping). A client-side copy of
      // that rule diverged for names like "İstanbul", so the message follows
      // the server's flags instead of what the "Create" option implied.
      if (byNameOutcome?.already_assigned) {
        message.info(t("contact.detail.labels.already_assigned", { name: byNameOutcome.name }));
      } else if (byNameOutcome && !byNameOutcome.label_created) {
        message.success(t("contact.detail.labels.existing_label_added", { name: byNameOutcome.name }));
      } else {
        message.success(t("contact.detail.labels.added"));
      }
      closeAddModal();
    },
    onError: (err: APIError) => {
      message.error(err.message || t("common.error"));
    },
  });

  const updateMutation = useMutation({
    mutationFn: ({ id, ...change }: { id: number; label_id: number; expected_label_id: number }) =>
      api.contactLabels.contactsLabelsUpdate(String(vaultId), String(contactId), id, change),
    onSuccess: () => {
      queryClient.invalidateQueries({
        queryKey: ["vaults", vaultId, "contacts", contactId, "labels"],
      });
      message.success(t("contact.detail.labels.updated"));
      setEditingLabel(null);
    },
    onError: (err: APIError) => {
      if (err.code === "CONFLICT") {
        setEditingLabel(null);
        queryClient.invalidateQueries({
          queryKey: ["vaults", vaultId, "contacts", contactId, "labels"],
        });
      }
      message.error(err.message || t("common.error"));
    },
  });

  const removeMutation = useMutation({
    mutationFn: (assignment: { id: number; label_id: number }) =>
      api.contactLabels.contactsLabelsDelete(String(vaultId), String(contactId), assignment.id, {
        expected_label_id: assignment.label_id,
      }),
    onSuccess: () => {
      queryClient.invalidateQueries({
        queryKey: ["vaults", vaultId, "contacts", contactId, "labels"],
      });
      message.success(t("contact.detail.labels.removed"));
    },
    onError: (err: APIError) => {
      message.error(err.message || t("common.error"));
    },
  });

  const sortedAllLabels = sortLabelsByName(
    allLabels,
    i18n.resolvedLanguage ?? i18n.language,
  );

  const availableLabels = sortedAllLabels.filter(
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    (l: any) => !labels.some((cl: any) => cl.label_id === l.id)
  );

  const typedLabelName = labelSearch.trim();
  // Only an exact name match is certain to be the same label; looser matches
  // (case, "-" vs " ", Unicode) are resolved by the server and reported back.
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  const typedNameExists = allLabels.some((l: any) => String(l.name).trim() === typedLabelName);
  const addLabelOptions = [
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    ...availableLabels.map((l: any) => ({ label: l.name, value: l.id as number | string })),
    ...(canCreateLabels && typedLabelName !== "" && !typedNameExists
      ? [{
          label: t("contact.detail.labels.create_option", { name: typedLabelName }),
          value: CREATE_LABEL_VALUE_PREFIX + typedLabelName,
        }]
      : []),
  ];
  const addLabelDisabled = availableLabels.length === 0 && !canCreateLabels;

  const editAvailableLabels = editingLabel
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    ? sortedAllLabels.filter((l: any) => l.id !== editingLabel.label_id && !labels.some((cl: any) => cl.label_id === l.id))
    : [];

  return (
    <Card
      title={
        <div style={{ display: "flex", alignItems: "center", gap: 8 }}>
          <Title level={5} style={{ margin: 0 }}>
            {t(CONTACT_MODULE_TITLE_KEYS.labels)}
          </Title>
        </div>
      }
      extra={
        <Button
          type="primary"
          size="small"
          icon={<PlusOutlined />}
          onClick={() => setIsModalOpen(true)}
        >
          {t("common.add")}
        </Button>
      }
    >
      {isLoading ? (
        <div style={{ textAlign: "center", padding: 20 }}>
          <Spin />
        </div>
      ) : labels.length === 0 ? (
        <div>
          <Text type="secondary">{t("contact.detail.labels.no_labels")}</Text>
          <div style={{ marginTop: 8 }}>
            <Link to={`/vaults/${vaultId}/settings`} style={{ fontSize: 12 }}>
              {t("contact.detail.manage_labels_hint")}
            </Link>
          </div>
        </div>
      ) : (
        <Space size={[8, 8]} wrap>
          {/* eslint-disable-next-line @typescript-eslint/no-explicit-any */}
          {labels.map((label: any) => {
            const labelTagColors = getReadableLabelTagColors(label.bg_color, label.text_color);
            return (
              <Tag
                key={label.id}
                color={labelTagColors.color}
                style={{
                  ...labelTagColors.style,
                  margin: 0,
                  fontSize: 14,
                  padding: "4px 10px",
                  borderRadius: 16,
                  display: "inline-flex",
                  alignItems: "center",
                  gap: 6,
                }}
              >
                {label.name}
                <EditOutlined
                  style={{ cursor: "pointer", opacity: 0.6 }}
                  onClick={() => setEditingLabel({ id: label.id, label_id: label.label_id })}
                />
                <DeleteOutlined
                  style={{ cursor: "pointer", opacity: 0.6 }}
                  onClick={() => removeMutation.mutate(label)}
                />
              </Tag>
            );
          })}
        </Space>
      )}

      <Modal
        title={t("contact.detail.labels.add")}
        open={isModalOpen}
        onCancel={closeAddModal}
        footer={null}
        destroyOnClose={true}
      >
        <Form
          form={form}
          layout="vertical"
          onFinish={(values) => addMutation.mutate(values)}
        >
          <Form.Item
            name="label_id"
            label={t("contact.detail.labels.select_placeholder")}
            rules={[{ required: true }]}
          >
            <Select
              placeholder={
                canCreateLabels
                  ? t("contact.detail.labels.select_or_create_placeholder")
                  : t("contact.detail.labels.select_placeholder")
              }
              showSearch
              searchValue={labelSearch}
              onSearch={setLabelSearch}
              optionFilterProp="label"
              filterOption={(input, option) =>
                typeof option?.value === "string" ||
                String(option?.label ?? "").toLowerCase().includes(input.trim().toLowerCase())
              }
              options={addLabelOptions}
              disabled={addLabelDisabled}
            />
          </Form.Item>
          {addLabelDisabled && (
            <div style={{ marginBottom: 16 }}>
              <Text type="secondary" style={{ display: "block" }}>
                {t("contact.detail.labels.no_labels_available")}
              </Text>
              <Link to={`/vaults/${vaultId}/settings`} style={{ fontSize: 12 }}>
                {t("contact.detail.manage_labels_hint")}
              </Link>
            </div>
          )}
          <div style={{ display: "flex", justifyContent: "flex-end", gap: 8 }}>
            <Button onClick={closeAddModal}>
              {t("common.cancel")}
            </Button>
            <Button 
              type="primary" 
              htmlType="submit" 
              loading={addMutation.isPending}
              disabled={addLabelDisabled}
            >
              {t("common.save")}
            </Button>
          </div>
        </Form>
      </Modal>
      <Modal
        title={t("contact.detail.labels.edit")}
        open={editingLabel !== null}
        onCancel={() => setEditingLabel(null)}
        footer={null}
        destroyOnClose={true}
      >
        <Form
          layout="vertical"
          onFinish={(values: { label_id: number }) => {
            if (editingLabel) {
              updateMutation.mutate({
                id: editingLabel.id,
                expected_label_id: editingLabel.label_id,
                label_id: values.label_id,
              });
            }
          }}
        >
          <Form.Item
            name="label_id"
            label={t("contact.detail.labels.select_placeholder")}
            rules={[{ required: true }]}
          >
            <Select
              placeholder={t("contact.detail.labels.select_placeholder")}
              // eslint-disable-next-line @typescript-eslint/no-explicit-any
              options={editAvailableLabels.map((l: any) => ({
                label: l.name,
                value: l.id,
              }))}
              disabled={editAvailableLabels.length === 0}
            />
          </Form.Item>
          {editAvailableLabels.length === 0 && (
            <div style={{ marginBottom: 16 }}>
              <Text type="secondary" style={{ display: "block" }}>
                {t("contact.detail.labels.no_labels_available")}
              </Text>
              <Link to={`/vaults/${vaultId}/settings`} style={{ fontSize: 12 }}>
                {t("contact.detail.manage_labels_hint")}
              </Link>
            </div>
          )}
          <div style={{ display: "flex", justifyContent: "flex-end", gap: 8 }}>
            <Button onClick={() => setEditingLabel(null)}>{t("common.cancel")}</Button>
            <Button
              type="primary"
              htmlType="submit"
              loading={updateMutation.isPending}
              disabled={editAvailableLabels.length === 0}
            >
              {t("common.save")}
            </Button>
          </div>
        </Form>
      </Modal>
    </Card>
  );
}
