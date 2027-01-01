import { v2, V2ProblemError, type V2Result } from "@/api/v2/request";
import { useRef } from "react";
import {
  adminSettingsKey,
  readAdminSettings,
  captureSettingsBaseline,
  type SettingsValues,
  type SettingsBaseline,
} from "@/api/v2/adminSettingsSnapshot";
import { jellyfinCompatStatusKey } from "@/api/v2/jellyfinStatusCache";
import { PASSWORD_RESET_CAPABILITY_KEY } from "@/hooks/queries/passwordReset";
import { refreshAuthProviders } from "../authProviders";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import type {
  AdminSettingUpdateResponse,
  AdminServerStatus,
  AdminSettingsUpdateResponse,
  AdminSettingsConnectionCheckRequest,
  JellyfinCompatSettingsPatch,
  JellyfinCompatStatus,
  JellyfinCompatWebInstallRequest,
} from "@/api/types";
import { serverText } from "@/i18n";
import { resetCompanionCapabilityAfter } from "@/player/companion/useWatchCompanion";
import {
  adminKeys,
  appKeyCapabilityKey,
  catalogKeys,
  compatKeys,
  isItemUnavailableEpisodesKey,
  requestKeys,
  settingsKeys,
  themeKeys,
} from "../keys";
import { invalidateAdminDefaultQueries } from "../settingValues";
import { adminDefaultSettingFor } from "@/lib/settingsAdminDefaults";
import { toast } from "sonner";
import { t, type MessageKey } from "@/i18n";

/**
 * server_settings keys surfaced by GET /settings/overlay-config, in the order
 * the admin overlay page presents them. The page edits exactly these, and
 * saving any of them must refresh every profile's cached overlay config.
 */
export const OVERLAY_CONFIG_SERVER_KEYS = [
  "defaults.card_quick_actions_enabled",
  "defaults.card_quick_actions",
  "overlays.enabled",
  "defaults.card_overlays",
] as const;

function affectsOverlayConfig(key: string) {
  return (OVERLAY_CONFIG_SERVER_KEYS as readonly string[]).includes(key);
}

function invalidateAdminDefaults(
  queryClient: ReturnType<typeof useQueryClient>,
  serverSettingKeys: string[],
) {
  return serverSettingKeys.flatMap((serverSettingKey) => {
    const key = adminDefaultSettingFor(serverSettingKey);
    return key ? [invalidateAdminDefaultQueries(queryClient, key)] : [];
  });
}

// Connect Apps connect-info reads the compat settings and, for
// password_login_available, the server-wide local password switch.
function affectsConnectInfo(key: string) {
  return key.startsWith("jellyfin_compat.") || key === "auth.local_password_login";
}

/* eslint-disable react-hooks/refs -- baseline capture must observe authority synchronously. */
function useRetainedSettingsBaseline(
  displayed: SettingsValues | undefined,
  current: SettingsValues | undefined,
) {
  const baseline = useRef<SettingsValues | undefined>(undefined);
  const context = captureProfileRequestContext();
  const authority = JSON.stringify(context ? adminSettingsKey(context) : null);
  const baselineAuthority = useRef(authority);
  if (baselineAuthority.current !== authority) {
    baselineAuthority.current = authority;
    baseline.current = undefined;
  }
  if (!baseline.current && current) baseline.current = current;
  return {
    capture: () => captureSettingsBaseline(displayed ?? baseline.current),
    reset: () => {
      baseline.current = undefined;
    },
  };
}
/* eslint-enable react-hooks/refs -- ends the baseline-capture exception */

export type CatalogSearchStatus = V2Result<"GET /api/v2/admin/catalog/search/status">;

function adminServerSettingsQuery(profileContext: ReturnType<typeof captureProfileRequestContext>) {
  return {
    queryKey: profileContext
      ? adminSettingsKey(profileContext)
      : [...adminKeys.serverSettings(), null],
    queryFn: () => {
      if (!profileContext) throw new StaleApiRequestContextError();
      return readAdminSettings(profileContext);
    },
    // The record carries its displayed validator in a WeakMap; do not replace it
    // with an older equal-valued record when only a redacted secret changed.
    structuralSharing: false,
    staleTime: 30_000,
  };
}

