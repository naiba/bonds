import { Button, Space, Typography, App } from "antd";
import { useMutation } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import type { APIError, InvitationType } from "@/api";
import { useInvitationDeliveryNotice } from "@/hooks/useInvitationDeliveryNotice";

interface PendingInvitationActionsProps {
  invitation: InvitationType;
  copyLink: (id: number) => Promise<{ data?: InvitationType }>;
  resend: (id: number) => Promise<{ data?: InvitationType }>;
  onChanged: () => void;
}

// Row actions for a pending invitation: copying the link records it as shown
// to the inviter (server side), resending issues a fresh emailed link.
export function PendingInvitationActions({ invitation, copyLink, resend, onChanged }: PendingInvitationActionsProps) {
  const { message, modal } = App.useApp();
  const { t } = useTranslation();
  const notifyDelivery = useInvitationDeliveryNotice();
  const copyMutation = useMutation({
    mutationFn: () => copyLink(invitation.id!),
    onSuccess: (res) => {
      onChanged();
      modal.info({
        title: t("invitations.copy_link"),
        content: <Typography.Paragraph copyable code>{res.data?.invite_link}</Typography.Paragraph>,
      });
    },
    onError: (e: APIError) => message.error(e.message),
  });
  const resendMutation = useMutation({
    mutationFn: () => resend(invitation.id!),
    onSuccess: (res) => {
      onChanged();
      notifyDelivery(res.data);
    },
    onError: (e: APIError) => message.error(e.message),
  });
  return (
    <Space size={0}>
      {invitation.invite_link ? (
        <Typography.Text copyable={{ text: invitation.invite_link }}>{t("invitations.copy_link")}</Typography.Text>
      ) : (
        invitation.can_copy_link && (
          <Button type="link" size="small" loading={copyMutation.isPending} onClick={() => copyMutation.mutate()}>
            {t("invitations.copy_link")}
          </Button>
        )
      )}
      <Button type="link" size="small" loading={resendMutation.isPending} onClick={() => resendMutation.mutate()}>
        {t("invitations.resend")}
      </Button>
    </Space>
  );
}
