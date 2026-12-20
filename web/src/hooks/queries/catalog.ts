import { useEffect, useMemo, useState } from "react";
import { useQueries, useQuery, useQueryClient, type Query } from "@tanstack/react-query";

import type { CatalogFiltersResponse, CatalogResponse } from "@/api/types";
import { catalogFiltersFromV2, catalogItemFromV2 } from "@/api/v2/catalog";
import { v2, V2ProblemError, type V2Body, type V2Query, type V2Result } from "@/api/v2/request";
import type { CatalogParams } from "@/hooks/queries/keys";
import { catalogKeys } from "@/hooks/queries/keys";
import { artworkQuery, type ArtworkWidthQuery } from "@/lib/artworkWidths";
import { createEmptyQueryDefinition, type CatalogSource } from "@/api/types";
import {
  buildCatalogApiSearchParams,
  catalogSourceAllowsOverlay,
  type CatalogSearchState,
} from "@/pages/catalogSearchParams";

// Search-as-you-type creates a distinct query key for every settled input.
// Keep enough history for a quick correction/backspace without retaining ten
// minutes of poster-heavy responses, and never automatically replay a timed
// out interactive search against PostgreSQL.
const INTERACTIVE_SEARCH_GC_TIME_MS = 30_000;

function catalogQueryFingerprint(state: CatalogSearchState): string {
  return JSON.stringify([state.query_definition, state.sort_from_server, state.explicit_sort]);
}

function catalogParamsForKey(
  state: CatalogSearchState,
  limit: number,
  includeTotal: boolean,
): CatalogParams {
  return {
    source: state.source,
    q: state.q,
    title: state.title,
    scope: state.scope,
    section_id: state.section_id,
    library_id: state.library_id,
    collection_id: state.collection_id,
    person_id: state.person_id,
    type: state.type_override ?? state.query_definition.media_scope,
    uses_source_order: state.uses_source_order,
    query_fingerprint: catalogQueryFingerprint(state),
    include_total: includeTotal,
    limit,
  };
}

const MAX_CATALOG_SEEK = 10_000_000;

type CatalogScopeQuery = V2Query<"GET /api/v2/catalog/filters">;

/**
 * The scope a facet document is computed over: the same source and ids the
 * browse sends, minus the overlay (search text, sort, rule groups) that the
 * facet endpoints ignore. Derived from the browse parameters so the two stay
 * in step.
 */
function catalogScopeQuery(state: CatalogSearchState): CatalogScopeQuery {
  const params = buildCatalogApiSearchParams(state);
  const source = params.get("source") as CatalogScopeQuery["source"];
  const scope = params.get("scope") as CatalogScopeQuery["scope"];
  return {
    source: source ?? undefined,
    scope: scope ?? undefined,
    section_id: params.get("section_id") ?? undefined,
    library_id: params.get("library_id") ?? undefined,
    collection_id: params.get("collection_id") ?? undefined,
    person_id: params.get("person_id") ?? undefined,
    type: params.get("type") ?? undefined,
  };
}

interface CatalogPage extends CatalogResponse {
  section_paging?: string;
  next_cursor?: string;
  search_diagnostics?: V2Result<"POST /api/v2/catalog/query">["search_diagnostics"];
  /**
   * The artwork widths this page was read with. The server binds them into
   * the page's cursors, so a page continuing from them must send them again.
   */
  artwork: ArtworkWidthQuery;
}

