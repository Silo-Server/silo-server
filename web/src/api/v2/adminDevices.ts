import type { ProfileRequestContextSnapshot } from "@/api/client";
import type { AdminDeviceSummary, AdminDeviceDetail } from "@/api/types";
import { requireAdminUserAuthority } from "./adminUsers";
import { v2, type V2Result } from "./request";
import { t } from "@/i18n";

type Device = V2Result<"GET /api/v2/admin/devices">["items"][number];
function userID(raw: string) {
  const id = Number(raw);
  if (!Number.isSafeInteger(id) || id <= 0) throw new Error("Unsupported account identifier.");
  return id;
}
function deviceOf(row: Device): AdminDeviceSummary {
  return {
    ...row,
    user_id: userID(row.user_id),
    last_updated: row.last_updated ?? "",
    profiles: row.profiles.map((p) => ({ ...p, last_updated: p.last_updated ?? "" })),
  };
}
export async function listAdminDevices(
  context: ProfileRequestContextSnapshot,
): Promise<AdminDeviceSummary[]> {
  const items: AdminDeviceSummary[] = [];
  const seen = new Set<string>();
  let cursor: string | undefined;
  for (let pageIndex = 0; pageIndex < 100; pageIndex++) {
    requireAdminUserAuthority(context);
    const result = await v2("GET /api/v2/admin/devices", {
      profileContext: context,
      query: { limit: 200, cursor },
    });
    requireAdminUserAuthority(context);
    if (!result.page || typeof result.page.has_more !== "boolean")
      throw new Error("Invalid device page.");
    items.push(...result.items.map(deviceOf));
    if (!result.page.has_more) return items;
    const next = result.page.next_cursor;
    if (!next || seen.has(next)) throw new Error("Invalid device continuation.");
    seen.add(next);
    cursor = next;
  }
  throw new Error(t("web.admin.errors.devicesTooMany"));
}
export type AdminDevicesSummary = NonNullable<
  V2Result<"GET /api/v2/admin/devices/accounts">["summary"]
>;
export type AdminDeviceAccount = Omit<
  V2Result<"GET /api/v2/admin/devices/accounts">["items"][number],
  "user_id"
> & { user_id: number };

/** One page of the accounts that have devices; the first carries the summary. */
export async function listAdminDeviceAccounts(
  context: ProfileRequestContextSnapshot,
  cursor: string | undefined,
  signal?: AbortSignal,
) {
  requireAdminUserAuthority(context);
  const result = await v2("GET /api/v2/admin/devices/accounts", {
    profileContext: context,
    query: { limit: 100, cursor, summary: cursor === undefined },
    signal,
  });
  requireAdminUserAuthority(context);
  return {
    accounts: result.items.map(
      (row): AdminDeviceAccount => ({ ...row, user_id: userID(row.user_id) }),
    ),
    summary: result.summary,
    next: result.page?.has_more ? result.page.next_cursor : undefined,
  };
}
export async function getAdminDevice(
  user: number,
  device: string,
  context: ProfileRequestContextSnapshot,
): Promise<AdminDeviceDetail> {
  requireAdminUserAuthority(context);
  const row = await v2("GET /api/v2/admin/devices/{user_id}/{device_id}", {
    profileContext: context,
    path: { user_id: String(user), device_id: device },
  });
  requireAdminUserAuthority(context);
  return {
    ...deviceOf(row),
    ...(row.connections ? { connections: row.connections } : {}),
    settings: row.settings.map((s) => ({
      ...s,
      user_id: userID(s.user_id),
      updated_at: s.updated_at ?? "",
    })),
  };
}
export async function resetAdminDeviceLearnedLimit(
  user: number,
  device: string,
  connectionId: string,
  context: ProfileRequestContextSnapshot,
): Promise<void> {
  requireAdminUserAuthority(context);
  await v2(
    "DELETE /api/v2/admin/devices/{user_id}/{device_id}/connections/{connection_id}/learned-limit",
    {
      profileContext: context,
      path: { user_id: String(user), device_id: device, connection_id: connectionId },
    },
  );
  requireAdminUserAuthority(context);
}
