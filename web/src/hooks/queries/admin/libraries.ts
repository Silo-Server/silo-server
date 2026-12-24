export { useScanLibrary, useCancelLibraryScans } from "./scanControls";
import { adminTaskJobFromV2 } from "@/api/v2/adminTasks";
import { useAdminTaskJobs } from "@/hooks/queries/admin/taskJobs";
import { useInfiniteQuery, useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { sameProviderChain } from "@/lib/providerChains";
import type {
  AdminJob,
  BookFormat,
  CatalogSeedExportRequest,
  CatalogSeedImportRequest,
  CreateLibraryRequest,
  DeleteLibraryRootOverrideRequest,
  Library,
  LibraryMetadataMatchFailureDetail,
  LibraryMetadataMatchQueueStatus,
  LibraryMountCheckResponse,
  LibraryRoot,
  StaleMediaID,
  LibraryProviderChainResponse,
  SetLibraryChainRequest,
  UnmatchedLibraryItem,
  UpsertLibraryRootOverrideRequest,
  FilesystemBrowseResponse,
} from "@/api/types";
import {
  adminJobFromV2,
  isLibraryTypeRefusal,
  librariesFromV2,
  libraryCreateToV2,
  libraryFromV2,
  libraryRealtimeMonitoringFromV2,
  libraryRootFromV2,
  metadataMatchQueueStatusFromV2,
  mountCheckFromV2,
  providerChainFromV2,
  providerChainToV2,
  skippedRootFromV2,
  staleMediaIDFromV2,
  unmatchedItemFromV2,
} from "@/api/v2/libraries";
import {
  v2,
  problemFieldDetail,
  V2ProblemError,
  type V2Body,
  type V2Result,
} from "@/api/v2/request";
import { rereadSeasonStates } from "@/components/realtimeCatalogInvalidation";
import { adminKeys, libraryKeys } from "../keys";
import { toast } from "sonner";
import { t } from "@/i18n";
import type { LibraryReorderEntry } from "@/pages/adminLibraryOrder";
import { usePageActivity } from "@/hooks/usePageActivity";

const ADMIN_STALE_TIME = 30_000;

function catalogImportBody(
  body: CatalogSeedImportRequest,
): V2Body<"POST /api/v2/admin/catalog/import"> {
  return {
    ...(body.source === "local_path"
      ? { local_path: body.local_path }
      : body.source === "export_job"
        ? { export_job_id: body.export_job_id }
        : body.source === "bucket_artifact"
          ? { artifact_key: body.artifact_key }
          : { remote_url: body.remote_url }),
    conflict_mode: body.conflict_mode,
    path_rewrites: body.path_rewrites,
  };
}
async function createCatalogExportJob(body?: CatalogSeedExportRequest): Promise<AdminJob> {
  return adminTaskJobFromV2(
    await v2("POST /api/v2/admin/catalog/export-jobs", {
      body: { library_ids: body?.library_ids?.map(String) },
      retryAuthentication: false,
    }),
  );
}
async function createCatalogImportJob(body: CatalogSeedImportRequest): Promise<AdminJob> {
  return adminTaskJobFromV2(
    await v2("POST /api/v2/admin/catalog/import-jobs", {
      body: catalogImportBody(body),
      retryAuthentication: false,
    }),
  );
}
async function importCatalogSeed(body: CatalogSeedImportRequest) {
  return v2("POST /api/v2/admin/catalog/import", {
    body: catalogImportBody(body),
    retryAuthentication: false,
  });
}
async function publishCatalogExportJob(id: string) {
  return v2("POST /api/v2/admin/catalog/export-jobs/{id}/publish", {
    path: { id },
    retryAuthentication: false,
  });
}

export function fetchAdminLibraries(signal?: AbortSignal): Promise<Library[]> {
  return v2("GET /api/v2/libraries", { signal }).then(librariesFromV2);
}

export function useAdminLibraries({ enabled = true }: { enabled?: boolean } = {}) {
  return useQuery({
    queryKey: adminKeys.libraries(),
    queryFn: ({ signal }) => fetchAdminLibraries(signal),
    staleTime: ADMIN_STALE_TIME,
    enabled,
  });
}

/**
 * Per-library real-time monitoring status. Only the admin library screens
 * read it. A node refreshes its report every minute and writes a state change
 * immediately, so the query polls while the page is active. Library create,
 * update, and delete invalidate it through the shared admin libraries prefix.
 */
export function useLibraryRealtimeMonitoring() {
  const pageActivity = usePageActivity();

  return useQuery({
    queryKey: adminKeys.libraryRealtimeMonitoring(),
    queryFn: ({ signal }) =>
      v2("GET /api/v2/libraries/realtime-monitoring", { signal }).then(
        libraryRealtimeMonitoringFromV2,
      ),
    staleTime: 0,
    refetchInterval: pageActivity.canApplyRealtimeUpdates ? 30_000 : false,
  });
}

/**
 * Library feature detection: `realtime_monitoring` says the server offers the
 * status above, `trickplay` that it makes seek previews.
 */
export function useLibraryCapabilities(enabled = true) {
  return useQuery({
    queryKey: adminKeys.libraryCapabilities(),
    queryFn: ({ signal }) => v2("GET /api/v2/libraries/capabilities", { signal }),
    staleTime: Infinity,
    retry: false,
    enabled,
  });
}

export function useReorderLibraries() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (entries: LibraryReorderEntry[]) =>
      v2("POST /api/v2/libraries/reorder", {
        body: { entries: entries.map((entry) => ({ ...entry, id: String(entry.id) })) },
      }),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: adminKeys.libraries() });
      queryClient.invalidateQueries({ queryKey: libraryKeys.all });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.admin.libraries.toast.reorderFailed"),
      );
    },
  });
}

