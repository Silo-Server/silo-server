import { useEffect, useRef } from "react";
import { useMutation, useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { captureProfileRequestContext, SessionRefreshUnavailableError } from "@/api/client";
import { v2, V2ProblemError, V2TimeoutError, V2TransportError } from "@/api/v2/request";
import { collectionKeys, favoriteKeys, watchlistKeys, watchProviderKeys } from "./keys";
import { invalidateAllRatingSurfaceQueries } from "./ratingsSurfaceRefresh";
import { bumpHomeRefreshSignal } from "@/pages/homeSurfaceRefresh";
import { PERSONAL_SCOPE } from "@/lib/collections/scope";
import { toast } from "sonner";
import { t, type MessageKey } from "@/i18n";
import { storage } from "@/utils/storage";
import type { PluginConfigSchema } from "@/api/types";

/** A settings change attempted before the connection's settings were read. */
class ReloadBeforeSavingError extends Error {}

/**
 * Why a watch-provider request failed, in the interface language, for the line
 * under the toast that names the action. A problem's text is already in that
 * language; errors whose message is English developer text get a translated
 * line instead, or none.
 */
function failureReason(err: unknown): string | undefined {
  if (err instanceof V2ProblemError || err instanceof ReloadBeforeSavingError) return err.message;
  // A body that isn't a problem document: a proxy's error page, for example.
  if (err instanceof V2TransportError) return t("error.internal_error");
  // No answer: the deadline, a failed fetch, or a sign-in refresh that got none.
  if (
    err instanceof V2TimeoutError ||
    err instanceof SessionRefreshUnavailableError ||
    err instanceof TypeError
  ) {
    return t("web.common.ui.loadError.timeout");
  }
  return undefined;
}

/**
 * Device-authorization outcomes whose shared problem text, written for other
 * flows, would mislead here: a code not approved yet answers conflict, and a
 * declined one not_permitted.
 */
function pollFailureReason(err: unknown): string | undefined {
  if (!(err instanceof V2ProblemError)) return undefined;
  if (err.problemType === "conflict") return t("web.common.toast.watchProviders.authNotApproved");
  if (err.problemType === "not_permitted") return t("web.common.toast.watchProviders.authDeclined");
  return undefined;
}

function toastFailure(action: MessageKey, err: unknown, reason?: string) {
  toast.error(t(action), { description: reason ?? failureReason(err) });
}

export type WatchProviderConnectionConfig = Record<string, Record<string, unknown>>;

export interface WatchProviderSummary {
  key: string;
  display_name: string;
  capabilities: WatchProviderCapabilities;
  connection_config_schema?: PluginConfigSchema[];
  connection_settings?: WatchProviderConnectionSetting[];
}

/** A setting a provider declares for each connection, such as whether Simkl logs rewatches. */
export interface WatchProviderConnectionSetting {
  key: string;
  label: string;
  description?: string;
  /** Only "boolean" today; a client skips a type it does not know. */
  type: string;
  default_value: unknown;
}

export const WatchProviderAuthMethod = {
  DeviceCode: "device_code",
  APIKey: "api_key",
} as const;
export type WatchProviderAuthMethod =
  (typeof WatchProviderAuthMethod)[keyof typeof WatchProviderAuthMethod];

export interface WatchProviderCapabilities {
  import_watched: boolean;
  import_progress: boolean;
  export_watched: boolean;
  export_unwatched: boolean;
  import_favorites: boolean;
  export_favorites: boolean;
  remove_favorites: boolean;
  import_watchlist: boolean;
  export_watchlist: boolean;
  remove_watchlist: boolean;
  provides_watchlist_order: boolean;
  scrobble_playback: boolean;
  import_ratings: boolean;
  export_ratings: boolean;
  sync_dropped: boolean;
}

export interface WatchProviderConnection {
  etag?: string;
  provider: string;
  display_name: string;
  capabilities: WatchProviderCapabilities;
  auth_method: WatchProviderAuthMethod;
  connected: boolean;
  provider_username?: string;
  import_watched_enabled: boolean;
  import_progress_enabled: boolean;
  export_watched_enabled: boolean;
  export_unwatched_enabled: boolean;
  import_favorites_enabled: boolean;
  export_favorites_enabled: boolean;
  sync_favorite_removals_enabled: boolean;
  import_watchlist_enabled: boolean;
  export_watchlist_enabled: boolean;
  sync_watchlist_removals_enabled: boolean;
  sync_watchlist_order_enabled: boolean;
  scrobble_enabled: boolean;
  import_ratings_enabled: boolean;
  export_ratings_enabled: boolean;
  sync_dropped_enabled: boolean;
  /** Values of the provider's connection_settings, defaults included. Present once connected. */
  connection_settings?: Record<string, unknown>;
  credentials_configured: boolean;
  connection_config_schema?: PluginConfigSchema[];
  last_inbound_sync_at?: string;
  last_progress_sync_at?: string;
  last_outbound_sync_at?: string;
  last_favorites_sync_at?: string;
  last_watchlist_sync_at?: string;
  last_scrobble_error_at?: string;
  last_error?: string;
}

export interface DeviceAuthSession {
  id: string;
  provider: string;
  user_code: string;
  verification_url: string;
  interval_seconds: number;
  expires_at: string;
}

export interface WatchProviderSyncRun {
  id: string;
  connection_id: string;
  trigger: "manual" | "scheduled";
  status: "queued" | "running" | "success" | "warning" | "failed";
  provider: string;
  inbound_watched_found: number;
  inbound_watched_imported: number;
  inbound_progress_found: number;
  inbound_progress_imported: number;
  outbound_found: number;
  outbound_sent: number;
  inbound_favorites_found: number;
  inbound_favorites_imported: number;
  outbound_favorites_found: number;
  outbound_favorites_sent: number;
  favorite_removals_sent: number;
  inbound_watchlist_found: number;
  inbound_watchlist_imported: number;
  outbound_watchlist_found: number;
  outbound_watchlist_sent: number;
  watchlist_removals_sent: number;
  inbound_ratings_found: number;
  inbound_ratings_imported: number;
  outbound_ratings_found: number;
  outbound_ratings_sent: number;
  warning?: string;
  error?: string;
  started_at: string;
  completed_at?: string;
  created_at: string;
}

export interface WatchProviderManualSyncResponse {
  run: WatchProviderSyncRun;
  retry_after_seconds: number;
}

export type UpdateWatchProviderConnection = Partial<
  Pick<
    WatchProviderConnection,
    | "import_watched_enabled"
    | "import_progress_enabled"
    | "export_watched_enabled"
    | "export_unwatched_enabled"
    | "import_favorites_enabled"
    | "export_favorites_enabled"
    | "sync_favorite_removals_enabled"
    | "import_watchlist_enabled"
    | "export_watchlist_enabled"
    | "sync_watchlist_removals_enabled"
    | "sync_watchlist_order_enabled"
    | "scrobble_enabled"
    | "import_ratings_enabled"
    | "export_ratings_enabled"
    | "sync_dropped_enabled"
  >
> & {
  /** Values to change, keyed by setting key; settings left out keep their value. */
  connection_settings?: Record<string, boolean>;
};

export async function fetchWatchProviders() {
  const result = await v2("GET /api/v2/watch-providers");
  return { providers: result.items as WatchProviderSummary[] };
}

async function fetchWatchProviderConnection(provider: string) {
  const profileContext = captureProfileRequestContext();
  const scope = profileContext ? { profileContext } : {};
  const result = await v2("GET /api/v2/watch-providers/{provider}/connection", {
    path: { provider },
    ...scope,
  });
  if (!result.connected) return result as WatchProviderConnection;
  let etag: string | undefined;
  const settings = await v2("GET /api/v2/watch-providers/{provider}/connection/settings", {
    path: { provider },
    ...scope,
    onResponse: (response) => {
      etag = response.headers.get("ETag") ?? undefined;
    },
  });
  return { ...result, ...settings, etag } as WatchProviderConnection;
}

export function startWatchProviderDeviceAuth(provider: string) {
  return v2("POST /api/v2/watch-providers/{provider}/auth/device-code", { path: { provider } });
}

export async function pollWatchProviderDeviceAuth(provider: string, authSessionId: string) {
  const result = await v2("POST /api/v2/watch-providers/{provider}/auth/poll", {
    path: { provider },
    body: { auth_session_id: authSessionId },
  });
  return result as WatchProviderConnection;
}

export async function connectWatchProviderAPIKey(
  provider: string,
  apiKey: string,
  connectionConfig: WatchProviderConnectionConfig = {},
) {
  const result = await v2("POST /api/v2/watch-providers/{provider}/auth/api-key", {
    path: { provider },
    body: { api_key: apiKey, connection_config: connectionConfig },
  });
  return result as WatchProviderConnection;
}

export async function updateWatchProviderConnection(
  provider: string,
  body: UpdateWatchProviderConnection,
  expectedETag: string,
) {
  const profileContext = captureProfileRequestContext();
  let etag: string | undefined;
  const result = await v2("PATCH /api/v2/watch-providers/{provider}/connection", {
    path: { provider },
    ...(profileContext ? { profileContext } : {}),
    onResponse: (response) => {
      etag = response.headers.get("ETag") ?? undefined;
    },
    body,
    headers: { "If-Match": expectedETag },
  });
  return { ...result, etag };
}

export function deleteWatchProviderConnection(provider: string) {
  return v2("DELETE /api/v2/watch-providers/{provider}/connection", { path: { provider } });
}

export function triggerWatchProviderSync(provider: string) {
  return v2("POST /api/v2/watch-providers/{provider}/sync", { path: { provider } });
}

export async function fetchWatchProviderSyncRuns(provider: string) {
  const result = await v2("GET /api/v2/watch-providers/{provider}/sync-runs", {
    path: { provider },
    query: { limit: 10 },
  });
  return { runs: result.items as WatchProviderSyncRun[] };
}

function getActiveProfileId() {
  return storage.get(storage.KEYS.PROFILE_ID);
}

export function useWatchProviders() {
  const profileId = getActiveProfileId();
  return useQuery({
    queryKey: watchProviderKeys.providers(profileId),
    queryFn: fetchWatchProviders,
    enabled: Boolean(profileId),
  });
}

export function useWatchProviderConnection(provider: string) {
  const profileId = getActiveProfileId();
  return useQuery({
    queryKey: watchProviderKeys.connection(profileId, provider),
    queryFn: () => fetchWatchProviderConnection(provider),
    enabled: Boolean(profileId),
  });
}

export function useWatchProviderSyncRuns(provider: string, enabled = true) {
  const profileId = getActiveProfileId();
  const queryClient = useQueryClient();
  const query = useQuery({
    queryKey: watchProviderKeys.syncRuns(profileId, provider),
    queryFn: () => fetchWatchProviderSyncRuns(provider),
    enabled: enabled && Boolean(profileId),
    refetchInterval: (query) => {
      const latest = query.state.data?.runs?.[0];
      return latest && isActiveSyncRun(latest) ? 4_000 : false;
    },
  });
  // A sync imports favorites, watchlist entries, ratings and dropped shows
  // while it runs, so the surfaces showing them refresh once the run this page
  // watched finishes.
  const latest = query.data?.runs?.[0];
  const observed = useRef<WatchProviderSyncRun | undefined>(undefined);
  useEffect(() => {
    if (!latest) return;
    const previous = observed.current;
    observed.current = latest;
    if (syncRunFinished(previous, latest)) {
      void invalidateSyncedSurfaces(queryClient);
    }
  }, [latest, queryClient]);
  return query;
}

function isActiveSyncRun(run: WatchProviderSyncRun) {
  return run.status === "queued" || run.status === "running";
}

// syncRunFinished reports whether latest is a run that finished since previous
// was seen: either the run previously seen as queued or running, or a newer
// run already final when first seen, such as a scheduled run that started and
// ended between two reads. The first read of the page is never a completion.
function syncRunFinished(previous: WatchProviderSyncRun | undefined, latest: WatchProviderSyncRun) {
  if (previous === undefined || isActiveSyncRun(latest)) return false;
  return previous.id === latest.id ? isActiveSyncRun(previous) : true;
}

async function invalidateSyncedSurfaces(queryClient: QueryClient) {
  await Promise.all([
    queryClient.invalidateQueries({ queryKey: favoriteKeys.all }),
    queryClient.invalidateQueries({ queryKey: watchlistKeys.list() }),
    invalidateAllRatingSurfaceQueries(queryClient),
  ]);
  bumpHomeRefreshSignal(queryClient);
}

export function useStartWatchProviderDeviceAuth(provider: string) {
  return useMutation({
    retry: false,
    mutationFn: () => startWatchProviderDeviceAuth(provider),
    onError: (err) => toastFailure("web.common.toast.watchProviders.startAuthFailed", err),
  });
}

/**
 * A connection change can turn the personal collection editor's own MDBList
 * lists on or off (`mdblist_account_lists`), and the capabilities never go
 * stale on their own, so they are read again.
 */
function invalidateCollectionAccountLists(queryClient: QueryClient) {
  void queryClient.invalidateQueries({ queryKey: PERSONAL_SCOPE.keys.capabilities });
  void queryClient.invalidateQueries({ queryKey: collectionKeys.mdblistAccountLists("personal") });
}

export function usePollWatchProviderDeviceAuth(provider: string) {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: (authSessionId: string) => pollWatchProviderDeviceAuth(provider, authSessionId),
    onSuccess: (connection) => {
      const profileId = getActiveProfileId();
      queryClient.setQueryData(watchProviderKeys.connection(profileId, provider), connection);
      queryClient.invalidateQueries({
        queryKey: watchProviderKeys.connection(profileId, provider),
      });
      invalidateCollectionAccountLists(queryClient);
      toast.success(t("web.common.toast.watchProviders.connected"));
    },
    onError: (err) =>
      toastFailure("web.common.toast.watchProviders.finishAuthFailed", err, pollFailureReason(err)),
  });
}

