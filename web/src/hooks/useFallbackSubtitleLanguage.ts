import { useMemo } from "react";
import {
  settingsCapabilitiesSupportKey,
  useEffectiveSettings,
  useSettingsCapabilities,
  type EffectiveSettingsMap,
} from "@/hooks/queries/settingValues";
import { SETTING_KEYS, type SettingKey } from "@/lib/settingsContract";

const FALLBACK_KEY = SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE;
const FALLBACK_KEYS: readonly SettingKey[] = [FALLBACK_KEY];

/** Whether the connected server has the fallback subtitle language setting. */
export function useFallbackSubtitleLanguageSupported(): boolean {
  return settingsCapabilitiesSupportKey(useSettingsCapabilities().data, FALLBACK_KEY);
}

/**
 * Adds the fallback subtitle language to an effective settings map. The key
 * stays absent on a server without the setting, and until its value is known.
 *
 * It is read apart from the caller's other keys because a server rejects a
 * whole read that names a key it doesn't define.
 */
export function useWithFallbackSubtitleLanguage(
  settings: EffectiveSettingsMap | undefined,
  options?: { libraryIds?: readonly number[] },
): EffectiveSettingsMap | undefined {
  const isSupported = useFallbackSubtitleLanguageSupported();
  const { data } = useEffectiveSettings({
    keys: FALLBACK_KEYS,
    enabled: isSupported,
    libraryIds: options?.libraryIds,
  });
  const fallback = isSupported ? data?.[FALLBACK_KEY] : undefined;
  return useMemo(
    () => (settings && fallback ? { ...settings, [FALLBACK_KEY]: fallback } : settings),
    [settings, fallback],
  );
}
