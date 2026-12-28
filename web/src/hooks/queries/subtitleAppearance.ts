import { useCallback, useMemo } from "react";
import { useQueryClient, type QueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import {
  captureProfileRequestContext,
  getOrCreateDeviceId,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import {
  isDefinitiveSettingMutationRejection,
  knownSettingsCapabilities,
  PartialSettingChangeError,
  profileSettingSender,
  refreshChangedSettings,
  rememberEffectiveValues,
  sendSettingChanges,
  settingsCapabilitiesQuery,
  settingsCapabilitiesSupportKey,
  useEffectiveSettings,
  useSettingsCapabilities,
  type SettingChange,
  type SettingChangeSender,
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
  requireActiveProfile,
} from "@/hooks/queries/profileSettingQueue";
import { t } from "@/i18n";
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
  constructor(
    cause: unknown,
    /** What the device has now, unless that could not be read. */
    readonly stored: StoredSubtitles | null,
  ) {
    super("The subtitles are still moved on this device", { cause });
    this.name = "SubtitleStillMovedError";
  }
}

/** Whether this server stores a place per device. False until it is known. */
export function useSubtitlePlaceSupported() {
  return settingsCapabilitiesSupportKey(useSettingsCapabilities().data, PLACE_KEY);
}

/** Stores a place on a device, or removes it when nothing of it is left. */
function subtitlePlaceChange(place: SubtitlePlace, identity: SettingIdentity): SettingChange {
  return { key: PLACE_KEY, identity, ...(isMoved(place) ? { value: place } : { delete: true }) };
}

/** What a change stores on one device: the whole style given, and the place. */
export function subtitleDeviceChanges(
  { place, ...style }: SubtitleChange,
  identity: SettingIdentity,
): SettingChange[] {
  return [
    ...(Object.keys(style).length > 0 ? [{ key: KEY, identity, value: style }] : []),
    ...(place ? [subtitlePlaceChange(place, identity)] : []),
  ];
}

interface StoredSubtitles {
  style: unknown;
  place: unknown;
}

/**
 * The place still owed to a device from before the server's capabilities were
 * known, by profile and device. A newer place sent for that device takes it
 * off, so one that goes out late never undoes a later move.
 */
const owedPlaces = new Map<string, SubtitlePlace>();
const deviceRow = (profileId: string, deviceId?: string) =>
  `${profileId} ${deviceId || getOrCreateDeviceId()}`;

/** One device's stored subtitles: how to write, read and cache them. */
export interface SubtitleStore extends SettingChangeSender {
  /** Called when a place is about to be sent. */
  replacePlace?: () => void;
  /** What is stored now, put into the cached reads as well. */
  read: () => Promise<StoredSubtitles>;
  /** Puts changes the server took into the cached reads. */
  remember: (changes: readonly SettingChange[]) => Promise<void>;
  /** Refetches those reads, without waiting for them. */
  refresh: (changes: readonly SettingChange[]) => void;
}

/**
 * Saves a change to the style, the place or both, for every editor there is.
 * Once this settles the cached reads show what was stored, whether or not
 * their refetch comes back. When the change may have been stored although it
 * failed (the answer was lost, or only the first part went through), a read
 * decides: the save fails only if the change is not there.
 */
export async function saveSubtitleChange(
  queryClient: QueryClient,
  { place, ...style }: SubtitleChange,
  changes: readonly SettingChange[],
  store: SubtitleStore,
) {
  if (changes.length === 0) return;
  if (place) store.replacePlace?.();
  try {
    await sendSettingChanges(queryClient, changes, store);
    await store.remember(changes);
  } catch (error) {
    const partial = error instanceof PartialSettingChangeError;
    if (error instanceof StaleApiRequestContextError) throw error;
    if (!partial && isDefinitiveSettingMutationRejection(error)) throw error;
    const onlyPlaceFailed = partial && error.failed.key === PLACE_KEY;
    if (onlyPlaceFailed) await store.remember(changes.filter((sent) => sent !== error.failed));
    const now = await store.read().catch(() => null);
    if (!now) throw onlyPlaceFailed ? new SubtitleStillMovedError(error, null) : error;
    const stored = storedSubtitleAppearance(now.style);
    const styleStored = (Object.keys(style) as (keyof SubtitleAppearance)[]).every(
      (key) => stored[key] === style[key],
    );
    const placeStored = !place || isSamePlace(parseSubtitlePlace(now.place), place);
    if (styleStored && placeStored) return;
    throw styleStored && Object.keys(style).length > 0
      ? new SubtitleStillMovedError(error, now)
      : error;
  } finally {
    store.refresh(changes);
  }
}

/** The subtitles of one of the account's devices, this browser unless `target` names another. */
export function profileSubtitleStore(
  queryClient: QueryClient,
  context: ProfileRequestContextSnapshot,
  target: Pick<SettingIdentity, "deviceId" | "profileId"> = {},
): SubtitleStore {
  const device = { profileId: target.profileId ?? context.profileId, deviceId: target.deviceId };
  return {
    ...profileSettingSender(context, () => requireActiveProfile(context)),
    replacePlace: () => void owedPlaces.delete(deviceRow(device.profileId, device.deviceId)),
    read: async () => {
      const known = knownSettingsCapabilities(queryClient);
      const keys = settingsCapabilitiesSupportKey(known, PLACE_KEY) ? [KEY, PLACE_KEY] : KEYS;
      const now = await readEffectiveSettings(keys, context, target);
      await rememberEffectiveValues(queryClient, device, now);
      return { style: now[KEY].value, place: now[PLACE_KEY]?.value };
    },
    remember: (changes) => {
      const stored: Parameters<typeof rememberEffectiveValues>[2] = {};
      for (const change of changes) {
        if ("value" in change) {
          stored[change.key] = { value: change.value, source: change.identity.scope };
        } else if (change.key === PLACE_KEY) {
          stored[PLACE_KEY] = { value: null, source: "default" };
        }
      }
      return rememberEffectiveValues(queryClient, device, stored);
    },
    refresh: (changes) => refreshChangedSettings(queryClient, changes),
  };
}

/**
 * Saves the given fields over the appearance in effect when the save goes out,
 * so an edit made meanwhile to another field survives. A `place` goes out in
 * the same batch. A server known to have no places is never sent one, and one
 * not known yet gets the style now and is owed the place until it has answered.
 */
async function saveOwnSubtitles(
  queryClient: QueryClient,
  change: SubtitleChange,
  context: ProfileRequestContextSnapshot,
) {
  const { place, ...patch } = change;
  const known = knownSettingsCapabilities(queryClient);
  const placeSupported = settingsCapabilitiesSupportKey(known, PLACE_KEY);
  // Its own copy, so that the same place owed again later is told apart.
  const owed = place && !known ? { ...place } : undefined;
  if (owed) owedPlaces.set(deviceRow(context.profileId), owed);
  const changes: SettingChange[] = [];
  if (Object.keys(patch).length > 0) {
    const read = (await readEffectiveSettings(KEYS, context))[KEY];
    // Built on the stored object as it is, which may hold a font only an
    // Apple device can name.
    const value = { ...storedSubtitleAppearance(read.value), ...patch };
    changes.push({ key: KEY, identity: PROFILE_SCOPE, value });
    if (read.source === "profile_device") {
      changes.push({ key: KEY, identity: DEVICE_SCOPE, delete: true });
    }
  }
  if (place && placeSupported) changes.push(subtitlePlaceChange(place, DEVICE_SCOPE));
  await saveSubtitleChange(
    queryClient,
    placeSupported ? change : patch,
    changes,
    profileSubtitleStore(queryClient, context),
  );
  if (owed) void saveOwedPlace(queryClient, owed, context);
}

/** Its save has settled by then, so this reports its own failure. */
async function saveOwedPlace(
  queryClient: QueryClient,
  place: SubtitlePlace,
  authority: ProfileRequestContextSnapshot,
) {
  try {
    await queryClient.fetchQuery(settingsCapabilitiesQuery);
    await queueProfileSettingChange(queryClient, KEY, authority, async (context) => {
      if (owedPlaces.get(deviceRow(context.profileId)) !== place) return;
      await saveOwnSubtitles(queryClient, { place }, context);
    });
  } catch (error) {
    if (error instanceof StaleApiRequestContextError) return;
    toast.error(t("web.subtitles.move.clearFailed"), { id: "subtitles-still-moved" });
  }
}

export function useSubtitleAppearanceSetting() {
  const capabilities = useSettingsCapabilities().data;
  const placeSupported = settingsCapabilitiesSupportKey(capabilities, PLACE_KEY);
  const query = useEffectiveSettings({ keys: KEYS });
  const placeQuery = useEffectiveSettings({ keys: PLACE_KEYS, enabled: placeSupported });
  const queryClient = useQueryClient();

  const entry = query.data?.[KEY];
  // The manifest default is the same object DEFAULT_SUBTITLE_APPEARANCE spells,
  // and the effective endpoint always answers, so an unset value arrives as the
  // default rather than as nothing to parse.
  const appearance = useMemo(() => parseSubtitleAppearance(entry?.value), [entry?.value]);
  const placeEntry = placeSupported ? placeQuery.data?.[PLACE_KEY] : undefined;
  const place = useMemo(() => parseSubtitlePlace(placeEntry?.value), [placeEntry?.value]);

  /** Whether a stored profile or device value differs from the contract default. */
  const isCustomized = entry !== undefined && entry.source !== "default";

  const save = useCallback(
    (change: SubtitleChange, authority = captureProfileRequestContext()) =>
      queueProfileSettingChange(queryClient, KEY, authority, (context) =>
        saveOwnSubtitles(queryClient, change, context),
      ),
    [queryClient],
  );
  const { reset: resetKey } = useProfileDefaultWriter(undefined);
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
    /** Whether the text may be moved here without this knowing. */
    placeUnread: placeEntry === undefined && (placeSupported || !capabilities),
    save,
    reset,
    isLoading: query.isLoading,
  };
}
