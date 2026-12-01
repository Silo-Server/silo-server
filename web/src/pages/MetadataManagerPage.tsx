// The Metadata Manager for a metadata curator, who has no admin area: the
// same listing and editor as /admin/metadata, held by the server to the
// curator's assigned libraries.
import { Navigate } from "react-router";
import { PageHeader } from "@/components/page/PageHeader";
import { MetadataManager } from "@/components/admin/libraries/metadata/MetadataManager";
import { useAuth } from "@/hooks/useAuth";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useIsActingAdmin } from "@/hooks/useIsActingAdmin";
import { useAvailableUserLibraries } from "@/hooks/queries/libraries";
import { useT } from "@/i18n";
import { canCurateMetadata } from "@/lib/permissions";
import type { UserLibrary } from "@/api/types";

const NO_LIBRARIES: UserLibrary[] = [];

export default function MetadataManagerPage() {
  const t = useT();
  const { user } = useAuth();
  const { profile } = useCurrentProfile();
  const actingAdmin = useIsActingAdmin();
  // Every library the curator may see, including ones hidden from their own
  // navigation, which they still manage.
  const { data: libraries = NO_LIBRARIES } = useAvailableUserLibraries({ includeHidden: true });
  useDocumentTitle(t("web.metadataManager.page.title"));
  if (actingAdmin) return <Navigate to="/admin/metadata" replace />;
  if (!canCurateMetadata(user, profile ?? null)) return <Navigate to="/" replace />;
  return (
    <div className="space-y-2 px-4 py-6 sm:px-6 lg:px-8">
      <PageHeader
        title={t("web.metadataManager.page.title")}
        subtitle={t("web.metadataManager.page.subtitle")}
      />
      <MetadataManager libraries={libraries} />
    </div>
  );
}