export function useSkippedLibraryRoots({
  enabled = true,
  search = "",
}: { enabled?: boolean; search?: string } = {}) {
  const query = search.trim();
  return useInfiniteQuery({
    queryKey: [...adminKeys.librarySkippedRoots(), query],
    queryFn: async ({ pageParam, signal }) => {
      const page = await v2("GET /api/v2/libraries/skipped-roots", {
        query: {
          limit: 50,
          ...(query ? { q: query } : {}),
          ...(pageParam ? { cursor: pageParam } : {}),
        },
        signal,
      });
      return {
        roots: page.items.map(skippedRootFromV2),
        nextCursor: page.page?.has_more ? page.page.next_cursor : undefined,
        total: page.total,
      };
    },
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (page) => page.nextCursor,
    enabled,
    staleTime: ADMIN_STALE_TIME,
  });
}

/** Page size of the library roots listing. */
const LIBRARY_ROOTS_PAGE_LIMIT = 50;

export interface LibraryRootsPage {
  roots: LibraryRoot[];
  /** Cursor of the next page, or undefined on the last page. */
  nextCursor: string | undefined;
  /** Roots matching the filter across every page, for the section header. */
  total: number;
}

/**
 * Fetches one page of a library's observed roots. Every page makes the server
 * reload the library's overrides and item-group claims, so callers page on
 * demand rather than walking the whole listing up front. The search is
 * server-side over root path, title and sample file path across every page.
 */
export async function fetchLibraryRootsPage(
  libraryId: number,
  state?: string,
  search?: string,
  cursor?: string,
  signal?: AbortSignal,
): Promise<LibraryRootsPage> {
  const page = await v2("GET /api/v2/libraries/roots", {
    query: {
      library_id: String(libraryId),
      limit: LIBRARY_ROOTS_PAGE_LIMIT,
      ...(state ? { state } : {}),
      ...(search ? { q: search } : {}),
      ...(cursor === undefined ? {} : { cursor }),
    },
    signal,
  });
  return {
    roots: page.items.map(libraryRootFromV2),
    nextCursor: page.page?.has_more && page.page.next_cursor ? page.page.next_cursor : undefined,
    total: page.total,
  };
}

/**
 * Pages a library's observed roots by cursor. The first page loads only while
 * `enabled` holds (the diagnostics section that shows the rows is collapsed
 * by default); further pages load through `fetchNextPage`. A change of
 * `search` is a new query key, so paging restarts from the first page.
 */
export function useLibraryRoots(
  libraryId?: number,
  state?: string,
  { enabled = true, search = "" }: { enabled?: boolean; search?: string } = {},
) {
  const trimmed = search.trim();
  return useInfiniteQuery({
    queryKey: adminKeys.libraryRoots(libraryId, state, trimmed),
    queryFn: ({ pageParam, signal }) =>
      fetchLibraryRootsPage(libraryId ?? 0, state, trimmed, pageParam, signal),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (lastPage) => lastPage.nextCursor,
    enabled: enabled && !!libraryId,
    staleTime: ADMIN_STALE_TIME,
  });
}

/** Flattens the loaded pages of useLibraryRoots into one list. */
export function flattenLibraryRoots(
  data: { pages: LibraryRootsPage[] } | undefined,
): LibraryRoot[] {
  return data?.pages.flatMap((page) => page.roots) ?? [];
}

export function useUpsertLibraryRootOverride() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ library_id, ...override }: UpsertLibraryRootOverrideRequest) =>
      v2("PUT /api/v2/libraries/roots/override", {
        body: { ...override, library_id: String(library_id) },
      }),
    onSuccess: (_data, variables) => {
      queryClient.invalidateQueries({
        queryKey: ["admin", "libraries", "roots", variables.library_id],
      });
      toast.success(t("web.admin.libraries.toast.rootOverrideSaved"));
    },
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.admin.libraries.toast.rootOverrideSaveFailed"),
      );
    },
  });
}

export function useDeleteLibraryRootOverride() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (body: DeleteLibraryRootOverrideRequest) =>
      v2("DELETE /api/v2/libraries/roots/override", {
        query: { library_id: String(body.library_id), root_path: body.root_path },
      }),
    onSuccess: (_data, variables) => {
      queryClient.invalidateQueries({
        queryKey: ["admin", "libraries", "roots", variables.library_id],
      });
      toast.success(t("web.admin.libraries.toast.rootOverrideRemoved"));
    },
    onError: (err) => {
      toast.error(
        err instanceof Error
          ? err.message
          : t("web.admin.libraries.toast.rootOverrideRemoveFailed"),
      );
    },
  });
}