export async function fetchCatalogPage(
  state: CatalogSearchState,
  limit: number,
  offset: number,
  options?: Pick<RequestInit, "signal"> & { artwork?: ArtworkWidthQuery },
  includeTotal = true,
  snapshot?: string,
  nextCursor?: string,
): Promise<CatalogPage> {
  if (!Number.isInteger(offset) || offset < 0 || offset > MAX_CATALOG_SEEK) {
    throw new RangeError("Narrow your filters or search to browse beyond this result window.");
  }
  const params = buildCatalogApiSearchParams(state);
  const overlay = catalogSourceAllowsOverlay(state.source);
  const body: V2Body<"POST /api/v2/catalog/query"> = {
    ...catalogScopeQuery(state),
    match: overlay ? state.query_definition.match : undefined,
    groups: overlay ? state.query_definition.groups : undefined,
    sort: params.get("sort") ?? undefined,
    order: (params.get("order") as "asc" | "desc" | null) ?? undefined,
    q: params.get("q") ?? undefined,
    query_limit: params.has("query_limit") ? Number(params.get("query_limit")) : undefined,
    limit,
    skip_total: includeTotal ? undefined : true,
    cursor: nextCursor || snapshot,
    seek: nextCursor ? undefined : offset > 0 || snapshot !== undefined ? offset : undefined,
  };
  const artwork = options?.artwork ?? artworkQuery("grid");
  const result = await v2("POST /api/v2/catalog/query", {
    body,
    query: artwork,
    signal: options?.signal ?? undefined,
  });
  return {
    artwork,
    items: result.items.map(catalogItemFromV2),
    total: result.total,
    total_exact: result.total_exact,
    search_diagnostics: result.search_diagnostics,
    has_more: result.page?.has_more ?? false,
    next_cursor: result.page?.next_cursor || undefined,
    snapshot: result.window_cursor,
    section_paging: result.section_paging,
    title: state.title,
    effective_sort: result.effective_sort
      ? {
          ...result.effective_sort,
          field: result.effective_sort.field as NonNullable<
            CatalogResponse["effective_sort"]
          >["field"],
          order: result.effective_sort.order as "asc" | "desc",
        }
      : undefined,
  };
}

/** The most items one `POST /api/v2/catalog/query` page may ask for (its `limit` maximum). */
const MAX_CATALOG_PAGE = 100;

/**
 * The items `state` lists, up to `max` (every one when `max` is omitted), read
 * a page of at most `MAX_CATALOG_PAGE` at a time through the response cursor.
 * Every page asks for the same `limit` and artwork widths: a cursor is bound
 * to the ones it was issued for, and a page may come back short with more to
 * follow.
 */
export async function fetchCatalogItems(
  state: CatalogSearchState,
  options: { max?: number; signal?: AbortSignal } = {},
): Promise<CatalogPage["items"]> {
  const { max = Number.POSITIVE_INFINITY, signal } = options;
  const limit = Math.min(MAX_CATALOG_PAGE, max);
  const artwork = artworkQuery("grid");
  const items: CatalogPage["items"] = [];
  let cursor: string | undefined;
  do {
    const page = await fetchCatalogPage(
      state,
      limit,
      0,
      { signal, artwork },
      false,
      undefined,
      cursor,
    );
    items.push(...page.items);
    cursor = page.has_more ? page.next_cursor : undefined;
  } while (cursor && items.length < max);
  return items.slice(0, max);
}

async function fetchCatalogFilters(
  state: CatalogSearchState,
  options?: Pick<RequestInit, "signal">,
  requestOptions: { includeTechnical?: boolean } = {},
): Promise<CatalogFiltersResponse> {
  const filters = await v2("GET /api/v2/catalog/filters", {
    query: {
      ...catalogScopeQuery(state),
      skip_technical: requestOptions.includeTechnical === false ? true : undefined,
    },
    signal: options?.signal ?? undefined,
  });
  return catalogFiltersFromV2(filters);
}

export type CatalogFacetName =
  | "genre"
  | "studio"
  | "network"
  | "country"
  | "original_language"
  | "content_rating"
  | "author"
  | "narrator"
  | "series";

export interface CatalogFacetSearchResponse {
  matches: string[];
  /** The matches in the same order, each with its title count in scope. */
  values: { value: string; count: number }[];
  has_more: boolean;
}

export async function fetchCatalogFacetSearch(
  state: CatalogSearchState,
  facet: CatalogFacetName,
  prefix: string,
  limit: number,
  options?: Pick<RequestInit, "signal">,
): Promise<CatalogFacetSearchResponse> {
  return v2("GET /api/v2/catalog/filters/search", {
    query: { ...catalogScopeQuery(state), facet, q: prefix, limit },
    signal: options?.signal ?? undefined,
  });
}

export function createCatalogSearchState(
  source: CatalogSource,
  patch: Partial<CatalogSearchState> = {},
): CatalogSearchState {
  return {
    source,
    query_definition: createEmptyQueryDefinition(),
    ...patch,
  };
}

