import {
  useInfiniteQuery,
  useIsMutating,
  useMutation,
  useQuery,
  useQueryClient,
  type MutationKey,
  type Query,
} from "@tanstack/react-query";
import { useRef, useState } from "react";
import { toast } from "sonner";
import { V2ProblemError } from "@/api/v2/request";
import { t } from "@/i18n";
import { v2 } from "@/api/v2/request";
import {
  browseDiscoverV2,
  cancelMediaRequestV2,
  removeFailedMediaRequestV2,
  createMediaRequestV2,
  followRequestMediaV2,
  getDiscoverRowV2,
  getRequestMediaDetailV2,
  unfollowRequestMediaV2,
  listDiscoverGenresV2,
  listDiscoverNetworksV2,
  listDiscoverSectionsV2,
  listDiscoverStudiosV2,
  getMediaRequestV2,
  listMyMediaRequestsV2,
  searchRequestMediaV2,
} from "@/api/v2/requests";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import type {
  CreateMediaRequestInput,
  DiscoverBrowseKind,
  DiscoverBrowseResponse,
  MediaRequest,
  RequestDiscoverySection,
  RequestListParams,
  RequestMediaPage,
  RequestSearchMediaType,
  RequestMediaType,
} from "@/api/types";
import { tmdbPageCount } from "@/lib/mediaRequests";
import { fetchUnavailableEpisodesAvailable } from "./catalogRead";
import { adminKeys, catalogKeys, requestKeys, watchlistKeys } from "./keys";

export const REQUESTS_STALE_TIME = 30_000;
const DISCOVER_BRAND_STALE_TIME = 24 * 60 * 60 * 1000;
const BROWSE_STALE_TIME = 60 * 1000;
/** How often a request surface is read again while something on it downloads. */
export const REQUEST_DOWNLOAD_REFETCH_INTERVAL = 30_000;

/**
 * Polls while a loaded request, or one of its servers, reports download
 * progress, and stops once none does. The server refreshes progress about
 * once a minute.
 */
export function requestDownloadRefetchInterval(
  requests: readonly Pick<MediaRequest, "download" | "targets">[] | undefined,
): number | false {
  const downloading = requests?.some(
    (request) => request.download || request.targets?.some((target) => target.download),
  );
  return downloading ? REQUEST_DOWNLOAD_REFETCH_INTERVAL : false;
}

function listParamsKey(params: RequestListParams) {
  return {
    status: params.status ?? "all",
    outcome: params.outcome ?? "all",
    limit: params.limit ?? 50,
    offset: params.offset ?? 0,
  };
}

export function isValidationFailure(err: unknown): boolean {
  return err instanceof V2ProblemError && err.problemType === "validation_failed";
}

export function invalidateRequestSurfaces(queryClient: ReturnType<typeof useQueryClient>) {
  // requestKeys.all = ["requests"], so invalidating it cascades to nested keys,
  // including requestKeys.search(...). Policy mutations rely on this to refresh
  // viewer-scoped search results when request eligibility changes.
  queryClient.invalidateQueries({ queryKey: requestKeys.all });
  queryClient.invalidateQueries({ queryKey: adminKeys.requestsRoot() });
  // Watchlist titles outside the library carry their request state.
  queryClient.invalidateQueries({ queryKey: watchlistKeys.titles() });
}

export function useRequestDiscovery() {
  return useQuery({
    queryKey: requestKeys.discovery(),
    queryFn: listDiscoverSectionsV2,
    staleTime: REQUESTS_STALE_TIME,
  });
}

export function useRequestFeatureStatus(
  options: { enabled?: boolean; refetchOnMount?: boolean } = {},
) {
  return useQuery({
    queryKey: requestKeys.status(),
    queryFn: () => v2("GET /api/v2/requests/status"),
    staleTime: REQUESTS_STALE_TIME,
    enabled: options.enabled ?? true,
    ...(options.refetchOnMount !== undefined && { refetchOnMount: options.refetchOnMount }),
  });
}

/**
 * Every title of one Discover row, read page by page as the viewer scrolls.
 * See nextDiscoverySectionPage for how the next page is chosen.
 */
export function useRequestDiscoverySection(section: string) {
  return useInfiniteQuery({
    queryKey: requestKeys.discoverySection(section),
    queryFn: ({ pageParam }) => getDiscoverRowV2(section, pageParam),
    initialPageParam: 1,
    getNextPageParam: nextDiscoverySectionPage,
    enabled: section.trim().length > 0,
    staleTime: REQUESTS_STALE_TIME,
  });
}