export const STALE_MEDIA_IDS_PAGE_LIMIT = 50;

export interface StaleMediaIDsPage {
  staleIDs: StaleMediaID[];
  /** Cursor of the next page, or undefined on the last page. */
  nextCursor: string | undefined;
  /** Stale IDs matching the filter across every page, for the section header. */
  total: number;
}

/**
 * Fetches one page of the stale provider identifiers. The listing is cursor
 * paginated; `cursor` is `page.next_cursor` of the previous page.
 */
export async function fetchStaleMediaIDsPage(
  cursor?: string,
  signal?: AbortSignal,
  search = "",
): Promise<StaleMediaIDsPage> {
  const page = await v2("GET /api/v2/libraries/stale-ids", {
    query: {
      limit: STALE_MEDIA_IDS_PAGE_LIMIT,
      ...(search ? { q: search } : {}),
      ...(cursor === undefined ? {} : { cursor }),
    },
    signal,
  });
  return {
    staleIDs: page.items.map(staleMediaIDFromV2),
    nextCursor: page.page?.has_more && page.page.next_cursor ? page.page.next_cursor : undefined,
    total: page.total,
  };
}

/**
 * Pages the stale provider identifiers by cursor. The first page loads only
 * while `enabled` holds (the diagnostics section that shows the rows is
 * collapsed by default); further pages load through `fetchNextPage`.
 */
export function useStaleMediaIDs({
  enabled = true,
  search = "",
}: { enabled?: boolean; search?: string } = {}) {
  const query = search.trim();
  return useInfiniteQuery({
    queryKey: [...adminKeys.staleMediaIDs(), query],
    queryFn: ({ pageParam, signal }) => fetchStaleMediaIDsPage(pageParam, signal, query),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (lastPage) => lastPage.nextCursor,
    enabled,
    staleTime: ADMIN_STALE_TIME,
  });
}

/** Flattens the loaded pages of useStaleMediaIDs into one list. */
export function flattenStaleMediaIDs(
  data: { pages: StaleMediaIDsPage[] } | undefined,
): StaleMediaID[] {
  return data?.pages.flatMap((page) => page.staleIDs) ?? [];
}

export function useCreateLibrary() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (body: CreateLibraryRequest): Promise<Library> =>
      v2("POST /api/v2/libraries", { body: libraryCreateToV2(body) }).then(libraryFromV2),
    onSuccess: (_created, body) => {
      toast.success(t("web.admin.libraries.toast.libraryCreated"));
      queryClient.invalidateQueries({ queryKey: adminKeys.libraries() });
      if (body.trickplay_enabled !== undefined || body.trickplay_generate !== undefined) {
        queryClient.invalidateQueries({ queryKey: adminKeys.trickplayLibraries() });
      }
    },
    onError: (err) => {
      toast.error(err instanceof Error ? err.message : t("web.admin.libraries.toast.saveFailed"));
    },
  });
}

const sameList = (a: readonly string[], b: readonly string[]) =>
  a.length === b.length && a.every((value, index) => value === b[index]);

/** The admin's changes to a folder list, made to the list as it is now. */
function rebasePaths(before: readonly string[], after: readonly string[], now: readonly string[]) {
  const added = after.filter((path) => !before.includes(path) && !now.includes(path));
  return [...now.filter((path) => !before.includes(path) || after.includes(path)), ...added];
}

export function useUpdateLibrary() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async ({
      id,
      body,
      pathsBefore,
    }: {
      id: number;
      body: V2Body<"PATCH /api/v2/libraries/{id}">;
      /** The folders that `body.paths` was made from. */
      pathsBefore?: readonly string[];
    }): Promise<Library> => {
      let paths = body.paths;
      if (paths && pathsBefore) {
        // The server replaces the whole list and has no If-Match for it. Folders that came since,
        // such as those of a library that was combined into this one, have to stay.
        const now = (await fetchAdminLibraries()).find((library) => library.id === id)?.paths;
        if (now && !sameList(now, pathsBefore)) paths = rebasePaths(pathsBefore, paths, now);
      }
      return v2("PATCH /api/v2/libraries/{id}", {
        path: { id: String(id) },
        body: paths ? { ...body, paths } : body,
      }).then(libraryFromV2);
    },
    onSuccess: (_updated, { body }) => {
      toast.success(t("web.admin.libraries.toast.libraryUpdated"));
      queryClient.invalidateQueries({ queryKey: adminKeys.libraries() });
      if (
        body.trickplay_enabled !== undefined ||
        body.trickplay_generate !== undefined ||
        body.enabled !== undefined
      ) {
        queryClient.invalidateQueries({ queryKey: adminKeys.trickplayLibraries() });
      }
    },
    onError: (err) => {
      // The library form shows this one beside the type.
      if (isLibraryTypeRefusal(err)) return;
      toast.error(err instanceof Error ? err.message : t("web.admin.libraries.toast.saveFailed"));
    },
  });
}

