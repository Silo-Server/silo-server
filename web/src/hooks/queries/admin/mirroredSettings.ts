import type { listAdminSettingValues } from "@/api/v2/adminAccountSettings";
import { SETTING_KEYS } from "@/lib/settingsContract";

export type AdminSettingValueRow = Awaited<
  ReturnType<typeof listAdminSettingValues>
>["values"][number];

/**
 * Keys the server stores as one mirrored pair. A delete of either half clears
 * both (settingscontract.MirrorKey), so the cache has to drop both too.
 */
export const MIRRORED_SETTING_KEYS: Partial<Record<string, string>> = {
  [SETTING_KEYS.PLAYBACK_AUTO_SKIP_INTRO]: SETTING_KEYS.PLAYBACK_INTRO_SKIP_MODE,
  [SETTING_KEYS.PLAYBACK_INTRO_SKIP_MODE]: SETTING_KEYS.PLAYBACK_AUTO_SKIP_INTRO,
};

/**
 * The companion row the server writes beside a saved mirrored key, converted
 * as settingscontract.MirrorWrite does: "always" pairs with true, "ask" and
 * "never" with false; true pairs with "always", false with "ask".
 */
function mirroredSettingRow(stored: AdminSettingValueRow): AdminSettingValueRow | undefined {
  const key = MIRRORED_SETTING_KEYS[stored.key];
  if (!key) return undefined;
  const value =
    stored.key === SETTING_KEYS.PLAYBACK_INTRO_SKIP_MODE
      ? stored.value === "always"
      : stored.value === true
        ? "always"
        : "ask";
  return { ...stored, key, value };
}

/**
 * Puts a saved row in a cached settings list, replacing the row stored at the
 * same place: key, scope, profile, device, app family, library and series. A
 * mirrored key's companion row was written in the same request, so it goes in
 * too.
 */
export function withSavedSettingRow(
  rows: AdminSettingValueRow[],
  stored: AdminSettingValueRow,
): AdminSettingValueRow[] {
  const written = [stored, mirroredSettingRow(stored)].filter(
    (row): row is AdminSettingValueRow => row !== undefined,
  );
  let next = rows;
  for (const write of written) {
    const target = (row: AdminSettingValueRow) =>
      row.key === write.key &&
      row.scope === write.scope &&
      row.profile_id === write.profile_id &&
      row.device_id === write.device_id &&
      row.client_family === write.client_family &&
      row.library_id === write.library_id &&
      row.series_id === write.series_id;
    next = next.some(target) ? next.map((row) => (target(row) ? write : row)) : [...next, write];
  }
  return next;
}