export function useAdminServerSettings({ enabled = true }: { enabled?: boolean } = {}) {
  const profileContext = captureProfileRequestContext();
  return useQuery({
    ...adminServerSettingsQuery(profileContext),
    enabled: enabled && profileContext !== null,
  });
}

const ADMIN_SENSITIVE_STATUS_QUERY = {
  queryKey: [...adminKeys.serverSettings(), "sensitive-status"] as const,
  queryFn: () => v2("GET /api/v2/admin/settings/sensitive-status"),
  staleTime: 30_000,
};

/**
 * Warms what every settings page waits on before it can draw, so a click on
 * Settings lands on a filled page instead of a skeleton. Call on intent
 * (hover, focus); fresh entries are left alone. The prefetch settles once
 * both requests have.
 */
export function usePrefetchAdminServerSettings() {
  const queryClient = useQueryClient();
  return (): Promise<unknown> => {
    const profileContext = captureProfileRequestContext();
    if (!profileContext) return Promise.resolve();
    return Promise.all([
      queryClient.prefetchQuery(adminServerSettingsQuery(profileContext)),
      queryClient.prefetchQuery(ADMIN_SENSITIVE_STATUS_QUERY),
    ]);
  };
}

export type StorageTransitionPolicy = "start_fresh" | "preserve_uploads" | "migrate_all";
export function useStorageTransitionCapabilities() {
  return useQuery({
    queryKey: [...adminKeys.serverStatus(), "storage-transition-capabilities"] as const,
    queryFn: () => v2("GET /api/v2/admin/storage-transitions/capabilities"),
    retry: false,
    staleTime: 60_000,
  });
}

export function useStorageTransitionSourceHealth(probe: boolean, enabled: boolean) {
  return useQuery({
    queryKey: [...adminKeys.serverStatus(), "storage-transition-source-health", probe] as const,
    enabled,
    queryFn: () => v2("GET /api/v2/admin/storage-transitions/source-health", { query: { probe } }),
    retry: false,
    staleTime: 0,
    refetchInterval: (query) =>
      !probe && query.state.data?.recovery_pending === true ? 5_000 : false,
  });
}

export function useCreateStorageTransition() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: (request: { policy: StorageTransitionPolicy; values: Record<string, string> }) =>
      v2("POST /api/v2/admin/storage-transitions", { body: request }),
    onSuccess: async () => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: adminKeys.serverSettings() }),
        queryClient.invalidateQueries({ queryKey: adminKeys.serverStatus() }),
        queryClient.invalidateQueries({ queryKey: ["admin", "jobs"] }),
        queryClient.invalidateQueries({ queryKey: adminKeys.jobs("storage_transition") }),
      ]);
    },
  });
}

export function useCancelStorageTransition() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: (id: string) => v2("POST /api/v2/admin/jobs/{id}/cancel", { path: { id } }),
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: adminKeys.jobs("storage_transition") });
    },
  });
}

/** Shape of `GET /admin/settings/restart-keys`. */
export interface RestartKeysResponse {
  keys: string[];
  prefixes: string[];
  /** Keys a prefix covers that apply without a restart; absent on older servers. */
  live_keys?: string[];
}

/**
 * The compiled restart-required registry (`internal/config/restart_keys.go`).
 * It only changes across deploys, so it is cached aggressively and never
 * retried: an older server without the endpoint degrades to "nothing needs a
 * restart" rather than to a broken settings page.
 */
export function useAdminRestartKeys() {
  return useQuery({
    queryKey: adminKeys.restartKeys(),
    queryFn: () => v2("GET /api/v2/admin/settings/restart-keys"),
    staleTime: 5 * 60_000,
    retry: false,
  });
}

