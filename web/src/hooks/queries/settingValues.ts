import { useCallback, useEffect, useMemo, useRef } from "react";
import {
  useMutation,
  useQuery,
  useQueryClient,
  type Query,
  type QueryClient,
} from "@tanstack/react-query";
import {
  getOrCreateDeviceId,
  isProfileRequestContextCurrent,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { v2, V2ProblemError, type V2Query, type V2Result } from "@/api/v2/request";
import type { paths } from "@/api/v2/schema";
import { storage } from "@/utils/storage";
import {
  SETTING_DEFINITIONS,
  SETTING_KEYS,
  SETTINGS_API_VERSION,
  type SettingKey,
} from "@/lib/settingsContract";
import { useEventChannel } from "@/components/realtimeEventsContext";
import { useOptionalAuth } from "@/hooks/useAuth";
import type { ShortcutTarget } from "@/lib/uiCustomization";
import { bumpHomeRefreshSignal } from "@/pages/homeSurfaceRefresh";
import { invalidateAdminDeviceOverrideCounts } from "./admin/userKeys";
import { deviceKeys, libraryKeys, sectionKeys, settingsKeys } from "./keys";
import { refreshLocalizedMediaQueries } from "./mediaSurfaceRefresh";
import { refusedOffline, refuseOffline, settingWriteOptions } from "./settingWriteOffline";

/**
 * Typed access to the canonical settings API.
 *
 * The hooks in ./settings.ts speak the legacy string-only endpoints: every
 * value is a string, scope is implied by which function you call, and an
 * unknown key is silently accepted. These speak the contract instead — values
 * are typed JSON, scope is explicit, and a key that is not in the manifest
 * cannot be expressed because SettingKey is generated from it.
 */

/** The remote scopes a value can live at. */
export type SettingScope =
  | "account"
  | "profile"
  | "profile_device"
  | "profile_client"
  | "profile_library"
  | "profile_series";

/** Where a resolved value came from, or "default" when nothing was stored. */
export type SettingSource = SettingScope | "default";

export interface SettingIdentity {
  scope: SettingScope;
  /** Required for profile_library. */
  libraryId?: number;
  /** Required for profile_series. */
  seriesId?: string;
  /**
   * A device other than the one this browser is. Omit to address the current
   * device, which is what every screen except "your devices" wants.
   */
  deviceId?: string;
  /**
   * A profile other than the signed-in one. Only the household parent may set
   * this; the server answers 403 for anyone else.
   */
  profileId?: string;
}

/**
 * Profile authorization captured as one synchronous snapshot when an intent is
 * created. A queued write must not combine one profile id with another
 * profile's PIN token after the active profile changes.
 */
export type ProfileAuthSnapshot = ProfileRequestContextSnapshot;

type EffectiveSettingV2 = V2Result<"GET /api/v2/settings/values/effective">["items"][number];

/**
 * One resolved setting as the v2 contract returns it, with the key narrowed
 * to the vendored manifest and the source/scope narrowed to the ladder this
 * client knows. The contract leaves those as open strings because legacy
 * stored rows can hold values outside the enum; the narrowing happens once,
 * in the query function, so every screen reads the typed shape.
 */
export type EffectiveSetting<T = unknown> = Omit<
  EffectiveSettingV2,
  "key" | "value" | "stored_value" | "source" | "scope" | "library_id" | "definition_revision"
> & {
  key: SettingKey;
  value: T;
  /** Present only when policy narrowed the answer; this is what the user chose. */
  stored_value?: T;
  source: SettingSource;
  /** The scope holding the value, so a reset can target it exactly. */
  scope?: SettingScope;
  /** The contract renders ids as strings; the app addresses libraries by number. */
  library_id?: number;
  definition_revision?: number;
};

/** The cache shape one effective-settings query resolves to. */
export type EffectiveSettingsMap = Partial<Record<SettingKey, EffectiveSetting>>;

const SETTING_SCOPES: readonly SettingScope[] = [
  "account",
  "profile",
  "profile_device",
  "profile_client",
  "profile_library",
  "profile_series",
];
const KNOWN_SETTING_KEYS = new Set<string>(Object.values(SETTING_KEYS));

function isSettingScope(value: string | undefined): value is SettingScope {
  return value !== undefined && (SETTING_SCOPES as readonly string[]).includes(value);
}

/**
 * Narrow one v2 effective-setting item onto the client's closed vocabularies.
 * The contract leaves key, source and scope as open strings (a newer server may
 * add values); an item this client does not know is dropped rather than
 * asserted, so callers never see a key outside SETTING_KEYS.
 */
function effectiveSettingFromV2(item: EffectiveSettingV2): EffectiveSetting | undefined {
  if (!KNOWN_SETTING_KEYS.has(item.key)) return undefined;
  const source: SettingSource | undefined =
    item.source === "default" ? "default" : isSettingScope(item.source) ? item.source : undefined;
  if (source === undefined) return undefined;
  return {
    ...item,
    key: item.key as SettingKey,
    source,
    scope: isSettingScope(item.scope) ? item.scope : undefined,
    library_id: item.library_id === undefined ? undefined : Number(item.library_id),
  };
}

type SettingIdentityQuery = V2Query<"PUT /api/v2/settings/values/{key}">;

function identityQuery(identity: SettingIdentity): SettingIdentityQuery {
  return {
    scope: identity.scope,
    library_id: identity.libraryId === undefined ? undefined : String(identity.libraryId),
    series_id: identity.seriesId,
    device_id: identity.deviceId,
    profile_id: identity.profileId,
  };
}

function activeProfileId() {
  return storage.get(storage.KEYS.PROFILE_ID);
}

/**
 * The cache key one useEffectiveSettings call resolves under. Exported so a
 * store that layers optimistic updates on top of an effective read (sidebar
 * pins) can target the exact entry that read populated.
 */
export function effectiveSettingsQueryKey(options?: {
  keys?: readonly SettingKey[];
  libraryIds?: readonly number[];
  seriesIds?: readonly string[];
  deviceId?: string;
  profileId?: string;
}) {
  const { keys, libraryIds, seriesIds, deviceId, profileId } = options ?? {};
  return [
    ...settingsKeys.all,
    "values",
    "effective",
    // The device and profile a read resolved for are part of the identity of
    // the answer, not just of the request. Without them a read of the Apple
    // TV's values would land on the same cache entry as this browser's and
    // serve one device's settings as another's.
    profileId ?? activeProfileId(),
    deviceId ?? "",
    keys ? [...keys].sort().join(",") : "*",
    libraryIds ? [...libraryIds].sort().join(",") : "",
    seriesIds ? [...seriesIds].sort().join(",") : "",
  ] as const;
}

/**
 * Resolve settings the way the server does, including the scope each answer
 * came from.
 *
 * Batched on purpose: a settings screen wants every key at once and a series
 * view wants several keys for one series, and the server answers either in one
 * read. Passing no keys returns every remote setting.
 */
export function useEffectiveSettings(options?: {
  keys?: readonly SettingKey[];
  libraryIds?: readonly number[];
  seriesIds?: readonly string[];
  /** Resolve for a device other than this browser. */
  deviceId?: string;
  /** Resolve for another profile on the account (household parent only). */
  profileId?: string;
  enabled?: boolean;
}) {
  const keys = options?.keys;
  const libraryIds = options?.libraryIds;
  const seriesIds = options?.seriesIds;
  const deviceId = options?.deviceId;
  const profileId = options?.profileId;
  // The server answers this read only for the profile the request acts as
  // (X-Profile-Id), so it waits until one is chosen: right after sign-in the
  // sole-profile bootstrap or "Who's watching?" picks it a moment later.
  // Subscribing to the auth context re-renders every reader when that happens;
  // the header itself comes from storage, so the gate reads the same source.
  useOptionalAuth();
  const hasActiveProfile = activeProfileId() !== null;

  return useQuery({
    queryKey: effectiveSettingsQueryKey({ keys, libraryIds, seriesIds, deviceId, profileId }),
    queryFn: () =>
      keys?.length
        ? loadEffectiveSettingsBatched({ keys, libraryIds, seriesIds, deviceId, profileId })
        : fetchEffectiveSettings({ libraryIds, seriesIds, deviceId, profileId }),
    enabled: hasActiveProfile && (options?.enabled ?? true),
    staleTime: 5 * 60 * 1000,
  });
}

/**
 * Puts values just stored or read into one device's cached reads, ahead of
 * their refresh: should that one fail, they stay in effect. This browser's own
 * device is read both by its id and without one.
 */
export async function rememberEffectiveValues(
  queryClient: QueryClient,
  { profileId, deviceId }: { profileId: string; deviceId?: string },
  values: Partial<Record<SettingKey, { value: unknown; source: SettingSource }>>,
) {
  const keys = Object.keys(values) as SettingKey[];
  const scope = [...settingsKeys.all, "values", "effective", profileId];
  const ownDeviceId = getOrCreateDeviceId();
  const reads = {
    predicate: ({ queryKey, state }: Pick<Query, "queryKey" | "state">) =>
      scope.every((part, i) => queryKey[i] === part) &&
      (queryKey[scope.length] || ownDeviceId) === (deviceId || ownDeviceId) &&
      keys.some((key) => (state.data as EffectiveSettingsMap | undefined)?.[key]),
  };
  // A read already on its way may answer with the value from before.
  await queryClient.cancelQueries(reads);
  queryClient.setQueriesData<EffectiveSettingsMap>(reads, (cached) => {
    if (!cached) return cached;
    const next = { ...cached };
    for (const key of keys) {
      const { value, source } = values[key]!;
      const scope = source === "default" ? undefined : source;
      if (cached[key])
        next[key] = { ...cached[key], value, source, scope, stored_value: undefined };
    }
    return next;
  });
}

interface EffectiveSettingsRequest {
  keys?: readonly SettingKey[];
  libraryIds?: readonly number[];
  seriesIds?: readonly string[];
  deviceId?: string;
  profileId?: string;
}

async function fetchEffectiveSettings(
  request: EffectiveSettingsRequest,
): Promise<EffectiveSettingsMap> {
  const { keys, libraryIds, seriesIds, deviceId, profileId } = request;
  const result = await v2("GET /api/v2/settings/values/effective", {
    query: {
      keys: keys?.length ? [...keys] : undefined,
      library_ids: libraryIds?.length ? libraryIds.map(String) : undefined,
      series_ids: seriesIds?.length ? [...seriesIds] : undefined,
      device_id: deviceId || undefined,
      profile_id: profileId || undefined,
    },
  });
  const byKey: EffectiveSettingsMap = {};
  for (const item of result.items) {
    const setting = effectiveSettingFromV2(item);
    if (setting) byKey[setting.key] = setting;
  }
  return byKey;
}

const EFFECTIVE_BATCH_MAX_KEYS = 50;

interface PendingEffectiveBatch {
  request: Omit<EffectiveSettingsRequest, "keys">;
  keys: Set<SettingKey>;
  waiters: {
    keys: readonly SettingKey[];
    resolve: (value: EffectiveSettingsMap) => void;
    reject: (reason: unknown) => void;
  }[];
}

const pendingEffectiveBatches = new Map<string, PendingEffectiveBatch>();

function effectiveBatchScope(request: EffectiveSettingsRequest): string {
  const { libraryIds, seriesIds, deviceId, profileId } = request;
  return JSON.stringify([
    profileId ?? activeProfileId() ?? "",
    deviceId ?? "",
    libraryIds ? [...libraryIds].sort() : [],
    seriesIds ? [...seriesIds].sort() : [],
  ]);
}

/**
 * Keyed reads that start in the same tick for the same scope share one request.
 *
 * Screens read settings one key at a time (useSettingValue), so a first render
 * of the app shell would otherwise send a dozen requests at once and, on
 * HTTP/1.1, hold up the requests the page actually needs behind them. Each
 * caller keeps its own query key and cache entry; only the network read is
 * shared, and every caller gets back exactly the keys it asked for.
 */
function loadEffectiveSettingsBatched(
  request: EffectiveSettingsRequest & { keys: readonly SettingKey[] },
): Promise<EffectiveSettingsMap> {
  const scope = effectiveBatchScope(request);
  let batch = pendingEffectiveBatches.get(scope);
  if (batch && batch.keys.size + request.keys.length > EFFECTIVE_BATCH_MAX_KEYS) {
    flushEffectiveBatch(scope, batch);
    batch = undefined;
  }
  if (!batch) {
    const { libraryIds, seriesIds, deviceId, profileId } = request;
    const opened: PendingEffectiveBatch = {
      request: { libraryIds, seriesIds, deviceId, profileId },
      keys: new Set(),
      waiters: [],
    };
    pendingEffectiveBatches.set(scope, opened);
    setTimeout(() => flushEffectiveBatch(scope, opened), 0);
    batch = opened;
  }
  for (const key of request.keys) batch.keys.add(key);
  const { waiters } = batch;
  return new Promise((resolve, reject) => {
    waiters.push({ keys: request.keys, resolve, reject });
  });
}

function flushEffectiveBatch(scope: string, batch: PendingEffectiveBatch) {
  if (pendingEffectiveBatches.get(scope) === batch) pendingEffectiveBatches.delete(scope);
  if (batch.waiters.length === 0) return;
  const waiters = batch.waiters.splice(0);
  fetchEffectiveSettings({ ...batch.request, keys: [...batch.keys] }).then(
    (byKey) => {
      for (const waiter of waiters) {
        const own: EffectiveSettingsMap = {};
        for (const key of waiter.keys) {
          const setting = byKey[key];
          if (setting) own[key] = setting;
        }
        waiter.resolve(own);
      }
    },
    (error: unknown) => {
      // The server rejects the whole read (422, a query.keys error) when any
      // one key is missing from its contract. Re-read each caller's own keys so
      // only the caller that asked for the unknown key fails, as it did before
      // batching.
      if (waiters.length > 1 && isUnknownSettingKeyError(error)) {
        for (const waiter of waiters) {
          fetchEffectiveSettings({ ...batch.request, keys: waiter.keys }).then(
            waiter.resolve,
            waiter.reject,
          );
        }
        return;
      }
      for (const waiter of waiters) waiter.reject(error);
    },
  );
}

/**
 * The effective value for one key, already unwrapped, falling back to the
 * contract default while the request is in flight.
 *
 * The default comes from the generated table rather than a literal at the call
 * site, which is what stops a client and the server disagreeing about what
 * "unset" means — the bug that made every default-on toggle flip off against a
 * server that did not know the key.
 */
export function useSettingValue<T = unknown>(
  key: SettingKey,
  options?: { libraryIds?: readonly number[]; seriesIds?: readonly string[]; enabled?: boolean },
) {
  const query = useEffectiveSettings({ keys: [key], ...options });
  const setting = query.data?.[key];
  return {
    ...query,
    value: (setting?.value ?? SETTING_DEFINITIONS[key].defaultValue) as T,
    source: setting?.source ?? "default",
    constrained: setting?.constrained ?? false,
    setting,
  };
}

/**
 * The values stored at exactly one scope, keyed by setting. A key with nothing
 * stored there is absent from the map.
 *
 * The effective read names only the winning scope, so a row the resolver
 * passes over — a device value kept while the profile's "apply to all
 * devices" value wins — is invisible to it. A screen that must show or reset
 * that row reads it here.
 */
export function useStoredSettingValues(options: {
  keys: readonly SettingKey[];
  identity: SettingIdentity;
  enabled?: boolean;
}) {
  const { keys, identity } = options;
  return useQuery({
    queryKey: [
      ...settingsKeys.all,
      "values",
      "stored",
      identity.profileId ?? activeProfileId(),
      identity.scope,
      identity.deviceId ?? "",
      identity.libraryId ?? "",
      identity.seriesId ?? "",
      [...keys].sort().join(","),
    ] as const,
    queryFn: async () => {
      const result = await v2("GET /api/v2/settings/values", {
        query: { ...identityQuery(identity), keys: [...keys] },
      });
      const byKey: Partial<Record<SettingKey, unknown>> = {};
      for (const item of result.items) {
        if (item.is_set && KNOWN_SETTING_KEYS.has(item.key)) {
          byKey[item.key as SettingKey] = item.value;
        }
      }
      return byKey;
    },
    enabled: (options.enabled ?? true) && keys.length > 0,
    staleTime: 5 * 60 * 1000,
  });
}

function isUnknownSettingKeyError(error: unknown): boolean {
  return (
    error instanceof V2ProblemError &&
    error.status === 422 &&
    (error.problem.errors?.some((detail) => detail.location === "query.keys") ?? false)
  );
}

/** The HTTP status of a documented v2 problem, or null for anything else (transport, network). */
export function settingMutationStatus(error: unknown): number | null {
  return error instanceof V2ProblemError ? error.status : null;
}

export function isDefinitiveSettingMutationRejection(error: unknown): boolean {
  // A write refused offline was never sent. Ordinary 4xx responses reject the
  // request before applying it. A 408 or 5xx can be emitted by the server or a
  // gateway after the mutation reached the handler, so those remain ambiguous.
  if (refusedOffline(error)) return true;
  const status = settingMutationStatus(error);
  return status !== null && status >= 400 && status < 500 && status !== 408;
}

/**
 * Whether a write or clear failed because nothing is stored at that scope.
 * For a reset that is the requested state, not a failure.
 */
export function isSettingValueMissing(error: unknown): boolean {
  return settingMutationStatus(error) === 404;
}

function shouldReconcileAfterMutationError(error: unknown): boolean {
  return !isDefinitiveSettingMutationRejection(error);
}

// Profile preferences that change which rows Home has, the cards they hold, or
// their order.
const HOME_REFRESH_KEYS: ReadonlySet<string> = new Set([
  SETTING_KEYS.HOME_HIDE_WATCHED_ITEMS,
  SETTING_KEYS.UI_NEXT_UP_MODE,
  SETTING_KEYS.UI_NEXT_UP_NEW_RELEASES_FIRST,
]);

// The Next Up settings also shape library pages, where the server adds the
// Next Up row and orders Continue Watching the same way as on Home.
const LIBRARY_SECTION_REFRESH_KEYS: ReadonlySet<string> = new Set([
  SETTING_KEYS.UI_NEXT_UP_MODE,
  SETTING_KEYS.UI_NEXT_UP_NEW_RELEASES_FIRST,
]);

function refreshHomeForSetting(queryClient: ReturnType<typeof useQueryClient>, key?: string) {
  if (!key || !HOME_REFRESH_KEYS.has(key)) return;
  // Home uses observer-less fetchQuery calls. Mark its data stale before
  // resetting the load queue, including when the settings screen has unmounted.
  const home = queryClient
    .invalidateQueries({ queryKey: sectionKeys.home(), refetchType: "none" })
    // Next up episodes decides which rows Home has (the server adds the Next
    // Up row), so a mounted Home refetches its layout before its rows reload;
    // the reload alone only refreshes the rows the old layout listed.
    .then(() =>
      key === SETTING_KEYS.UI_NEXT_UP_MODE
        ? queryClient.refetchQueries({ queryKey: sectionKeys.homeLayout(), type: "active" })
        : undefined,
    )
    .then(() => bumpHomeRefreshSignal(queryClient));
  if (!LIBRARY_SECTION_REFRESH_KEYS.has(key)) return home;
  return Promise.all([
    home,
    queryClient.invalidateQueries({ queryKey: sectionKeys.libraryRoot() }),
  ]).then(() => undefined);
}

// A profile with a library limit gets its hidden libraries left out of the
// server's library list, so the list has to refetch when the profile hides or
// shows one; otherwise navigation keeps the old list until it goes stale.
function refreshLibrariesForSetting(queryClient: ReturnType<typeof useQueryClient>, key?: string) {
  if (key !== SETTING_KEYS.UI_DISABLED_LIBRARY_IDS) return;
  return queryClient.invalidateQueries({ queryKey: libraryKeys.all });
}

const METADATA_LANGUAGE_KEYS: ReadonlySet<string> = new Set([
  SETTING_KEYS.CATALOG_METADATA_LANGUAGE,
  SETTING_KEYS.CATALOG_METADATA_LANGUAGE_OVERRIDES,
]);

// The metadata language decides the localized titles and descriptions in the
// media reads (catalog, home sections, people, collections, episodes). The
// write does not wait for their refetch, so the settings controls unlock as
// soon as the value is saved.
function refreshLocalizedMediaForSetting(
  queryClient: ReturnType<typeof useQueryClient>,
  key?: string,
) {
  if (!key || !METADATA_LANGUAGE_KEYS.has(key)) return;
  return refreshLocalizedMediaQueries(queryClient);
}

/**
 * Refreshes what an administrator default changes for the admin's own session:
 * the effective values and the rows they shape. Other sessions refresh from the
 * user_settings.changed event the server publishes for the same write.
 */
export function invalidateAdminDefaultQueries(
  queryClient: ReturnType<typeof useQueryClient>,
  key: SettingKey,
) {
  return refreshForSettingChange(queryClient, key);
}

/** Marks the effective values stale, and the media reads the key shapes. */
function refreshForSettingChange(queryClient: ReturnType<typeof useQueryClient>, key?: string) {
  return Promise.all([
    queryClient.invalidateQueries({ queryKey: [...settingsKeys.all, "values"] }),
    refreshRowsForSetting(queryClient, key),
  ]).then(() => undefined);
}

function refreshRowsForSetting(queryClient: ReturnType<typeof useQueryClient>, key?: string) {
  return Promise.all([
    refreshHomeForSetting(queryClient, key),
    refreshLibrariesForSetting(queryClient, key),
    refreshLocalizedMediaForSetting(queryClient, key),
  ]);
}

/**
 * How long after an administrator-default event to re-read once more. Every
 * node reloads its copy of the defaults when one changes, but the event can
 * reach this client before the node answering its re-read has; nodes converge
 * within the server's 10-second cache TTL (config.AdminDefaultsCacheTTL).
 */
const ADMIN_DEFAULT_SETTLE_MS = 11_000;

/**
 * How long to gather device-level change events before refreshing the device
 * lists once. A device reset sends one event per cleared key, all at once, and
 * each Admin › Devices read walks every account's store; refreshing per event
 * would start one such read per key.
 */
const DEVICE_COUNT_SETTLE_MS = 250;

/** Refreshes the reads a setting write changes, as useSetSettingValue does. */
export function invalidateSettingValueQueries(
  queryClient: ReturnType<typeof useQueryClient>,
  identity: SettingIdentity,
  key: SettingKey,
) {
  return Promise.all([
    refreshForSettingChange(queryClient, key),
    refreshDeviceCountsForScope(queryClient, identity.scope),
  ]).then(() => undefined);
}

/**
 * A device-scoped change alters that device's "how many things differ" count,
 * which the device list shows, and its override count, which an admin's device
 * lists show. Without this the badges stay stale until the lists' own
 * staleTime expires. Used for this tab's writes and for the change events other
 * tabs and devices cause.
 */
function refreshDeviceCountsForScope(
  queryClient: ReturnType<typeof useQueryClient>,
  scope: SettingScope | "default" | undefined,
) {
  if (scope !== "profile_device") return Promise.resolve();
  return Promise.all([
    queryClient.invalidateQueries({ queryKey: deviceKeys.all }),
    invalidateAdminDeviceOverrideCounts(queryClient),
  ]).then(() => undefined);
}

/** Write one value at one scope. */
export function useSetSettingValue() {
  const qc = useQueryClient();

  return useMutation({
    ...settingWriteOptions,
    mutationFn: ({
      key,
      value,
      identity,
    }: {
      key: SettingKey;
      value: unknown;
      identity: SettingIdentity;
      /**
       * Whole-document editors may serialize several optimistic writes and
       * invalidate once their queue drains. Intermediate refetches would
       * otherwise replace the newest optimistic document with an older server
       * value. Ordinary callers should leave this enabled.
       */
      invalidateOnSettled?: boolean;
    }) =>
      v2("PUT /api/v2/settings/values/{key}", {
        path: { key },
        query: identityQuery(identity),
        body: { value },
      }),
    onSuccess: (_data, variables) => {
      if (variables.invalidateOnSettled === false) return;
      // Keep ordinary controls pending until their active effective-value
      // reads reconcile. Otherwise a rapid follow-up edit can spread a stale
      // object and silently undo the first field that was just saved.
      return invalidateSettingValueQueries(qc, variables.identity, variables.key);
    },
    onError: (error, variables) => {
      if (variables.invalidateOnSettled === false) return;
      if (shouldReconcileAfterMutationError(error)) {
        return invalidateSettingValueQueries(qc, variables.identity, variables.key);
      }
    },
  });
}

/**
 * Ensure one profile-wide navigation shortcut is present or absent.
 *
 * This semantic endpoint is intentionally separate from useSetSettingValue:
 * nav.shortcuts is shared by every client family, so replacing its whole
 * document can erase a shortcut another device added from the same base.
 */
export function useSetNavigationShortcutPresence() {
  const qc = useQueryClient();

  const mutateAsync = useCallback(
    async ({
      item,
      present,
      profileAuth,
      invalidateOnSettled,
    }: {
      item: ShortcutTarget;
      present: boolean;
      /** Profile id and matching PIN token captured with this intent. */
      profileAuth: ProfileAuthSnapshot;
      /** A local serialized editor can defer refetching until its queue drains. */
      invalidateOnSettled?: boolean;
    }) => {
      try {
        return await v2("PUT /api/v2/settings/values/nav.shortcuts/item", {
          // The contract types the item as an open object; the shortcut's
          // members are fixed by the nav.shortcuts definition it lands in.
          body: { item: { ...item }, present },
          profileContext: profileAuth,
        });
      } finally {
        if (invalidateOnSettled !== false && isProfileRequestContextCurrent(profileAuth)) {
          void qc.invalidateQueries({ queryKey: [...settingsKeys.all, "values"] });
        }
      }
    },
    [qc],
  );

  // This deliberately is not a TanStack mutation. Mutation variables remain
  // in the mutation cache after settlement; the PIN token should live only in
  // the in-memory serialized queue/request closure that needs it.
  return { mutateAsync };
}

/** A value to store at one scope, or to clear there. */
export type SettingChange = { key: SettingKey; identity: SettingIdentity } & (
  | { value: unknown }
  | { delete: true }
);

/** Some of several changes were stored before one failed. */
export class PartialSettingChangeError extends Error {
  constructor(
    cause: unknown,
    /** The change that failed. Those sent before it were stored. */
    readonly failed: SettingChange,
  ) {
    super("Only some of the settings were saved", { cause });
    this.name = "PartialSettingChangeError";
  }
}

/** How to send changes on behalf of whoever asked for them. */
export interface SettingChangeSender {
  /** Throws once the profile that asked is no longer the active one. */
  requireActive: () => void;
  /** All or nothing. */
  sendAll: (changes: readonly SettingChange[]) => Promise<unknown>;
  sendOne: (change: SettingChange) => Promise<unknown>;
}

/**
 * Sends changes that belong together: as one all-or-nothing batch where the
 * server is known to have one, else one after the other in the order given.
 */
export async function sendSettingChanges(
  queryClient: QueryClient,
  changes: readonly SettingChange[],
  { requireActive, sendAll, sendOne }: SettingChangeSender,
) {
  if (changes.length > 1 && knownSettingsCapabilities(queryClient)?.supports_batched_writes) {
    requireActive();
    try {
      await sendAll(changes);
      return;
    } catch (error) {
      // The server's store can't write several values at once.
      if (settingMutationStatus(error) !== 501) throw error;
    }
  }
  let stored = false;
  for (const change of changes) {
    // Each one waited for the last, and the profile may have changed since.
    requireActive();
    try {
      await sendOne(change);
    } catch (error) {
      throw stored ? new PartialSettingChangeError(error, change) : error;
    }
    stored = true;
  }
}

/** Sends changes to the signed-in account's settings, each bound to the profile that asked. */
export function profileSettingSender(
  profileContext: ProfileRequestContextSnapshot,
  requireActive: () => void,
): SettingChangeSender {
  return {
    requireActive,
    sendAll: async (changes) => {
      refuseOffline();
      await v2("PUT /api/v2/settings/values/batch", {
        body: {
          entries: changes.map(({ key, identity, ...change }) => ({
            key,
            ...identityQuery(identity),
            ...change,
          })),
        },
        profileContext,
      });
    },
    sendOne: async ({ key, identity, ...change }) => {
      refuseOffline();
      const row = { path: { key }, query: identityQuery(identity), profileContext };
      if ("value" in change) {
        await v2("PUT /api/v2/settings/values/{key}", { ...row, body: { value: change.value } });
        return;
      }
      await v2("DELETE /api/v2/settings/values/{key}", row).catch((error: unknown) => {
        // Nothing to clear is the state this asks for.
        if (!isSettingValueMissing(error)) throw error;
      });
    },
  };
}

/** Refreshes the reads several setting changes affect, without waiting for them. */
export function refreshChangedSettings(
  queryClient: QueryClient,
  changes: readonly SettingChange[],
) {
  void queryClient.invalidateQueries({ queryKey: [...settingsKeys.all, "values"] });
  for (const { key } of changes) void refreshRowsForSetting(queryClient, key);
  if (changes.some(({ identity }) => identity.scope === "profile_device")) {
    void refreshDeviceCountsForScope(queryClient, "profile_device");
  }
}

/** Clear the value at one scope, so the setting inherits again. */
export function useClearSettingValue() {
  const qc = useQueryClient();

  return useMutation({
    ...settingWriteOptions,
    mutationFn: ({ key, identity }: { key: SettingKey; identity: SettingIdentity }) =>
      v2("DELETE /api/v2/settings/values/{key}", { path: { key }, query: identityQuery(identity) }),
    onSuccess: (_data, variables) => {
      return invalidateSettingValueQueries(qc, variables.identity, variables.key);
    },
    onError: (error, variables) => {
      // DELETE is idempotent for reset callers: a 404 means another client
      // already cleared the value, so stale effective caches must catch up.
      if (shouldReconcileAfterMutationError(error) || isSettingValueMissing(error)) {
        return invalidateSettingValueQueries(qc, variables.identity, variables.key);
      }
    },
  });
}

/**
 * The server's contract revision, for the server-upgrade-required case: a
 * client built against a newer manifest hides definitions the connected server
 * does not know rather than offering a choice it will refuse.
 */
type SettingsCapabilities = Pick<
  V2Result<"GET /api/v2/settings/contract/capabilities">,
  "api_version" | "manifest_revision" | "contract_etag"
> &
  Partial<
    Pick<
      V2Result<"GET /api/v2/settings/contract/capabilities">,
      | "supports_batched_effective"
      | "supports_idempotent_writes"
      | "supports_atomic_shortcuts"
      | "supports_device_rename"
      | "supports_custom_overlays"
      | "supports_batched_writes"
    >
  >;

/**
 * Whether the v2 write operations declare the X-Silo-Mutation-Id header. v1
 * honored it for idempotent replay; the v2 operations declare no such header
 * yet, so this client sends none and must not claim replay semantics. The
 * constant is typed from the generated contract: when the header lands on
 * both writes, this line stops compiling until the writes forward the id.
 */
type MutationIDHeader = "X-Silo-Mutation-Id";
type SettingValueWriteHeaders =
  paths["/api/v2/settings/values/{key}"]["put"]["parameters"]["header"];
type NavigationShortcutWriteHeaders =
  paths["/api/v2/settings/values/nav.shortcuts/item"]["put"]["parameters"]["header"];
const V2_WRITES_DECLARE_MUTATION_ID: MutationIDHeader extends keyof SettingValueWriteHeaders &
  keyof NavigationShortcutWriteHeaders
  ? true
  : false = false;

/**
 * Whether this server can safely read and write one vendored definition. The
 * writes are plain desired-state PUTs, so idempotent replay is not required.
 */
export function settingsCapabilitiesSupportKey(
  capabilities: SettingsCapabilities | undefined,
  key: SettingKey,
) {
  return (
    capabilities?.api_version === SETTINGS_API_VERSION &&
    capabilities.manifest_revision >= SETTING_DEFINITIONS[key].introducedIn &&
    capabilities.supports_batched_effective === true
  );
}

/**
 * Atomic shortcut mutations need both the revision-5 definition and the
 * semantic endpoint capability. Missing flags from older servers fail closed.
 */
export function settingsCapabilitiesSupportAtomicShortcuts(
  capabilities: SettingsCapabilities | undefined,
) {
  return (
    settingsCapabilitiesSupportKey(capabilities, SETTING_KEYS.NAV_SHORTCUTS) &&
    capabilities?.supports_atomic_shortcuts === true
  );
}

/** The capabilities read, for code that needs them outside a component. */
export const settingsCapabilitiesQuery = {
  queryKey: [...settingsKeys.all, "capabilities"] as const,
  queryFn: async (): Promise<SettingsCapabilities> => {
    const capabilities = await v2("GET /api/v2/settings/contract/capabilities");
    // The server's flag describes the v1 header. Report replay only when
    // the v2 writes this client uses can actually carry a mutation id.
    return {
      ...capabilities,
      supports_idempotent_writes:
        V2_WRITES_DECLARE_MUTATION_ID && capabilities.supports_idempotent_writes,
    };
  },
  staleTime: 30 * 60 * 1000,
};

/** What the server is known to support so far; a save never waits to find out. */
export function knownSettingsCapabilities(queryClient: QueryClient) {
  return queryClient.getQueryData<SettingsCapabilities>(settingsCapabilitiesQuery.queryKey);
}

export function useSettingsCapabilities(options?: { enabled?: boolean }) {
  return useQuery({ ...settingsCapabilitiesQuery, enabled: options?.enabled ?? true });
}

/** The user_settings.changed payload. Identity only — never a value. */
interface UserSettingsChangedPayload {
  key?: string;
  /** "default" when an administrator default changed (no row, no account). */
  scope?: SettingScope | "default";
  profile_id?: string;
}

/**
 * Keeps this client's resolved settings honest while another device edits them.
 *
 * The server publishes user_settings.changed on every canonical write and
 * delete, carrying only what changed and never the value. Recipients read
 * values over HTTP under their current authority. The event is a pure
 * invalidation signal: mark the value
 * queries stale and let react-query refetch the ones a mounted screen is
 * actually reading. Nothing is written into the cache from the socket.
 *
 * In a burst (a settings screen saving several keys, a profile sync writing a
 * batch, a device reset) each event restarts the mounted value reads, which
 * read one profile and are cheap. The device lists, which can read every
 * account, refresh once per burst instead (DEVICE_COUNT_SETTLE_MS).
 */
export function useSettingValuesRealtime() {
  const qc = useQueryClient();
  const settleTimers = useRef(new Set<ReturnType<typeof setTimeout>>());
  const deviceRefreshPending = useRef(false);
  useEffect(() => {
    const timers = settleTimers.current;
    return () => {
      for (const timer of timers) clearTimeout(timer);
      timers.clear();
      deviceRefreshPending.current = false;
    };
  }, []);

  const handlers = useMemo(
    () => ({
      onEvent: (message: unknown) => {
        const event = message as { event?: string; data?: UserSettingsChangedPayload };
        if (event?.event !== "user_settings.changed") return;

        // Keep a profile-addressed change from refreshing another profile's
        // values, including when connected to an older server. An
        // account-scoped change carries no profile and does affect us.
        const changedProfile = event.data?.profile_id;
        const activeProfile = activeProfileId();
        if (changedProfile && activeProfile && changedProfile !== activeProfile) return;

        const key = event.data?.key;
        void refreshForSettingChange(qc, key);
        if (event.data?.scope === "profile_device" && !deviceRefreshPending.current) {
          deviceRefreshPending.current = true;
          const timer = setTimeout(() => {
            settleTimers.current.delete(timer);
            deviceRefreshPending.current = false;
            void refreshDeviceCountsForScope(qc, "profile_device");
          }, DEVICE_COUNT_SETTLE_MS);
          settleTimers.current.add(timer);
        }
        if (event.data?.scope === "default") {
          const timer = setTimeout(() => {
            settleTimers.current.delete(timer);
            void refreshForSettingChange(qc, key);
          }, ADMIN_DEFAULT_SETTLE_MS);
          settleTimers.current.add(timer);
        }
      },
    }),
    [qc],
  );

  useEventChannel("user_settings", handlers);
}