export function useCatalogWindow(
  state: CatalogSearchState,
  options: {
    limit?: number;
    visibleRange?: [number, number];
    includeTotal?: boolean;
    enabled?: boolean;
  } = {},
) {
  const queryClient = useQueryClient();
  const limit = options.limit ?? 60;
  const includeTotal = options.includeTotal ?? true;
  const enabled = options.enabled ?? true;
  const isInteractiveSearch = state.source === "query" && Boolean(state.q);
  const page0Params = catalogParamsForKey(state, limit, includeTotal);
  const remainingPageParams = catalogParamsForKey(state, limit, false);
  const visibleRange = options.visibleRange ?? [0, limit - 1];
  const bufferPages = state.source === "query" && state.q ? 0 : 1;
  const visibleStartPage = Math.max(0, Math.floor(visibleRange[0] / limit));
  const visibleEndPage = Math.floor(visibleRange[1] / limit);
  const startPage = Math.max(0, visibleStartPage - bufferPages);
  const endPage = visibleEndPage + bufferPages;
  const page0Key = catalogKeys.list({ ...page0Params, limit, offset: 0 });

  // Fetch page 0 separately so its root window cursor is available
  // synchronously for subsequent page queries, preventing duplicate items
  // when new items are added between page fetches (e.g. during a scan).
  const page0Result = useQuery({
    queryKey: page0Key,
    queryFn: ({ signal }: { signal: AbortSignal }) =>
      fetchCatalogPage(state, limit, 0, { signal }, includeTotal),
    staleTime: 10 * 60 * 1000,
    ...(isInteractiveSearch
      ? { gcTime: INTERACTIVE_SEARCH_GC_TIME_MS, retry: false as const }
      : {}),
    enabled,
    placeholderData: isInteractiveSearch ? (previousData) => previousData : undefined,
  });

  const snapshot = page0Result.data?.snapshot;
  // Page 0's snapshot cursor is bound to the widths page 0 was read with, so
  // every later page sends those, not widths recomputed after a resize or a
  // late images capability.
  const artwork = page0Result.data?.artwork;
  const canFetchRemainingPages =
    enabled && page0Result.data !== undefined && !page0Result.isPlaceholderData;

  const lastKnownPage =
    page0Result.data?.total_exact === true
      ? Math.max(0, Math.ceil(page0Result.data.total / limit) - 1)
      : undefined;
  const remainingPageIndices = useMemo(() => {
    const indices = new Set<number>();
    for (let page = startPage; page <= Math.min(endPage, lastKnownPage ?? endPage); page++) {
      if (page > 0) {
        indices.add(page);
      }
    }
    return Array.from(indices).sort((a, b) => a - b);
  }, [endPage, startPage, lastKnownPage]);

  const remainingPageOptions = {
    staleTime: 10 * 60 * 1000,
    ...(isInteractiveSearch
      ? { gcTime: INTERACTIVE_SEARCH_GC_TIME_MS, retry: false as const }
      : {}),
  };
  const pageKey = (pageIndex: number) =>
    pageIndex === 0
      ? page0Key
      : catalogKeys.list({ ...remainingPageParams, limit, offset: pageIndex * limit, snapshot });
  // Every page past the first is keyed by page 0's snapshot, so each page 0
  // refetch (a realtime event invalidating the list, say) re-keys them all.
  // Until a page loads under the new snapshot, show what it held under an
  // earlier one instead of dropping the grid back to skeletons.
  const earlierSnapshotPage = (pageIndex: number) => {
    let newest: Query<CatalogPage>["state"] | undefined;
    // The key without a snapshot matches this page under every snapshot.
    const samePage = catalogKeys.list({ ...remainingPageParams, limit, offset: pageIndex * limit });
    for (const query of queryClient.getQueryCache().findAll({ queryKey: samePage })) {
      const { state } = query as Query<CatalogPage>;
      if (
        state.data !== undefined &&
        // A background refresh can cross a grouping change without ever
        // sending an old cursor. Offsets then identify different cards.
        state.data.section_paging === page0Result.data?.section_paging &&
        state.data.snapshot !== snapshot &&
        state.dataUpdatedAt > (newest?.dataUpdatedAt ?? 0)
      ) {
        newest = state;
      }
    }
    return newest?.data;
  };
  const continuationCursor = (page: CatalogPage | undefined) =>
    snapshot !== undefined &&
    page?.snapshot === snapshot &&
    page.items.length === limit &&
    page.has_more
      ? page.next_cursor
      : undefined;
  // A continuation is cheap only where the server can start an index scan at
  // the cursor: title order over the catalog's own titles, not episodes or
  // search. Elsewhere it scans from the first row like a seek does.
  const apiParams = buildCatalogApiSearchParams(state);
  const continuationIsIndexed =
    state.source === "query" &&
    !state.q &&
    apiParams.get("type") !== "episode" &&
    (apiParams.get("sort") ?? page0Result.data?.effective_sort?.field) === "title";
  // Reuse a completed previous page. Where continuations are cheap, a jump
  // seeks only for the first visible page and each later window page waits
  // for the one before it; elsewhere every page of a jump seeks in parallel.
  const fetchRemainingPage = async (pageIndex: number, signal: AbortSignal) => {
    const previous = queryClient.getQueryState<CatalogPage>(pageKey(pageIndex - 1));
    let nextCursor: string | undefined;
    if (
      previous?.status === "success" &&
      previous.fetchStatus === "idle" &&
      !previous.isInvalidated
    ) {
      nextCursor = continuationCursor(previous.data);
    } else if (
      continuationIsIndexed &&
      pageIndex > visibleStartPage &&
      remainingPageIndices.includes(pageIndex - 1) &&
      (previous === undefined ||
        previous.status === "pending" ||
        previous.fetchStatus === "fetching")
    ) {
      nextCursor = continuationCursor(await awaitPage(pageIndex - 1, signal));
    }
    return fetchCatalogPage(
      state,
      limit,
      pageIndex * limit,
      { signal, artwork },
      false,
      snapshot,
      nextCursor,
    );
  };
  // Joins the previous page's request (or starts it); resolves undefined when
  // it fails, so the caller seeks instead.
  const awaitPage = (pageIndex: number, signal: AbortSignal) => {
    const previous = queryClient
      .fetchQuery({
        ...remainingPageOptions,
        queryKey: pageKey(pageIndex),
        queryFn: ({ signal: previousSignal }) => fetchRemainingPage(pageIndex, previousSignal),
      })
      .catch(() => undefined);
    const aborted = new Promise<never>((_, reject) => {
      if (signal.aborted) reject(signal.reason);
      signal.addEventListener("abort", () => reject(signal.reason), { once: true });
    });
    return Promise.race([previous, aborted]);
  };
  // The page above a jump can't continue from anything, so it seeks too; when
  // the rest of the jump seeks once, start it after the first visible page
  // settles rather than alongside it.
  const firstVisiblePage = queryClient.getQueryState(pageKey(visibleStartPage));
  const firstVisiblePageSettled =
    !remainingPageIndices.includes(visibleStartPage) ||
    (firstVisiblePage !== undefined && firstVisiblePage.status !== "pending");

  const remainingResults = useQueries({
    queries: remainingPageIndices.map((pageIndex) => {
      return {
        queryKey: pageKey(pageIndex),
        queryFn: ({ signal }: { signal: AbortSignal }) => fetchRemainingPage(pageIndex, signal),
        ...remainingPageOptions,
        placeholderData: () => earlierSnapshotPage(pageIndex),
        enabled:
          canFetchRemainingPages &&
          (!continuationIsIndexed || pageIndex >= visibleStartPage || firstVisiblePageSettled),
      };
    }),
  });

  const title = page0Result.data?.title ?? state.title;
  const isLoading = page0Result.isLoading;
  const failedVisibleResults = remainingResults.filter((result, queryIndex) => {
    const pageIndex = remainingPageIndices[queryIndex];
    return (
      pageIndex !== undefined &&
      pageIndex >= visibleStartPage &&
      pageIndex <= visibleEndPage &&
      (result.isError || (result.isPaused && result.data === undefined))
    );
  });
  const failedPage = failedVisibleResults.find((result) => result.isError);
  const isPagePaused = failedVisibleResults.some((result) => result.isPaused);

  const pageResults = useMemo(() => {
    const map = new Map<number, CatalogResponse>();
    if (page0Result.data) {
      map.set(0, page0Result.data);
    }
    remainingPageIndices.forEach((pageIndex, queryIndex) => {
      const data = remainingResults[queryIndex]?.data;
      if (data) {
        map.set(pageIndex, data);
      }
    });
    return map;
  }, [page0Result.data, remainingPageIndices, remainingResults]);

  const pages = useMemo(() => {
    const map = new Map<number, CatalogResponse["items"]>();
    pageResults.forEach((page, pageIndex) => {
      map.set(pageIndex, page.items);
    });
    return map;
  }, [pageResults]);

  const estimateKey = JSON.stringify({
    source: state.source,
    q: state.q,
    title: state.title,
    scope: state.scope,
    section_id: state.section_id,
    library_id: state.library_id,
    collection_id: state.collection_id,
    person_id: state.person_id,
    type: state.type_override ?? state.query_definition.media_scope,
    query_fingerprint: catalogQueryFingerprint(state),
    limit,
  });

  const nonExactPageStats = useMemo(() => {
    let maxLoadedEnd = 0;
    let highestPageIndex = -1;
    let highestPageHasMore = false;
    pageResults.forEach((page, pageIndex) => {
      if (page.items.length > 0) {
        maxLoadedEnd = Math.max(maxLoadedEnd, pageIndex * limit + page.items.length);
      }
      if (pageIndex >= highestPageIndex) {
        highestPageIndex = pageIndex;
        highestPageHasMore = page.has_more;
      }
    });
    return { maxLoadedEnd, highestPageHasMore };
  }, [limit, pageResults]);

  // The furthest any page of this browse and snapshot has loaded. Pages
  // scrolled out of the window drop out of `pageResults`, but the titles they
  // returned still exist; a new snapshot starts over.
  const loadedEndKey = `${estimateKey}|${snapshot ?? ""}`;
  const [loadedEndMark, setLoadedEndMark] = useState({ key: loadedEndKey, end: 0 });
  const loadedEnd = Math.max(
    nonExactPageStats.maxLoadedEnd,
    loadedEndMark.key === loadedEndKey ? loadedEndMark.end : 0,
  );
  if (loadedEndMark.key !== loadedEndKey || loadedEndMark.end < loadedEnd) {
    setLoadedEndMark({ key: loadedEndKey, end: loadedEnd });
  }

  const initialEstimatedTotalItems = useMemo(() => {
    if (page0Result.data?.total_exact !== false) {
      return page0Result.data?.total ?? 0;
    }
    if (nonExactPageStats.maxLoadedEnd === 0) {
      return 0;
    }
    return nonExactPageStats.maxLoadedEnd + (nonExactPageStats.highestPageHasMore ? limit * 5 : 0);
  }, [
    limit,
    nonExactPageStats.highestPageHasMore,
    nonExactPageStats.maxLoadedEnd,
    page0Result.data?.total,
    page0Result.data?.total_exact,
  ]);

  const [estimatedTotalItems, setEstimatedTotalItems] = useState(0);

  useEffect(() => {
    setEstimatedTotalItems(0);
  }, [estimateKey]);

  useEffect(() => {
    const totalExact = page0Result.data?.total_exact !== false;
    if (totalExact) {
      setEstimatedTotalItems(page0Result.data?.total ?? 0);
      return;
    }

    if (nonExactPageStats.maxLoadedEnd === 0) {
      return;
    }

    const estimateStep = limit * 5;
    setEstimatedTotalItems((current) => {
      if (!nonExactPageStats.highestPageHasMore) {
        return nonExactPageStats.maxLoadedEnd;
      }

      const seededEstimate = current > 0 ? current : nonExactPageStats.maxLoadedEnd + estimateStep;
      const needsMoreRunway = visibleRange[1] >= seededEstimate - limit * 2;
      const expandedEstimate = needsMoreRunway ? seededEstimate + estimateStep : seededEstimate;

      return Math.max(expandedEstimate, nonExactPageStats.maxLoadedEnd);
    });
  }, [
    limit,
    nonExactPageStats.highestPageHasMore,
    nonExactPageStats.maxLoadedEnd,
    page0Result.data?.total,
    page0Result.data?.total_exact,
    visibleRange,
  ]);

  const totalItems =
    page0Result.data?.total_exact !== false
      ? (page0Result.data?.total ?? 0)
      : Math.max(estimatedTotalItems, initialEstimatedTotalItems);
  const pageQueries = [page0Result, ...remainingResults];

  return {
    data: {
      title,
      totalItems,
      totalExact: page0Result.data?.total_exact,
      // Items known to exist: the exact total when the source reports one,
      // else the end of the furthest page loaded. Unlike `totalItems`, never
      // the scroll runway estimated past it.
      knownItems:
        page0Result.data?.total_exact !== false ? (page0Result.data?.total ?? 0) : loadedEnd,
      pages,
      // Whether the first page holds the whole result. Undefined until it loads.
      firstPageComplete: page0Result.data ? !page0Result.data.has_more : undefined,
      // Collection sources report the order they actually resolved in, after
      // the viewer's saved override and the collection's configured default.
      // Absent means the collection kept its own source order.
      effectiveSort: page0Result.data?.effective_sort,
    },
    isLoading,
    isError: page0Result.isError || failedPage !== undefined,
    isPagePaused,
    // Whether a read is making progress. One paused offline isn't, and in
    // title order neither is a later page waiting on a paused one, so a retry
    // waiting for the connection doesn't leave Try again busy until reconnect.
    isFetching:
      pageQueries.some((result) => result.isFetching) &&
      !pageQueries.some((result) => result.isPaused),
    // Offline, the data library pauses the first page instead of failing it,
    // so it reports neither loading nor an error. With no page to show yet,
    // nothing is known about the result, empty or not.
    isPaused:
      page0Result.isPaused && (page0Result.data === undefined || page0Result.isPlaceholderData),
    isPlaceholderData: page0Result.isPlaceholderData,
    error: page0Result.error ?? failedPage?.error,
    // Only the first page speaks for the source itself; a later page failing
    // says nothing about whether the collection or section exists.
    sourceError: page0Result.error,
    refetch: async () => {
      if (
        state.source === "section" &&
        remainingResults.some(
          ({ error }) => error instanceof V2ProblemError && error.problemType === "invalid_cursor",
        )
      ) {
        // Positions may have changed. Don't retry rejected cursors or use
        // pages from any older snapshot as placeholders for the new grid.
        queryClient.removeQueries({
          queryKey: catalogKeys.list(remainingPageParams),
          predicate: (query) => (query.queryKey[2] as CatalogParams).offset !== 0,
        });
        // Clear the root cursor synchronously so a render during the retry
        // cannot start more requests against the rejected window.
        await queryClient.resetQueries({ queryKey: page0Key, exact: true });
        return;
      }
      // Page 0 owns the snapshot and total, so refresh it together with every
      // failed visible page. Retrying only page 0 leaves a timed-out later page
      // missing from the grid and immediately recreates the same partial view.
      await Promise.all([
        page0Result.refetch(),
        ...failedVisibleResults.map((result) => result.refetch()),
      ]);
    },
  };
}

