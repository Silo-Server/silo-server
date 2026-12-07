import { useCallback, useMemo } from "react";
import { useQueryClient } from "@tanstack/react-query";
import {
  effectiveSettingsQueryKey,
  settingsCapabilitiesSupportKey,
  useEffectiveSettings,
  useSettingsCapabilities,
  useStoredSettingValues,
  type EffectiveSettingsMap,
} from "@/hooks/queries/settingValues";
import { useProfileDefaultWriter } from "@/hooks/queries/profileDefaults";
import { captureProfileRequestContext, isCapturedProfileAuthorityActive } from "@/api/client";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { parseSubtitleBrightness, type SubtitleBrightness } from "@/lib/subtitleBrightness";

const KEY = SETTING_KEYS.PLAYBACK_SUBTITLE_BRIGHTNESS;
const KEYS = [KEY];
const PROFILE_SCOPE = { scope: "profile" } as const;

export function useSubtitleBrightnessSetting() {
  const capabilities = useSettingsCapabilities();
  const isSupported = settingsCapabilitiesSupportKey(capabilities.data, KEY);
  const query = useEffectiveSettings({ keys: KEYS, enabled: isSupported });
  const { refetch: readProfile } = useStoredSettingValues({
    keys: KEYS,
    identity: PROFILE_SCOPE,
    // Only an edit that would otherwise copy a device value needs this read.
    enabled: false,
  });
  const queryClient = useQueryClient();
  const writer = useProfileDefaultWriter(undefined);
  const { save: saveKey, reset: resetKey } = writer;
  const entry = isSupported ? query.data?.[KEY] : undefined;
  const brightness = useMemo(() => parseSubtitleBrightness(entry?.value), [entry?.value]);

  const save = useCallback(
    async (patch: Partial<SubtitleBrightness>) => {
      if (!isSupported) throw new Error("Subtitle brightness is unavailable");
      const authority = captureProfileRequestContext();
      const read = queryClient.getQueryData<EffectiveSettingsMap>(
        effectiveSettingsQueryKey({ keys: KEYS }),
      )?.[KEY];
      if (!read) throw new Error("Subtitle brightness has not loaded");

      const base =
        read.source === "profile_device"
          ? (await readProfile({ throwOnError: true })).data?.[KEY]
          : read.value;
      if (authority && !isCapturedProfileAuthorityActive(authority)) {
        throw new Error("Profile changed before subtitle brightness could be saved");
      }
      const next = { ...parseSubtitleBrightness(base), ...patch };
      await saveKey(KEY, next, read.source);
      return next;
    },
    [isSupported, queryClient, readProfile, saveKey],
  );
  const reset = useCallback(async () => {
    if (!isSupported) throw new Error("Subtitle brightness is unavailable");
    await resetKey(KEY);
  }, [isSupported, resetKey]);

  return {
    brightness,
    isSupported,
    isCustomized: entry !== undefined && entry.source !== "default",
    isReady: entry !== undefined,
    isSaving: writer.isSaving,
    save,
    reset,
  };
}
