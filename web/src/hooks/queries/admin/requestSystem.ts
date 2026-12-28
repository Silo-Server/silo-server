import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  acceptRequestPermissionSuggestions,
  getAdminRequestSystem,
  getRequestPermissionCatalog,
  getRequestPermissionSettings,
  putRequestPermissionSettings,
  updateAdminRequestSystem,
  type AdminRequestSystem,
  type RequestPermissionCatalog,
  type RequestPermissionScope,
  type RequestPermissionSettings,
  type RequestSystemRef,
} from "@/api/adminRequestSystem";
import { captureProfileRequestContext } from "@/api/client";
import { adminAuthorityScope, type AdminAuthority } from "@/api/v2/adminAuthority";
import { isRequestEditorConflict } from "@/api/v2/adminRequests";
import { adminKeys, requestKeys } from "../keys";
import { REQUESTS_STALE_TIME } from "../useRequests";

/** The active request plugin and the alternatives available to administrators. */
export function useAdminRequestSystem(options: { enabled?: boolean } = {}) {
  return useQuery({
    queryKey: adminKeys.requestSystem(),
    queryFn: getAdminRequestSystem,
    enabled: options.enabled ?? true,
    staleTime: REQUESTS_STALE_TIME,
    retry: false,
  });
}

export function useUpdateAdminRequestSystem() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: ({
      current,
      change,
    }: {
      current: AdminRequestSystem;
      change: Parameters<typeof updateAdminRequestSystem>[1];
    }) => updateAdminRequestSystem(current, change),
    onSuccess: async (saved, { change }) => {
      if (change.import_existing) {
        // Load the imported servers before the new system's settings form opens.
        await queryClient.invalidateQueries({ queryKey: adminKeys.pluginInstallations() });
      }
      queryClient.setQueryData(adminKeys.requestSystem(), saved);
      // Every request screen reads from the system that runs now.
      void queryClient.invalidateQueries({ queryKey: requestKeys.all });
      void queryClient.invalidateQueries({ queryKey: adminKeys.requestsRoot() });
    },
    onError: (error) => {
      if (isRequestEditorConflict(error)) {
        void queryClient.invalidateQueries({ queryKey: adminKeys.requestSystem() });
      }
    },
  });
}

function systemName(system: RequestSystemRef): string {
  return `${system.plugin_id}/${system.capability_id}`;
}

function scopeName(scope: RequestPermissionScope): string {
  return scope.kind === "server" ? "server" : `${scope.kind}/${scope.id}`;
}

function catalogKey(system: RequestSystemRef | undefined, authority?: AdminAuthority) {
  return adminKeys.requestPermissions(
    system ? systemName(system) : "",
    "catalog",
    adminAuthorityScope(authority ?? captureProfileRequestContext()),
  );
}

function settingsKey(
  system: RequestSystemRef | undefined,
  scope: RequestPermissionScope | undefined,
  authority?: AdminAuthority,
) {
  return adminKeys.requestPermissions(
    system ? systemName(system) : "",
    scope ? scopeName(scope) : "",
    adminAuthorityScope(authority ?? captureProfileRequestContext()),
  );
}

/** The permissions a request system declares; not asked while `system` is undefined. */
export function useRequestPermissionCatalog(
  system: RequestSystemRef | undefined,
  authority?: AdminAuthority,
) {
  return useQuery({
    queryKey: catalogKey(system, authority),
    queryFn: () => getRequestPermissionCatalog(system!, authority),
    enabled: system !== undefined,
    staleTime: REQUESTS_STALE_TIME,
    retry: false,
  });
}

/** What one scope says about them; not asked while either is undefined. */
export function useRequestPermissionSettings(
  system: RequestSystemRef | undefined,
  scope: RequestPermissionScope | undefined,
  authority?: AdminAuthority,
) {
  return useQuery({
    queryKey: settingsKey(system, scope, authority),
    queryFn: () => getRequestPermissionSettings(system!, scope!, authority),
    enabled: system !== undefined && scope !== undefined,
    staleTime: REQUESTS_STALE_TIME,
    retry: false,
  });
}

/** Saves one scope's settings. Silent: the editor reports it with the rest of its save. */
export function useSaveRequestPermissions() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: ({
      system,
      scope,
      save,
      authority,
    }: {
      system: RequestSystemRef;
      scope: RequestPermissionScope;
      save: RequestPermissionSettings;
      authority?: AdminAuthority;
    }) => putRequestPermissionSettings(system, scope, save, authority),
    onSuccess: (saved, { system, scope, authority }) => {
      queryClient.setQueryData(settingsKey(system, scope, authority), saved);
      void queryClient.invalidateQueries({ queryKey: requestKeys.all });
    },
    onError: (_error, { system, scope, authority }) => {
      void queryClient.invalidateQueries({ queryKey: settingsKey(system, scope, authority) });
    },
  });
}

export function useAcceptRequestPermissionSuggestions() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: (catalog: RequestPermissionCatalog) => acceptRequestPermissionSuggestions(catalog),
    // Refused or not, the catalog and the server's settings are read again:
    // another administrator may have accepted them.
    onSettled: (_saved, _error, catalog) =>
      queryClient.invalidateQueries({
        queryKey: adminKeys.requestPermissionsRoot(systemName(catalog)),
      }),
  });
}
