import { useCallback, useMemo } from "react";
import { useQueryClient, type QueryClient } from "@tanstack/react-query";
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
import {
  captureProfileRequestContext,
  getProfileTokenGeneration,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { adminAuthorityScope } from "@/api/v2/adminAuthority";
import { v2 } from "@/api/v2/request";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { parseSubtitleBrightness, type SubtitleBrightness } from "@/lib/subtitleBrightness";

const KEY = SETTING_KEYS.PLAYBACK_SUBTITLE_BRIGHTNESS;
const KEYS = [KEY];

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

async function readEffectiveBrightness(profileContext: ProfileRequestContextSnapshot) {
  const { items } = await v2("GET /api/v2/settings/values/effective", {
    query: { keys: KEYS },
    profileContext,
  });
  const resolved = items.find((item) => item.key === KEY);
  if (!resolved) throw new Error("Subtitle brightness has not loaded");
  return resolved;
}

export function useSubtitleBrightnessSetting({ enabled = true }: { enabled?: boolean } = {}) {
  const capabilities = useSettingsCapabilities({ enabled });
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
      return queueBrightnessChange(queryClient, authority, async (profileContext, assertActive) => {
        // The PUT replaces the whole value. Another client may have changed
        // an untouched range since this editor's query last ran.
        const read = await readEffectiveBrightness(profileContext);
        assertActive();
        // A device override wins as a whole object, so an edit made where one
        // applies goes into that row. Writing the profile and clearing the
        // device row would drop the device's other ranges, which is what an
        // override for one screen (an OLED TV's HDR, say) exists to keep.
        const identity = read.source === "profile_device" ? DEVICE_SCOPE : PROFILE_SCOPE;
        const next = { ...parseSubtitleBrightness(read.value), ...patch };
        await setValue.mutateAsync({ key: KEY, value: next, identity });
        return next;
      });
    },
    [isSupported, queryClient, setValue],
  );
  const reset = useCallback(
    async (authority = captureProfileRequestContext()) => {
      if (!isSupported) throw new Error("Subtitle brightness is unavailable");
      return queueBrightnessChange(queryClient, authority, async (profileContext, assertActive) => {
        await resetKey(KEY, assertActive);
        assertActive();
        const resolved = await readEffectiveBrightness(profileContext);
        assertActive();
        return parseSubtitleBrightness(resolved.value);
      });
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
