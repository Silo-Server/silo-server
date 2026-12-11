import {
  hashKey,
  useQuery,
  useQueryClient,
  type FetchStatus,
  type QueryClient,
} from "@tanstack/react-query";
import { useCallback, useEffect, useState } from "react";

import type {
  EpisodeListItem,
  EpisodesResponse,
  FileVersion,
  ItemDetail,
  MangaSeriesFiles,
  SeasonDetailResponse,
  SeasonsResponse,
} from "@/api/types";
import {
  catalogItemDetailFromV2,
  episodeFromV2,
  fileVersionFromV2,
  mangaFilesFromV2,
  seasonFromV2,
} from "@/api/v2/catalog";
import { v2 } from "@/api/v2/request";
import type { components } from "@/api/v2/schema";
import { artworkQuery, type ArtworkSurface } from "@/lib/artworkWidths";
import { formatIsoLocalDate } from "@/lib/datetime";
import { catalogKeys } from "./keys";

type ReadOptions = Pick<RequestInit, "signal"> | undefined;

function signalOf(options: ReadOptions): AbortSignal | undefined {
  return options?.signal ?? undefined;
}

function libraryQuery(libraryId?: number): { library_id?: string } {
  return libraryId ? { library_id: String(libraryId) } : {};
}

export async function fetchCatalogItemDetail(
  id: string,
  libraryId?: number,
  options?: ReadOptions,
  surface: Extract<ArtworkSurface, "detail" | "onDeck"> = "detail",
): Promise<ItemDetail> {
  const detail = await v2("GET /api/v2/catalog/items/{id}", {
    path: { id },
    query: { ...libraryQuery(libraryId), ...artworkQuery(surface) },
    signal: signalOf(options),
  });
  return catalogItemDetailFromV2(detail);
}

export async function fetchCatalogItemVersions(
  id: string,
  options?: ReadOptions,
): Promise<FileVersion[]> {
  const versions = await v2("GET /api/v2/catalog/items/{id}/versions", {
    path: { id },
    signal: signalOf(options),
  });
  return versions.items.map(fileVersionFromV2);
}

export async function fetchCatalogItemEpisodes(
  id: string,
  libraryId?: number,
  options?: ReadOptions,
): Promise<EpisodesResponse> {
  const episodes = await v2("GET /api/v2/catalog/items/{id}/episodes", {
    path: { id },
    query: { ...libraryQuery(libraryId), ...artworkQuery("episodes") },
    signal: signalOf(options),
  });
  return { episodes: episodes.items.map(episodeFromV2) };
}

export async function fetchCatalogItemUnavailableEpisodes(
  id: string,
  libraryId?: number,
  options?: ReadOptions,
): Promise<EpisodesResponse> {
  const episodes = await v2("GET /api/v2/catalog/items/{id}/unavailable-episodes", {
    path: { id },
    query: { ...libraryQuery(libraryId), ...artworkQuery("episodes") },
    signal: signalOf(options),
  });
  return { episodes: episodes.items.map(episodeFromV2) };
}

export async function fetchCatalogSeriesSeasons(
  seriesId: string,
  libraryId?: number,
  options?: ReadOptions,
): Promise<SeasonsResponse> {
  const seasons = await v2("GET /api/v2/catalog/series/{id}/seasons", {
    path: { id: seriesId },
    query: { ...libraryQuery(libraryId), ...artworkQuery("seasons") },
    signal: signalOf(options),
  });
  return { seasons: seasons.items.map(seasonFromV2) };
}

export async function fetchCatalogSeasonDetail(
  seriesId: string,
  seasonNum: number,
  libraryId?: number,
  options?: ReadOptions,
): Promise<SeasonDetailResponse> {
  const season = await v2("GET /api/v2/catalog/series/{id}/seasons/{num}", {
    path: { id: seriesId, num: seasonNum },
    query: { ...libraryQuery(libraryId), ...artworkQuery("detail") },
    signal: signalOf(options),
  });
  return { season: seasonFromV2(season) };
}