export function useDeleteLibrary() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (id: number): Promise<AdminJob> =>
      v2("DELETE /api/v2/libraries/{id}", { path: { id: String(id) } }).then(adminJobFromV2),
    onSuccess: () => {
      toast.success(t("web.admin.libraries.toast.deletionStarted"));
      queryClient.invalidateQueries({ queryKey: adminKeys.libraries() });
      queryClient.invalidateQueries({ queryKey: adminKeys.jobs("delete_library") });
    },
    onError: (err) => {
      toast.error(err instanceof Error ? err.message : t("web.admin.libraries.toast.deleteFailed"));
    },
  });
}

/** What combining two books libraries would change. Read anew each time it is shown. */
export function useLibraryCombinePreview(pair: { targetId: number; sourceId: number } | null) {
  return useQuery({
    queryKey: adminKeys.libraryCombinePreview(pair?.targetId ?? 0, pair?.sourceId ?? 0),
    queryFn: ({ signal }) =>
      v2("GET /api/v2/libraries/{id}/combine", {
        path: { id: String(pair!.targetId) },
        query: { source_library_id: String(pair!.sourceId) },
        signal,
      }),
    enabled: pair !== null,
    staleTime: 0,
    gcTime: 0,
    // Fails at once, also while offline: the dialog says so and offers to try again.
    networkMode: "always",
    retry: false,
    // The admin is reading it. Starting with an outdated one is refused.
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  });
}

/** Starts combining, or goes on after an interruption. The dialog shows why it was refused. */
export function useCombineLibraries() {
  const queryClient = useQueryClient();
  return useMutation({
    // Sent even offline, so it fails at once. It can't be undone, so it must not wait for a
    // connection and start when nobody expects it.
    networkMode: "always",
    retry: false,
    mutationFn: ({
      targetId,
      sourceId,
      revision,
    }: {
      targetId: number;
      sourceId: number;
      revision: string;
    }) =>
      v2("POST /api/v2/libraries/{id}/combine", {
        path: { id: String(targetId) },
        body: { source_library_id: String(sourceId), revision },
        retryAuthentication: false,
      }).then(adminJobFromV2),
    onSuccess: () => {
      toast.success(t("web.admin.libraries.toast.combineStarted"));
    },
    // Also after an error: when the answer got lost, combining may have started.
    onSettled: () => {
      queryClient.invalidateQueries({ queryKey: adminKeys.libraries() });
      queryClient.invalidateQueries({ queryKey: adminKeys.jobs("combine_libraries") });
    },
  });
}

/** The jobs that combined libraries, newest first; read again every few seconds while `running`. */
export function useLibraryCombineJobs(running: boolean) {
  return useAdminTaskJobs("combine_libraries", 20, running ? "always" : false);
}

export function useCheckLibraryMount() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (id: number): Promise<LibraryMountCheckResponse> =>
      v2("POST /api/v2/libraries/{id}/check-mount", { path: { id: String(id) } }).then(
        mountCheckFromV2,
      ),
    onSuccess: (data) => {
      toast.success(
        data.healthy
          ? t("web.admin.libraries.toast.mountCheckPassed")
          : t("web.admin.libraries.toast.mountCheckUnreachable"),
      );
      queryClient.invalidateQueries({ queryKey: adminKeys.libraries() });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.admin.libraries.toast.mountCheckFailed"),
      );
    },
  });
}

export function useScanAllLibraries() {
  return useMutation({
    retry: false,
    mutationFn: () =>
      v2("POST /api/v2/admin/tasks/{key}/run", {
        path: { key: "scan_libraries" },
        retryAuthentication: false,
      }),
    onSuccess: () => {
      toast.success(t("web.admin.libraries.toast.scanAllStarted"));
    },
    onError: (err) => {
      toast.error(err instanceof Error ? err.message : t("web.admin.libraries.toast.scanFailed"));
    },
  });
}

export function useLibraryMetadataMatchQueues() {
  const pageActivity = usePageActivity();

  return useQuery({
    queryKey: adminKeys.libraryMatchQueueStatuses(),
    queryFn: ({ signal }): Promise<LibraryMetadataMatchQueueStatus[]> =>
      v2("GET /api/v2/libraries/metadata-match-queue", { signal }).then((page) =>
        page.items.map(metadataMatchQueueStatusFromV2),
      ),
    staleTime: 0,
    refetchInterval: pageActivity.canApplyRealtimeUpdates ? 10_000 : false,
  });
}

const METADATA_MATCH_QUEUE_PAGE_SIZE = 10;

type MetadataMatchQueueDetailV2 = V2Result<"GET /api/v2/libraries/{id}/metadata-match-queue">;

/**
 * One page of a library's matcher backlog as the admin screen renders it.
 * The v2 listing is cursor paginated; the page carries the cursor of the
 * next page so an infinite query can retain the chain across refetches.
 */
