import { useInfiniteQuery } from "@tanstack/react-query";
import { captureProfileRequestContext } from "@/api/client";
import { listAdminDeviceAccounts } from "@/api/v2/adminDevices";
import { adminUserScope, captureAdminUserAuthority } from "@/api/v2/adminUsers";
import { adminKeys } from "../keys";

const ADMIN_STALE_TIME = 30_000;

/**
 * The accounts that have devices, by name, one page at a time, with counts over
 * every device.
 */
export function useAdminDeviceAccounts() {
  const context = captureProfileRequestContext();
  return useInfiniteQuery({
    queryKey: [...adminKeys.devices(), adminUserScope(context), "accounts"],
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam, signal }) =>
      listAdminDeviceAccounts(context ?? captureAdminUserAuthority(), pageParam, signal),
    // A cursor the list already visited would loop; stop there.
    getNextPageParam: ({ next }, _pages, _last, params) =>
      next && !params.includes(next) ? next : undefined,
    select: ({ pages }) => ({
      accounts: pages.flatMap((page) => page.accounts),
      summary: pages[0]?.summary,
    }),
    enabled: context !== null,
    // Admin › Devices reads the full list instead when this fails.
    retry: false,
    staleTime: ADMIN_STALE_TIME,
  });
}
