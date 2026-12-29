import { Link } from "react-router";

import { Button } from "@/components/ui/button";
import { useAdminServerSettings } from "@/hooks/queries/admin/settings";
import { useT } from "@/i18n";

/**
 * The way back into first-run setup, on every admin page while it is
 * unfinished. Creating the account is all it takes to use the server, so an
 * admin who left there, or who went to set up storage first, is never sent
 * back; and online skip markers wait for setup to end (#5479).
 *
 * The settings map carries every default, so a server that has the setting
 * answers "false" here; a failed read, or an older server, shows nothing.
 */
export function SetupBanner() {
  const t = useT();
  const { data: settings } = useAdminServerSettings();
  if (settings?.["setup.completed"] !== "false") return null;
  return (
    <div
      role="status"
      className="bg-surface-raised mb-4 flex flex-wrap items-center gap-3 rounded-2xl px-4 py-3 sm:mb-6 sm:px-5 lg:mt-2"
    >
      <div className="min-w-0 flex-1 basis-64">
        <p className="text-sm font-medium">{t("web.admin.common.setupBanner.title")}</p>
        <p className="text-muted-foreground text-xs">
          {t("web.admin.common.setupBanner.description")}
        </p>
      </div>
      <Button asChild size="sm">
        <Link to="/setup">{t("web.admin.common.setupBanner.action")}</Link>
      </Button>
    </div>
  );
}
