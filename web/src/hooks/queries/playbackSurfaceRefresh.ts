import type { Query, QueryClient, QueryFilters } from "@tanstack/react-query";
import { isLibraryLayoutQueryKey } from "@/lib/queryInvalidation";
import { mayHaveChanged, type ChangedTitles } from "./homeRowRefresh";
import {
  catalogKeys,
  historyKeys,
  isTitlePageRecapKey,
  personKeys,
  progressKeys,
  recKeys,
  sectionKeys,
  watchCompanionKeys,
} from "./keys";

const playbackSurfaceFilters = (titles: ChangedTitles): QueryFilters[] => [
  { queryKey: catalogKeys.all },
  { queryKey: progressKeys.all },
  { queryKey: historyKeys.all },
  { queryKey: recKeys.all },
  { queryKey: personKeys.all },
  {
    queryKey: sectionKeys.homeItemsRoot(),
    predicate: (query) => mayHaveChanged(query, titles),
  },
  {
    queryKey: sectionKeys.libraryRoot(),
    predicate: (query) => !isLibraryLayoutQueryKey(query.queryKey),
  },
  {
    queryKey: watchCompanionKeys.reads(),
    predicate: (query) => isTitlePageRecapKey(query.queryKey),
  },
];

/**
 * Marks playback-derived surfaces stale so the next mounted screen revalidates
 * continue-watching and related rows without a full app refresh. titles are
 * the ones whose Home cards the plays can change (titlesChangedByPlay).
 */
export async function invalidatePlaybackSurfaceQueries(
  queryClient: QueryClient,
  titles: ChangedTitles,
) {
  await Promise.all(
    playbackSurfaceFilters(titles).map((filters) => queryClient.invalidateQueries(filters)),
  );
}

const isFirstFetch = (query: Query) =>
  query.state.data === undefined && query.state.fetchStatus === "fetching";

/**
 * Re-reads playback-derived surfaces after a write has landed. A first fetch
 * still in flight may have read before the write, and invalidating it would
 * reuse that fetch, so it is cancelled and started again.
 */
export async function refreshPlaybackSurfaceQueries(
  queryClient: QueryClient,
  titles: ChangedTitles,
) {
  await Promise.all(
    playbackSurfaceFilters(titles).map((filters) =>
      queryClient.cancelQueries({
        ...filters,
        predicate: (query) => isFirstFetch(query) && (filters.predicate?.(query) ?? true),
      }),
    ),
  );
  await invalidatePlaybackSurfaceQueries(queryClient, titles);
}
