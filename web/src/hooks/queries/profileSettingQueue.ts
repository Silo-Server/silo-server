import type { QueryClient } from "@tanstack/react-query";
import {
  getProfileTokenGeneration,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { adminAuthorityScope } from "@/api/v2/adminAuthority";
import { v2 } from "@/api/v2/request";
import type { SettingKey } from "@/lib/settingsContract";

// The settings page and the player edit the same documents. Keep each one's
// reads and writes in order even if one of the editors unmounts mid-request.
const queues = new WeakMap<QueryClient, Map<string, Promise<unknown>>>();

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
  const assertActive = () => {
    if (
      !isCapturedProfileAuthorityActive(authority) ||
      authority.profileTokenGeneration !== getProfileTokenGeneration()
    ) {
      throw new StaleApiRequestContextError();
    }
  };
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

/** The value in effect right now, read past the cache. */
export async function readEffectiveSetting(
  key: SettingKey,
  profileContext: ProfileRequestContextSnapshot,
) {
  const { items } = await v2("GET /api/v2/settings/values/effective", {
    query: { keys: [key] },
    profileContext,
  });
  const resolved = items.find((item) => item.key === key);
  if (!resolved) throw new Error(`${key} has not loaded`);
  return resolved;
}