export function useConnectWatchProviderAPIKey(provider: string) {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: ({
      apiKey,
      connectionConfig,
    }: {
      apiKey: string;
      connectionConfig?: WatchProviderConnectionConfig;
    }) => connectWatchProviderAPIKey(provider, apiKey, connectionConfig),
    onSuccess: (connection) => {
      const profileId = getActiveProfileId();
      queryClient.setQueryData(watchProviderKeys.connection(profileId, provider), connection);
      queryClient.invalidateQueries({
        queryKey: watchProviderKeys.connection(profileId, provider),
      });
      invalidateCollectionAccountLists(queryClient);
      toast.success(t("web.common.toast.watchProviders.connected"));
    },
    onError: (err) => toastFailure("web.common.toast.watchProviders.connectFailed", err),
  });
}

export function useUpdateWatchProviderConnection(provider: string) {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    onMutate: () => ({ profileId: getActiveProfileId() }),
    mutationFn: (body: UpdateWatchProviderConnection) => {
      const current = queryClient.getQueryData<WatchProviderConnection>(
        watchProviderKeys.connection(getActiveProfileId(), provider),
      );
      if (!current?.etag) {
        throw new ReloadBeforeSavingError(t("web.common.toast.watchProviders.reloadBeforeSaving"));
      }
      return updateWatchProviderConnection(provider, body, current.etag);
    },
    onSuccess: (settings, _variables, context) => {
      queryClient.setQueryData<WatchProviderConnection>(
        watchProviderKeys.connection(context?.profileId, provider),
        (current) => (current ? { ...current, ...settings } : undefined),
      );
    },
    onError: async (err, _variables, context) => {
      if (err instanceof V2ProblemError && err.status === 412) {
        await queryClient.invalidateQueries({
          queryKey: watchProviderKeys.connection(context?.profileId, provider),
        });
        return;
      }
      toastFailure("web.common.toast.watchProviders.updateFailed", err);
    },
  });
}