/** The metadata languages the server's profiles use, which the picker starts from. */
export function useAdminProfileMetadataLanguages() {
  return useQuery({
    queryKey: adminKeys.profileMetadataLanguages(),
    queryFn: () => v2("GET /api/v2/admin/settings/profile-metadata-languages"),
    retry: false,
  });
}

/** Reads server status from whichever process answers, bypassing the query cache. */
export async function fetchAdminServerStatus(): Promise<AdminServerStatus> {
  const profileContext = captureProfileRequestContext();
  if (!profileContext) throw new StaleApiRequestContextError();
  const status = await v2("GET /api/v2/admin/server/status", { profileContext });
  if (!isCapturedProfileAuthorityActive(profileContext)) throw new StaleApiRequestContextError();
  return status;
}

export function useAdminServerStatus(enabled = true) {
  return useQuery({
    queryKey: adminKeys.serverStatus(),
    enabled,
    queryFn: fetchAdminServerStatus,
    staleTime: 15_000,
  });
}

/**
 * The server acknowledged the settings write, but the account or profile
 * the page acts for ended before the save returned: the write itself can
 * have ended this session (turning Silo app sign-in off ends every session a
 * key opened). Unlike its parent class, it never means the write wasn't sent.
 */
export class SettingsWrittenSessionEndedError extends StaleApiRequestContextError {
  constructor() {
    super();
    this.name = "SettingsWrittenSessionEndedError";
  }
}

