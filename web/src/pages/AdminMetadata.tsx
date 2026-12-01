import { PageHeader } from "@/components/page/PageHeader";
import { MetadataManager } from "@/components/admin/libraries/metadata/MetadataManager";
import { useAdminLibraries } from "@/hooks/queries/admin/libraries";
import { useT } from "@/i18n";
import type { Library } from "@/api/types";

const NO_LIBRARIES: Library[] = [];

export default function AdminMetadata() {
  const t = useT();
  const { data: libraries = NO_LIBRARIES } = useAdminLibraries();
  return (
    <div className="space-y-2">
      <PageHeader
        title={t("web.admin.metadata.page.title")}
        subtitle={t("web.admin.metadata.page.subtitle")}
      />
      <MetadataManager libraries={libraries} />
    </div>
  );
}
