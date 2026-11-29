import { Typography, App } from "antd";
import { useTranslation } from "react-i18next";
import type { InvitationType } from "@/api";

// Shows the outcome of sending an invitation email. The server only returns
// invite_link when the instance does not require email verification, so a
// failed delivery either shows the link to share or asks to resend later.
export function useInvitationDeliveryNotice() {
  const { message, modal } = App.useApp();
  const { t } = useTranslation();
  return (invitation: InvitationType | undefined) => {
    if (invitation?.email_sent !== false) {
      message.success(t("invitations.email_sent"));
      return;
    }
    if (invitation.invite_link) {
      modal.warning({
        title: t("invitations.email_not_sent_title"),
        content: (
          <>
            <Typography.Paragraph>{t("invitations.email_not_sent_hint")}</Typography.Paragraph>
            <Typography.Paragraph copyable code>{invitation.invite_link}</Typography.Paragraph>
          </>
        ),
      });
      return;
    }
    modal.warning({
      title: t("invitations.email_not_sent_title"),
      content: t("invitations.email_not_sent_resend_hint"),
    });
  };
}
