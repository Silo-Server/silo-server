import { Link } from "react-router";
import { Settings2 } from "lucide-react";

import { PageHeader } from "@/components/page/PageHeader";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";
import { IssueQueue } from "@/pages/admin-issues/IssueQueue";

/** Where problem-report settings and tracker connections live. */
export const ISSUE_SETTINGS_HREF = "/admin/settings/issues";

/** The problem-report queue. `?status=`, `?content_id=` narrow it. */
export default function AdminIssues() {
  const t = useT();
  return (
    <div className="space-y-6">
      <PageHeader
        title={t("web.admin.issues.page.title")}
        subtitle={t("web.admin.issues.page.subtitle")}
        actions={
          <Button asChild variant="outline" size="sm">
            <Link to={ISSUE_SETTINGS_HREF}>
              <Settings2 aria-hidden="true" />
              {t("web.admin.issues.page.settingsLink")}
            </Link>
          </Button>
        }
      />
      <IssueQueue />
    </div>
  );
}
