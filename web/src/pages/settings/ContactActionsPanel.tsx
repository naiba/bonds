import { useState } from "react";
import { Button, Input, List, Popconfirm, Space, Typography, App } from "antd";
import { PlusOutlined, DeleteOutlined, EditOutlined } from "@ant-design/icons";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import { api } from "@/api";
import type { APIError, GithubComNaibaBondsInternalDtoContactActionResponse as ContactAction } from "@/api";

const { Text } = Typography;

const placeholderNames = ["first_name", "middle_name", "last_name", "nickname", "name", "email", "phone"];

interface ContactActionForm {
  label: string;
  url_template: string;
}

const emptyForm: ContactActionForm = { label: "", url_template: "" };

export default function ContactActionsPanel() {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const queryClient = useQueryClient();
  const queryKey = ["settings", "personalize", "contact-actions"];
  const [editingId, setEditingId] = useState<number | "new" | null>(null);
  const [form, setForm] = useState<ContactActionForm>(emptyForm);

  const { data: actions = [], isLoading } = useQuery<ContactAction[]>({
    queryKey,
    queryFn: async () => (await api.contactActions.personalizeContactActionsList()).data ?? [],
  });

  const closeForm = () => {
    setEditingId(null);
    setForm(emptyForm);
  };

  const saveMutation = useMutation({
    mutationFn: () =>
      editingId === "new"
        ? api.contactActions.personalizeContactActionsCreate(form)
        : api.contactActions.personalizeContactActionsUpdate(editingId as number, form),
    onSuccess: () => {
      closeForm();
      queryClient.invalidateQueries({ queryKey });
    },
    onError: (e: APIError) => message.error(e.message),
  });

  const deleteMutation = useMutation({
    mutationFn: (id: number) => api.contactActions.personalizeContactActionsDelete(id),
    onSuccess: () => queryClient.invalidateQueries({ queryKey }),
    onError: (e: APIError) => message.error(e.message),
  });

  const startEdit = (action: ContactAction) => {
    setEditingId(action.id ?? null);
    setForm({ label: action.label ?? "", url_template: action.url_template ?? "" });
  };

  const formFields = (
    <Space orientation="vertical" style={{ width: "100%" }}>
      <Input
        placeholder={t("common.label")}
        value={form.label}
        onChange={(e) => setForm({ ...form, label: e.target.value })}
      />
      <Input
        placeholder={t("settings.personalize.contact_actions.url_template_placeholder")}
        value={form.url_template}
        onChange={(e) => setForm({ ...form, url_template: e.target.value })}
      />
      <Space>
        <Button
          type="primary"
          size="small"
          loading={saveMutation.isPending}
          disabled={!form.label.trim() || !form.url_template.trim()}
          onClick={() => saveMutation.mutate()}
        >
          {t("common.save")}
        </Button>
        <Button size="small" onClick={closeForm}>
          {t("common.cancel")}
        </Button>
      </Space>
    </Space>
  );

  return (
    <div>
      <Text type="secondary" style={{ display: "block", marginBottom: 12 }}>
        {t("settings.personalize.contact_actions.help", {
          placeholders: placeholderNames.map((name) => `{${name}}`).join(" "),
        })}
      </Text>
      <List
        loading={isLoading}
        dataSource={actions}
        locale={{ emptyText: t("settings.personalize.no_items") }}
        renderItem={(action) =>
          editingId === action.id ? (
            <List.Item>{formFields}</List.Item>
          ) : (
            <List.Item
              actions={[
                <Button key="edit" type="text" size="small" icon={<EditOutlined />} onClick={() => startEdit(action)} />,
                <Popconfirm
                  key="delete"
                  title={t("settings.personalize.delete_confirm")}
                  onConfirm={() => deleteMutation.mutate(action.id as number)}
                >
                  <Button type="text" size="small" danger icon={<DeleteOutlined />} />
                </Popconfirm>,
              ]}
            >
              <List.Item.Meta title={action.label} description={<Text code>{action.url_template}</Text>} />
            </List.Item>
          )
        }
      />
      {editingId === "new" ? (
        formFields
      ) : (
        <Button
          type="dashed"
          icon={<PlusOutlined />}
          block
          onClick={() => {
            setForm(emptyForm);
            setEditingId("new");
          }}
        >
          {t("settings.personalize.add_item")}
        </Button>
      )}
    </div>
  );
}
