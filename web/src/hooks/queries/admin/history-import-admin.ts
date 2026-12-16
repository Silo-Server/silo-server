import { importStartOptions } from "@/hooks/queries/history-import-start";
import { V2ProblemError } from "@/api/v2/request";
import { latestImportRun } from "@/api/v2/historyImportTypes";
import {
  type QueryClient,
  skipToken,
  useQueries,
  useMutation,
  useQuery,
  useQueryClient,
  useInfiniteQuery,
} from "@tanstack/react-query";
import {
  adminImportScope,
  importAuthority,
  isAdminImportConflict,
  listAdminImportMappings,
  createAdminImportMapping,
  updateAdminImportMapping,
  deleteAdminImportMapping,
  createAdminImportRun,
  bulkAdminImportRuns,
  getAdminImportRunsPage,
  getAdminImportRun,
  cancelAdminImportRun,
  importRunActive,
  type AdminImportRun,
} from "@/api/v2/adminHistoryImports";
import type {
  CreateHistoryImportMappingRequest,
  UpdateHistoryImportMappingRequest,
} from "@/api/types";
import { adminKeys } from "../keys";
import { toast } from "sonner";
import { t } from "@/i18n";

// --- Mappings ---

export function useAdminHistoryImportMappings(
  sourceId: number | undefined,
  hasActiveRuns?: boolean,
) {
  return useQuery({
    queryKey: [...adminKeys.historyImportMappings(sourceId), adminImportScope()],
    queryFn: () => listAdminImportMappings(sourceId!),
    retry: false,
    enabled: sourceId != null && sourceId > 0,
    staleTime: hasActiveRuns ? 5_000 : 30_000,
  });
}

export function useCreateAdminMapping() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: (body: CreateHistoryImportMappingRequest) => createAdminImportMapping(body),
    onSuccess: (_data, variables) => {
      toast.success(t("web.admin.historyImport.toast.mappingCreated"));
      queryClient.invalidateQueries({
        queryKey: adminKeys.historyImportMappings(variables.source_id),
      });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.admin.historyImport.toast.mappingCreateFailed"),
      );
    },
  });
}

export function useUpdateAdminMapping() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: ({
      id,
      body,
      etag,
    }: {
      id: number;
      body: UpdateHistoryImportMappingRequest;
      etag?: string;
    }) => updateAdminImportMapping(id, body, etag),
    onSuccess: () => {
      toast.success(t("web.admin.historyImport.toast.mappingUpdated"));
      return queryClient.invalidateQueries({ queryKey: ["admin", "historyImportMappings"] });
    },
    onError: (err) => {
      if (isAdminImportConflict(err)) {
        // Refresh the destination even if the admin cancels.
        return queryClient.invalidateQueries({ queryKey: ["admin", "historyImportMappings"] });
      }
      toast.error(
        err instanceof Error ? err.message : t("web.admin.historyImport.toast.mappingUpdateFailed"),
      );
    },
  });
}

export function useDeleteAdminMapping() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: ({ id, etag }: { id: number; etag?: string }) => deleteAdminImportMapping(id, etag),
    onSuccess: () => {
      toast.success(t("web.admin.historyImport.toast.mappingDeleted"));
      queryClient.invalidateQueries({ queryKey: ["admin", "historyImportMappings"] });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.admin.historyImport.toast.mappingDeleteFailed"),
      );
    },
  });
}

// --- Runs ---

/** A mapping or source to import, with an optional lookback window in hours. */
export type AdminRunStart = { id: number; lookbackHours?: number; mappingEtags?: string[] };

function recordRunResponse(client: QueryClient, scope: string, run: AdminImportRun) {
  client.setQueryData<AdminImportRun>(
    [...adminKeys.historyImportAdminRun(run.id), scope],
    (current) => latestImportRun(current, { ...current, ...run }),
  );
}

export function useCreateAdminRunForMapping() {
  const queryClient = useQueryClient();
  const scope = adminImportScope();
  return useMutation({
    ...importStartOptions(scope),
    retry: false,
    mutationFn: ({ id, lookbackHours, mappingEtags }: AdminRunStart) =>
      createAdminImportRun(id, lookbackHours, mappingEtags),
    onSuccess: (response, _, start) => {
      const run = start.reconcile(response);
      recordRunResponse(queryClient, scope, run);
      toast.success(t("web.admin.historyImport.toast.importQueued"));
      queryClient.invalidateQueries({ queryKey: ["admin", "historyImportAdminRuns"] });
      queryClient.invalidateQueries({ queryKey: ["admin", "historyImportMappings"] });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.admin.historyImport.toast.importStartFailed"),
      );
      if (err instanceof V2ProblemError && err.status === 409) {
        return queryClient.invalidateQueries({ queryKey: ["admin", "historyImportMappings"] });
      }
    },
  });
}

