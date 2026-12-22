import { QueryClient, QueryObserver } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  calendarKeys,
  catalogKeys,
  collectionKeys,
  downloadKeys,
  libraryKeys,
  profileKeys,
  recKeys,
  requestKeys,
  sectionKeys,
} from "@/hooks/queries/keys";
import {
  recoverPersonMissingState,
  createCatalogInvalidationScheduler,
  invalidateAccessDependentState,
  userStateChangeAffectsSectionMembership,
} from "./realtimeCatalogInvalidation";

const WINDOW_MS = 2_000;

function catalogListKey(libraryId: number) {
  return catalogKeys.list({
    source: "section",
    scope: "library",
    section_id: "all",
    library_id: libraryId,
    limit: 60,
    offset: 0,
  });
}

/** Seeds one cached query per library so invalidation scope is observable. */
function seedLibraries(queryClient: QueryClient, libraryIds: number[]) {
  for (const libraryId of libraryIds) {
    queryClient.setQueryData(catalogListKey(libraryId), { items: [] });
  }
}

function invalidatedLibraries(queryClient: QueryClient, libraryIds: number[]) {
  return libraryIds.filter(
    (libraryId) => queryClient.getQueryState(catalogListKey(libraryId))?.isInvalidated,
  );
}

describe("createCatalogInvalidationScheduler", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  it("invalidates the first event immediately", async () => {
    const queryClient = new QueryClient();
    seedLibraries(queryClient, [1, 3]);
    const sectionKey = sectionKeys.libraryItems(3, "recently-added");
    queryClient.setQueryData(sectionKey, { section: { id: "recently-added", items: [] } });
    const scheduler = createCatalogInvalidationScheduler(queryClient, WINDOW_MS);

    scheduler.schedule({ libraryId: 3, allowDashboardRefetch: false });
    await vi.advanceTimersByTimeAsync(0);

    expect(invalidatedLibraries(queryClient, [1, 3])).toEqual([3]);
    expect(queryClient.getQueryState(sectionKey)?.isInvalidated).toBe(true);
  });

  // A corrected match can give the series another TMDB ID, which the request
  // a season page offers names; that request is read again.
  it("invalidates the changed series' season request states", async () => {
    const queryClient = new QueryClient();
    const changed = requestKeys.seasonState("series-1", "season-1");
    const other = requestKeys.seasonState("series-2", "season-9");
    queryClient.setQueryData(changed, { state: "requestable" });
    queryClient.setQueryData(other, { state: "requestable" });
    const scheduler = createCatalogInvalidationScheduler(queryClient, WINDOW_MS);

    scheduler.schedule({ itemId: "series-1", allowDashboardRefetch: false });
    await vi.advanceTimersByTimeAsync(0);

    expect(queryClient.getQueryState(changed)?.isInvalidated).toBe(true);
    expect(queryClient.getQueryState(other)?.isInvalidated).toBe(false);
  });

  it("invalidates the season request states of every series and season a coalesced window names", async () => {
    const queryClient = new QueryClient();
    // series-3's season is named by its own id, as a season's number edit does.
    const keys = ["series-1", "series-2", "series-3"].map((id) =>
      requestKeys.seasonState(id, `${id}-s1`),
    );
    const scheduler = createCatalogInvalidationScheduler(queryClient, WINDOW_MS);
    scheduler.schedule({ allowDashboardRefetch: false });
    await vi.advanceTimersByTimeAsync(0);
    for (const key of keys) queryClient.setQueryData(key, { state: "requestable" });

    // A library-wide event and two series events land in one window.
    scheduler.schedule({ libraryId: 3, allowDashboardRefetch: false });
    scheduler.schedule({ itemId: "series-1", allowDashboardRefetch: false });
    scheduler.schedule({ itemId: "series-2", allowDashboardRefetch: false });
    scheduler.schedule({ itemId: "series-3-s1", allowDashboardRefetch: false });
    await vi.advanceTimersByTimeAsync(WINDOW_MS);

    for (const key of keys) expect(queryClient.getQueryState(key)?.isInvalidated).toBe(true);
  });

  // A season's first read that started before the series was matched again
  // must not settle its state: invalidating a query with no answer yet would
  // only join that read.
  it("restarts a season request state's first read that a catalog update overtakes", async () => {
    const queryClient = new QueryClient();
    const key = requestKeys.seasonState("series-1", "series-1-s1");
    const answers = ["before the match changed", "after the match changed"];
    let release: ((value: string) => void) | undefined;
    const reads: string[] = [];
    const observer = new QueryObserver(queryClient, {
      queryKey: key,
      queryFn: () =>
        new Promise<string>((resolve) => {
          const answer = answers[reads.length]!;
          reads.push(answer);
          release = () => resolve(answer);
        }),
      retry: false,
    });
    const unsubscribe = observer.subscribe(() => {});
    const scheduler = createCatalogInvalidationScheduler(queryClient, WINDOW_MS);

    scheduler.schedule({ itemId: "series-1", allowDashboardRefetch: false });
    await vi.advanceTimersByTimeAsync(0);
    release?.("");
    await vi.advanceTimersByTimeAsync(0);

    expect(queryClient.getQueryData(key)).toBe("after the match changed");
    unsubscribe();
  });

  it("coalesces a burst into a single trailing sweep", async () => {
    const queryClient = new QueryClient();
    const invalidateQueries = vi.spyOn(queryClient, "invalidateQueries");
    const scheduler = createCatalogInvalidationScheduler(queryClient, WINDOW_MS);

    scheduler.schedule({ libraryId: 3, allowDashboardRefetch: false });
    await vi.advanceTimersByTimeAsync(0);
    const afterLeadingEdge = invalidateQueries.mock.calls.length;

    for (let i = 0; i < 50; i += 1) {
      scheduler.schedule({ itemId: `item-${i}`, libraryId: 3, allowDashboardRefetch: false });
    }
    await vi.advanceTimersByTimeAsync(WINDOW_MS - 1);

    expect(invalidateQueries.mock.calls.length).toBe(afterLeadingEdge);

    await vi.advanceTimersByTimeAsync(1);

    // Exactly one more sweep for all 50 events, not 50 sweeps. It re-reads the
    // season request states of the items it named, in one call, while the first
    // sweep also refreshed the section rows, which now wait.
    expect(invalidateQueries.mock.calls.length).toBe(afterLeadingEdge * 2);
  });

  it("widens to an unscoped sweep when a window spans several libraries", async () => {
    const queryClient = new QueryClient();
    seedLibraries(queryClient, [1, 3]);
    const scheduler = createCatalogInvalidationScheduler(queryClient, WINDOW_MS);

    // Leading edge consumes the first event; the rest share one window.
    scheduler.schedule({ libraryId: 3, allowDashboardRefetch: false });
    await vi.advanceTimersByTimeAsync(0);
    seedLibraries(queryClient, [1, 3]);

    scheduler.schedule({ libraryId: 3, allowDashboardRefetch: false });
    scheduler.schedule({ libraryId: 1, allowDashboardRefetch: false });
    await vi.advanceTimersByTimeAsync(WINDOW_MS);

    expect(invalidatedLibraries(queryClient, [1, 3])).toEqual([1, 3]);
  });

  it("drops queued work on cancel", async () => {
    const queryClient = new QueryClient();
    const scheduler = createCatalogInvalidationScheduler(queryClient, WINDOW_MS);

    scheduler.schedule({ libraryId: 3, allowDashboardRefetch: false });
    await vi.advanceTimersByTimeAsync(0);
    seedLibraries(queryClient, [3]);

    scheduler.schedule({ libraryId: 3, allowDashboardRefetch: false });
    scheduler.cancel();
    await vi.advanceTimersByTimeAsync(WINDOW_MS * 2);

    expect(invalidatedLibraries(queryClient, [3])).toEqual([]);

    // The window timer is gone too, so the next event leads again.
    scheduler.schedule({ libraryId: 3, allowDashboardRefetch: false });
    await vi.advanceTimersByTimeAsync(0);

    expect(invalidatedLibraries(queryClient, [3])).toEqual([3]);
  });

  it("keeps a library-wide event broad when coalesced with a single item", async () => {
    const queryClient = new QueryClient();
    const otherDetailKey = catalogKeys.itemDetail("item-2");
    queryClient.setQueryData(otherDetailKey, { content_id: "item-2" });
    const scheduler = createCatalogInvalidationScheduler(queryClient, WINDOW_MS);

    try {
      scheduler.schedule({ itemId: "item-1", libraryId: 3, allowDashboardRefetch: false });
      await vi.advanceTimersByTimeAsync(0);
      expect(queryClient.getQueryState(otherDetailKey)?.isInvalidated).toBe(false);

      scheduler.schedule({ itemId: "item-1", libraryId: 3, allowDashboardRefetch: false });
      scheduler.schedule({ libraryId: 3, allowDashboardRefetch: false });
      await vi.advanceTimersByTimeAsync(WINDOW_MS);

      expect(queryClient.getQueryState(otherDetailKey)?.isInvalidated).toBe(true);
    } finally {
      scheduler.cancel();
      queryClient.clear();
    }
  });

  it("marks home section data stale (without refetching) on a library-scoped sweep", async () => {
    const queryClient = new QueryClient();
    const homeLayoutKey = sectionKeys.homeLayout();
    const homeItemsKey = sectionKeys.homeItems("recently-added");
    const loadHomeLayout = vi.fn(async () => ({ sections: [] }));
    const loadHomeItems = vi.fn(async () => ({ items: [] }));
    queryClient.setQueryData(homeLayoutKey, { sections: [] });
    queryClient.setQueryData(homeItemsKey, { items: [] });
    const layoutObserver = new QueryObserver(queryClient, {
      queryKey: homeLayoutKey,
      queryFn: loadHomeLayout,
      staleTime: Infinity,
    });
    const itemsObserver = new QueryObserver(queryClient, {
      queryKey: homeItemsKey,
      queryFn: loadHomeItems,
      staleTime: Infinity,
    });
    const unsubscribeLayout = layoutObserver.subscribe(() => {});
    const unsubscribeItems = itemsObserver.subscribe(() => {});
    const scheduler = createCatalogInvalidationScheduler(queryClient, WINDOW_MS);

    try {
      expect(loadHomeLayout).not.toHaveBeenCalled();
      expect(loadHomeItems).not.toHaveBeenCalled();
      scheduler.schedule({ libraryId: 3, allowDashboardRefetch: false });
      await vi.advanceTimersByTimeAsync(0);

      // Active home queries become stale so the home queue can refresh them,
      // without this library sweep starting its own reads.
      expect(queryClient.getQueryState(homeLayoutKey)?.isInvalidated).toBe(true);
      expect(queryClient.getQueryState(homeItemsKey)?.isInvalidated).toBe(true);
      expect(loadHomeLayout).not.toHaveBeenCalled();
      expect(loadHomeItems).not.toHaveBeenCalled();
      expect(queryClient.isFetching()).toBe(0);
    } finally {
      scheduler.cancel();
      unsubscribeLayout();
      unsubscribeItems();
      queryClient.clear();
    }
  });

  it("marks a person's missing titles stale (without refetching) when the library changes", async () => {
    // A scan can add a title the list shows as missing. Reloading the list
    // asks TMDB about every credit, so it waits for the next visit or focus.
    const queryClient = new QueryClient();
    const missingKey = requestKeys.personMissing("7", undefined);
    const loadMissing = vi.fn(async () => ({ tmdb_linked: true, items: [] }));
    queryClient.setQueryData(missingKey, { tmdb_linked: true, items: [] });
    const observer = new QueryObserver(queryClient, {
      queryKey: missingKey,
      queryFn: loadMissing,
      staleTime: Infinity,
    });
    const unsubscribe = observer.subscribe(() => {});
    const scheduler = createCatalogInvalidationScheduler(queryClient, WINDOW_MS);

    try {
      scheduler.schedule({ libraryId: 3, allowDashboardRefetch: false });
      await vi.advanceTimersByTimeAsync(0);

      expect(queryClient.getQueryState(missingKey)?.isInvalidated).toBe(true);
      expect(loadMissing).not.toHaveBeenCalled();
    } finally {
      scheduler.cancel();
      unsubscribe();
      queryClient.clear();
    }
  });
});

