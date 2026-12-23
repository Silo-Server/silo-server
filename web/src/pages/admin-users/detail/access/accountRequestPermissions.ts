import type { AdminUser } from "@/api/types";
import {
  useAdminRequestSystem,
  useRequestPermissionCatalog,
  useRequestPermissionSettings,
} from "@/hooks/queries/admin/requestSystem";
import type { Translate } from "@/i18n";
import {
  formatRequestQuota,
  type RequestLimitLayer,
  type RequestPolicySource,
  type RequestServerDefaults,
} from "@/lib/requestAccess";
import {
  formatPermissionLevel,
  permissionRows,
  resolvePermission,
  serverLimits,
  settingOf,
  type PermissionLayer,
  type PermissionRow,
  type ResolvedPermission,
} from "@/lib/requestPermissions";

type Resolved = ResolvedPermission<RequestPolicySource>;

const ACCOUNT: RequestPolicySource = { kind: "account" };
const SERVER: RequestPolicySource = { kind: "server" };

/**
 * How a request plugin's permissions resolve for an account: its own settings,
 * then its access group's, then the server's. An administrator has no group,
 * holds what neither they nor the plugin turned off, and has no limits.
 */
export function useAccountRequestPermissions(
  user: AdminUser,
  groupName: string | undefined,
  /** The request limits of each scope, which answer for the basic permission. */
  limits: {
    account?: RequestLimitLayer;
    group?: RequestLimitLayer;
    server?: RequestServerDefaults;
  },
) {
  const lookup = useAdminRequestSystem();
  const system = lookup.data?.active ?? undefined;
  const catalog = useRequestPermissionCatalog(system);
  const own = useRequestPermissionSettings(system, { kind: "account", id: user.id });
  const admin = user.role === "admin";
  const groupID = admin ? null : user.access_group_id;
  const group = useRequestPermissionSettings(
    system,
    groupID === null ? undefined : { kind: "group", id: groupID },
  );
  const server = useRequestPermissionSettings(system, { kind: "server" });

  const ready =
    catalog.data && own.data && server.data && (groupID === null || group.data !== undefined);
  const below: PermissionLayer<RequestPolicySource>[] = [[ACCOUNT, [], limits.account]];
  if (group.data) {
    below.push([{ kind: "group", name: groupName ?? "" }, group.data.settings, limits.group]);
  }
  const serverWide = limits.server && serverLimits(limits.server);
  if (server.data) below.push([SERVER, server.data.settings, serverWide]);

  /** What the row is when the account says nothing. */
  function inherited(row: PermissionRow): Resolved {
    if (!admin) return resolvePermission(row, below);
    // What the server says of one media type does not hold an administrator back.
    const basic = resolvePermission(row, [
      [ACCOUNT, [], limits.account],
      [SERVER, [], serverWide],
    ]);
    return {
      level: row.basic ? basic.level : "allowed",
      levelSource: row.basic ? basic.levelSource : undefined,
      quota: { unlimited: true },
      quotaSource: undefined,
    };
  }

  /** Whether any scope says something of its own about the row. */
  function isSet(row: PermissionRow): boolean {
    return [own.data, group.data, server.data].some(
      (scope) => scope && settingOf(scope.settings, row),
    );
  }

  /** What the row is with the account's own say on top. */
  function effective(row: PermissionRow): Resolved {
    const account = own.data?.settings ?? [];
    if (!admin) return resolvePermission(row, [[ACCOUNT, account], ...below]);
    const resolved = resolvePermission(row, [[ACCOUNT, account]]);
    // Nothing takes the right to approve from an administrator.
    return resolved.levelSource && row.graded
      ? { ...inherited(row), level: resolved.level, levelSource: ACCOUNT }
      : inherited(row);
  }

  return {
    system,
    admin,
    rows: ready ? permissionRows(catalog.data.permissions) : undefined,
    own: ready ? own.data : undefined,
    inherited,
    effective,
    isSet,
    isError: lookup.isError || catalog.isError || own.isError || group.isError || server.isError,
    refetch: () => {
      void lookup.refetch();
      if (!system) return;
      void catalog.refetch();
      void own.refetch();
      if (groupID !== null) void group.refetch();
      void server.refetch();
    },
    refetchOwn: own.refetch,
  };
}

export type AccountRequestPermissions = ReturnType<typeof useAccountRequestPermissions>;

/** "Allowed", or "Allowed, 5 requests per 7 days". */
export function permissionValueText(t: Translate, { level, quota }: Resolved): string {
  const text = formatPermissionLevel(level);
  return level === "off" || quota.unlimited
    ? text
    : t("web.admin.settings.requests.permissions.levelWithLimit", {
        level: text,
        limit: formatRequestQuota(quota),
      });
}