export function useAdminBulkRun() {
  const queryClient = useQueryClient();
  const scope = adminImportScope();
  return useMutation({
    ...importStartOptions(scope),
    retry: false,
    mutationFn: ({ id, lookbackHours, mappingEtags }: AdminRunStart) =>
      bulkAdminImportRuns(id, lookbackHours, mappingEtags),
    onSuccess: (data, _, start) => {
      for (const outcome of data.outcomes)
        if (outcome.run) recordRunResponse(queryClient, scope, start.reconcile(outcome.run));
      toast.success(
        t("web.admin.historyImport.toast.bulkQueued", {
          accepted: data.accepted,
          active: data.active,
          failed: data.failed,
        }),
      );
      queryClient.invalidateQueries({ queryKey: ["admin", "historyImportAdminRuns"] });
      queryClient.invalidateQueries({ queryKey: ["admin", "historyImportMappings"] });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.admin.historyImport.toast.bulkStartFailed"),
      );
    },
  });
}

/**
 * How often an admin runs list polls: while a run it shows is active, at the
 * shortest Retry-After those runs gave; not after an error or with none
 * active. Realtime refreshes leave a list that is polling to its poll.
 */
export function adminImportRunsPollInterval(state: {
  status: string;
  data?: { pages?: { items: AdminImportRun[] }[] };
}): number | false {
  if (state.status === "error") return false;
  const active = (state.data?.pages?.flatMap((page) => page.items) ?? []).filter(importRunActive);
  return active.length ? Math.min(...active.map((run) => run.retryAfterMs ?? 5000)) : false;
}

export function useAdminHistoryImportRuns(sourceId?: number, enabled = true) {
  const queryClient = useQueryClient();
  const scope = adminImportScope();
  const query = useInfiniteQuery({
    enabled,
    queryKey: [
      ...adminKeys.historyImportAdminRuns(sourceId == null ? {} : { source_id: sourceId }),
      scope,
    ],
    initialPageParam: undefined as string | undefined,
    queryFn: async ({ pageParam }) => {
      const profileContext = importAuthority();
      if (adminImportScope() !== scope)
        throw new Error(t("web.admin.historyImport.toast.profileChanged"));
      const page = await getAdminImportRunsPage(sourceId, pageParam, profileContext);
      const items = await Promise.all(
        page.items.map(async (run) => {
          if (!importRunActive(run)) return run;
          const key = [...adminKeys.historyImportAdminRun(run.id), scope];
          // Register the list row before its first GET so events can update it
          // even while this monitor or a sibling is still loading.
          const previous =
            queryClient.getQueryData<AdminImportRun>(key) ??
            queryClient.setQueryData<AdminImportRun>(key, run);
          const response = await getAdminImportRun(run.id, previous?.location, profileContext);
          return (
            queryClient.setQueryData<AdminImportRun>(key, (current) => ({
              ...latestImportRun(current, response, previous),
              location: response.location,
              retryAfterMs: response.retryAfterMs,
            })) ?? response
          );
        }),
      );
      return { ...page, items };
    },
    getNextPageParam: (last, _pages, _lastParam, params) =>
      last.nextCursor && !params.includes(last.nextCursor) ? last.nextCursor : undefined,
    retry: false,
    staleTime: 5000,
    refetchInterval: (query) => adminImportRunsPollInterval(query.state),
  });
  // Events update only the monitors. Writing to the infinite query would
  // restart its poll timer and race with retained pages during pagination.
  const rows = query.data?.pages.flatMap((page) => page.items);
  const ids = [...new Set(rows?.filter(importRunActive).map((run) => run.id))];
  const monitors = useQueries({
    queries: ids.map((id) => ({
      queryKey: [...adminKeys.historyImportAdminRun(id), scope],
      queryFn: skipToken,
    })),
  });
  const live = new Map(ids.map((id, i) => [id, monitors[i]?.data as AdminImportRun | undefined]));
  return {
    data: rows?.map((row) => (row.terminal ? row : (live.get(row.id) ?? row))),
    error: query.error,
    hasNextPage: query.hasNextPage,
    fetchNextPage: query.fetchNextPage,
    isFetchingNextPage: query.isFetchingNextPage,
  };
}

export function useCancelAdminRun() {
  const queryClient = useQueryClient();
  const scope = adminImportScope();
  return useMutation({
    retry: false,
    mutationFn: cancelAdminImportRun,
    onSuccess: (run) => {
      recordRunResponse(queryClient, scope, run);
      toast.success(
        importRunActive(run)
          ? t("web.admin.historyImport.toast.cancelRequested")
          : t("web.admin.historyImport.toast.runCanceled"),
      );
      queryClient.invalidateQueries({ queryKey: ["admin", "historyImportAdminRuns"] });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.admin.historyImport.toast.cancelFailed"),
      );
    },
  });
}
