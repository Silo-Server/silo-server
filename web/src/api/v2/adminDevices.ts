import type { ProfileRequestContextSnapshot } from "@/api/client";
import type { AdminDeviceSummary, AdminDeviceDetail } from "@/api/types";
import { requireAdminUserAuthority } from "./adminUsers";
import { v2, type V2Query, type V2Result } from "./request";

type DevicePage = V2Result<"GET /api/v2/admin/devices">;
type Device = DevicePage["items"][number];

/** Filters and order of the device list; the server applies them to every device. */
export type AdminDeviceListQuery = Omit<
  V2Query<"GET /api/v2/admin/devices">,
  "cursor" | "limit" | "summary"
>;
export type AdminDeviceListSummary = NonNullable<DevicePage["summary"]>;

/** A first page that fills the screen, then larger ones: a refresh reads every loaded page. */
const FIRST_PAGE_SIZE = 50;
const NEXT_PAGE_SIZE = 200;

function userID(raw: string) {
  const id = Number(raw);
  if (!Number.isSafeInteger(id) || id <= 0) throw new Error("Unsupported account identifier.");
  return id;
}
function deviceOf(row: Device): AdminDeviceSummary {
  return {
    ...row,
    platform_kind: row.platform_kind ?? "unknown",
    user_id: userID(row.user_id),
    last_updated: row.last_updated ?? "",
    profiles: row.profiles.map((p) => ({ ...p, last_updated: p.last_updated ?? "" })),
  };
}
/** One page of the device list. The first page also counts the whole list. */
export async function listAdminDevices(
  context: ProfileRequestContextSnapshot,
  query: AdminDeviceListQuery,
  cursor: string | undefined,
  signal?: AbortSignal,
) {
  requireAdminUserAuthority(context);
  const result = await v2("GET /api/v2/admin/devices", {
    profileContext: context,
    query: cursor
      ? { ...query, limit: NEXT_PAGE_SIZE, cursor }
      : { ...query, limit: FIRST_PAGE_SIZE, summary: true },
    signal,
  });
  requireAdminUserAuthority(context);
  return {
    devices: result.items.map(deviceOf),
    summary: result.summary,
    nextCursor: result.page?.has_more ? result.page.next_cursor : undefined,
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
