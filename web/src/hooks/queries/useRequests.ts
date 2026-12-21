import {
  useInfiniteQuery,
  useMutation,
  useMutationState,
  useQuery,
  useQueryClient,
  type Query,
} from "@tanstack/react-query";
import { useRef, useState } from "react";
import { toast } from "sonner";
import { t } from "@/i18n";
import { v2, V2ProblemError, type V2Body } from "@/api/v2/request";
import {
  browseDiscoverV2,
  cancelMediaRequestV2,
  cancelRequestSelectionV2,
  followRequestSelectionV2,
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
  listRequestOptionsV2,
  updatePendingRequestOptionsV2,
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
  RequestOptionsToSend,
  RequestSearchMediaType,
  RequestMediaType,
} from "@/api/types";
import { tmdbPageCount } from "@/lib/mediaRequests";
import { useUnavailableEpisodesAvailable } from "./catalogRead";
import { adminKeys, requestKeys, watchlistKeys } from "./keys";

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

export function invalidateRequestSurfaces(
  queryClient: ReturnType<typeof useQueryClient>,
  // Leave season request states alone: a change to one title's follow re-reads
  // that title itself, and must not restart another title's awaited re-read.
  { exceptSeasonStates = false } = {},
) {
  // requestKeys.all = ["requests"], so invalidating it cascades to nested keys,
  // including requestKeys.search(...). Policy mutations rely on this to refresh
  // viewer-scoped search results when request eligibility changes.
  queryClient.invalidateQueries({
    queryKey: requestKeys.all,
    ...(exceptSeasonStates && {
      predicate: (query) => query.queryKey[1] !== requestKeys.seasonStateAll()[1],
    }),
  });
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

/** An offer is scoped to the viewer and the exact set of selected seasons.
 * Drop it when the picker closes and abort a superseded lookup. */
export function useTitleRequestOptions(
  mediaType: RequestMediaType,
  tmdbID: number,
  seasons: number[] | undefined,
  open: boolean,
  purpose: "settings" | "selections" = "settings",
) {
  const status = useRequestFeatureStatus({ enabled: open });
  const supported =
    purpose === "selections"
      ? status.data?.request_selections_supported === true
      : status.data?.request_options_supported === true ||
        status.data?.request_results_supported === true ||
        status.data?.request_versions_supported === true;
  const { profile } = useCurrentProfile();
  const options = useQuery({
    queryKey: [...requestKeys.options(mediaType, tmdbID, seasons), profile?.id],
    queryFn: ({ signal }) => listRequestOptionsV2(mediaType, tmdbID, signal, seasons),
    enabled: open && supported,
    gcTime: 0,
    retry: false,
    refetchOnWindowFocus: false,
  });
  return {
    offer: open && supported ? options.data : undefined,
    loading: open && (status.isLoading || (supported && options.isFetching)),
    failed: open && supported && options.isError,
    refresh: options.refetch,
  };
}

/** The toasts and cache refresh every media request submission shares. */
function mediaRequestCreateCallbacks(queryClient: ReturnType<typeof useQueryClient>) {
  return {
    onSuccess: () => {
      toast.success(t("web.common.requests.toast.submitted"));
      invalidateRequestSurfaces(queryClient);
    },
    onError: (err: Error) => {
      toast.error(err instanceof Error ? err.message : t("requests.error.create"));
    },
  };
}

export function useCreateMediaRequest() {
  const queryClient = useQueryClient();
  const { onSuccess, onError } = mediaRequestCreateCallbacks(queryClient);
  return useMutation({
    retry: false,
    mutationFn: (body: CreateMediaRequestInput) => createMediaRequestV2(body),
    onSuccess,
    onError: (err) => {
      // Another profile may have reserved this result while the picker was open.
      if (err instanceof V2ProblemError && err.status === 409)
        invalidateRequestSurfaces(queryClient);
      onError(err);
    },
  });
}

// A second click can arrive before the mutation's pending state renders.
// A dialog submits one selection at a time. Independent title cards may
// still submit concurrently through useCreateMediaRequest.
export function useRequestDialogSubmit() {
  const { mutate, isPending } = useCreateMediaRequest();
  const sending = useRef(false);
  return {
    isPending,
    mutate(body: CreateMediaRequestInput, options: Parameters<typeof mutate>[1]) {
      if (sending.current) return;
      sending.current = true;
      mutate(body, {
        ...options,
        onSettled: (...args) => {
          sending.current = false;
          options?.onSettled?.(...args);
        },
      });
    },
  };
}

/** Follows or unfollows a title someone else has already requested. */
export function useToggleRequestFollow() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: (
      input: { follow: boolean } & (
        | { id: string }
        | { mediaType: RequestMediaType; tmdbID: number }
      ),
    ) => {
      if ("id" in input)
        return followRequestSelectionV2(input.id, input.follow).then(() => undefined);
      return input.follow
        ? followRequestMediaV2(input.mediaType, input.tmdbID).then(() => undefined)
        : unfollowRequestMediaV2(input.mediaType, input.tmdbID);
    },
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

export function useUpdatePendingRequestOptions() {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: ({ id, chosen }: { id: string; chosen: RequestOptionsToSend }) =>
      updatePendingRequestOptionsV2(id, chosen),
    onSuccess: () => {
      toast.success(t("web.requests.options.saved"));
    },
    onSettled: () => invalidateRequestSurfaces(queryClient),
    onError: (err) => {
      toast.error(err instanceof Error ? err.message : t("web.requests.options.saveFailed"));
    },
  });
}