export function useUpdateServerSettings(displayed?: SettingsValues) {
  const { data: current } = useAdminServerSettings();
  const retained = useRetainedSettingsBaseline(displayed, current);
  const queryClient = useQueryClient();
  const mutation = useMutation({
    retry: false,
    mutationFn: async (intent: SettingsBaseline & { values: SettingsValues; quiet?: boolean }) => {
      let acknowledgedETag = "";
      const result = await v2("PUT /api/v2/admin/settings", {
        body: { values: intent.values },
        headers: { "If-Match": intent.etag },
        profileContext: intent.profileContext,
        retryAuthentication: false,
        onResponse: (response) => {
          acknowledgedETag = response.headers.get("ETag") ?? "";
        },
      });
      return { ...result, acknowledgedETag };
    },
    onSuccess: async (_data, { values, profileContext }) => {
      if (!isCapturedProfileAuthorityActive(profileContext)) return;
      const keys = Object.keys(values);
      const invalidations = [
        queryClient.invalidateQueries({ queryKey: adminKeys.serverSettings() }),
        queryClient.invalidateQueries({ queryKey: adminKeys.serverStatus() }),
        queryClient.invalidateQueries({
          queryKey: [...adminKeys.serverSettings(), "sensitive-status"] as const,
        }),
      ];
      if (keys.includes("auth.local_password_login") || keys.includes("server.public_url")) {
        invalidations.push(refreshAuthProviders(queryClient));
      }
      if (keys.includes("recommendations.external.enabled")) {
        invalidations.push(
          queryClient.invalidateQueries({ queryKey: adminKeys.recommendationsStatus() }),
          queryClient.invalidateQueries({ queryKey: requestKeys.status() }),
          queryClient.invalidateQueries({ queryKey: requestKeys.discovery() }),
        );
      }
      if (keys.includes("auth.app_key_sign_in")) {
        invalidations.push(
          queryClient.invalidateQueries({
            queryKey: appKeyCapabilityKey(profileContext.serverOrigin),
          }),
        );
      }
      if (keys.some((key) => key.startsWith("jellyfin_compat."))) {
        invalidations.push(
          queryClient.invalidateQueries({ queryKey: adminKeys.jellyfinCompatStatus() }),
        );
      }
      if (keys.some(affectsConnectInfo)) {
        // The user-facing Connect Apps card reads the same settings and
        // caches them for minutes, so it has to drop its copy too.
        invalidations.push(queryClient.invalidateQueries({ queryKey: compatKeys.all }));
      }
      if (keys.includes("server.public_url")) {
        // Invitation and reset links are built on the public URL, so the
        // capability answers that gate them change with it.
        invalidations.push(
          queryClient.invalidateQueries({
            queryKey: adminKeys.users(),
            predicate: (query) => query.queryKey.at(-1) === "capabilities",
          }),
          // Self-service reset also needs the public URL.
          queryClient.invalidateQueries({ queryKey: PASSWORD_RESET_CAPABILITY_KEY }),
        );
      }
      if (keys.some((key) => key.startsWith("catalog.search."))) {
        invalidations.push(
          queryClient.invalidateQueries({ queryKey: adminKeys.catalogSearchStatus() }),
        );
      }
      if (keys.some((key) => key.startsWith("backup."))) {
        invalidations.push(queryClient.invalidateQueries({ queryKey: adminKeys.backups() }));
      }
      if (keys.some((key) => key.startsWith("branding."))) {
        invalidations.push(queryClient.invalidateQueries({ queryKey: themeKeys.branding() }));
      }
      if (keys.some(affectsOverlayConfig)) {
        invalidations.push(
          queryClient.invalidateQueries({ queryKey: settingsKeys.overlayConfig() }),
        );
      }
      if (keys.includes("catalog.show_unavailable_episodes")) {
        // The switch changes the capability answer, the episode lists and
        // season request state, which are all cached for a while. The
        // capability and lists are reset, not invalidated: a season opened
        // later must read them afresh rather than show the cached answer first.
        invalidations.push(
          queryClient.resetQueries({ queryKey: catalogKeys.unavailableEpisodesCapability() }),
          queryClient.resetQueries({
            queryKey: catalogKeys.all,
            predicate: (query) => isItemUnavailableEpisodesKey(query.queryKey),
          }),
          queryClient.invalidateQueries({ queryKey: requestKeys.seasonStateAll() }),
        );
      }
      invalidations.push(...resetCompanionCapabilityAfter(queryClient, keys));
      invalidations.push(...invalidateAdminDefaults(queryClient, keys));
      await Promise.all(invalidations);
      if (isCapturedProfileAuthorityActive(profileContext)) retained.reset();
    },
    onError: (err, intent) => {
      if (!isCapturedProfileAuthorityActive(intent.profileContext)) return;
      // A caller that reports the refusal itself, in its own words, asks
      // for no toast.
      if (!intent.quiet) {
        toast.error(
          err instanceof Error ? err.message : t("web.admin.settings.hooks.settings.updateFailed"),
        );
      }
      // A validation refusal can mean a restart left one of these keys set by
      // the environment. Read the list again so the form drops that draft and
      // the next save can go through.
      if (err instanceof V2ProblemError && err.problemType === "validation_failed") {
        void queryClient.invalidateQueries({ queryKey: ADMIN_SENSITIVE_STATUS_QUERY.queryKey });
      }
    },
  });
  const capture = (values: SettingsValues) => ({
    ...retained.capture(),
    values: { ...values },
  });
  return {
    ...mutation,
    variables: mutation.variables?.values,
    mutate: (
      values: SettingsValues,
      options?: { onSuccess?: (result: AdminSettingsUpdateResponse) => void },
    ) => {
      try {
        const intent = capture(values);
        mutation.mutate(intent, {
          onSuccess: (result) => {
            if (isCapturedProfileAuthorityActive(intent.profileContext))
              options?.onSuccess?.(result);
          },
        });
      } catch (error) {
        toast.error(
          error instanceof Error
            ? error.message
            : t("web.admin.settings.hooks.settings.reloadBeforeSaving"),
        );
      }
    },
    /** `over` is the snapshot to save over, in place of the one the page shows. */
    mutateAsync: async (
      values: SettingsValues,
      { quiet = false, over }: { quiet?: boolean; over?: SettingsValues } = {},
    ) => {
      let intent;
      try {
        intent = over
          ? { ...captureSettingsBaseline(over), values: { ...values }, quiet }
          : { ...capture(values), quiet };
      } catch (error) {
        if (!quiet) {
          toast.error(
            error instanceof Error
              ? error.message
              : t("web.admin.settings.hooks.settings.reloadBeforeSaving"),
          );
        }
        throw error;
      }
      const result = await mutation.mutateAsync(intent);
      if (!isCapturedProfileAuthorityActive(intent.profileContext))
        throw new SettingsWrittenSessionEndedError();
      // The refetch may already include a competing write. Advance retained
      // edits only when it matches the state captured by our acknowledged PUT.
      const refreshed = queryClient.getQueryState<SettingsValues>(
        adminSettingsKey(intent.profileContext),
      );
      const settingsSnapshot =
        refreshed?.status === "success" &&
        !refreshed.isInvalidated &&
        refreshed.data &&
        result.acknowledgedETag &&
        captureSettingsBaseline(refreshed.data).etag === result.acknowledgedETag
          ? refreshed.data
          : undefined;
      return { ...result, settingsSnapshot };
    },
  };
}

