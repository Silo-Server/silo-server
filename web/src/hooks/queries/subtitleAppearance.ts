import { useCallback, useMemo } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { captureProfileRequestContext } from "@/api/client";
import {
  isDefinitiveSettingMutationRejection,
  PartialSettingChangeError,
  refreshChangedSettings,
  rememberEffectiveValues,
  settingsCapabilitiesQuery,
  settingsCapabilitiesSupportKey,
  useChangeSettingValues,
  useEffectiveSettings,
  useSettingsCapabilities,
  type SettingChange,
  type SettingIdentity,
} from "@/hooks/queries/settingValues";
import {
  DEVICE_SCOPE,
  PROFILE_SCOPE,
  useProfileDefaultWriter,
} from "@/hooks/queries/profileDefaults";
import {
  queueProfileSettingChange,
  readEffectiveSettings,
} from "@/hooks/queries/profileSettingQueue";
import { SETTING_KEYS } from "@/lib/settingsContract";
import {
  parseSubtitleAppearance,
  storedSubtitleAppearance,
  type SubtitleAppearance,
} from "@/lib/subtitleAppearance";
import {
  isMoved,
  isSamePlace,
  parseSubtitlePlace,
  type SubtitlePlace,
} from "@/lib/subtitlePosition";

/**
 * The one place subtitle appearance is read and written.
 *
 * playback.subtitle_appearance resolves profile_device → profile → default.
 * Appearance is a profile preference that follows the profile to every device,
 * so both the settings screen and the in-player panel write the profile row.
 * A device row outranks it, so a save clears this browser's row: otherwise a
 * row written by an older web build (which saved per device) would keep
 * winning here and the saved look would never show.
 *
 * player.subtitle_place is where the text was moved to in this browser only.
 *
 * Three surfaces render this value — the settings screen, the in-player panel,
 * and the cue renderer — and sharing one hook is what keeps them from
 * disagreeing about which scope a save lands at.
 */
const KEY = SETTING_KEYS.PLAYBACK_SUBTITLE_APPEARANCE;
const PLACE_KEY = SETTING_KEYS.PLAYER_SUBTITLE_PLACE;
const KEYS = [KEY];
const PLACE_KEYS = [PLACE_KEY];

/** An edit to the style, to the place on one device, or to both at once. */
export type SubtitleChange = Partial<SubtitleAppearance> & { place?: SubtitlePlace };

/** The preset was stored, but the device's place could not be cleared. */
export class SubtitleStillMovedError extends Error {
  constructor(cause: unknown) {
    super("The subtitles are still moved on this device", { cause });
    this.name = "SubtitleStillMovedError";
  }
}

/** Whether this server stores a place per device. False until it is known. */
export function useSubtitlePlaceSupported() {
  return settingsCapabilitiesSupportKey(useSettingsCapabilities().data, PLACE_KEY);
}

/** Stores a place on a device, or removes it when nothing of it is left. */
export function subtitlePlaceWrite(
  place: SubtitlePlace,
): { value: SubtitlePlace } | { delete: true } {
  return isMoved(place) ? { value: place } : { delete: true };
}

/** What a change stores on one device: the whole style given, and the place. */
export function subtitleDeviceChanges(
  { place, ...style }: SubtitleChange,
  identity: SettingIdentity,
): SettingChange[] {
  return [
    ...(Object.keys(style).length > 0 ? [{ key: KEY, identity, value: style }] : []),
    ...(place ? [{ key: PLACE_KEY, identity, ...subtitlePlaceWrite(place) }] : []),
  ];
}

/**
 * Sends a change to the style, the place or both. When it may have been stored
 * although it failed (the answer was lost, or only the first part went
 * through), `read` decides: the change fails only if it is not there.
 */
export async function sendSubtitleChange(
  { place, ...style }: SubtitleChange,
  send: () => Promise<unknown>,
  read: () => Promise<{ style: unknown; place: unknown }>,
) {
  try {
    await send();
  } catch (error) {
    const partial = error instanceof PartialSettingChangeError;
    if (!partial && isDefinitiveSettingMutationRejection(error)) throw error;
    const now = await read().catch(() => {
      throw error;
    });
    const stored = storedSubtitleAppearance(now.style);
    const styleStored = (Object.keys(style) as (keyof SubtitleAppearance)[]).every(
      (key) => stored[key] === style[key],
    );
    const placeStored = !place || isSamePlace(parseSubtitlePlace(now.place), place);
    if (styleStored && placeStored) return;
    throw styleStored && Object.keys(style).length > 0 ? new SubtitleStillMovedError(error) : error;
  }
}

