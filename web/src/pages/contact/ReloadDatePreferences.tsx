import { useQueryClient } from "@tanstack/react-query";
import { Button } from "antd";
import { useTranslation } from "react-i18next";

// Restore date controls in place so a failed first read never requires
// discarding the rest of a contact draft.
export default function ReloadDatePreferences() {
  const client = useQueryClient();
  const { t } = useTranslation();
  return (
    <Button
      size="small"
      onClick={() =>
        void client.invalidateQueries({ queryKey: ["settings", "preferences"] })
      }
    >
      {t("admin.settings.reload")} · {t("settings.preferences.title")}
    </Button>
  );
}
