import {
  useInfiniteQuery,
  useMutation,
  useMutationState,
  useQuery,
  useQueryClient,
  type Mutation,
  type Query,
} from "@tanstack/react-query";
import { useMemo, useState } from "react";
import { toast } from "sonner";
import { V2ProblemError } from "@/api/v2/request";
import { t } from "@/i18n";
import { v2, type V2Body } from "@/api/v2/request";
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
  return useMutation({
    retry: false,
    mutationFn: (body: CreateMediaRequestInput) => createMediaRequestV2(body),
    ...mediaRequestCreateCallbacks(queryClient),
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
  /** Someone else's request covers the season: the viewer can follow it. */
  | { kind: "followable"; following: boolean; pending: boolean; toggle: () => void }
  | { kind: "none" };

const NO_SEASON_REQUEST: SeasonRequest = { kind: "none" };
const SEASON_REQUESTED: SeasonRequest = { kind: "requested" };
const SEASON_REQUEST_MUTATION = ["requests", "season-request"] as const;
const SEASON_FOLLOW_MUTATION = ["requests", "season-follow"] as const;

/** Season posts or follows of this kind in flight, on any card. */
function pendingSeasonMutations(mutationKey: readonly string[]) {
  return { mutationKey, status: "pending" } as const;
}

/** The title a season post or follow is for. */
function mutationSeriesId(mutation: Mutation<unknown, Error, unknown, unknown>) {
  return (mutation.state.variables as { seriesId?: string } | undefined)?.seriesId;
}

/**
 * Whether a season post or follow of this kind is in flight for the title, on
 * any card. mutate marks a mutation pending in the shared cache before it
 * returns, so this sees a click made in the same tick, before any render.
 */
function titleMutationPending(
  queryClient: ReturnType<typeof useQueryClient>,
  mutationKey: readonly string[],
  seriesId: string,
): boolean {
  return (
    queryClient.getMutationCache().findAll({
      ...pendingSeasonMutations(mutationKey),
      predicate: (mutation) => mutationSeriesId(mutation) === seriesId,
    }).length > 0
  );
}

interface SeasonRequestVariables {
  seriesId: string;
  seasonId: string;
  body: V2Body<"POST /api/v2/requests">;
}

/**
 * A refusal that will not change on retry: a 4xx other than a conflict (409)
 * and the ones that pass (401 sign-in, 408 timeout, 429 rate limit). A 403 is
 * the request policy saying no, so it counts.
 */
function isRequestRefusal(err: unknown): boolean {
  return (
    err instanceof V2ProblemError &&
    err.status >= 400 &&
    err.status < 500 &&
    ![401, 408, 409, 429].includes(err.status)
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
  const queryKey = requestKeys.seasonStateTitle(seriesId);
  await queryClient.cancelQueries({
    queryKey,
    predicate: (query) => !query.isActive() || query.state.data === undefined,
  });
  void queryClient.invalidateQueries({ queryKey, refetchType: "none" });
  return queryClient.refetchQueries({ queryKey, type: "active" }, { cancelRefetch: restart });
}

// When a follow of the series last failed (0 when it has not, or a later one
// succeeded) and when one last succeeded, shared by every season's request on
// the page. Outside the request keys, which request changes invalidate; it is
// never read from the server.
interface SeriesFollowOutcome {
  failedAt: number;
  succeededAt: number;
}

const NO_FOLLOW_OUTCOME: SeriesFollowOutcome = { failedAt: 0, succeededAt: 0 };

function followOutcomeKey(seriesId: string) {
  return ["season-follow-outcome", seriesId] as const;
}

// What a refusal is remembered by: the season and the request the server
// offered for it, since a season keeps its id when an admin corrects its number.
function refusalKey(seasonId: string, body: unknown): string {
  return `${seasonId} ${JSON.stringify(body)}`;
}

/**
 * The requests the server refused, by season and body, kept by whoever owns
 * the page: an admin can correct a season's number, keeping its id, and that
 * request is new.
 */
export interface RefusedSeasons {
  has: (seasonId: string, body: unknown) => boolean;
  add: (seasonId: string, body: unknown) => void;
}

/**
 * A refused-seasons store for components that mount and unmount season
 * requests, such as the cards of a run that folds: a card that unmounts
 * forgets nothing the store holds.
 */
export function useRefusedSeasons(): RefusedSeasons {
  const [refused, setRefused] = useState<ReadonlySet<string>>(() => new Set());
  return useMemo(
    () => ({
      has: (seasonId, body) => refused.has(refusalKey(seasonId, body)),
      add: (seasonId, body) => setRefused((seen) => new Set(seen).add(refusalKey(seasonId, body))),
    }),
    [refused],
  );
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
  /** Keeps refusals past this hook's unmount; without it they last as long as the hook. */
  sharedRefused?: RefusedSeasons,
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
    // A failed or held state reads again when the window regains focus, so a
    // title held by a failed re-read is released without a reload.
    refetchOnWindowFocus: (query) => query.state.status === "error" || query.state.isInvalidated,
    // The hold below reads isInvalidated from the cache, which renders nothing;
    // a finished read must render the hook even when it answers as before.
    notifyOnChangeProps: ["data", "dataUpdatedAt", "error", "isError", "isFetching"],
  });
  // The season a request from here succeeded for, until its re-read settles.
  const [sentFor, setSentFor] = useState<string | null>(null);
  // The requests the server refused from here (see RefusedSeasons).
  const ownRefused = useRefusedSeasons();
  const refused = sharedRefused ?? ownRefused;
  // While a follow of the series is out, and after one failed, from any of its
  // seasons, a follow chip keeps the state it had until a read answers after
  // it, but only a state read since the last successful follow: an older one
  // is out of date.
  const followOutcome =
    useQuery({
      queryKey: followOutcomeKey(seriesId),
      queryFn: () => NO_FOLLOW_OUTCOME,
      enabled: false,
      staleTime: Infinity,
    }).data ?? NO_FOLLOW_OUTCOME;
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
        refused.add(variables.seasonId, variables.body);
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
    mutationFn: ({ tmdbId, on }: { seriesId: string; tmdbId: number; on: boolean }) =>
      on
        ? followRequestMediaV2("series", tmdbId).then(() => undefined)
        : unfollowRequestMediaV2("series", tmdbId),
    onSuccess: async (_data, variables) => {
      toast.success(
        variables.on
          ? t("web.common.requests.toast.following")
          : t("web.common.requests.toast.unfollowed"),
      );
      const succeededAt = Date.now();
      invalidateRequestSurfaces(queryClient, { exceptSeasonStates: true });
      // Restart the title's reads too: one already on screen may have started
      // before the follow was written.
      await rereadTitle(queryClient, variables.seriesId, true);
      // Recorded once the reads settle, so this follow's own chip holds while
      // they run; a state read before the follow succeeded is out of date.
      queryClient.setQueryData(followOutcomeKey(variables.seriesId), {
        failedAt: 0,
        succeededAt,
      });
    },
    onError: async (err, variables) => {
      toast.error(err instanceof Error ? err.message : t("requests.error.follow"));
      queryClient.setQueryData(
        followOutcomeKey(variables.seriesId),
        (outcome: SeriesFollowOutcome | undefined) => ({
          ...(outcome ?? NO_FOLLOW_OUTCOME),
          failedAt: Date.now(),
        }),
      );
      await rereadTitle(queryClient, variables.seriesId, true);
    },
  });
  // Every follow in flight, from this page or one since left, so a series
  // stays pending when the viewer comes back to it.
  const followPending = useMutationState({
    filters: pendingSeasonMutations(SEASON_FOLLOW_MUTATION),
    select: mutationSeriesId,
  }).includes(seriesId);
  const inFlight = useMutationState({
    filters: pendingSeasonMutations(SEASON_REQUEST_MUTATION),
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
    followable &&
    state.dataUpdatedAt >= followOutcome.succeededAt &&
    (followPending || state.dataUpdatedAt < followOutcome.failedAt);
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
        // One follow per title, across cards, even before a render sees it.
        if (titleMutationPending(queryClient, SEASON_FOLLOW_MUTATION, seriesId)) return;
        follow.mutate({ seriesId, tmdbId, on: !answer.following });
      },
    };
  }
  if (answer.state !== "requestable" || !answer.request || refused.has(seasonId, answer.request)) {
    return NO_SEASON_REQUEST;
  }
  const body = answer.request;
  return {
    kind: "requestable",
    pending: false,
    request: () => {
      // A request holds the whole title: one post per title, across cards,
      // even before a render sees it pending.
      if (titleMutationPending(queryClient, SEASON_REQUEST_MUTATION, seriesId)) return;
      setSentFor(null);
      create.mutate({ seriesId, seasonId, body });
    },
  };
}
