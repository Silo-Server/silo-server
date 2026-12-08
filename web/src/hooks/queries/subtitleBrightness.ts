import { useCallback, useMemo } from "react";
import { useQueryClient, type QueryClient } from "@tanstack/react-query";
import {
  effectiveSettingsQueryKey,
  settingsCapabilitiesSupportKey,
  useEffectiveSettings,
  useSettingsCapabilities,
  useStoredSettingValues,
  type EffectiveSettingsMap,
} from "@/hooks/queries/settingValues";
import { useProfileDefaultWriter } from "@/hooks/queries/profileDefaults";
import {
  captureProfileRequestContext,
  getProfileTokenGeneration,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { adminAuthorityScope } from "@/api/v2/adminAuthority";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { parseSubtitleBrightness, type SubtitleBrightness } from "@/lib/subtitleBrightness";

const KEY = SETTING_KEYS.PLAYBACK_SUBTITLE_BRIGHTNESS;
const KEYS = [KEY];
const PROFILE_SCOPE = { scope: "profile" } as const;

// The settings page and the player edit the same document. Keep their reads
// and writes in order even if one of the editors unmounts mid-request.
const brightnessQueues = new WeakMap<QueryClient, Map<string, Promise<unknown>>>();

function queueBrightnessChange<T>(
  client: QueryClient,
  authority: ProfileRequestContextSnapshot | null,
  change: (authority: ProfileRequestContextSnapshot, assertActive: () => void) => Promise<T>,
): Promise<T> {
  if (!authority) return Promise.reject(new StaleApiRequestContextError());
  const scope = adminAuthorityScope(authority);
  let queue = brightnessQueues.get(client);
  if (!queue) {
    queue = new Map();
    brightnessQueues.set(client, queue);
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

async function readEffectiveBrightness(client: QueryClient, profileId: string) {
  const queryKey = effectiveSettingsQueryKey({ keys: KEYS, profileId });
  const usable = () => {
    const state = client.getQueryState<EffectiveSettingsMap>(queryKey);
    return state?.status === "success" && !state.isInvalidated ? state.data?.[KEY] : undefined;
  };
  // Writes invalidate this query and await active refetches. If that read
  // failed or the editor was unmounted, resolve it before using it as a base.
  const cached = usable();
  if (cached) return cached;
  await client.refetchQueries({ queryKey, exact: true }, { throwOnError: true });
  const resolved = usable();
  if (!resolved) throw new Error("Subtitle brightness has not loaded");
  return resolved;
}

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
    async (patch: Partial<SubtitleBrightness>, authority = captureProfileRequestContext()) => {
      if (!isSupported) throw new Error("Subtitle brightness is unavailable");
      return queueBrightnessChange(queryClient, authority, async ({ profileId }, assertActive) => {
        const read = await readEffectiveBrightness(queryClient, profileId);
        assertActive();
        const base =
          read.source === "profile_device"
            ? (await readProfile({ throwOnError: true })).data?.[KEY]
            : read.value;
        const next = { ...parseSubtitleBrightness(base), ...patch };
        await saveKey(KEY, next, read.source, assertActive);
        return next;
      });
    },
    [isSupported, queryClient, readProfile, saveKey],
  );
  const reset = useCallback(
    async (authority = captureProfileRequestContext()) => {
      if (!isSupported) throw new Error("Subtitle brightness is unavailable");
      return queueBrightnessChange(queryClient, authority, async ({ profileId }, assertActive) => {
        await resetKey(KEY, assertActive);
        assertActive();
        const resolved = await readEffectiveBrightness(queryClient, profileId);
        return parseSubtitleBrightness(resolved.value);
      });
    },
    [isSupported, queryClient, resetKey],
  );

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
