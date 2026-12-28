import {
  useInfiniteQuery,
  useIsMutating,
  useMutation,
  useQuery,
  useQueryClient,
  type Query,
} from "@tanstack/react-query";
import { toast } from "sonner";
import type { RequestTitleRef } from "@/api/requestSystem";
import { v2 } from "@/api/v2/request";
import {
  browseDiscoverV2,
  getDiscoverRowV2,
  getRequestMediaDetailV2,
  listDiscoverGenresV2,
  listDiscoverNetworksV2,
  listDiscoverSectionsV2,
  listDiscoverStudiosV2,
  searchRequestMediaV2,
} from "@/api/v2/requests";
import type { RequestActionControls } from "@/hooks/useRequestAction";
import { useT } from "@/i18n";
import type { RequestActionTarget } from "@/lib/requestActions";
import { coversSeason, isOpenRecord, recordText } from "@/lib/requestSystem";
import { usePluginTitle } from "./useRequestSystem";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import type {
  DiscoverBrowseKind,
  DiscoverBrowseResponse,
  RequestDiscoverySection,
  RequestMediaPage,
  RequestSearchMediaType,
  RequestMediaType,
} from "@/api/types";
import { tmdbPageCount } from "@/lib/mediaRequests";
import { useUnavailableEpisodesAvailable } from "./catalogRead";
import { adminKeys, requestKeys, watchlistKeys } from "./keys";
import { REQUESTS_STALE_TIME } from "./requestTiming";

export { REQUESTS_STALE_TIME };

const DISCOVER_BRAND_STALE_TIME = 24 * 60 * 60 * 1000;
const BROWSE_STALE_TIME = 60 * 1000;

export function invalidateRequestSurfaces(queryClient: ReturnType<typeof useQueryClient>) {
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

/** Following belongs to a profile and an open request. It never submits an order. */
export function useRequestFollow(
  target: RequestTitleRef | undefined,
  following = false,
  catalogSeasonID?: string,
) {
  const t = useT();
  const client = useQueryClient();
  const status = useRequestFeatureStatus({ enabled: !!target }).data;
  const mutationKey = ["requests", "follow", target?.media_type, target?.tmdb_id];
  const pending = useIsMutating({ mutationKey }) > 0;
  const toggle = useMutation({
    mutationKey,
    retry: false,
    mutationFn: async ({ media_type, tmdb_id }: RequestTitleRef) => {
      const options = {
        path: { media_type, tmdb_id },
        query: catalogSeasonID ? { catalog_season_id: catalogSeasonID } : {},
      };
      if (following) await v2("DELETE /api/v2/requests/follows/{media_type}/{tmdb_id}", options);
      else await v2("PUT /api/v2/requests/follows/{media_type}/{tmdb_id}", options);
    },
    onSuccess: () => {
      toast.success(
        t(
          following
            ? "web.common.requests.toast.unfollowed"
            : "web.common.requests.toast.following",
        ),
      );
    },
    onError: () => {
      toast.error(t("requests.error.follow"));
    },
    // A failed write can also mean the request finished while the page was open.
    onSettled: async (_data, _error, ref) => {
      await Promise.all([
        client.invalidateQueries({
          queryKey: requestKeys.systemTitle(ref.media_type, ref.tmdb_id),
        }),
        ref.media_type === "series" &&
          client.invalidateQueries({ queryKey: requestKeys.seasonStateAll() }),
      ]);
    },
  });
  if (!target || !status?.follow_supported || !status.allowed || !status.requests_enabled) return;
  return {
    following,
    pending,
    onToggle: () => {
      if (!client.isMutating({ mutationKey })) toggle.mutate(target);
    },
  };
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

/** What a season's missing episode cards offer. */
type SeasonRequest =
  | { kind: "requestable"; pending: boolean; request: () => void }
  | { kind: "requested"; label?: string }
  | { kind: "followable"; following: boolean; pending: boolean; onToggle: () => void }
  | { kind: "none" };

/** The catalog identifies the season. The plugin supplies its form and status. */
export function useSeasonRequest(
  season: { content_id: string; series_id?: string | null; season_number?: number | null },
  libraryId: number | undefined,
  enabled: boolean,
  controls: Pick<RequestActionControls, "start" | "isPending">,
): SeasonRequest {
  const t = useT();
  const seriesId = season.series_id ?? "";
  const seasonId = season.content_id;
  const available = useUnavailableEpisodesAvailable(enabled && !!seasonId && !!seriesId);
  const state = useQuery({
    queryKey: requestKeys.seasonState(seriesId, seasonId, libraryId),
    queryFn: ({ signal }) =>
      v2("GET /api/v2/catalog/items/{id}/request-state", {
        path: { id: seasonId },
        query: libraryId ? { library_id: String(libraryId) } : {},
        signal,
      }),
    enabled: available,
    staleTime: 0,
    refetchOnWindowFocus: true,
  });
  // An admin may have changed the numbering since this page loaded.
  const answer =
    available &&
    !state.isError &&
    (!state.isFetching || state.data?.state === "requested") &&
    state.data?.season_number === season.season_number
      ? state.data
      : undefined;
  const tmdbID = answer?.state === "requested" ? answer.tmdb_id : undefined;
  const title = usePluginTitle(tmdbID ? { media_type: "series", tmdb_id: tmdbID } : undefined, {
    enabled: Boolean(tmdbID),
    refetchStatus: false,
  });
  const covering =
    answer &&
    title?.records.filter((one) => isOpenRecord(one) && coversSeason(one, answer.season_number));
  const record = covering?.find((one) => one.mine) ?? covering?.[0];
  const follow = useRequestFollow(
    tmdbID && title?.requestable && record?.mine === false && answer?.requested_by_viewer === false
      ? { media_type: "series", tmdb_id: tmdbID }
      : undefined,
    answer?.following,
    seasonId,
  );
  if (follow) return { kind: "followable", ...follow, pending: follow.pending || state.isFetching };
  if (answer?.state === "requested") {
    return { kind: "requested", label: record && recordText(t, record) };
  }
  const body = answer?.request;
  if (
    answer?.state !== "requestable" ||
    !body ||
    body.seasons?.length !== 1 ||
    body.seasons[0] !== answer.season_number ||
    body.catalog_season_id !== seasonId
  ) {
    return { kind: "none" };
  }
  const target: RequestActionTarget = {
    type: "create",
    mediaType: "series",
    tmdbID: body.tmdb_id,
    title: body.title ?? "",
    seasons: body.seasons,
    catalogSeasonID: body.catalog_season_id,
  };
  return {
    kind: "requestable",
    pending: controls.isPending(target),
    request: () => controls.start(target),
  };
}