/**
 * Saves what the admin answered in first-run setup over the latest settings,
 * so the answers win. The server saves settings while it starts, and an earlier
 * step may have saved some too, so the version the page read can be out of date
 * without anyone else having edited anything. Resolves once the settings were
 * read again; `current` is false when that read failed.
 */
export function useSaveSetupAnswers() {
  const queryClient = useQueryClient();
  const update = useUpdateServerSettings();
  return async (
    answers: SettingsValues,
  ): Promise<{ restartRequired: boolean; current: boolean }> => {
    const profileContext = captureProfileRequestContext();
    if (!profileContext) throw new StaleApiRequestContextError();
    const settingsKey = adminSettingsKey(profileContext);
    for (let attempt = 1; ; attempt++) {
      const latest = await readAdminSettings(profileContext);
      const changes = Object.fromEntries(
        Object.entries(answers).filter(([key, value]) => (latest[key] ?? "") !== value),
      );
      if (Object.keys(changes).length === 0) {
        queryClient.setQueryData(settingsKey, latest);
        return { restartRequired: false, current: true };
      }
      try {
        const saved = await update.mutateAsync(changes, { quiet: true, over: latest });
        const read = queryClient.getQueryState(settingsKey);
        return {
          restartRequired: saved.restart_required,
          current: read?.status === "success" && !read.isInvalidated,
        };
      } catch (err) {
        const moved = err instanceof V2ProblemError && err.status === 412;
        if (!moved || attempt === 3) throw err;
      }
    }
  };
}