/**
 * Whether a library holds any item at all, independent of the viewer's
 * filters, search, and browse type. Reads one unfiltered item without a total
 * so it stays cheap on large libraries; callers enable it only once their own
 * view came back empty. It lives under the catalog list key for the library,
 * so the catalog events a scan emits refresh it.
 */
export function useLibraryHasItems(libraryId: number, options: { enabled?: boolean } = {}) {
  const state = createCatalogSearchState("query", {
    library_id: libraryId,
    query_definition: { ...createEmptyQueryDefinition(), library_ids: [libraryId] },
  });
  const limit = 1;
  return useQuery({
    queryKey: catalogKeys.list({ ...catalogParamsForKey(state, limit, false), offset: 0 }),
    queryFn: ({ signal }) => fetchCatalogPage(state, limit, 0, { signal }, false),
    select: (page: CatalogPage) => page.items.length > 0,
    enabled: (options.enabled ?? true) && Number.isSafeInteger(libraryId) && libraryId > 0,
    staleTime: 60 * 1000,
  });
}

/** The letter index of a title-ordered browse; see `queryCatalogLetters`. */
export type CatalogLetters = V2Result<"POST /api/v2/catalog/letters">;
export type CatalogLetter = CatalogLetters["letters"][number];
export type CatalogLetterRun = CatalogLetters["runs"][number];