export interface LibraryMetadataMatchQueuePage extends Omit<
  MetadataMatchQueueDetailV2,
  "library_id" | "page" | "movies" | "series" | "raw_files"
> {
  library_id: number;
  limit: number;
  /** The failure detail with the fields the screen reads narrowed. */
  movies: Array<
    Omit<MetadataMatchQueueDetailV2["movies"][number], "failure_detail" | "library_id"> & {
      library_id: number;
      failure_detail?: LibraryMetadataMatchFailureDetail;
    }
  >;
  series: Array<
    Omit<MetadataMatchQueueDetailV2["series"][number], "failure_detail" | "library_id"> & {
      library_id: number;
      failure_detail?: LibraryMetadataMatchFailureDetail;
    }
  >;
  raw_files: Array<
    Omit<MetadataMatchQueueDetailV2["raw_files"][number], "library_id"> & { library_id: number }
  >;
  has_more: boolean;
  /** Cursor of the next page, or undefined on the last page. */
  nextCursor: string | undefined;
}

function failureDetailFromV2(detail: unknown): LibraryMetadataMatchFailureDetail | undefined {
  if (typeof detail !== "object" || detail === null || Array.isArray(detail)) return undefined;
  return detail as LibraryMetadataMatchFailureDetail;
}

export function metadataMatchQueuePageFromV2(
  detail: MetadataMatchQueueDetailV2,
): LibraryMetadataMatchQueuePage {
  const { page, ...rest } = detail;
  return {
    ...rest,
    library_id: Number(detail.library_id),
    limit: METADATA_MATCH_QUEUE_PAGE_SIZE,
    movies: detail.movies.map((entry) => ({
      ...entry,
      library_id: Number(entry.library_id),
      failure_detail: failureDetailFromV2(entry.failure_detail),
    })),
    series: detail.series.map((entry) => ({
      ...entry,
      library_id: Number(entry.library_id),
      failure_detail: failureDetailFromV2(entry.failure_detail),
    })),
    raw_files: detail.raw_files.map((entry) => ({
      ...entry,
      library_id: Number(entry.library_id),
    })),
    has_more: page.has_more,
    nextCursor: page.has_more && page.next_cursor ? page.next_cursor : undefined,
  };
}

/** Fetches one page of a library's matcher backlog; `cursor` is the previous page's `nextCursor`. */
export async function fetchLibraryMetadataMatchQueuePage(
  libraryId: number,
  cursor?: string,
  signal?: AbortSignal,
): Promise<LibraryMetadataMatchQueuePage> {
  const detail = await v2("GET /api/v2/libraries/{id}/metadata-match-queue", {
    path: { id: String(libraryId) },
    query: {
      limit: METADATA_MATCH_QUEUE_PAGE_SIZE,
      ...(cursor === undefined ? {} : { cursor }),
    },
    signal,
  });
  return metadataMatchQueuePageFromV2(detail);
}

/**
 * Pages a library's matcher backlog by cursor. The loaded pages keep their
 * cursors, so the periodic refetch refreshes each page in place instead of
 * walking the chain from the first page again.
 */
export function useLibraryMetadataMatchQueueDetail(libraryId: number | null) {
  const pageActivity = usePageActivity();

  return useInfiniteQuery({
    queryKey: adminKeys.libraryMatchQueueDetail(libraryId ?? 0),
    queryFn: ({ pageParam, signal }) =>
      fetchLibraryMetadataMatchQueuePage(libraryId ?? 0, pageParam, signal),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (lastPage) => lastPage.nextCursor,
    enabled: libraryId !== null,
    staleTime: 0,
    refetchInterval: pageActivity.canApplyRealtimeUpdates ? 10_000 : false,
  });
}

export function useRetryLibraryMetadataMatchQueue() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (id: number) =>
      v2("POST /api/v2/libraries/{id}/metadata-match-queue/retry", {
        path: { id: String(id) },
      }),
    onSuccess: (_data, id) => {
      toast.success(t("web.admin.libraries.toast.matcherBacklogQueued"));
      queryClient.invalidateQueries({ queryKey: adminKeys.libraryMatchQueueStatuses() });
      queryClient.invalidateQueries({ queryKey: adminKeys.libraryMatchQueueDetail(id) });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.admin.libraries.toast.matcherBacklogFailed"),
      );
    },
  });
}

/**
 * A library's saved provider chain. With `bookFormats` it has a level for each of them, even for
 * one the library doesn't hold: the chain it keeps while the format is off, or the default one.
 */
export function useLibraryProviders(libraryId: number | null, bookFormats?: readonly BookFormat[]) {
  return useQuery({
    queryKey: [...adminKeys.libraryProviders(libraryId ?? 0), bookFormats ?? null],
    queryFn: ({ signal }): Promise<LibraryProviderChainResponse> =>
      v2("GET /api/v2/libraries/{id}/providers", {
        path: { id: String(libraryId) },
        ...(bookFormats ? { query: { book_formats: [...bookFormats] } } : {}),
        signal,
      }).then((d) => providerChainFromV2(d.levels)),
    enabled: libraryId !== null,
    staleTime: ADMIN_STALE_TIME,
  });
}

