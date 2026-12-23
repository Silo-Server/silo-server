import { useMemo } from "react";
import { toast } from "sonner";
import type { RequestPermissionCatalog, RequestSystemRef } from "@/api/adminRequestSystem";
import { v2ErrorText } from "@/api/v2/request";
import { EditorConflict } from "@/components/admin/EditorConflict";
import type { useStagedRequestPermissions } from "@/components/admin/useStagedRequestPermissions";
import { useMediaTypeText, usePermissionText } from "@/components/requests/permissionText";
import { RequestPermissionFields } from "@/components/requests/RequestPermissionFields";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import {
  useAcceptRequestPermissionSuggestions,
  useRequestPermissionCatalog,
} from "@/hooks/queries/admin/requestSystem";
import { useT } from "@/i18n";
import { formatRequestQuota, type RequestServerDefaults } from "@/lib/requestAccess";
import {
  formatPermissionLevel,
  permissionRows,
  resolvePermission,
  rowsWithoutSetting,
  serverLimits,
  type PermissionRow,
} from "@/lib/requestPermissions";
import { FieldGroup } from "./FieldGroup";

type Staged = ReturnType<typeof useStagedRequestPermissions>;

/**
 * The server's settings for the permissions a request plugin adds. The page's
 * save bar saves them; accepting the plugin's suggestions saves on its own.
 */
export function RequestPermissionsGroup({
  system,
  staged,
  general,
}: {
  system: RequestSystemRef;
  staged: Staged;
  /** The approval and limit for every media type, which the basic permission follows. */
  general?: RequestServerDefaults;
}) {
  const t = useT();
  const catalog = useRequestPermissionCatalog(system).data;
  const { base, draft } = staged;
  // Rows the server has no setting for: all of them at first, later the ones
  // a newer version of the plugin brought.
  const unset = useMemo(
    () => (base ? rowsWithoutSetting(base.rows, base.saved.settings) : []),
    [base],
  );
  const added = catalog?.suggestions_accepted ? unset : [];
  // Two menus that both say "Use general settings" need what that comes to.
  const inherited = (row: PermissionRow) => {
    if (!general) return undefined;
    const { level, quota } = resolvePermission(row, [["server", [], serverLimits(general)]]);
    return { level: formatPermissionLevel(level), limit: formatRequestQuota(quota) };
  };

  return (
    <FieldGroup
      label={t("web.admin.settings.requests.permissions.label")}
      description={t("web.admin.settings.requests.permissions.description")}
      dirty={staged.changes > 0}
    >
      <div className="space-y-4 py-3.5">
        {staged.loadFailed ? (
          <div role="alert" className="flex flex-wrap items-center gap-3 text-sm">
            <p>{t("web.admin.settings.requests.permissions.loadFailed")}</p>
            <Button variant="outline" size="sm" onClick={() => void staged.reload()}>
              {t("common.retry")}
            </Button>
          </div>
        ) : !base || !draft ? (
          <div
            role="status"
            aria-label={t("web.admin.settings.requests.permissions.loading")}
            className="space-y-2"
          >
            <Skeleton className="h-9 w-full" />
            <Skeleton className="h-9 w-full" />
          </div>
        ) : (
          <>
            {catalog && !catalog.suggestions_accepted ? (
              <Suggestions catalog={catalog} unset={unset} disabled={staged.changes > 0} />
            ) : null}
            {added.length > 0 ? (
              <p role="note" className="bg-muted/50 rounded-lg px-3 py-2.5 text-sm">
                {t("web.admin.settings.requests.permissions.added", {
                  count: added.length,
                  count_text: added.length,
                })}
              </p>
            ) : null}
            <RequestPermissionFields
              rows={base.rows}
              scope="server"
              draft={draft}
              onChange={(key, row) => staged.update((all) => ({ ...all, [key]: row }))}
              errors={staged.errors}
              inheritLabel={t("web.admin.settings.requests.permissions.asSettings")}
              inherited={inherited}
              added={new Set(added.map((row) => row.key))}
              disabled={staged.isSaving}
            />
            {staged.conflict ? (
              <EditorConflict
                onReload={async () => {
                  if (!(await staged.reload())) {
                    toast.error(t("web.admin.settings.requests.permissions.loadFailed"));
                  }
                }}
              />
            ) : null}
          </>
        )}
      </div>
    </FieldGroup>
  );
}

/** The plugin's suggested settings, for a first setup. A row that is set already keeps its value. */
function Suggestions({
  catalog,
  unset,
  disabled,
}: {
  catalog: RequestPermissionCatalog;
  unset: PermissionRow[];
  /** Accepting starts over from the server, so not over staged edits. */
  disabled: boolean;
}) {
  const t = useT();
  const text = usePermissionText();
  const mediaText = useMediaTypeText();
  const accept = useAcceptRequestPermissionSuggestions();
  const open = new Set(unset.map((row) => row.key));
  const suggested = catalog.permissions
    .filter((permission) => permission.suggested !== "off")
    .flatMap((permission) =>
      permissionRows([permission])
        .filter((row) => open.has(row.key))
        .map((row) => ({ row, level: formatPermissionLevel(permission.suggested) })),
    );
  if (suggested.length === 0) return null;
  return (
    <section
      aria-labelledby="request-suggestions"
      className="bg-muted/50 space-y-2 rounded-lg p-3 text-sm"
    >
      <h3 id="request-suggestions" className="font-medium">
        {t("web.admin.settings.requests.permissions.suggestedTitle")}
      </h3>
      <p className="text-muted-foreground">
        {t("web.admin.settings.requests.permissions.suggestedBody")}
      </p>
      <ul className="list-disc ps-5">
        {suggested.map(({ row, level }) => (
          <li key={row.key}>
            {t("web.admin.settings.requests.permissions.suggestion", {
              permission: text(row.permission).name,
              media: mediaText(row.mediaType),
              level,
            })}
          </li>
        ))}
      </ul>
      <Button
        size="sm"
        variant="outline"
        disabled={disabled || accept.isPending}
        onClick={() =>
          accept.mutate(catalog, {
            onSuccess: () => toast.success(t("web.admin.settings.requests.permissions.accepted")),
            onError: (error) =>
              toast.error(
                v2ErrorText(error, t("web.admin.settings.requests.permissions.acceptFailed")),
              ),
          })
        }
      >
        {t("web.admin.settings.requests.permissions.accept")}
      </Button>
    </section>
  );
}
