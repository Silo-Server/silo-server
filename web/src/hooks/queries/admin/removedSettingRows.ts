import type { QueryClient, QueryKey } from "@tanstack/react-query";
import { MIRRORED_SETTING_KEYS, type AdminSettingValueRow } from "./mirroredSettings";
import type { AdminSettingIdentity } from "./users";

/** A removal's keys with the mirrored half of each pair it also clears. */
function withMirroredKeys(removedKeys: readonly string[]) {
  return new Set(
    removedKeys.flatMap((key) => {
      const mirror = MIRRORED_SETTING_KEYS[key];
      return mirror ? [key, mirror] : [key];
    }),
  );
}

/** Whether a cached row is stored at the identity under one of the keys. */
function isRowAt(row: AdminSettingValueRow, identity: AdminSettingIdentity, keys: Set<string>) {
  // useAdminUserDeviceSettings reports a missing id as "".
  const same = (a: string | number | null | undefined, b: string | number | undefined) =>
    String(a ?? "") === String(b ?? "");
  return (
    row.scope === identity.scope &&
    same(row.profile_id, identity.profileId) &&
    same(row.client_family, identity.clientFamily) &&
    same(row.device_id, identity.deviceId) &&
    same(row.library_id, identity.libraryId) &&
    same(row.series_id, identity.seriesId) &&
    keys.has(row.key)
  );
}

/** One write of a row: its revision, write time and value. */
const rowVersion = (row: AdminSettingValueRow) =>
  JSON.stringify([row.revision, row.updated_at ?? "", row.value]);

/** The cached row a removal targets, by key: its revision and version. */
export type RemovedRowVersions = ReadonlyMap<string, { revision: number; version: string }>;

/**
 * Whether the removal cleared a cached row it targets. The server stores a
 * new row at revision 1 and adds 1 on each save to an existing one. So a row
 * past the revision read before the removal was sent is a save the server
 * handled first, which the removal then cleared; a row at a lower revision,
 * or the same revision written again (a row of revision 1 deleted and saved
 * again), is a save handled after it, which stays. A key not cached when the
 * removal was sent can't be told apart, so its row goes.
 */
function clearedByRemoval(row: AdminSettingValueRow, versions: RemovedRowVersions) {
  const before = versions.get(row.key);
  if (before === undefined || row.revision > before.revision) return true;
  return rowVersion(row) === before.version;
}

/** A device override's identity. */
export const deviceOverride = (target: {
  profileId: string;
  deviceId: string;
}): AdminSettingIdentity => ({
  scope: "profile_device",
  profileId: target.profileId,
  deviceId: target.deviceId,
});

/**
 * Reads each cached row a removal targets, before it is sent, so that once
 * it settles only the rows it cleared go (clearedByRemoval).
 */
export function cachedRowVersions(
  queryClient: QueryClient,
  settingsKey: QueryKey,
  identity: AdminSettingIdentity,
  removedKeys: readonly string[],
): RemovedRowVersions {
  const keys = withMirroredKeys(removedKeys);
  const rows = queryClient.getQueryData<AdminSettingValueRow[]>(settingsKey) ?? [];
  return new Map(
    rows
      .filter((row) => isRowAt(row, identity, keys))
      .map((row) => [row.key, { revision: row.revision, version: rowVersion(row) }]),
  );
}

/**
 * Takes removed setting rows out of the cached settings list before the
 * removal settles. The Preferences tab and a reopened subtitle appearance
 * editor read their rows and override flags from that list, so they can't
 * wait on a refetch that may be slow, skipped or fail: they would offer the
 * deleted values back. With `versions` (cachedRowVersions), only rows the
 * removal cleared go: a row the server saved after it stays.
 */
export async function dropSettingRows(
  queryClient: QueryClient,
  settingsKey: QueryKey,
  identity: AdminSettingIdentity,
  removedKeys: readonly string[],
  versions?: RemovedRowVersions,
) {
  if (removedKeys.length === 0) return;
  const keys = withMirroredKeys(removedKeys);
  await queryClient.cancelQueries({ queryKey: settingsKey });
  queryClient.setQueryData<AdminSettingValueRow[]>(settingsKey, (rows) =>
    rows?.filter(
      (row) =>
        !(
          isRowAt(row, identity, keys) &&
          (versions === undefined || clearedByRemoval(row, versions))
        ),
    ),
  );
}