// useLibraryProviderDefaults fetches the provider chain the server would seed
// for a new library of the given type — the single source of truth the create
// form renders instead of re-deriving defaults from plugin manifests.
export function useLibraryProviderDefaults(libraryType: string) {
  return useQuery({
    queryKey: adminKeys.libraryProviderDefaults(libraryType),
    queryFn: ({ signal }): Promise<LibraryProviderChainResponse> =>
      v2("GET /api/v2/libraries/provider-defaults", {
        query: { library_type: libraryType },
        signal,
      }).then((d) => providerChainFromV2(d.levels)),
    enabled: libraryType !== "",
    staleTime: ADMIN_STALE_TIME,
  });
}

/**
 * Saves the provider chains of the levels in `body`. The server replaces the chains of all levels
 * at once, so the others are sent as they are now. Answers whether anything differed.
 */
export function useSetLibraryProviders() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async ({ id, body }: { id: number; body: SetLibraryChainRequest }) => {
      const path = { id: String(id) };
      const now = providerChainFromV2(
        (await v2("GET /api/v2/libraries/{id}/providers", { path })).levels,
      ).levels;
      const changed = Object.entries(body.levels).some(
        ([level, chain]) => !sameProviderChain(chain, now[level] ?? []),
      );
      if (changed) {
        await v2("PUT /api/v2/libraries/{id}/providers", {
          path,
          body: providerChainToV2({ ...now, ...body.levels }),
        });
      }
      return changed;
    },
    onSuccess: (changed, variables) => {
      if (changed) toast.success(t("web.admin.libraries.toast.providerChainUpdated"));
      queryClient.invalidateQueries({
        queryKey: adminKeys.libraryProviders(variables.id),
      });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.admin.libraries.toast.providerChainFailed"),
      );
    },
  });
}

export function useUploadLibraryPoster() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async ({ id, file }: { id: number; file: File }): Promise<Library> => {
      const library = await v2("PUT /api/v2/libraries/{id}/poster", {
        path: { id: String(id) },
        form: { poster: file },
      });
      return libraryFromV2(library);
    },
    onSuccess: () => {
      toast.success(t("web.admin.libraries.toast.posterUpdated"));
      queryClient.invalidateQueries({ queryKey: adminKeys.libraries() });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.admin.libraries.toast.posterUploadFailed"),
      );
    },
  });
}

export function useDeleteLibraryPoster() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (id: number) =>
      v2("DELETE /api/v2/libraries/{id}/poster", { path: { id: String(id) } }),
    onSuccess: () => {
      toast.success(t("web.admin.libraries.toast.posterRemoved"));
      queryClient.invalidateQueries({ queryKey: adminKeys.libraries() });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.admin.libraries.toast.posterRemoveFailed"),
      );
    },
  });
}

// quick refreshes only stale items; full refreshes every item in the library.
export type LibraryRefreshMode = "quick" | "full";

export interface RefreshLibraryMetadataVariables {
  id: number;
  mode: LibraryRefreshMode;
}

export function useRefreshLibraryMetadata() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ id, mode }: RefreshLibraryMetadataVariables): Promise<AdminJob> =>
      v2("POST /api/v2/libraries/{id}/refresh-metadata", {
        path: { id: String(id) },
        body: { mode },
      }).then(adminJobFromV2),
    onSuccess: (_job, { mode }) => {
      toast.success(
        mode === "full"
          ? t("web.admin.libraries.toast.fullRefreshQueued")
          : t("web.admin.libraries.toast.refreshQueued"),
      );
      queryClient.invalidateQueries({ queryKey: adminKeys.jobs("library_refresh") });
      queryClient.invalidateQueries({ queryKey: adminKeys.jobs("__all") });
    },
    onError: (err) => {
      // A 409 means a refresh for this library is already queued or running;
      // refetch the job lists so the active job shows up.
      if (err instanceof V2ProblemError && err.status === 409) {
        toast.error(err.message);
        queryClient.invalidateQueries({ queryKey: adminKeys.jobs("library_refresh") });
        queryClient.invalidateQueries({ queryKey: adminKeys.jobs("__all") });
        return;
      }
      toast.error(
        err instanceof Error ? err.message : t("web.admin.libraries.toast.refreshFailed"),
      );
    },
  });
}

export function useCancelAdminJob() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (id: string): Promise<AdminJob> =>
      v2("POST /api/v2/library-jobs/{job_id}/cancel", { path: { job_id: id } }).then(
        adminJobFromV2,
      ),
    onSuccess: () => {
      toast.success(t("web.admin.libraries.toast.cancellationRequested"));
      queryClient.invalidateQueries({ queryKey: adminKeys.jobs("library_refresh") });
      queryClient.invalidateQueries({ queryKey: adminKeys.jobs("__all") });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.admin.libraries.toast.cancelJobFailed"),
      );
    },
  });
}

const UNMATCHED_PAGE_SIZE = 10;

