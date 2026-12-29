import {
  settingsCapabilitiesSupportKey,
  useEffectiveSettings,
  useSettingsCapabilities,
} from "@/hooks/queries/settingValues";
import { SETTING_KEYS } from "@/lib/settingsContract";

const UNSTARTED_COUNTS_KEY = SETTING_KEYS.UI_CARD_UNSTARTED_EPISODE_COUNTS;

/**
 * Whether this profile asked to see the episode count on posters of series
 * and seasons it hasn't started.
 *
 * Only posters of an unstarted series or season call it, so other cards never
 * read the setting. Off for every profile that has not opted in, and off
 * against a server whose manifest predates the setting.
 */
export function useUnstartedEpisodeCounts(): boolean {
  const capabilitiesQuery = useSettingsCapabilities();
  const isSupported = settingsCapabilitiesSupportKey(capabilitiesQuery.data, UNSTARTED_COUNTS_KEY);
  const query = useEffectiveSettings({ keys: [UNSTARTED_COUNTS_KEY], enabled: isSupported });
  // A disabled query can still hold data cached before a server downgrade.
  // Ignore it until the connected server proves it knows the key.
  if (!isSupported) return false;
  return query.data?.[UNSTARTED_COUNTS_KEY]?.value === true;
}