export async function fetchCatalogLetters(
  state: CatalogSearchState,
  options?: Pick<RequestInit, "signal">,
): Promise<CatalogLetters> {
  const scope = catalogScopeQuery(state);
  const order = buildCatalogApiSearchParams(state).get("order");
  return v2("POST /api/v2/catalog/letters", {
    body: {
      library_id: scope.library_id,
      type: scope.type,
      match: state.query_definition.match,
      groups: state.query_definition.groups,
      order: order === "desc" ? "desc" : "asc",
    },
    signal: options?.signal ?? undefined,
  });
}

/**
 * The letter index of a title-ordered query-source browse: how many titles
 * file under each letter and the list position of each letter's first title,
 * for an alphabetical jump bar. Keyed like the browse it indexes, so a filter
 * or order change asks again and a library refresh invalidates both.
 */
export function useCatalogLetters(state: CatalogSearchState, options: { enabled?: boolean } = {}) {
  const scope = catalogScopeQuery(state);
  return useQuery({
    queryKey: catalogKeys.letters({
      library_id: scope.library_id ? Number(scope.library_id) : undefined,
      type: scope.type,
      query_fingerprint: catalogQueryFingerprint(state),
    }),
    queryFn: ({ signal }) => fetchCatalogLetters(state, { signal }),
    enabled: (options.enabled ?? true) && state.source === "query" && !state.q,
    staleTime: 10 * 60 * 1000,
  });
}