export async function fetchCatalogSeasonEpisodes(
  seriesId: string,
  seasonNum: number,
  libraryId?: number,
  options?: ReadOptions,
  surface: Extract<ArtworkSurface, "episodes" | "upNext"> = "episodes",
): Promise<EpisodesResponse> {
  const episodes = await v2("GET /api/v2/catalog/series/{id}/seasons/{num}/episodes", {
    path: { id: seriesId, num: seasonNum },
    query: { ...libraryQuery(libraryId), ...artworkQuery(surface) },
    signal: signalOf(options),
  });
  return { episodes: episodes.items.map(episodeFromV2) };
}

export function useCatalogItemDetail(id: string | undefined, libraryId?: number) {
  return useQuery({
    queryKey: catalogKeys.itemDetail(id!, libraryId),
    queryFn: ({ signal }) => fetchCatalogItemDetail(id!, libraryId, { signal }),
    enabled: !!id,
  });
}

/**
 * Reads an item's detail from the server whatever the cache holds, and returns
 * the item only once that read has landed; from then on it follows the cache.
 * A cached copy can predate a write: an unobserved query isn't refetched when
 * invalidated, so a stale copy renders while the reopening refetch runs.
 */
export function useFreshCatalogItemDetail(id: string, libraryId?: number) {
  const queryClient = useQueryClient();
  const queryHash = hashKey(catalogKeys.itemDetail(id, libraryId));
  const [read, setRead] = useState<{ queryHash: string; error: unknown }>();
  const current = read?.queryHash === queryHash ? read : undefined;
  const { data, fetchStatus, refetch } = useCatalogItemDetail(id, libraryId);

  // Only a server response counts: a cache update is a manual success, and a
  // cancelled fetch reverts without one. Once the item is shown it stays.
  useEffect(
    () =>
      queryClient.getQueryCache().subscribe((event) => {
        if (event.type !== "updated" || event.query.queryHash !== queryHash) return;
        const { action } = event;
        if (action.type === "success" && !action.manual) {
          setRead({ queryHash, error: null });
        } else if (action.type === "error") {
          setRead((prev) =>
            prev?.queryHash === queryHash && prev.error === null
              ? prev
              : { queryHash, error: action.error },
          );
        }
      }),
    [queryClient, queryHash],
  );

  // Read on opening, replacing a read already running: it may have started
  // before a write that has since landed.
  useEffect(() => {
    void refetch();
  }, [queryHash, refetch]);

  // Read again when another caller cancels the read before it lands.
  const waiting = current === undefined;
  useEffect(() => {
    const live = queryClient.getQueryCache().get(queryHash)?.state.fetchStatus;
    if (waiting && fetchStatus === "idle" && live === "idle") void refetch();
  }, [queryClient, queryHash, waiting, fetchStatus, refetch]);

  return {
    item: current?.error === null ? data : undefined,
    error: current?.error ?? null,
    retry: () => setRead(undefined),
  };
}

export function useCatalogItemVersions(id: string | undefined) {
  return useQuery({
    queryKey: catalogKeys.itemVersions(id!),
    queryFn: ({ signal }) => fetchCatalogItemVersions(id!, { signal }),
    enabled: !!id,
  });
}

export async function fetchMangaSeriesFiles(
  id: string,
  options?: ReadOptions,
): Promise<MangaSeriesFiles> {
  const files = await v2("GET /api/v2/catalog/items/{id}/manga-files", {
    path: { id },
    signal: signalOf(options),
  });
  return mangaFilesFromV2(files);
}

// useMangaSeriesFiles backs the series "View Details" dialog; enabled defers
// the fetch until the dialog actually opens.
export function useMangaSeriesFiles(id: string | undefined, enabled: boolean) {
  return useQuery({
    queryKey: [...catalogKeys.itemDetail(id!), "manga-files"],
    queryFn: ({ signal }) => fetchMangaSeriesFiles(id!, { signal }),
    enabled: !!id && enabled,
  });
}