export function useUpdateServerSetting(displayed?: SettingsValues) {
  const { data: current } = useAdminServerSettings();
  const retained = useRetainedSettingsBaseline(displayed, current);
  const queryClient = useQueryClient();
  const mutation = useMutation({
    retry: false,
    mutationFn: (intent: SettingsBaseline & { key: string; value: string }) =>
      v2("PUT /api/v2/admin/settings/{key}", {
        path: { key: intent.key },
        body: { value: intent.value },
        headers: { "If-Match": intent.etag },
        profileContext: intent.profileContext,
        retryAuthentication: false,
      }),
    onSuccess: async (_data, variables) => {
      if (!isCapturedProfileAuthorityActive(variables.profileContext)) return;
      const invalidations = [
        queryClient.invalidateQueries({ queryKey: adminKeys.serverSettings() }),
        queryClient.invalidateQueries({ queryKey: adminKeys.serverStatus() }),
        queryClient.invalidateQueries({
          queryKey: [...adminKeys.serverSettings(), "sensitive-status"] as const,
        }),
      ];
      if (variables.key === "auth.local_password_login" || variables.key === "server.public_url") {
        invalidations.push(refreshAuthProviders(queryClient));
      }
      if (variables.key === "auth.app_key_sign_in") {
        invalidations.push(
          queryClient.invalidateQueries({
            queryKey: appKeyCapabilityKey(variables.profileContext.serverOrigin),
          }),
        );
      }
      if (variables.key.startsWith("jellyfin_compat.")) {
        invalidations.push(
          queryClient.invalidateQueries({ queryKey: adminKeys.jellyfinCompatStatus() }),
        );
      }
      if (affectsConnectInfo(variables.key)) {
        invalidations.push(queryClient.invalidateQueries({ queryKey: compatKeys.all }));
      }
      if (variables.key.startsWith("catalog.search.")) {
        invalidations.push(
          queryClient.invalidateQueries({ queryKey: adminKeys.catalogSearchStatus() }),
        );
      }
      // Branding settings are served live by the public `/theme/branding`
      // endpoint and require no restart. Refresh that cache so saved changes
      // apply immediately instead of waiting out its stale window.
      if (variables.key.startsWith("branding.")) {
        invalidations.push(queryClient.invalidateQueries({ queryKey: themeKeys.branding() }));
      }
      if (affectsOverlayConfig(variables.key)) {
        invalidations.push(
          queryClient.invalidateQueries({ queryKey: settingsKeys.overlayConfig() }),
        );
      }
      invalidations.push(...invalidateAdminDefaults(queryClient, [variables.key]));
      await Promise.all(invalidations);
      if (isCapturedProfileAuthorityActive(variables.profileContext)) retained.reset();
    },
    onError: (err, intent) => {
      if (!isCapturedProfileAuthorityActive(intent.profileContext)) return;
      toast.error(
        err instanceof Error ? err.message : t("web.admin.settings.hooks.settings.updateOneFailed"),
      );
    },
  });
  const capture = (values: { key: string; value: string }) => ({
    ...retained.capture(),
    ...values,
  });
  return {
    ...mutation,
    variables: mutation.variables
      ? { key: mutation.variables.key, value: mutation.variables.value }
      : undefined,
    mutate: (
      values: { key: string; value: string },
      options?: { onSuccess?: (result: AdminSettingUpdateResponse) => void },
    ) => {
      try {
        const intent = capture(values);
        mutation.mutate(intent, {
          onSuccess: (result) => {
            if (isCapturedProfileAuthorityActive(intent.profileContext))
              options?.onSuccess?.(result);
          },
        });
      } catch (error) {
        toast.error(
          error instanceof Error
            ? error.message
            : t("web.admin.settings.hooks.settings.reloadBeforeSaving"),
        );
      }
    },
    mutateAsync: async (values: { key: string; value: string }) => {
      const intent = capture(values);
      const result = await mutation.mutateAsync(intent);
      if (!isCapturedProfileAuthorityActive(intent.profileContext))
        throw new StaleApiRequestContextError();
      return result;
    },
  };
}

export function useAdminSensitiveStatus() {
  return useQuery(ADMIN_SENSITIVE_STATUS_QUERY);
}

/**
 * Runs one server-side connection check. The result's `message` is already in
 * the interface language: the catalog's text for `message_key` when this
 * language has it, else the server's English.
 */
export function useCheckAdminSettingsConnection() {
  return useMutation({
    mutationFn: async ({
      kind,
      body,
    }: {
      kind: string;
      body: AdminSettingsConnectionCheckRequest;
    }) => {
      const result = await v2("POST /api/v2/admin/settings/check/{kind}", {
        path: { kind },
        body,
        retryAuthentication: false,
      });
      return {
        ...result,
        message: serverText(result.message_key, result.message_args, result.message),
      };
    },
    retry: false,
  });
}

/**
 * Search status. The Search page polls it every 2s while an index rebuild is
 * pending; `pollRebuild: false` is for readers that sit on every admin page
 * (the sidebar's health dots), where that poll would run a full-catalog count
 * on the server every 2s from anywhere in admin.
 */
export function useCatalogSearchStatus(enabled = true, { pollRebuild = true } = {}) {
  return useQuery({
    queryKey: adminKeys.catalogSearchStatus(),
    queryFn: ({ signal }) => v2("GET /api/v2/admin/catalog/search/status", { signal }),
    enabled,
    staleTime: 15_000,
    refetchInterval: (query) =>
      pollRebuild && query.state.data?.index.rebuild_required ? 2_000 : false,
  });
}