/**
 * The page after lastPage in a Discover row. When the server reads several
 * source pages to fill one (a rating-restricted profile, a row that leaves out
 * titles the library has, or titles dropped as repeats) it answers with
 * next_page, since page + 1 would repeat titles; a next_page past the last
 * page means that read reached the end, and one that does not move forward
 * is ignored as the end. A page without one read a single source page, so
 * page + 1 follows, up to TMDB's cap.
 */
function nextDiscoverySectionPage(
  lastPage: RequestDiscoverySection,
  _allPages: RequestDiscoverySection[],
  lastPageParam: number,
): number | undefined {
  const pageCount = tmdbPageCount(lastPage.total_pages);
  const cursor = lastPage.next_page;
  if (cursor) return cursor > lastPageParam && cursor <= pageCount ? cursor : undefined;
  return lastPageParam < pageCount ? lastPageParam + 1 : undefined;
}

export interface DiscoverBrandQueryOptions {
  /** When false, the list is not read. Default: true. */
  enabled?: boolean;
  /** Retry policy; the admin routing editor passes false so a refusal is not repeated. */
  retry?: boolean;
}

export function useDiscoverStudios(options: DiscoverBrandQueryOptions = {}) {
  return useQuery({
    queryKey: requestKeys.discoverStudios(),
    queryFn: listDiscoverStudiosV2,
    staleTime: DISCOVER_BRAND_STALE_TIME,
    enabled: options.enabled ?? true,
    ...(options.retry !== undefined ? { retry: options.retry } : {}),
  });
}

export function useDiscoverNetworks(options: DiscoverBrandQueryOptions = {}) {
  return useQuery({
    queryKey: requestKeys.discoverNetworks(),
    queryFn: listDiscoverNetworksV2,
    staleTime: DISCOVER_BRAND_STALE_TIME,
    enabled: options.enabled ?? true,
    ...(options.retry !== undefined ? { retry: options.retry } : {}),
  });
}

export function useDiscoverGenres() {
  return useQuery({
    queryKey: requestKeys.discoverGenres(),
    queryFn: listDiscoverGenresV2,
    staleTime: DISCOVER_BRAND_STALE_TIME,
  });
}

export interface UseRequestBrowseArgs {
  kind: DiscoverBrowseKind;
  slug: string;
  mediaType?: RequestMediaType;
  sort: "popularity" | "vote_average" | "release_date";
}

/** A studio, network, or genre, read page by page as the viewer scrolls. */
export function useRequestBrowse({ kind, slug, mediaType, sort }: UseRequestBrowseArgs) {
  return useInfiniteQuery({
    queryKey: requestKeys.discoverBrowse(kind, slug, mediaType, sort),
    queryFn: ({ pageParam }) => browseDiscoverV2({ kind, slug, mediaType, sort, page: pageParam }),
    initialPageParam: 1,
    getNextPageParam: nextBrowsePage,
    enabled: slug.trim().length > 0 && (kind !== "genre" || Boolean(mediaType)),
    staleTime: BROWSE_STALE_TIME,
  });
}

/**
 * The page after lastPage of a studio, network, or genre. Browse pages read
 * TMDB one page at a time (the server does no rating backfill here), so
 * page + 1 is the next page, up to TMDB's cap.
 */
function nextBrowsePage(
  lastPage: DiscoverBrowseResponse,
  _allPages: DiscoverBrowseResponse[],
  lastPageParam: number,
): number | undefined {
  return lastPageParam < tmdbPageCount(lastPage.total_pages) ? lastPageParam + 1 : undefined;
}

export function useRequestMediaDetail(
  mediaType: RequestMediaType,
  tmdbID: number,
  options: { enabled?: boolean } = {},
) {
  return useQuery({
    queryKey: requestKeys.detail(mediaType, tmdbID),
    queryFn: () => getRequestMediaDetailV2(mediaType, tmdbID),
    enabled: tmdbID > 0 && (options.enabled ?? true),
    staleTime: REQUESTS_STALE_TIME,
    refetchInterval: (query) =>
      query.state.data?.request.download ? REQUEST_DOWNLOAD_REFETCH_INTERVAL : false,
  });
}

export interface UseRequestSearchOptions {
  /** When false, suppresses the query regardless of the query string. Default: true. */
  enabled?: boolean;
  /** When true, suppresses the query until the active profile is loaded. Default: false. */
  requireProfile?: boolean;
  /** Cache freshness window for this search surface. Default: existing Requests page timing. */
  staleTime?: number;
  /** Inactive cache lifetime for rapidly changing interactive search keys. */
  gcTime?: number;
  /** Retry policy; interactive search surfaces should not replay expensive failures. */
  retry?: boolean | number;
  /**
   * Keeps showing the previous page's results while another page of the same
   * search loads, so a paged grid does not collapse between pages.
   */
  keepPreviousPage?: boolean;
}