/** What getUnavailableEpisodesCapability reports. */
interface UnavailableEpisodesSupport {
  /** The server lists a season's episodes that have no file and answers season request states. */
  episodes: boolean;
  /** It also lists a series' seasons that have no file (listCatalogItemUnavailableSeasons). */
  seasons: boolean;
}

const NO_UNAVAILABLE_SUPPORT: UnavailableEpisodesSupport = { episodes: false, seasons: false };

/** Whether the server lists a season's episodes, and a series' seasons, that have no file. */
async function fetchUnavailableEpisodesSupport(
  options?: ReadOptions,
): Promise<UnavailableEpisodesSupport> {
  const capability = await v2("GET /api/v2/capabilities/unavailable-episodes", {
    signal: signalOf(options),
  });
  const episodes = capability.state === "available";
  return { episodes, seasons: episodes && capability.unavailable_seasons === true };
}

/**
 * Whether a read with no answer yet is actually under way. A read that the
 * browser being offline has paused counts as settled, so a page does not hold
 * its content behind a skeleton until the connection returns.
 */
function readInFlight(query: { isPending: boolean; fetchStatus: FetchStatus }): boolean {
  return query.isPending && query.fetchStatus === "fetching";
}

/**
 * What the server offers of the unavailable-episodes feature, and whether
 * the read is still out. Reads the capability only while enabled, and answers
 * nothing while the last read failed.
 */
function useUnavailableEpisodesCapability(enabled: boolean): {
  support: UnavailableEpisodesSupport;
  pending: boolean;
} {
  const capability = useQuery({
    queryKey: catalogKeys.unavailableEpisodesCapability(),
    queryFn: ({ signal }) => fetchUnavailableEpisodesSupport({ signal }),
    staleTime: 60 * 1000,
    enabled,
  });
  const pending = enabled && readInFlight(capability);
  // TanStack keeps the cached answer when a refresh fails; the server may
  // have changed since, so a failed read counts as no support for either.
  if (!enabled || capability.isError || !capability.data) {
    return { support: NO_UNAVAILABLE_SUPPORT, pending };
  }
  return { support: capability.data, pending };
}

/**
 * Whether the server lists unavailable episodes and answers season request
 * states. Reads the capability only while enabled, and answers no while the
 * last read failed.
 */
export function useUnavailableEpisodesAvailable(enabled: boolean): boolean {
  return useUnavailableEpisodesCapability(enabled).support.episodes;
}

/** A season of a series that no library has a file for (listCatalogItemUnavailableSeasons). */
export type UnavailableSeason = components["schemas"]["UnavailableSeason"];

const NO_UNAVAILABLE_SEASONS: UnavailableSeason[] = [];

/**
 * A series' seasons the library has none of, missing or upcoming as of the
 * viewer's local date. Empty when the server does not offer the list and when
 * the list fails: the season row then shows only the seasons the library has.
 * Pending while the capability read, or a supporting server's list, is still
 * out, so a page can wait rather than redraw once the list arrives; a read
 * paused while offline is not pending.
 */
export function useCatalogSeriesUnavailableSeasons(
  seriesId: string | undefined,
  libraryId?: number,
): { seasons: UnavailableSeason[]; pending: boolean } {
  const { support, pending: capabilityPending } = useUnavailableEpisodesCapability(!!seriesId);
  const today = formatIsoLocalDate(new Date());
  const list = useQuery({
    queryKey: catalogKeys.seriesUnavailableSeasons(seriesId!, today, libraryId),
    queryFn: async ({ signal }) => {
      const seasons = await v2("GET /api/v2/catalog/items/{id}/unavailable-seasons", {
        path: { id: seriesId! },
        query: { ...libraryQuery(libraryId), ...artworkQuery("seasons"), today },
        signal,
      });
      // A later server may add states; the row only knows how to show these.
      return seasons.items.filter(
        (season) => season.state === "missing" || season.state === "upcoming",
      );
    },
    enabled: !!seriesId && support.seasons,
  });
  if (!support.seasons || list.isError) {
    return { seasons: NO_UNAVAILABLE_SEASONS, pending: capabilityPending };
  }
  return { seasons: list.data ?? NO_UNAVAILABLE_SEASONS, pending: readInFlight(list) };
}