export interface UnmatchedLibraryItemsPage {
  items: UnmatchedLibraryItem[];
  total: number;
  /** Cursor of the next page, or undefined on the last page. */
  nextCursor: string | undefined;
}

/**
 * Fetches one page of the unmatched-item listing; `cursor` is the previous
 * page's `nextCursor`. The search is server-side and spans the whole table.
 * With `ignored` set it pages the items an admin ignored instead.
 */
export async function fetchUnmatchedLibraryItemsPage(
  search: string,
  cursor?: string,
  signal?: AbortSignal,
  ignored = false,
): Promise<UnmatchedLibraryItemsPage> {
  const result = await v2("GET /api/v2/libraries/unmatched-items", {
    query: {
      limit: UNMATCHED_PAGE_SIZE,
      ...(search ? { q: search } : {}),
      ...(ignored ? { ignored: true } : {}),
      ...(cursor === undefined ? {} : { cursor }),
    },
    signal,
  });
  return {
    items: result.items.map(unmatchedItemFromV2),
    total: result.total,
    nextCursor:
      result.page?.has_more && result.page.next_cursor ? result.page.next_cursor : undefined,
  };
}

/**
 * Pages the unmatched-item listing by cursor, or with `ignored` the items an
 * admin ignored. The loaded pages keep their cursors, so opening page N costs
 * one request and a refetch refreshes the loaded pages in place instead of
 * walking the chain from the first page.
 */
export function useUnmatchedLibraryItems(search = "", ignored = false) {
  const trimmed = search.trim();
  return useInfiniteQuery({
    queryKey: adminKeys.unmatchedItems(trimmed, ignored),
    queryFn: ({ pageParam, signal }) =>
      fetchUnmatchedLibraryItemsPage(trimmed, pageParam, signal, ignored),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (lastPage) => lastPage.nextCursor,
    staleTime: ADMIN_STALE_TIME,
  });
}

export { UNMATCHED_PAGE_SIZE };

export interface UnmatchedItemIgnoreVariables {
  contentId: string;
  title: string;
  /** True ignores the item; false restores it to the unmatched list. */
  ignored: boolean;
}

function setUnmatchedItemIgnored({ contentId, ignored }: UnmatchedItemIgnoreVariables) {
  const path = { content_id: contentId };
  return ignored
    ? v2("PUT /api/v2/libraries/unmatched-items/{content_id}/ignore", { path })
    : v2("DELETE /api/v2/libraries/unmatched-items/{content_id}/ignore", { path });
}

/**
 * Marks an unmatched item as intentionally unmatched, so it leaves the list
 * and automatic matching leaves it alone, or restores an ignored one. The
 * success toast offers Undo, which flips the item back.
 */
export function useSetUnmatchedItemIgnored() {
  const queryClient = useQueryClient();
  const refresh = () => queryClient.invalidateQueries({ queryKey: adminKeys.unmatchedItems() });

  const undoMutation = useMutation({
    mutationFn: (variables: UnmatchedItemIgnoreVariables) =>
      setUnmatchedItemIgnored({ ...variables, ignored: !variables.ignored }),
    onError: (err) => {
      toast.error(err instanceof Error ? err.message : t("web.admin.libraries.toast.undoFailed"));
    },
    onSettled: refresh,
  });

  return useMutation({
    mutationFn: setUnmatchedItemIgnored,
    onError: (err, variables) => {
      toast.error(
        err instanceof Error
          ? err.message
          : variables.ignored
            ? t("web.admin.libraries.toast.ignoreFailed")
            : t("web.admin.libraries.toast.restoreFailed"),
      );
    },
    onSuccess: (_data, variables) => {
      toast.success(
        variables.ignored
          ? t("web.admin.libraries.toast.ignored", { title: variables.title })
          : t("web.admin.libraries.toast.restored", { title: variables.title }),
        {
          description: variables.ignored
            ? t("web.admin.libraries.toast.ignoredDescription")
            : t("web.admin.libraries.toast.restoredDescription"),
          action: {
            label: t("web.admin.libraries.toast.undo"),
            onClick: () => undoMutation.mutate(variables),
          },
        },
      );
    },
    // Refresh after a failure too: a 409 means the item was matched since the
    // list loaded, so its row is stale either way.
    onSettled: refresh,
  });
}

export function useConfirmEmptyRootCleanup() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (id: number) =>
      v2("POST /api/v2/libraries/{id}/confirm-empty-root-cleanup", {
        path: { id: String(id) },
      }),
    onSuccess: () => {
      toast.success(t("web.admin.libraries.toast.cleanupConfirmed"));
      queryClient.invalidateQueries({ queryKey: adminKeys.libraries() });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.admin.libraries.toast.cleanupConfirmFailed"),
      );
    },
  });
}

export function useCatalogExportJobs(kind = "catalog_export") {
  return useAdminTaskJobs(kind, 10);
}
export function useCatalogImportJobs(kind = "catalog_import") {
  return useAdminTaskJobs(kind, 10);
}
export function useLibraryRefreshJobs(kind = "library_refresh") {
  return useAdminTaskJobs(kind, 50);
}
export function useAllAdminJobs(limit = 30) {
  return useAdminTaskJobs("", limit);
}