export function useRequestSearch(
  mediaType: RequestSearchMediaType,
  query: string,
  page = 1,
  options: UseRequestSearchOptions = {},
) {
  const normalizedQuery = query.trim();
  const { profile } = useCurrentProfile();
  // Use a sentinel viewerKey when there is no profile so the cache key is stable,
  // but suppress the actual fetch — see the `enabled` gate below. This prevents
  // any anonymous request results from being written into a bucket that could
  // later be read by a different viewer.
  const viewerKey = profile?.id ?? "anon";
  const enabledOverride = options.enabled ?? true;
  const requireProfile = options.requireProfile ?? false;

  const queryKey = requestKeys.search(mediaType, normalizedQuery, page, viewerKey);
  return useQuery<RequestMediaPage>({
    queryKey,
    queryFn: ({ signal }) => searchRequestMediaV2(mediaType, normalizedQuery, page, signal),
    enabled:
      enabledOverride && normalizedQuery.length > 1 && (!requireProfile || Boolean(profile?.id)),
    staleTime: options.staleTime ?? REQUESTS_STALE_TIME,
    ...(options.gcTime !== undefined ? { gcTime: options.gcTime } : {}),
    ...(options.retry !== undefined ? { retry: options.retry } : {}),
    // Only another page of the same search: a new query or type must not show
    // the old one's titles.
    placeholderData: options.keepPreviousPage
      ? (previous: RequestMediaPage | undefined, previousQuery?: Query<RequestMediaPage>) =>
          previousQuery && sameSearchOtherPage(previousQuery.queryKey, queryKey)
            ? previous
            : undefined
      : undefined,
  });
}

function sameSearchOtherPage(previous: readonly unknown[], next: readonly unknown[]): boolean {
  // requestKeys.search: ["requests", "search", viewerKey, mediaType, query, page]
  return previous.slice(0, 5).every((part, index) => part === next[index]);
}

/**
 * Sends a media request. mutationKey lets other components see it in flight;
 * onSettled runs once the request settles, and the mutation
 * stays pending until the promise it returns settles.
 */
export function useCreateMediaRequest(options?: {
  mutationKey?: MutationKey;
  onSettled?: () => Promise<unknown>;
}) {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationKey: options?.mutationKey,
    mutationFn: (body: CreateMediaRequestInput) => createMediaRequestV2(body),
    onSettled: options?.onSettled,
    onSuccess: () => {
      toast.success(t("web.common.requests.toast.submitted"));
      invalidateRequestSurfaces(queryClient);
    },
    onError: (err) => {
      toast.error(err instanceof Error ? err.message : t("requests.error.create"));
    },
  });
}

/** Follows or unfollows a title someone else has already requested. */
export function useToggleRequestFollow() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: ({
      mediaType,
      tmdbID,
      follow,
    }: {
      mediaType: RequestMediaType;
      tmdbID: number;
      follow: boolean;
    }) =>
      follow
        ? followRequestMediaV2(mediaType, tmdbID).then(() => undefined)
        : unfollowRequestMediaV2(mediaType, tmdbID),
    onSuccess: (_data, { follow }) => {
      toast.success(
        follow
          ? t("web.common.requests.toast.following")
          : t("web.common.requests.toast.unfollowed"),
      );
      invalidateRequestSurfaces(queryClient);
    },
    onError: (err) => {
      toast.error(err instanceof Error ? err.message : t("requests.error.follow"));
    },
  });
}

export function useCancelMediaRequest() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: (id: string) => cancelMediaRequestV2(id),
    onSuccess: () => {
      toast.success(t("web.common.requests.toast.cancelled"));
    },
    // A refused action still refreshes the queue: another admin may have
    // acted first, and the row should show what happened.
    onSettled: () => invalidateRequestSurfaces(queryClient),
    onError: (err) => {
      toast.error(err instanceof Error ? err.message : t("web.common.requests.toast.cancelFailed"));
    },
  });
}

export function useRemoveFailedMediaRequest() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: (id: string) => removeFailedMediaRequestV2(id),
    onSuccess: () => {
      toast.success(t("web.common.requests.toast.removed"));
    },
    // A refused removal still refreshes: an admin may have retried it, and the
    // row should show what happened.
    onSettled: () => invalidateRequestSurfaces(queryClient),
    onError: (err) => {
      toast.error(err instanceof Error ? err.message : t("web.common.requests.toast.removeFailed"));
    },
  });
}