const NO_UNAVAILABLE_EPISODES: EpisodeListItem[] = [];

/**
 * A season's dated episodes with no file: those still to air and the aired
 * ones missing. Empty when the server does not offer the list, and when the
 * list fails, even if an earlier answer is cached: the cards are extra, and a
 * stale one would offer a request the season may no longer need.
 */
export function useCatalogItemUnavailableEpisodes(
  id: string | undefined,
  libraryId?: number,
): EpisodeListItem[] {
  const available = useUnavailableEpisodesAvailable(!!id);
  const list = useQuery({
    queryKey: catalogKeys.itemUnavailableEpisodes(id!, libraryId),
    queryFn: ({ signal }) => fetchCatalogItemUnavailableEpisodes(id!, libraryId, { signal }),
    enabled: !!id && available,
  });
  if (!available || list.isError) return NO_UNAVAILABLE_EPISODES;
  return list.data?.episodes ?? NO_UNAVAILABLE_EPISODES;
}

export function useCatalogItemEpisodes(id: string | undefined, libraryId?: number) {
  return useQuery({
    queryKey: catalogKeys.itemEpisodes(id!, libraryId),
    queryFn: ({ signal }) => fetchCatalogItemEpisodes(id!, libraryId, { signal }),
    enabled: !!id,
  });
}

/**
 * Warms an item's detail query ahead of opening it. It keeps the app's retry
 * policy: an item page opened while this is still running joins this request.
 */
export function prefetchCatalogItemDetail(
  queryClient: QueryClient,
  id: string,
  libraryId?: number,
): Promise<void> {
  return queryClient.prefetchQuery({
    queryKey: catalogKeys.itemDetail(id, libraryId),
    queryFn: ({ signal }) => fetchCatalogItemDetail(id, libraryId, { signal }),
  });
}

/**
 * Returns a callback that warms a season detail page (item detail + episodes),
 * so opening it from a series page renders without a request waterfall.
 * Prefetches are no-ops while the cached data is fresh.
 */
export function usePrefetchCatalogSeason(libraryId?: number) {
  const queryClient = useQueryClient();
  return useCallback(
    (seasonId: string) =>
      Promise.all([
        prefetchCatalogItemDetail(queryClient, seasonId, libraryId),
        queryClient.prefetchQuery({
          queryKey: catalogKeys.itemEpisodes(seasonId, libraryId),
          queryFn: ({ signal }) => fetchCatalogItemEpisodes(seasonId, libraryId, { signal }),
        }),
      ]),
    [queryClient, libraryId],
  );
}

export function useCatalogSeriesSeasons(seriesId: string | undefined, libraryId?: number) {
  return useQuery({
    queryKey: catalogKeys.seriesSeasons(seriesId!, libraryId),
    queryFn: ({ signal }) => fetchCatalogSeriesSeasons(seriesId!, libraryId, { signal }),
    enabled: !!seriesId,
  });
}

export function useCatalogSeasonDetail(
  seriesId: string | undefined,
  seasonNum: number,
  libraryId?: number,
) {
  return useQuery({
    queryKey: catalogKeys.seasonDetail(seriesId!, seasonNum, libraryId),
    queryFn: ({ signal }) => fetchCatalogSeasonDetail(seriesId!, seasonNum, libraryId, { signal }),
    select: (data) => data.season,
    enabled: !!seriesId && seasonNum >= 0,
  });
}

export function useCatalogSeasonEpisodes(
  seriesId: string | undefined,
  seasonNum: number,
  libraryId?: number,
) {
  return useQuery({
    queryKey: catalogKeys.seasonEpisodes(seriesId!, seasonNum, libraryId),
    queryFn: ({ signal }) =>
      fetchCatalogSeasonEpisodes(seriesId!, seasonNum, libraryId, { signal }),
    enabled: !!seriesId && seasonNum >= 0,
  });
}