function useCatalogSources(local: boolean) {
  const client = useQueryClient();
  const queryKey = [
    ...(local ? adminKeys.localImportSources() : adminKeys.catalogImportSources()),
    "pages",
  ];
  const query = useInfiniteQuery({
    queryKey,
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam, signal }) =>
      v2(
        local
          ? "GET /api/v2/admin/catalog/local-import-sources"
          : "GET /api/v2/admin/catalog/import-sources",
        { query: { limit: 50, cursor: pageParam }, signal },
      ),
    getNextPageParam: (page) => (page.page?.has_more ? page.page.next_cursor : undefined),
    staleTime: 0,
  });
  return {
    ...query,
    data: query.data?.pages.flatMap((page) => page.items),
    restart: () => client.resetQueries({ queryKey, exact: true }),
  };
}
export function useCatalogImportSources() {
  return useCatalogSources(false);
}
export function useLocalImportSources() {
  return useCatalogSources(true);
}

export function useCreateCatalogExportJob() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: (body?: CatalogSeedExportRequest) => createCatalogExportJob(body),
    onSuccess: () => {
      toast.success(t("web.admin.libraries.toast.exportQueued"));
      queryClient.invalidateQueries({ queryKey: adminKeys.jobs("catalog_export") });
    },
    onError: (err) => {
      if (err instanceof V2ProblemError && err.problem.status === 409) {
        toast.error(err.message);
        queryClient.invalidateQueries({ queryKey: adminKeys.jobs("catalog_export") });
        return;
      }
      toast.error(
        err instanceof Error ? err.message : t("web.admin.libraries.toast.exportQueueFailed"),
      );
    },
  });
}

export function usePublishCatalogExportJob() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: (id: string) => publishCatalogExportJob(id),
    onSuccess: () => {
      toast.success(t("web.admin.libraries.toast.exportLinkSaved"));
      queryClient.invalidateQueries({ queryKey: adminKeys.jobs("catalog_export") });
    },
    onError: (err) => {
      toast.error(
        err instanceof Error ? err.message : t("web.admin.libraries.toast.exportPublishFailed"),
      );
    },
  });
}

export function useImportCatalogSeed() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: async (
      body: CatalogSeedImportRequest & { execution?: "queued" | "synchronous" },
    ) => {
      if (body.execution === "synchronous")
        return { mode: "sync" as const, result: await importCatalogSeed(body) };
      return { mode: "job" as const, job: await createCatalogImportJob(body) };
    },
    onSuccess: (payload) => {
      if (payload.mode === "job") {
        toast.success(t("web.admin.libraries.toast.importQueued"));
        queryClient.invalidateQueries({ queryKey: adminKeys.jobs("catalog_import") });
        return;
      }
      void rereadSeasonStates(queryClient);
      toast.success(
        t("web.admin.libraries.toast.imported", {
          items: t("web.admin.libraries.toast.importedItems", {
            count: payload.result.items_created,
            count_text: payload.result.items_created,
          }),
          files: t("web.admin.libraries.toast.importedFiles", {
            count: payload.result.files_created,
            count_text: payload.result.files_created,
          }),
        }),
      );
      queryClient.invalidateQueries({ queryKey: adminKeys.libraries() });
    },
    onError: (err) => {
      if (
        err instanceof V2ProblemError &&
        err.problem.errors?.some((error) => error.code === "path_rewrite_required")
      ) {
        toast.error([err.message, ...err.problem.errors.map(problemFieldDetail)].join(" "));
        return;
      }
      toast.error(err instanceof Error ? err.message : t("web.admin.libraries.toast.importFailed"));
    },
  });
}

export function useFilesystemBrowse(path: string) {
  return useFilesystemBrowseWhen(path, true);
}

export function useFilesystemBrowseWhen(path: string, enabled: boolean, namePrefix = "") {
  const client = useQueryClient();
  const queryKey = [...adminKeys.filesystemBrowse(path), "pages", namePrefix];
  const query = useInfiniteQuery({
    queryKey,
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam, signal }) =>
      v2("GET /api/v2/admin/filesystem/browse", {
        query: { path, name_prefix: namePrefix || undefined, limit: 50, cursor: pageParam },
        signal,
      }),
    getNextPageParam: (page) => (page.page?.has_more ? page.page.next_cursor : undefined),
    staleTime: 60_000,
    enabled: enabled && path.trim().length > 0,
  });
  const first = query.data?.pages[0];
  return {
    ...query,
    data: first
      ? {
          path: first.path,
          parent: first.parent,
          entries: query.data!.pages.flatMap((page) => page.items),
        }
      : undefined,
    restart: () => client.resetQueries({ queryKey, exact: true }),
  };
}

export function fetchFilesystemBrowse(path: string): Promise<FilesystemBrowseResponse> {
  return v2("GET /api/v2/admin/filesystem/browse", { query: { path, limit: 1 } }).then((page) => ({
    path: page.path,
    parent: page.parent,
    entries: page.items,
  }));
}