/**
 * The exact number of titles a query-source browse matches, for a count beside
 * its filters. Order never changes which titles match, so the count is keyed
 * without the sort and read in title order, the order every executor counts
 * cheaply: a re-sort reuses it. A `query_limit` caps it the way it caps the
 * browse. Undefined while it loads, when its latest read failed (a failed
 * refresh drops the cached count rather than show a stale one), or when the
 * server could only estimate it.
 */
export function useCatalogCount(state: CatalogSearchState, options: { enabled?: boolean } = {}) {
  const scope = catalogScopeQuery(state);
  const queryLimit = state.query_definition.limit;
  const unordered = { ...state.query_definition, sort: undefined, limit: undefined };
  const query = useQuery({
    queryKey: catalogKeys.count({
      library_id: scope.library_id ? Number(scope.library_id) : undefined,
      type: scope.type,
      query_fingerprint: JSON.stringify(unordered),
    }),
    queryFn: async ({ signal }) => {
      const page = await fetchCatalogPage(
        {
          ...state,
          query_definition: { ...unordered, sort: { field: "title", order: "asc" } },
        },
        1,
        0,
        { signal },
        true,
      );
      return page.total_exact === false ? null : page.total;
    },
    enabled: (options.enabled ?? true) && state.source === "query" && !state.q,
    staleTime: 10 * 60 * 1000,
  });
  const total = query.isError ? undefined : (query.data ?? undefined);
  return {
    count:
      total !== undefined && queryLimit !== undefined && queryLimit > 0
        ? Math.min(total, queryLimit)
        : total,
    isLoading: query.isLoading,
  };
}

export function useCatalogFilters(
  state: CatalogSearchState,
  options: { enabled?: boolean; includeTechnical?: boolean } = {},
) {
  const scope = catalogScopeQuery(state);
  const enabled = options.enabled ?? true;
  const includeTechnical = options.includeTechnical ?? true;

  return useQuery({
    queryKey: catalogKeys.filters({
      source: state.source,
      scope: scope.scope,
      section_id: scope.section_id,
      library_id: scope.library_id ? Number(scope.library_id) : undefined,
      collection_id: scope.collection_id,
      person_id: scope.person_id,
      type: scope.type,
      include_technical: includeTechnical,
    }),
    queryFn: ({ signal }) => fetchCatalogFilters(state, { signal }, { includeTechnical }),
    enabled: enabled && catalogSourceAllowsOverlay(state.source),
    staleTime: 5 * 60 * 1000,
  });
}

export function useCatalogMetadataFilters() {
  return useCatalogFilters(createCatalogSearchState("query"), { includeTechnical: false });
}
