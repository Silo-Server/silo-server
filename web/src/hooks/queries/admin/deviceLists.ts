import { useInfiniteQuery } from "@tanstack/react-query";
import { captureProfileRequestContext } from "@/api/client";
import {
  listAdminDevices,
  listAdminDeviceUsers,
  type AdminDeviceListQuery,
  type AdminDeviceListSummary,
  type AdminDeviceUserListQuery,
} from "@/api/v2/adminDevices";
import { adminUserScope, captureAdminUserAuthority } from "@/api/v2/adminUsers";
import { adminKeys } from "../keys";

const DEVICE_LIST_STALE_TIME = 30_000;

interface AdminDevicePageOf<Row> {
  items: Row[];
  page?: { has_more: boolean; next_cursor?: string };
  summary?: AdminDeviceListSummary;
}

/**
 * A device list, one page at a time. A device used while the list is open can
 * move its row to a later page, so each row is listed once.
 */
function useAdminDevicePages<Row, Query>(
  name: string,
  query: Query,
  read: (
    context: ReturnType<typeof captureAdminUserAuthority>,
    query: Query,
    cursor: string | undefined,
    signal: AbortSignal,
  ) => Promise<AdminDevicePageOf<Row>>,
  rowKey: (row: Row) => string,
  enabled: boolean,
) {
  const context = captureProfileRequestContext();
  const scope = adminUserScope(context);
  return useInfiniteQuery({
    queryKey: [...adminKeys.devices(), scope, name, query],
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam, signal }) =>
      read(context ?? captureAdminUserAuthority(), query, pageParam, signal),
    // A cursor the list already visited would loop; stop there.
    getNextPageParam: ({ page }, _pages, _lastParam, params) =>
      page?.has_more && !params.includes(page.next_cursor) ? page.next_cursor : undefined,
    select: ({ pages }) => ({
      rows: [
        ...new Map(pages.flatMap((page) => page.items.map((row) => [rowKey(row), row]))).values(),
      ],
      summary: pages[0]?.summary,
    }),
    // A new filter keeps the rows on screen until its first page arrives, but
    // never another administrator's rows.
    placeholderData: (previous, previousQuery) =>
      previousQuery?.queryKey.includes(scope) ? previous : undefined,
    enabled: enabled && context !== null,
    staleTime: DEVICE_LIST_STALE_TIME,
  });
}

/** Devices across accounts, or one account's with `user_id`. */
export function useAdminDevices(query: AdminDeviceListQuery, enabled = true) {
  return useAdminDevicePages(
    "list",
    query,
    listAdminDevices,
    (device) => `${device.user_id}:${device.device_id}`,
    enabled,
  );
}

/** The users who have devices, with totals over the devices the filters select. */
export function useAdminDeviceUsers(query: AdminDeviceUserListQuery, enabled = true) {
  return useAdminDevicePages(
    "users",
    query,
    listAdminDeviceUsers,
    (user) => String(user.user_id),
    enabled,
  );
}