export function useDeleteWatchProviderConnection(provider: string) {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: () => deleteWatchProviderConnection(provider),
    onSuccess: () => {
      const profileId = getActiveProfileId();
      queryClient.invalidateQueries({
        queryKey: watchProviderKeys.connection(profileId, provider),
      });
      invalidateCollectionAccountLists(queryClient);
      toast.success(t("web.common.toast.watchProviders.disconnected"));
    },
    onError: (err) => toastFailure("web.common.toast.watchProviders.disconnectFailed", err),
  });
}

export function useTriggerWatchProviderSync(provider: string) {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: () => triggerWatchProviderSync(provider),
    onSuccess: (response) => {
      const profileId = getActiveProfileId();
      queryClient.setQueryData(watchProviderKeys.syncRuns(profileId, provider), {
        runs: [response.run],
      });
      queryClient.invalidateQueries({ queryKey: watchProviderKeys.syncRuns(profileId, provider) });
      queryClient.invalidateQueries({
        queryKey: watchProviderKeys.connection(profileId, provider),
      });
      queryClient.invalidateQueries({ queryKey: favoriteKeys.all });
      queryClient.invalidateQueries({ queryKey: watchlistKeys.list() });
      toast.success(t("web.common.toast.watchProviders.syncStarted"));
    },
    onError: (err) => {
      if (err instanceof V2ProblemError && err.status === 429) {
        const retryAfter = err.retryAfterSeconds;
        toast.error(
          retryAfter
            ? syncAvailableIn(retryAfter)
            : t("web.common.toast.watchProviders.syncCoolingDown"),
        );
        return;
      }
      toastFailure("web.common.toast.watchProviders.syncFailed", err);
    },
  });
}

function syncAvailableIn(seconds: number) {
  if (seconds < 60)
    return t("web.common.toast.watchProviders.syncAvailableSeconds", { count: seconds });
  const minutes = Math.ceil(seconds / 60);
  if (minutes < 60)
    return t("web.common.toast.watchProviders.syncAvailableMinutes", { count: minutes });
  const hours = Math.floor(minutes / 60);
  const remainingMinutes = minutes % 60;
  const values = { count: hours, count_text: hours };
  return remainingMinutes > 0
    ? t("web.common.toast.watchProviders.syncAvailableHoursMinutes", {
        ...values,
        minutes: remainingMinutes,
      })
    : t("web.common.toast.watchProviders.syncAvailableHours", values);
}
