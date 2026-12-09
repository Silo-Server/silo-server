import {
  settingsCapabilitiesSupportKey,
  useEffectiveSettings,
  useSettingsCapabilities,
} from "@/hooks/queries/settingValues";
import { SETTING_KEYS } from "@/lib/settingsContract";

const SPOILER_KEYS = [
  SETTING_KEYS.CATALOG_HIDE_UNWATCHED_EPISODE_IMAGES,
  SETTING_KEYS.CATALOG_HIDE_UNWATCHED_EPISODE_OVERVIEWS,
] as const;

export interface EpisodeSpoilerPrefs {
  /** Blur the still of an episode the profile has not started. */
  hideImages: boolean;
  /** Hide the description of an episode the profile has not started. */
  hideOverviews: boolean;
  /**
   * The settings are not known yet: still being read, or the last read
   * failed. Both then read off, so a surface that must not show a spoiler
   * holds back until this clears.
   */
  unresolved?: boolean;
}

/**
 * The profile's spoiler protection for unwatched episodes. Pair it with
 * isEpisodeUnwatched from lib/episodeSpoilers to decide per episode.
 *
 * Both are off until the profile turns them on, and off against a server whose
 * manifest predates the settings, so an older server shows episodes as before.
 * A caller that may not show episodes passes `enabled: false` to skip the
 * lookup; both are then off.
 */
export function useEpisodeSpoilerPrefs({
  enabled = true,
}: { enabled?: boolean } = {}): EpisodeSpoilerPrefs {
  const capabilitiesQuery = useSettingsCapabilities({ enabled });
  // Both keys share one introduced_in revision, so one check covers both.
  const isSupported =
    enabled && settingsCapabilitiesSupportKey(capabilitiesQuery.data, SPOILER_KEYS[0]);
  const query = useEffectiveSettings({ keys: SPOILER_KEYS, enabled: isSupported });
  // A disabled query can still hold data cached before a server downgrade.
  // Ignore it until the connected server proves it knows the keys.
  // Unresolved until the capabilities read succeeds, and then, when the server
  // has the settings, until they are read.
  const unresolved = enabled && (!capabilitiesQuery.isSuccess || (isSupported && !query.isSuccess));
  if (!isSupported) return { hideImages: false, hideOverviews: false, unresolved };
  return {
    hideImages: query.data?.[SPOILER_KEYS[0]]?.value === true,
    hideOverviews: query.data?.[SPOILER_KEYS[1]]?.value === true,
    unresolved,
  };
}
