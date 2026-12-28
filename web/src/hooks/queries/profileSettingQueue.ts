import type { QueryClient } from "@tanstack/react-query";
import {
  getProfileTokenGeneration,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { adminAuthorityScope } from "@/api/v2/adminAuthority";
import { v2 } from "@/api/v2/request";
import type { SettingIdentity, SettingSource } from "@/hooks/queries/settingValues";
import type { SettingKey } from "@/lib/settingsContract";

// The settings page and the player edit the same documents. Keep each one's
// reads and writes in order even if one of the editors unmounts mid-request.
const queues = new WeakMap<QueryClient, Map<string, Promise<unknown>>>();

/** Throws once the profile a change was made in is no longer the active one. */
export function requireActiveProfile(authority: ProfileRequestContextSnapshot) {
  if (
    !isCapturedProfileAuthorityActive(authority) ||
    authority.profileTokenGeneration !== getProfileTokenGeneration()
  ) {
    throw new StaleApiRequestContextError();
  }
}

/** Runs one change of a setting after every earlier change this profile made to it. */
export function queueProfileSettingChange<T>(
  client: QueryClient,
  key: SettingKey,
  authority: ProfileRequestContextSnapshot | null,
  change: (authority: ProfileRequestContextSnapshot, assertActive: () => void) => Promise<T>,
): Promise<T> {
  if (!authority) return Promise.reject(new StaleApiRequestContextError());
  const scope = `${key} ${adminAuthorityScope(authority)}`;
  let queue = queues.get(client);
  if (!queue) {
    queue = new Map();
    queues.set(client, queue);
  }
  const pending = queue;
  const assertActive = () => requireActiveProfile(authority);
  const run = () => {
    assertActive();
    return change(authority, assertActive);
  };
  const result = (pending.get(scope) ?? Promise.resolve()).then(run, run).finally(() => {
    if (pending.get(scope) === result) pending.delete(scope);
  });
  pending.set(scope, result);
  return result;
}

/** The values in effect right now, read past the cache. */
export async function readEffectiveSettings<Key extends SettingKey>(
  keys: readonly Key[],
  profileContext: ProfileRequestContextSnapshot,
  /** A device or profile other than this browser's own. */
  { deviceId, profileId }: Pick<SettingIdentity, "deviceId" | "profileId"> = {},
) {
  const { items } = await v2("GET /api/v2/settings/values/effective", {
    query: { keys: [...keys], device_id: deviceId, profile_id: profileId },
    profileContext,
  });
  const values = {} as Record<Key, { value: unknown; source: SettingSource }>;
  for (const key of keys) {
    const item = items.find((candidate) => candidate.key === key);
    if (!item) throw new Error(`${key} has not loaded`);
    values[key] = { value: item.value, source: item.source as SettingSource };
  }
  return values;
}
