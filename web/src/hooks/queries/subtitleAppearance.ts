import { useCallback, useEffect, useMemo, useRef } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { captureProfileRequestContext } from "@/api/client";
import { adminAuthorityScope } from "@/api/v2/adminAuthority";
import { v2 } from "@/api/v2/request";
import {
  effectiveSettingsQueryKey,
  useEffectiveSettings,
  useSettingsCapabilities,
  type EffectiveSettingsMap,
} from "@/hooks/queries/settingValues";
import { useProfileDefaultWriter } from "@/hooks/queries/profileDefaults";
import {
  queueProfileSettingChange,
  readEffectiveSetting,
} from "@/hooks/queries/profileSettingQueue";
import { discardSubtitlePlace } from "@/hooks/useSubtitlePlaceDraft";
import { SETTING_KEYS, SETTINGS_API_VERSION } from "@/lib/settingsContract";
import { parseSubtitleAppearance, type SubtitleAppearance } from "@/lib/subtitleAppearance";
import { acceptsFreePosition, withoutFreePosition } from "@/lib/subtitlePosition";

/**
 * The one place subtitle appearance is read and written.
 *
 * playback.subtitle_appearance resolves profile_device → profile → default.
 * Appearance is a profile preference that follows the profile to every device,
 * so both the settings screen and the in-player panel write the profile row.
 * A device row outranks it, so the shared writer clears this browser's row on
 * every save: otherwise a row written by an older web build (which saved per
 * device) would keep winning here and the saved look would never show.
 *
 * Three surfaces render this value — the settings screen, the in-player panel,
 * and the cue renderer — and sharing one hook is what keeps them from
 * disagreeing about which scope a save lands at.
 */
const KEY = SETTING_KEYS.PLAYBACK_SUBTITLE_APPEARANCE;
const KEYS = [KEY];

/**
 * Whether this server stores a free subtitle position, and the appearance as it
 * accepts it. `forWrite` answers for the moment it is called, so a queued save
 * can use it after the render that queued it. While the revision is unknown
 * nothing can be moved, so coordinates can only be ones the server stored:
 * they stay.
 */
export function useSubtitlePositionGate() {
  const { data } = useSettingsCapabilities();
  const revision = data?.api_version === SETTINGS_API_VERSION ? data.manifest_revision : undefined;
  const revisionRef = useRef(revision);
  useEffect(() => {
    revisionRef.current = revision;
  }, [revision]);
  const forWrite = useCallback(
    <T extends Partial<SubtitleAppearance>>(appearance: T) =>
      revisionRef.current === undefined || acceptsFreePosition(revisionRef.current)
        ? appearance
        : withoutFreePosition(appearance),
    [],
  );
  return { canMove: acceptsFreePosition(revision), forWrite };
}

export function useSubtitleAppearanceSetting() {
  const query = useEffectiveSettings({ keys: KEYS });
  const writer = useProfileDefaultWriter(undefined);
  const queryClient = useQueryClient();
  const { canMove, forWrite } = useSubtitlePositionGate();

  const entry = query.data?.[KEY];
  // The manifest default is the same object DEFAULT_SUBTITLE_APPEARANCE spells,
  // and the effective endpoint always answers, so an unset value arrives as the
  // default rather than as nothing to parse.
  const appearance = useMemo(() => parseSubtitleAppearance(entry?.value), [entry?.value]);

  /** Whether a stored profile or device value differs from the contract default. */
  const isCustomized = entry !== undefined && entry.source !== "default";

  const { save: saveKey, reset: resetKey } = writer;
  /**
   * Saves the given fields over the appearance in effect when the save goes
   * out, so an edit made meanwhile to another field survives. `leaving` is for
   * a page that is closing: no answer can reach it any more, so the change goes
   * out in one request, over the appearance already loaded.
   */
  const save = useCallback(
    async (
      patch: Partial<SubtitleAppearance>,
      authority = captureProfileRequestContext(),
      leaving = false,
    ) => {
      if (leaving) {
        const loaded = queryClient.getQueryData<EffectiveSettingsMap>(
          effectiveSettingsQueryKey({ keys: KEYS }),
        )?.[KEY];
        if (!authority || !loaded) return;
        await v2("PUT /api/v2/settings/values/{key}", {
          path: { key: KEY },
          query: { scope: "profile" },
          body: { value: forWrite({ ...(loaded.value as object), ...patch }) },
          profileContext: authority,
          keepalive: true,
        });
        return;
      }
      return queueProfileSettingChange(
        queryClient,
        KEY,
        authority,
        async (context, assertActive) => {
          const read = await readEffectiveSetting(KEY, context);
          assertActive();
          // Built on the stored object as it is, which may hold a font only an
          // Apple device can name.
          const next = { ...(read.value as object), ...patch };
          await saveKey(KEY, forWrite(next), assertActive, read.source);
        },
      );
    },
    [forWrite, queryClient, saveKey],
  );
  const reset = useCallback(
    (authority = captureProfileRequestContext()) => {
      discardSubtitlePlace(adminAuthorityScope(authority));
      return queueProfileSettingChange(queryClient, KEY, authority, (_context, assertActive) =>
        resetKey(KEY, assertActive),
      );
    },
    [queryClient, resetKey],
  );

  return {
    appearance,
    isCustomized,
    isReady: entry !== undefined,
    loadFailure: entry === undefined && query.isError ? query : null,
    /** Whether the server stores a free position. False until it is known. */
    canMove: canMove && entry !== undefined,
    save,
    reset,
    isSaving: writer.isSaving,
    isLoading: query.isLoading,
  };
}