describe("userStateChangeAffectsSectionMembership", () => {
  it("ignores progress ticks and accepts every membership change", () => {
    expect(userStateChangeAffectsSectionMembership("progress")).toBe(false);
    for (const change of ["favorite", "watchlist", "history", "watched", "home_dismissal"]) {
      expect(userStateChangeAffectsSectionMembership(change)).toBe(true);
    }
  });

  it("treats an unknown change as membership-affecting", () => {
    expect(userStateChangeAffectsSectionMembership(undefined)).toBe(true);
  });
});

describe("invalidateAccessDependentState", () => {
  it("marks every access-dependent surface stale", async () => {
    const queryClient = new QueryClient();
    const keys = [
      libraryKeys.user("profile-1"),
      catalogListKey(1),
      catalogKeys.itemDetail("movie-1"),
      sectionKeys.home(),
      collectionKeys.list(),
      calendarKeys.week("2026-09-28", "all"),
      requestKeys.status(),
      downloadKeys.capability(),
      profileKeys.list(),
    ];
    for (const key of keys) queryClient.setQueryData(key, {});
    const picker = [...recKeys.tasteSeedItems(), "profile-1"];
    queryClient.setQueryData(picker, { pages: [{ items: [{ content_id: "movie-1" }] }] });

    invalidateAccessDependentState(queryClient, { allowDashboardRefetch: false });
    await Promise.resolve();

    expect(keys.filter((key) => !queryClient.getQueryState(key)?.isInvalidated)).toEqual([]);
    // Opening a prefetched picker must not paint a title from the former scope.
    expect(queryClient.getQueryData(picker)).toBeUndefined();
  });

  it("reloads a person's missing list whose first read began under the old access", async () => {
    // The read in flight answers for the profile's previous rating limit.
    const queryClient = new QueryClient();
    const missingKey = requestKeys.personMissing("7", undefined);
    const finishes: Array<(value: unknown) => void> = [];
    const load = vi.fn(() => new Promise((resolve) => finishes.push(resolve)));
    const observer = new QueryObserver(queryClient, { queryKey: missingKey, queryFn: load });
    const unsubscribe = observer.subscribe(() => undefined);

    try {
      invalidateAccessDependentState(queryClient, { allowDashboardRefetch: false });
      finishes[0]?.({ items: ["old limit"] });
      await vi.waitFor(() => expect(load).toHaveBeenCalledTimes(2));
      finishes[1]?.({ items: ["new limit"] });
      await vi.waitFor(() =>
        expect(observer.getCurrentResult().data).toEqual({ items: ["new limit"] }),
      );
    } finally {
      unsubscribe();
      queryClient.clear();
    }
  });

  it("drops a shown person's missing list and reads it once from the first page", async () => {
    // Its pages answer for the old rating limit: a reload that fails must not
    // leave them on screen, and one access change is one read.
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const missingKey = requestKeys.personMissing("7", undefined);
    queryClient.setQueryData(missingKey, { items: ["old limit"] });
    const load = vi.fn(() => Promise.reject(new Error("offline")));
    const observer = new QueryObserver(queryClient, {
      queryKey: missingKey,
      queryFn: load,
      staleTime: Infinity,
    });
    const unsubscribe = observer.subscribe(() => undefined);

    try {
      invalidateAccessDependentState(queryClient, { allowDashboardRefetch: false });
      await vi.waitFor(() => expect(observer.getCurrentResult().isError).toBe(true));

      expect(load).toHaveBeenCalledTimes(1);
      expect(observer.getCurrentResult().data).toBeUndefined();
    } finally {
      unsubscribe();
      queryClient.clear();
    }
  });

  it("reads a person page's request-block check again when its first read predates the change", async () => {
    // A read in flight answers for the access before the change; a refetch
    // would join it rather than replace it.
    const queryClient = new QueryClient();
    const finishes: Array<(value: unknown) => void> = [];
    const capability = vi.fn(() => new Promise((resolve) => finishes.push(resolve)));
    const observer = new QueryObserver(queryClient, {
      queryKey: requestKeys.personMissingCapability(),
      queryFn: capability,
      staleTime: Infinity,
    });
    const unsubscribe = observer.subscribe(() => undefined);

    try {
      invalidateAccessDependentState(queryClient, { allowDashboardRefetch: false });
      await vi.waitFor(() => expect(capability).toHaveBeenCalledTimes(2));
      finishes[0]?.({ allowed: true });
      finishes[1]?.({ allowed: false });
      await vi.waitFor(() => expect(observer.getCurrentResult().data).toEqual({ allowed: false }));
    } finally {
      unsubscribe();
      queryClient.clear();
    }
  });

  it("reads request status again after a socket gap when its first read predates the gap", async () => {
    // Requests may have been turned off during the gap; a read in flight
    // answers for before it, and a refetch would join it.
    const queryClient = new QueryClient();
    queryClient.setQueryData(requestKeys.personMissing("7", undefined), {
      pages: [],
      pageParams: [],
    });
    const finishes: Array<(value: unknown) => void> = [];
    const status = vi.fn(() => new Promise((resolve) => finishes.push(resolve)));
    const observer = new QueryObserver(queryClient, {
      queryKey: requestKeys.status(),
      queryFn: status,
      staleTime: Infinity,
    });
    const unsubscribe = observer.subscribe(() => undefined);

    try {
      void recoverPersonMissingState(queryClient);
      await vi.waitFor(() => expect(status).toHaveBeenCalledTimes(2));
      finishes[0]?.({ requests_enabled: true });
      finishes[1]?.({ requests_enabled: false });
      await vi.waitFor(() =>
        expect(observer.getCurrentResult().data).toEqual({ requests_enabled: false }),
      );
    } finally {
      unsubscribe();
      queryClient.clear();
    }
  });

  it("refreshes catalog lists while another list page is on its first read", async () => {
    const queryClient = new QueryClient();
    queryClient.setQueryData(catalogListKey(1), {});
    // A page still loading, such as a letter jump's seek, holds a scan's list
    // refreshes; an access change must not wait for it.
    const firstRead = new QueryObserver(queryClient, {
      queryKey: catalogListKey(2),
      queryFn: () => new Promise<never>(() => undefined),
    });
    const unsubscribe = firstRead.subscribe(() => undefined);

    invalidateAccessDependentState(queryClient, { allowDashboardRefetch: false });
    await Promise.resolve();

    expect(queryClient.getQueryState(catalogListKey(1))?.isInvalidated).toBe(true);
    unsubscribe();
    queryClient.clear();
  });
});