export function useSubtitleAppearanceSetting() {
  const placeSupported = useSubtitlePlaceSupported();
  const query = useEffectiveSettings({ keys: KEYS });
  const placeQuery = useEffectiveSettings({ keys: PLACE_KEYS, enabled: placeSupported });
  const writer = useProfileDefaultWriter(undefined);
  const queryClient = useQueryClient();
  const changeValues = useChangeSettingValues();

  const entry = query.data?.[KEY];
  // The manifest default is the same object DEFAULT_SUBTITLE_APPEARANCE spells,
  // and the effective endpoint always answers, so an unset value arrives as the
  // default rather than as nothing to parse.
  const appearance = useMemo(() => parseSubtitleAppearance(entry?.value), [entry?.value]);
  const placeEntry = placeSupported ? placeQuery.data?.[PLACE_KEY] : undefined;
  const place = useMemo(() => parseSubtitlePlace(placeEntry?.value), [placeEntry?.value]);

  /** Whether a stored profile or device value differs from the contract default. */
  const isCustomized = entry !== undefined && entry.source !== "default";

  const { mutateAsync: send } = changeValues;
  /**
   * Saves the given fields over the appearance in effect when the save goes
   * out, so an edit made meanwhile to another field survives. A `place` goes
   * out in the same batch.
   */
  const save = useCallback(
    (change: SubtitleChange, authority = captureProfileRequestContext()) =>
      queueProfileSettingChange(queryClient, KEY, authority, async (context, assertActive) => {
        const { place, ...patch } = change;
        // A server that has no such key is never sent it, and one not known yet
        // is asked first.
        const withPlace =
          place !== undefined &&
          settingsCapabilitiesSupportKey(
            await queryClient.ensureQueryData(settingsCapabilitiesQuery),
            PLACE_KEY,
          );
        const readKeys = withPlace ? [KEY, PLACE_KEY] : KEYS;
        const changes: SettingChange[] = [];
        const stored: Parameters<typeof rememberEffectiveValues>[2] = {};
        if (Object.keys(patch).length > 0) {
          const read = (await readEffectiveSettings(KEYS, context))[KEY];
          // Built on the stored object as it is, which may hold a font only an
          // Apple device can name.
          const value = { ...storedSubtitleAppearance(read.value), ...patch };
          changes.push({ key: KEY, identity: PROFILE_SCOPE, value });
          if (read.source === "profile_device") {
            changes.push({ key: KEY, identity: DEVICE_SCOPE, delete: true });
          }
          stored[KEY] = { value, source: "profile" };
        }
        if (withPlace) {
          changes.push({ key: PLACE_KEY, identity: DEVICE_SCOPE, ...subtitlePlaceWrite(place) });
          stored[PLACE_KEY] = isMoved(place)
            ? { value: place, source: "profile_device" }
            : { value: null, source: "default" };
        }
        if (changes.length === 0) return;
        assertActive();
        await sendSubtitleChange(
          withPlace ? change : patch,
          () => send(changes),
          async () => {
            const now = await readEffectiveSettings(readKeys, context);
            await rememberEffectiveValues(queryClient, context.profileId, now);
            return { style: now[KEY].value, place: now[PLACE_KEY]?.value };
          },
        );
        await rememberEffectiveValues(queryClient, context.profileId, stored);
        refreshChangedSettings(queryClient, changes);
      }),
    [queryClient, send],
  );
  const { reset: resetKey } = writer;
  /** Back to the default look. Where this browser moved the text stays. */
  const reset = useCallback(
    (authority = captureProfileRequestContext()) =>
      queueProfileSettingChange(queryClient, KEY, authority, (_context, assertActive) =>
        resetKey(KEY, assertActive),
      ),
    [queryClient, resetKey],
  );

  return {
    appearance,
    /** The style as stored, which may name a font this app can't show. */
    stored: entry?.value,
    place,
    isCustomized,
    isReady: entry !== undefined,
    loadFailure: entry === undefined && query.isError ? query : null,
    /** Whether the text can be moved here: the server stores it, and it was read. */
    canMove: placeEntry !== undefined && entry !== undefined,
    save,
    reset,
    isSaving: writer.isSaving || changeValues.isPending,
    isLoading: query.isLoading,
  };
}