export function useJellyfinCompatStatus() {
  const profileContext = captureProfileRequestContext();
  return useQuery({
    queryKey: profileContext
      ? jellyfinCompatStatusKey(profileContext)
      : [...adminKeys.jellyfinCompatStatus(), null],
    enabled: profileContext !== null,
    queryFn: async (): Promise<JellyfinCompatStatus> => {
      if (!profileContext || !isCapturedProfileAuthorityActive(profileContext))
        throw new StaleApiRequestContextError();
      const status = await v2("GET /api/v2/admin/jellyfin-compat/status", { profileContext });
      if (!isCapturedProfileAuthorityActive(profileContext))
        throw new StaleApiRequestContextError();
      return {
        ...status,
        operation: status.operation
          ? { ...status.operation, started_at: status.operation.started_at ?? "" }
          : undefined,
      };
    },
    staleTime: 15_000,
  });
}

export function useUpdateJellyfinCompatSettings() {
  const { data: displayed } = useAdminServerSettings();
  const queryClient = useQueryClient();
  const mutation = useMutation({
    retry: false,
    mutationFn: (intent: SettingsBaseline & { body: JellyfinCompatSettingsPatch }) =>
      v2("PATCH /api/v2/admin/jellyfin-compat/settings", {
        body: intent.body,
        headers: { "If-Match": intent.etag },
        profileContext: intent.profileContext,
        retryAuthentication: false,
      }),
    onSuccess: async (_result, intent) => {
      if (!isCapturedProfileAuthorityActive(intent.profileContext)) return;
      await Promise.all([
        queryClient.invalidateQueries({
          queryKey: jellyfinCompatStatusKey(intent.profileContext),
          exact: true,
        }),
        queryClient.invalidateQueries({ queryKey: adminKeys.serverSettings() }),
        queryClient.invalidateQueries({ queryKey: adminKeys.serverStatus() }),
        queryClient.invalidateQueries({ queryKey: compatKeys.all }),
      ]);
    },
    onError: (err, intent) => {
      if (!isCapturedProfileAuthorityActive(intent.profileContext)) return;
      toast.error(
        err instanceof Error
          ? err.message
          : t("web.admin.settings.hooks.settings.jellyfinCompat.updateFailed"),
      );
    },
  });
  const capture = (body: JellyfinCompatSettingsPatch) => ({
    ...captureSettingsBaseline(displayed),
    body: { ...body },
  });
  return {
    ...mutation,
    variables: mutation.variables?.body,
    mutate: (body: JellyfinCompatSettingsPatch) => {
      try {
        mutation.mutate(capture(body));
      } catch (error) {
        toast.error(
          error instanceof Error
            ? error.message
            : t("web.admin.settings.hooks.settings.reloadBeforeSaving"),
        );
      }
    },
    mutateAsync: async (body: JellyfinCompatSettingsPatch) => {
      const intent = capture(body);
      const result = await mutation.mutateAsync(intent);
      if (!isCapturedProfileAuthorityActive(intent.profileContext))
        throw new StaleApiRequestContextError();
      return result;
    },
  };
}

/**
 * Jellyfin Web asset commands are coalescing: a repeat while the same-kind
 * operation runs returns that running operation, and a running operation of the
 * other kind is a 409. Each intent captures its authority at click time, sends
 * once without authentication replay, and refuses to run after the authority
 * changed. Progress is local to the replica that accepted it.
 */
