import { useEffect } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import type { QueryClient } from "@tanstack/react-query";
import { mediaSurfaceKeys, sectionKeys } from "@/hooks/queries/keys";
import {
  activeSectionQueryMatchesLibrary,
  isBooksHomeQueryKey,
  isLibraryLayoutQueryKey,
} from "@/lib/queryInvalidation";

export function useSectionRefreshSignal() {
  return useQuery({
    queryKey: mediaSurfaceKeys.refreshSignal(),
    queryFn: () => 0,
    initialData: 0,
    staleTime: Number.POSITIVE_INFINITY,
    gcTime: Number.POSITIVE_INFINITY,
  });
}

export function bumpHomeRefreshSignal(queryClient: QueryClient) {
  queryClient.setQueryData<number>(
    mediaSurfaceKeys.refreshSignal(),
    (current) => (current ?? 0) + 1,
  );
}

/**
 * The shortest time between two section refreshes that catalog events cause. A
 * metadata refresh or scan sends events for as long as it runs, and each
 * refresh reads every row of an open Home again.
 */
export const CATALOG_SECTION_REFRESH_GAP_MS = 10_000;

interface CatalogSectionRefresh {
  /** Section pages whose rows are still loading. */
  loads: number;
  nextAt: number;
  /** The libraries a waiting refresh covers; undefined stands for all of them. */
  owed: Set<number | undefined>;
  timer?: ReturnType<typeof setTimeout>;
}

const catalogSectionRefreshes = new WeakMap<QueryClient, CatalogSectionRefresh>();

function catalogSectionRefresh(queryClient: QueryClient): CatalogSectionRefresh {
  let refresh = catalogSectionRefreshes.get(queryClient);
  if (!refresh) {
    refresh = { loads: 0, nextAt: 0, owed: new Set() };
    catalogSectionRefreshes.set(queryClient, refresh);
  }
  return refresh;
}

/**
 * Refreshes Home and the library pages for a catalog event whose caller has
 * already marked their rows stale. The refresh signal restarts a page from its
 * first row, so while a stream of events outpaced the page its lower rows
 * never loaded. An event that arrives while a page is still loading its rows,
 * or soon after the last such refresh, waits; every event that waits shares
 * one refresh. Changes the viewer made, and changes to what they may see, use
 * bumpHomeRefreshSignal, which never waits.
 */
export function refreshSectionsForCatalogEvent(queryClient: QueryClient, libraryId?: number) {
  const refresh = catalogSectionRefresh(queryClient);
  if (refresh.loads === 0 && refresh.owed.size === 0 && Date.now() >= refresh.nextAt) {
    refreshStaleSections(queryClient, refresh, [libraryId]);
    return;
  }
  refresh.owed.add(libraryId);
  armOwedRefresh(queryClient, refresh);
}

function refreshStaleSections(
  queryClient: QueryClient,
  refresh: CatalogSectionRefresh,
  libraryIds: ReadonlyArray<number | undefined>,
) {
  refresh.nextAt = Date.now() + CATALOG_SECTION_REFRESH_GAP_MS;
  // A row read that began before an event and landed after it counts as fresh,
  // so mark the rows again.
  void queryClient.invalidateQueries({
    queryKey: sectionKeys.all,
    refetchType: "none",
    predicate: ({ queryKey }) =>
      queryKey[1] === "home" ||
      (!isLibraryLayoutQueryKey(queryKey) &&
        libraryIds.some((id) => activeSectionQueryMatchesLibrary(queryKey, id))),
  });
  // A row is read again on the signal, and the home of a books library by its own query.
  void queryClient.refetchQueries({
    queryKey: sectionKeys.libraryRoot(),
    type: "active",
    predicate: ({ queryKey }) =>
      isBooksHomeQueryKey(queryKey) &&
      libraryIds.some((id) => activeSectionQueryMatchesLibrary(queryKey, id)),
  });
  bumpHomeRefreshSignal(queryClient);
}

function armOwedRefresh(queryClient: QueryClient, refresh: CatalogSectionRefresh) {
  if (refresh.owed.size === 0 || refresh.loads > 0 || refresh.timer !== undefined) return;
  refresh.timer = setTimeout(
    () => {
      refresh.timer = undefined;
      // A page began loading meanwhile; the end of that load arms this again.
      if (refresh.loads > 0) return;
      const libraryIds = [...refresh.owed];
      refresh.owed.clear();
      refreshStaleSections(queryClient, refresh, libraryIds);
    },
    Math.max(0, refresh.nextAt - Date.now()),
  );
}

/** Makes refreshes for catalog events wait while a page still loads its rows. */
export function useHoldCatalogRefreshWhile(loading: boolean) {
  const queryClient = useQueryClient();
  useEffect(() => {
    if (!loading) return;
    const refresh = catalogSectionRefresh(queryClient);
    refresh.loads += 1;
    return () => {
      refresh.loads -= 1;
      armOwedRefresh(queryClient, refresh);
    };
  }, [loading, queryClient]);
}
