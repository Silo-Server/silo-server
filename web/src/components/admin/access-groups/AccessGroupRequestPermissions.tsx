/* eslint-disable react-refresh/only-export-components -- the part and the staged edit it shows. */
import { useState } from "react";
import { toast } from "sonner";
import type { AdminAuthority } from "@/api/v2/adminAuthority";
import { readableErrorText } from "@/api/v2/request";
import { EditorConflict } from "@/components/admin/EditorConflict";
import { useStagedRequestPermissions } from "@/components/admin/useStagedRequestPermissions";
import { RequestPermissionFields } from "@/components/requests/RequestPermissionFields";
import { Button } from "@/components/ui/button";
import {
  useAdminRequestSystem,
  useRequestPermissionSettings,
} from "@/hooks/queries/admin/requestSystem";
import { useT } from "@/i18n";
import {
  describeInheritedValue,
  formatRequestQuota,
  type RequestLimitLayer,
  type RequestServerDefaults,
} from "@/lib/requestAccess";
import {
  formatPermissionLevel,
  resolvePermission,
  serverLimits,
  type PermissionRow,
} from "@/lib/requestPermissions";

/**
 * A group's settings for the permissions of the request plugin that runs, as
 * one more record the group editor saves. Without a plugin it holds no
 * changes and shows nothing.
 */
export function useGroupRequestPermissions(groupID: number, authority: AdminAuthority | undefined) {
  const t = useT();
  const lookup = useAdminRequestSystem();
  const system = lookup.data?.active ?? undefined;
  const staged = useStagedRequestPermissions(system, { kind: "group", id: groupID }, authority);
  const server = useRequestPermissionSettings(system, { kind: "server" }, authority).data;
  const [error, setError] = useState("");
  return {
    ...staged,
    system,
    /** It is not known whether a plugin runs requests. */
    lookupFailed: lookup.isError && !lookup.data,
    lookUpAgain: () => void lookup.refetch(),
    server,
    error,
    /** Saves the staged edits; false when that failed, which the part then shows. */
    save: async (): Promise<boolean> => {
      setError("");
      try {
        return await staged.save();
      } catch (cause) {
        setError(
          t("web.admin.settings.requests.permissions.saveFailed", {
            reason: readableErrorText(cause, t("web.admin.access.groups.saveFailed")),
          }),
        );
        return false;
      }
    },
    discard: () => {
      staged.discard();
      setError("");
    },
  };
}

export function AccessGroupRequestPermissions({
  staged,
  limits,
  serverSettings,
}: {
  staged: ReturnType<typeof useGroupRequestPermissions>;
  /** The group's own request limits, which come before what the server says of a media type. */
  limits?: RequestLimitLayer;
  serverSettings?: RequestServerDefaults;
}) {
  const t = useT();
  const { system, base, draft, server } = staged;
  const error = staged.error ? (
    <p role="alert" className="text-destructive text-sm">
      {staged.error}
    </p>
  ) : null;
  // A save can fail after the built-in system took over; that still needs saying.
  if (!system && !staged.lookupFailed) return error;
  const inherited = (row: PermissionRow) => {
    if (!server || (row.basic && !(limits && serverSettings))) return undefined;
    const { level, quota } = resolvePermission(row, [
      ["group", [], limits],
      ["server", server.settings, serverSettings && serverLimits(serverSettings)],
    ]);
    return {
      level: describeInheritedValue(formatPermissionLevel(level), { kind: "server" }, null),
      limit: describeInheritedValue(formatRequestQuota(quota), { kind: "server" }, null),
    };
  };
  return (
    <div className="border-border/60 space-y-4 border-t pt-4">
      {staged.lookupFailed || staged.loadFailed ? (
        <div role="alert" className="flex flex-wrap items-center gap-3 text-sm">
          <p>{t("web.admin.settings.requests.permissions.loadFailed")}</p>
          <Button
            variant="outline"
            size="sm"
            onClick={staged.lookupFailed ? staged.lookUpAgain : () => void staged.reload()}
          >
            {t("common.retry")}
          </Button>
        </div>
      ) : !base || !draft ? (
        <p role="status" className="text-muted-foreground text-sm">
          {t("web.admin.settings.requests.permissions.loading")}
        </p>
      ) : (
        <RequestPermissionFields
          rows={base.rows}
          scope="group"
          draft={draft}
          onChange={(key, row) => staged.update((all) => ({ ...all, [key]: row }))}
          errors={staged.errors}
          inheritLabel={t("web.admin.access.groups.requests.inheritLabel")}
          inherited={inherited}
          disabled={staged.isSaving}
        />
      )}
      {error}
      {staged.conflict ? (
        <EditorConflict
          onReload={async () => {
            if (!(await staged.reload())) {
              toast.error(t("web.admin.settings.requests.permissions.loadFailed"));
            }
          }}
        />
      ) : null}
    </div>
  );
}