type JellyfinWebIntent = {
  body: JellyfinCompatWebInstallRequest;
  profileContext: ProfileRequestContextSnapshot | null;
};
function jellyfinWebIntent(body: JellyfinCompatWebInstallRequest = {}): JellyfinWebIntent {
  return { body: { ...body }, profileContext: captureProfileRequestContext() };
}
function jellyfinWebAuthorityActive(intent: JellyfinWebIntent): boolean {
  return intent.profileContext !== null && isCapturedProfileAuthorityActive(intent.profileContext);
}
function useJellyfinWebCommand(
  kind: "install" | "remove",
  started: MessageKey,
  failed: MessageKey,
) {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: async (intent: JellyfinWebIntent): Promise<JellyfinCompatStatus> => {
      if (!intent.profileContext || !jellyfinWebAuthorityActive(intent))
        throw new StaleApiRequestContextError();
      const common = { profileContext: intent.profileContext, retryAuthentication: false };
      const status =
        kind === "install"
          ? await v2("POST /api/v2/admin/jellyfin-compat/web/install", {
              ...common,
              body: intent.body,
            })
          : await v2("POST /api/v2/admin/jellyfin-compat/web/remove", common);
      if (!jellyfinWebAuthorityActive(intent)) throw new StaleApiRequestContextError();
      return {
        ...status,
        operation: status.operation
          ? { ...status.operation, started_at: status.operation.started_at ?? "" }
          : undefined,
      };
    },
    onSuccess: async (_result, intent) => {
      if (!intent.profileContext || !jellyfinWebAuthorityActive(intent)) return;
      toast.success(t(started));
      await Promise.all([
        queryClient.invalidateQueries({
          queryKey: jellyfinCompatStatusKey(intent.profileContext),
          exact: true,
        }),
        queryClient.invalidateQueries({ queryKey: adminKeys.serverSettings() }),
        queryClient.invalidateQueries({ queryKey: adminKeys.serverStatus() }),
      ]);
    },
    onError: (err, intent) => {
      if (!jellyfinWebAuthorityActive(intent)) return;
      toast.error(err instanceof Error ? err.message : t(failed));
    },
  });
}

export function useInstallJellyfinCompatWeb() {
  const mutation = useJellyfinWebCommand(
    "install",
    "web.admin.settings.hooks.settings.jellyfinWeb.installStarted",
    "web.admin.settings.hooks.settings.jellyfinWeb.installFailed",
  );
  return {
    ...mutation,
    variables: mutation.variables?.body,
    mutate: (body: JellyfinCompatWebInstallRequest = {}) =>
      mutation.mutate(jellyfinWebIntent(body)),
    mutateAsync: (body: JellyfinCompatWebInstallRequest = {}) =>
      mutation.mutateAsync(jellyfinWebIntent(body)),
  };
}

export function useRemoveJellyfinCompatWeb() {
  const mutation = useJellyfinWebCommand(
    "remove",
    "web.admin.settings.hooks.settings.jellyfinWeb.removeStarted",
    "web.admin.settings.hooks.settings.jellyfinWeb.removeFailed",
  );
  return {
    ...mutation,
    mutate: () => mutation.mutate(jellyfinWebIntent()),
    mutateAsync: () => mutation.mutateAsync(jellyfinWebIntent()),
  };
}

/** Reads one stored setting. Protected/empty values stay absent. */
export function useAdminSettingValue(key: string) {
  const profileContext = captureProfileRequestContext();
  return useQuery({
    queryKey: [
      ...adminKeys.serverSettings(),
      "key",
      key,
      profileContext?.serverOrigin,
      profileContext?.authContextVersion,
      profileContext?.profileId,
    ],
    enabled: profileContext !== null,
    queryFn: async (): Promise<string | null> => {
      if (!profileContext || !isCapturedProfileAuthorityActive(profileContext))
        throw new StaleApiRequestContextError();
      try {
        const result = await v2("GET /api/v2/admin/settings/{key}", {
          path: { key },
          profileContext,
        });
        if (!isCapturedProfileAuthorityActive(profileContext))
          throw new StaleApiRequestContextError();
        return result.value;
      } catch (error) {
        if (!isCapturedProfileAuthorityActive(profileContext))
          throw new StaleApiRequestContextError();
        if (error instanceof V2ProblemError && error.status === 404) return null;
        throw error;
      }
    },
  });
}
