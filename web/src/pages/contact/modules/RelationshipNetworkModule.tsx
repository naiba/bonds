import { Card } from "antd";
import { useTranslation } from "react-i18next";
import NetworkGraph from "@/components/NetworkGraph";
import { CONTACT_MODULE_TITLE_KEYS } from "./contactModuleTitleKeys";

interface RelationshipNetworkModuleProps {
  readonly vaultId: string;
  readonly contactId: string;
}

export default function RelationshipNetworkModule({
  vaultId,
  contactId,
}: RelationshipNetworkModuleProps) {
  const { t } = useTranslation();

  return (
    <Card title={t(CONTACT_MODULE_TITLE_KEYS.relationship_network)}>
      <NetworkGraph vaultId={vaultId} contactId={contactId} />
    </Card>
  );
}