/**
 * The viewer's own requests. A surface that shows no download progress passes
 * pollDownloads: false so a download does not make it read the list again.
 */
/** One request by ID; the viewer's account's own, or any for an admin. */
export function useMediaRequest(id: string | undefined, options: { enabled?: boolean } = {}) {
  return useQuery({
    queryKey: requestKeys.one(id ?? ""),
    queryFn: () => getMediaRequestV2(id as string),
    enabled: Boolean(id) && (options.enabled ?? true),
    staleTime: REQUESTS_STALE_TIME,
  });
}

export function useMyMediaRequests(
  params: RequestListParams = {},
  options: { enabled?: boolean; pollDownloads?: boolean } = {},
) {
  const key = listParamsKey(params);
  const pollDownloads = options.pollDownloads ?? true;
  return useQuery({
    queryKey: requestKeys.mine(key),
    queryFn: () => listMyMediaRequestsV2(params),
    enabled: options.enabled ?? true,
    staleTime: REQUESTS_STALE_TIME,
    refetchInterval: (query) =>
      pollDownloads ? requestDownloadRefetchInterval(query.state.data) : false,
  });
}

/** What a season's missing episode cards offer for requesting the season. */
export type SeasonRequest =
  | { kind: "requestable"; pending: boolean; request: () => void }
  | { kind: "requested" }
  | { kind: "none" };

const NO_SEASON_REQUEST: SeasonRequest = { kind: "none" };
const SEASON_REQUESTED: SeasonRequest = { kind: "requested" };

/**
 * A season's request state (getCatalogItemRequestState) and the request it
 * offers. The read is cheap and runs only while enabled, on servers with the
 * unavailable-episodes capability; a failed read offers nothing. Requesting
 * posts the server's body unchanged, then re-reads every season of the title.
 * Until that re-read answers, the requesting chip reads Requesting… and every
 * other Request chip of the title holds, so no chip offers a request the
 * server may already have.
 */
export function useSeasonRequest(
  season: { content_id: string; series_id?: string | null },
  libraryId: number | undefined,
  enabled: boolean,
): SeasonRequest {
  const queryClient = useQueryClient();
  const seriesId = season.series_id ?? "";
  const titleKey = requestKeys.seasonStateTitle(seriesId);
  const capability = useQuery({
    queryKey: catalogKeys.unavailableEpisodesCapability(),
    queryFn: ({ signal }) => fetchUnavailableEpisodesAvailable({ signal }),
    staleTime: 60 * 1000,
    enabled,
  });
  const state = useQuery({
    queryKey: requestKeys.seasonState(seriesId, season.content_id, libraryId),
    queryFn: ({ signal }) =>
      v2("GET /api/v2/catalog/items/{id}/request-state", {
        path: { id: season.content_id },
        query: libraryId ? { library_id: String(libraryId) } : {},
        signal,
      }),
    enabled: enabled && capability.data === true && !!seriesId && !!season.content_id,
  });
  const createKey = [...titleKey, "create"] as const;
  const create = useCreateMediaRequest({
    mutationKey: createKey,
    onSettled: () => queryClient.invalidateQueries({ queryKey: titleKey, refetchType: "all" }),
  });
  const titleHeld = useIsMutating({ mutationKey: createKey }) > 0;
  // isPending only turns true on the next render, so a double click would
  // otherwise send the request twice.
  const sending = useRef(false);
  // The season a request from here succeeded for: it reads Requested from then on.
  const [sentFor, setSentFor] = useState<string | null>(null);
  // The season a request from here failed for. The server can answer
  // requestable for a season TMDB does not list and then refuse it, so the
  // season is not offered again on this page.
  const [failedFor, setFailedFor] = useState<string | null>(null);

  if (!enabled || capability.data !== true) return NO_SEASON_REQUEST;
  if (sentFor === season.content_id) return SEASON_REQUESTED;
  if (create.isPending) return { kind: "requestable", pending: true, request: () => {} };
  if (titleHeld || state.isError || !state.data) return NO_SEASON_REQUEST;
  const answer = state.data;
  if (answer.state === "requested") return SEASON_REQUESTED;
  if (answer.state !== "requestable" || !answer.request || failedFor === season.content_id) {
    return NO_SEASON_REQUEST;
  }
  const body = answer.request;
  const seasonId = season.content_id;
  return {
    kind: "requestable",
    pending: false,
    request: () => {
      if (sending.current) return;
      sending.current = true;
      create.mutate(body as CreateMediaRequestInput, {
        onSuccess: () => setSentFor(seasonId),
        onError: () => setFailedFor(seasonId),
        onSettled: () => (sending.current = false),
      });
    },
  };
}
