import { QueryClient, QueryObserver } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  calendarKeys,
  catalogKeys,
  collectionKeys,
  downloadKeys,
  libraryKeys,
  profileKeys,
  requestKeys,
  sectionKeys,
} from "@/hooks/queries/keys";
import {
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
  it("reads a series' season list again once a first read a catalog update overtook lands", async () => {
    const queryClient = new QueryClient();
    const key = catalogKeys.seriesUnavailableSeasons("series-1", "2026-06-01");
    const answers = ["before the refresh", "after the refresh"];
    const releases: Array<() => void> = [];
    const observer = new QueryObserver(queryClient, {
      queryKey: key,
      queryFn: () =>
        new Promise<string>((resolve) => {
          const answer = answers[releases.length]!;
          releases.push(() => resolve(answer));
        }),
      retry: false,
    });
    const unsubscribe = observer.subscribe(() => {});
    const scheduler = createCatalogInvalidationScheduler(queryClient, WINDOW_MS);

    // Sweeps during a slow first read leave it running, so it always lands.
    scheduler.schedule({ itemId: "series-1", allowDashboardRefetch: false });
    await vi.advanceTimersByTimeAsync(0);
    scheduler.schedule({ itemId: "series-1", allowDashboardRefetch: false });
    await vi.advanceTimersByTimeAsync(WINDOW_MS);
    expect(releases).toHaveLength(1);

    releases[0]!();
    await vi.advanceTimersByTimeAsync(0);
    expect(releases).toHaveLength(2);
    releases[1]!();
    await vi.advanceTimersByTimeAsync(0);

    expect(queryClient.getQueryData(key)).toBe("after the refresh");
    unsubscribe();
  });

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

    // Exactly one more sweep for all 50 events, not 50 sweeps; it also
    // re-reads the season request states of the items it named, in one call.
    expect(invalidateQueries.mock.calls.length).toBe(afterLeadingEdge * 2 + 1);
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

    invalidateAccessDependentState(queryClient, { allowDashboardRefetch: false });
    await Promise.resolve();

    expect(keys.filter((key) => !queryClient.getQueryState(key)?.isInvalidated)).toEqual([]);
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
