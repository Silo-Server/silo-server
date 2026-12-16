import type { QueryClient } from "@tanstack/react-query";
import { adminAuthorityScope } from "@/api/v2/adminAuthority";
import { adminKeys } from "../keys";

// Kept out of users.ts so the setting hooks, which load at launch, can refresh
// admin reads without pulling the admin pages' code into the launch bundle.

/** The prefix of every per-account admin read made under one admin authority. */
export const adminUsersKey = (scope = adminAuthorityScope()) => [...adminKeys.users(), scope];
/** The name of the account devices query (useAdminUserDevices) under adminUsersKey. */
export const ACCOUNT_DEVICES_QUERY = "account-devices";
/** The name of the query for an account's stored setting values under adminUsersKey. */
export const ACCOUNT_SETTINGS_QUERY = "settings";

/**
 * Marks stale the admin reads that count device overrides: Admin › Devices,
 * the account's Devices card and its stored values (the Preferences counts).
 * Without a userId it covers every account, for a device-level write from the
 * admin's own Settings, which names no account. A read nobody has cached costs
 * nothing.
 */
export function invalidateAdminDeviceOverrideCounts(
  queryClient: QueryClient,
  scope = adminAuthorityScope(),
  userId?: number,
) {
  const account = (query: string) =>
    userId === undefined
      ? [...adminUsersKey(scope), query]
      : [...adminUsersKey(scope), query, userId];
  return Promise.all([
    queryClient.invalidateQueries({ queryKey: adminKeys.devices() }),
    queryClient.invalidateQueries({ queryKey: account(ACCOUNT_DEVICES_QUERY) }),
    queryClient.invalidateQueries({ queryKey: account(ACCOUNT_SETTINGS_QUERY) }),
  ]);
}
