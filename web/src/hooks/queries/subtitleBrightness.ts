import { useCallback, useMemo } from "react";
import { useQueryClient } from "@tanstack/react-query";
import {
  settingsCapabilitiesSupportKey,
  useEffectiveSettings,
  useSetSettingValue,
  useSettingsCapabilities,
} from "@/hooks/queries/settingValues";
import {
  DEVICE_SCOPE,
  PROFILE_SCOPE,
  useProfileDefaultWriter,
} from "@/hooks/queries/profileDefaults";
import { captureProfileRequestContext } from "@/api/client";
import {
  queueProfileSettingChange,
  readEffectiveSettings,
} from "@/hooks/queries/profileSettingQueue";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { parseSubtitleBrightness, type SubtitleBrightness } from "@/lib/subtitleBrightness";

const KEY = SETTING_KEYS.PLAYBACK_SUBTITLE_BRIGHTNESS;
const KEYS = [KEY];

export function useSubtitleBrightnessSetting() {
  const capabilities = useSettingsCapabilities();
  const isSupported = settingsCapabilitiesSupportKey(capabilities.data, KEY);
  const query = useEffectiveSettings({ keys: KEYS, enabled: isSupported });
  const queryClient = useQueryClient();
  const setValue = useSetSettingValue();
  const writer = useProfileDefaultWriter(undefined);
  const { reset: resetKey } = writer;
  const entry = isSupported ? query.data?.[KEY] : undefined;
  const brightness = useMemo(() => parseSubtitleBrightness(entry?.value), [entry?.value]);
  const canReset = capabilities.data !== undefined && (!isSupported || entry !== undefined);
  const loadQuery = capabilities.data ? query : capabilities;

  const save = useCallback(
    async (patch: Partial<SubtitleBrightness>, authority = captureProfileRequestContext()) => {
      if (!isSupported) throw new Error("Subtitle brightness is unavailable");
      return queueProfileSettingChange(
        queryClient,
        KEY,
        authority,
        async (profileContext, assertActive) => {
          // The PUT replaces the whole value. Another client may have changed
          // an untouched range since this editor's query last ran.
          const read = (await readEffectiveSettings(KEYS, profileContext))[KEY];
          assertActive();
          // A device override wins as a whole object, so an edit made where one
          // applies goes into that row. Writing the profile and clearing the
          // device row would drop the device's other ranges, which is what an
          // override for one screen (an OLED TV's HDR, say) exists to keep.
          const identity = read.source === "profile_device" ? DEVICE_SCOPE : PROFILE_SCOPE;
          const next = { ...parseSubtitleBrightness(read.value), ...patch };
          await setValue.mutateAsync({ key: KEY, value: next, identity });
          return next;
        },
      );
    },
    [isSupported, queryClient, setValue],
  );
  const reset = useCallback(
    async (authority = captureProfileRequestContext()) => {
      if (!isSupported) throw new Error("Subtitle brightness is unavailable");
      return queueProfileSettingChange(
        queryClient,
        KEY,
        authority,
        async (profileContext, assertActive) => {
          await resetKey(KEY, assertActive);
          assertActive();
          const resolved = (await readEffectiveSettings(KEYS, profileContext))[KEY];
          assertActive();
          return parseSubtitleBrightness(resolved.value);
        },
      );
    },
    [isSupported, queryClient, resetKey],
  );

  return {
    brightness,
    isSupported,
    isCustomized: entry !== undefined && entry.source !== "default",
    /** Edits go to this device's own row, not the profile's. */
    isDeviceOverride: entry?.source === "profile_device",
    isReady: entry !== undefined,
    isSaving: writer.isSaving || setValue.isPending,
    canReset,
    loadFailure: !canReset && loadQuery.isError ? loadQuery : null,
    save,
    reset,
  };
}
