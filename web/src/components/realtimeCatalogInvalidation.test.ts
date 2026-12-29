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
  createCatalogInvalidationScheduler,
  invalidateAccessDependentState,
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

  it("reads the open home of a books library again no more often than its rows", async () => {
    const queryClient = new QueryClient();
    const queryFn = vi.fn(() => Promise.resolve({}));
    const queryKey = sectionKeys.booksHome(3);
    const close = new QueryObserver(queryClient, { queryKey, queryFn }).subscribe(() => {});
    await vi.advanceTimersByTimeAsync(0);
    queryFn.mockClear();
    const scheduler = createCatalogInvalidationScheduler(queryClient, WINDOW_MS);

    // A scan of nine seconds, with an event in each second.
    for (let second = 0; second < 9; second += 1) {
      scheduler.schedule({ itemId: `item-${second}`, libraryId: 3, allowDashboardRefetch: false });
      await vi.advanceTimersByTimeAsync(1_000);
    }
    expect(queryFn).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(10_000);
    expect(queryFn).toHaveBeenCalledTimes(2);
    close();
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
});