export function useCancelMediaRequest(scope: "request" | "selection" = "request") {
  const queryClient = useQueryClient();
  return useMutation({
    retry: false,
    mutationFn: (id: string) =>
      scope === "selection" ? cancelRequestSelectionV2(id) : cancelMediaRequestV2(id),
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
  /** Someone else's request covers the season: the viewer can follow it. */
  | { kind: "followable"; following: boolean; pending: boolean; toggle: () => void }
  | { kind: "none" };

const NO_SEASON_REQUEST: SeasonRequest = { kind: "none" };
const SEASON_REQUESTED: SeasonRequest = { kind: "requested" };
const SEASON_REQUEST_MUTATION = ["requests", "season-request"] as const;
const SEASON_FOLLOW_MUTATION = ["requests", "season-follow"] as const;

interface SeasonRequestVariables {
  seriesId: string;
  seasonId: string;
  body: V2Body<"POST /api/v2/requests">;
}

/**
 * A refusal that will not change on retry: a 4xx other than a conflict (409)
 * and temporary failures. Policy can change after a 403, so let a fresh
 * request-state answer decide whether to offer the season again.
 */
function isRequestRefusal(err: unknown): boolean {
  return (
    err instanceof V2ProblemError &&
    err.status >= 400 &&
    err.status < 500 &&
    ![401, 403, 408, 409, 429].includes(err.status)
  );
}

/**
 * Re-reads the title's request states after a post or follow settles. A
 * request has restarted the title's reads on screen already
 * (invalidateRequestSurfaces on success, a title invalidation on failure), so
 * this joins those fresh reads rather than starting more. A follow leaves
 * season states out of its invalidation, so another title's awaited re-read
 * runs on, and passes restart to restart its own title's reads here instead.
 * Two kinds of read still in flight started before the post answered and are
 * cancelled, so their answer cannot release the hold: a season off screen,
 * and a season's first read (an invalidation restarts only a read that
 * already has an answer). Every state of the title is marked stale, and a
 * stale state offers nothing until a read answers, so a season off screen
 * reads again when it is next shown.
 */
async function rereadTitle(
  queryClient: ReturnType<typeof useQueryClient>,
  seriesId: string,
  // Restart the title's reads on screen as well, for a caller that did not.
  restart = false,
) {
  // A first read has no TMDB ID yet. It may belong to another copy of this
  // title, so restart it too if it predates the mutation.
  const unanswered = {
    queryKey: requestKeys.seasonStateAll(),
    predicate: (query: Query) =>
      query.queryKey[2] !== seriesId &&
      query.state.data === undefined &&
      query.state.fetchStatus === "fetching",
  };
  for (const query of queryClient.getQueryCache().findAll(unanswered)) {
    void queryClient.cancelQueries({ queryKey: query.queryKey, exact: true });
    void queryClient.invalidateQueries({ queryKey: query.queryKey, exact: true });
  }
  const queryKey = requestKeys.seasonStateTitle(seriesId);
  await queryClient.cancelQueries({
    queryKey,
    predicate: (query) => !query.isActive() || query.state.data === undefined,
  });
  void queryClient.invalidateQueries({ queryKey, refetchType: "none" });
  return queryClient.refetchQueries({ queryKey, type: "active" }, { cancelRefetch: restart });
}

// What a refusal is remembered by: the season and the request the server
// offered for it, since a season keeps its id when an admin corrects its number.
function refusalKey(seasonId: string, body: unknown): string {
  return `${seasonId} ${JSON.stringify(body)}`;
}

/**
 * A season's request state (getCatalogItemRequestState) and the request it
 * offers. The read is cheap and runs only while enabled, on servers with the
 * unavailable-episodes capability; a failed read offers nothing. Requesting
 * posts the server's body unchanged. Whatever the post's outcome, every
 * season of the title is then read again, and until a read answers the
 * season in flight reads Requesting… (Requested once the post succeeded)
 * and the title's other seasons offer nothing. A failed read keeps holding
 * until a later read answers; the request is never posted again on its own.
 * Only a refusal (see isRequestRefusal) keeps the season from being offered
 * again on this page, for as long as the server offers the same request: it
 * can answer requestable for a season TMDB does not list, then refuse it.
 */
export function useSeasonRequest(
  /** season_number is the number the page shows; a request naming another is not offered. */
  season: { content_id: string; series_id?: string | null; season_number?: number | null },
  libraryId: number | undefined,
  enabled: boolean,
): SeasonRequest {
  const queryClient = useQueryClient();
  const seriesId = season.series_id ?? "";
  const seasonId = season.content_id;
  const available = useUnavailableEpisodesAvailable(enabled && !!seasonId);
  const stateKey = requestKeys.seasonState(seriesId, seasonId, libraryId);
  const state = useQuery({
    queryKey: stateKey,
    queryFn: ({ signal }) =>
      v2("GET /api/v2/catalog/items/{id}/request-state", {
        path: { id: seasonId },
        query: libraryId ? { library_id: String(libraryId) } : {},
        signal,
      }),
    enabled: available && !!seriesId,
    // An admin can disable requests from another client while this page is away.
    staleTime: 0,
    refetchOnWindowFocus: true,
    // The hold below reads isInvalidated from the cache, which renders nothing;
    // a finished read must render the hook even when it answers as before.
    notifyOnChangeProps: ["data", "dataUpdatedAt", "error", "isError", "isFetching"],
  });
  // The season a request from here succeeded for, until its re-read settles.
  const [sentFor, setSentFor] = useState<string | null>(null);
  // The requests the server refused from here, by season and body: an admin
  // can correct a season's number, keeping its id, and that request is new.
  const [refused, setRefused] = useState<ReadonlySet<string>>(() => new Set());
  // When a follow from here last failed, per series: until a read answers
  // after it, a follow chip keeps the state it had; a later successful follow
  // forgets it.
  const [followFailedAt, setFollowFailedAt] = useState<ReadonlyMap<string, number>>(
    () => new Map(),
  );
  // isPending only turns true on the next render, so a double click would
  // otherwise send the request twice.
  const sendingFor = useRef<string | null>(null);
  // The series a follow from here is in flight for, cleared when it settles
  // (one click per series, even before a render sees it pending).
  const followingFor = useRef(new Set<string>());
  const { onSuccess, onError } = mediaRequestCreateCallbacks(queryClient);
  const create = useMutation({
    mutationKey: SEASON_REQUEST_MUTATION,
    retry: false,
    mutationFn: ({ body }: SeasonRequestVariables) => createMediaRequestV2(body),
    onSuccess: (_data, variables) => {
      setSentFor(variables.seasonId);
      onSuccess();
    },
    onError: (err, variables) => {
      if (isRequestRefusal(err)) {
        setRefused((seen) => new Set(seen).add(refusalKey(variables.seasonId, variables.body)));
      }
      // Restart the title's reads on screen, as a success does through
      // invalidateRequestSurfaces: a read that started before the post
      // answered must not release the hold.
      void queryClient.invalidateQueries({
        queryKey: requestKeys.seasonStateTitle(variables.seriesId),
      });
      onError(err);
    },
    // Awaited: the post stays in flight, and the title held, until the re-read settles.
    onSettled: (_data, _err, variables) => rereadTitle(queryClient, variables.seriesId),
  });
  // Following covers the title's active request, so every season of the
  // title reads again once it changes, or once a follow fails (the request
  // may have closed since the read); the chip stays pending until they do.
  const follow = useMutation({
    mutationKey: SEASON_FOLLOW_MUTATION,
    retry: false,
    mutationFn: ({
      tmdbId,
      on,
      seasonId,
    }: {
      seriesId: string;
      seasonId: string;
      tmdbId: number;
      on: boolean;
    }) =>
      on
        ? followRequestMediaV2("series", tmdbId, seasonId).then(() => undefined)
        : unfollowRequestMediaV2("series", tmdbId, seasonId),
    onSuccess: (_data, variables) => {
      toast.success(
        variables.on
          ? t("web.common.requests.toast.following")
          : t("web.common.requests.toast.unfollowed"),
      );
      setFollowFailedAt((failed) => {
        if (!failed.has(variables.seriesId)) return failed;
        const next = new Map(failed);
        next.delete(variables.seriesId);
        return next;
      });
      invalidateRequestSurfaces(queryClient, { exceptSeasonStates: true });
    },
    onError: (err, variables) => {
      toast.error(err instanceof Error ? err.message : t("requests.error.follow"));
      setFollowFailedAt((failed) => new Map(failed).set(variables.seriesId, Date.now()));
    },
    onSettled: async (_data, _err, variables) => {
      // Follows belong to the TMDB title, even across different library copies.
      void queryClient.invalidateQueries({
        queryKey: requestKeys.seasonStateAll(),
        predicate: (query) => {
          const cached = query.state.data as typeof state.data;
          return query.queryKey[2] !== variables.seriesId && cached?.tmdb_id === variables.tmdbId;
        },
      });
      // Restart the title's reads too: one already on screen may have started
      // before the follow was written.
      await rereadTitle(queryClient, variables.seriesId, true);
      followingFor.current.delete(variables.seriesId);
    },
  });
  // Every follow in flight, from this page or one since left, so a series
  // stays pending when the viewer comes back to it.
  const followPending = useMutationState({
    filters: { mutationKey: SEASON_FOLLOW_MUTATION, status: "pending" },
    select: (mutation) => (mutation.state.variables as { seriesId?: string } | undefined)?.seriesId,
  }).includes(seriesId);
  const inFlight = useMutationState({
    filters: { mutationKey: SEASON_REQUEST_MUTATION, status: "pending" },
    select: (mutation) => mutation.state.variables as SeasonRequestVariables | undefined,
  }).filter((variables) => variables?.seriesId === seriesId);

  if (!available) return NO_SEASON_REQUEST;
  if (inFlight.some((variables) => variables?.seasonId === seasonId)) {
    return sentFor === seasonId
      ? SEASON_REQUESTED
      : { kind: "requestable", pending: true, request: () => {} };
  }
  // Only a follow chip outlasts a follow's re-read: it stays pending while the
  // follow is out, and after a failed follow keeps its state until a read
  // answers. Every other chip holds as usual.
  const followable = state.data?.state === "requested" && state.data.requested_by_viewer === false;
  const keepsChip =
    followable && (followPending || state.dataUpdatedAt < (followFailedAt.get(seriesId) ?? 0));
  const held =
    inFlight.length > 0 ||
    (!keepsChip && (state.isError || queryClient.getQueryState(stateKey)?.isInvalidated === true));
  if (held || !state.data) return NO_SEASON_REQUEST;
  const answer = state.data;
  // A renumbering the page has not caught up with yet: the answer is about
  // another season than the one the page shows.
  if (season.season_number != null && answer.season_number !== season.season_number) {
    return NO_SEASON_REQUEST;
  }
  if (answer.state === "requested") {
    const tmdbId = answer.tmdb_id;
    // Only someone else's request can be followed; an answer that does not say
    // whose it is reads plain Requested.
    if (answer.requested_by_viewer !== false || !tmdbId) return SEASON_REQUESTED;
    return {
      kind: "followable",
      following: answer.following,
      pending: followPending,
      toggle: () => {
        if (followPending || followingFor.current.has(seriesId)) return;
        followingFor.current.add(seriesId);
        follow.mutate({ seriesId, seasonId, tmdbId, on: !answer.following });
      },
    };
  }
  if (
    answer.state !== "requestable" ||
    !answer.request ||
    refused.has(refusalKey(seasonId, answer.request))
  ) {
    return NO_SEASON_REQUEST;
  }
  const body = answer.request;
  return {
    kind: "requestable",
    pending: false,
    request: () => {
      if (sendingFor.current === seriesId) return;
      sendingFor.current = seriesId;
      setSentFor(null);
      create.mutate(
        { seriesId, seasonId, body },
        {
          onSettled: (_data, _err, variables) => {
            if (sendingFor.current === variables.seriesId) sendingFor.current = null;
          },
        },
      );
    },
  };
}
