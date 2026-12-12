import type { QueryClient } from "@tanstack/react-query";
import {
  adminKeys,
  calendarKeys,
  collectionKeys,
  downloadKeys,
  episodeKeys,
  libraryKeys,
  profileKeys,
  requestKeys,
  sectionKeys,
} from "@/hooks/queries/keys";
import { invalidateMediaSurfaceQueries } from "@/hooks/queries/mediaSurfaceRefresh";
import { bumpHomeRefreshSignal } from "@/pages/homeSurfaceRefresh";

export interface CatalogInvalidationOptions {
  itemId?: string;
  libraryId?: number;
  allowDashboardRefetch: boolean;
  includeLibraryLists?: boolean;
  /** Refresh catalog lists even while a list page is on its first read. */
  skipFirstReadHold?: boolean;
}

export function invalidateCatalogState(
  queryClient: QueryClient,
  options: CatalogInvalidationOptions,
) {
  const {
    itemId,
    libraryId,
    allowDashboardRefetch,
    includeLibraryLists = true,
    skipFirstReadHold,
  } = options;
  // Library-scoped sweeps leave home section queries out (see
  // activeSectionQueryMatchesLibrary) so a scan cannot storm them — but the
  // refresh-signal bump below still reloads Home's rows through fetchQuery,
  // which would happily serve the fresh-but-outdated cache. Mark home data
  // stale without refetching, so only the (already throttled) queue reset
  // fetches, and it fetches real data.
  if (libraryId !== undefined) {
    void queryClient.invalidateQueries({ queryKey: sectionKeys.home(), refetchType: "none" });
  }
  // A new title can leave a person's missing list. Every open person page
  // would reload it at once, so it waits for the next visit or window focus
  // (PersonMissingTitles turns focus refetching on for it).
  markPersonMissingStale(queryClient, "none");
  void invalidateMediaSurfaceQueries(queryClient, {
    itemId,
    libraryId,
    itemMayBeNew: true,
    skipFirstReadHold,
  }).then(() => {
    bumpHomeRefreshSignal(queryClient);
  });
  if (includeLibraryLists) {
    void queryClient.invalidateQueries({
      queryKey: adminKeys.libraries(),
      refetchType: allowDashboardRefetch ? "active" : "none",
    });
    void queryClient.invalidateQueries({ queryKey: adminKeys.libraryMatchQueueStatuses() });
    void queryClient.invalidateQueries({ queryKey: libraryKeys.all });
  }
  void queryClient.invalidateQueries({
    queryKey: adminKeys.stats(),
    refetchType: allowDashboardRefetch ? "active" : "none",
  });
}

/**
 * Refetches everything the viewer's access decides: which libraries and titles
 * they see (home, browse, search, details, people, collections, calendar) and
 * what they may do with them (requests, downloads, and the profile list that
 * carries the household manager's per-profile limits). Runs when the events
 * socket reports that the account's access group, permissions, playback
 * quality, role or a profile's access limits changed.
 */
/**
 * Marks every cached person missing list stale, reloading the shown ones only
 * when refetchType says so. A read already in flight would clear the mark
 * when it lands (and answers for the state before the change), so its list
 * is marked again once the read settles. It is not cancelled: a scan sweeps
 * every few seconds and would keep a slow read from ever finishing.
 */
function markPersonMissingStale(queryClient: QueryClient, refetchType: "none" | "active") {
  const filters = { queryKey: requestKeys.personMissingAll() };
  void queryClient.invalidateQueries({ ...filters, refetchType });
  const cache = queryClient.getQueryCache();
  const inFlight = new Set(cache.findAll({ ...filters, fetchStatus: "fetching" }));
  if (inFlight.size === 0) return;
  const unsubscribe = cache.subscribe((event) => {
    if (!inFlight.has(event.query)) return;
    if (event.type !== "removed" && event.query.state.fetchStatus !== "idle") return;
    inFlight.delete(event.query);
    if (event.type !== "removed") {
      void queryClient.invalidateQueries({
        queryKey: event.query.queryKey,
        exact: true,
        refetchType,
      });
    }
    if (inFlight.size === 0) unsubscribe();
  });
}

export function invalidateAccessDependentState(
  queryClient: QueryClient,
  options: Pick<CatalogInvalidationOptions, "allowDashboardRefetch">,
) {
  // Lists showing titles the viewer may no longer see refresh now, without
  // waiting for a page still on its first read.
  invalidateCatalogState(queryClient, {
    allowDashboardRefetch: options.allowDashboardRefetch,
    includeLibraryLists: true,
    skipFirstReadHold: true,
  });
  for (const queryKey of [
    collectionKeys.all,
    episodeKeys.all,
    calendarKeys.all,
    requestKeys.all,
    downloadKeys.all,
    profileKeys.list(),
  ]) {
    void queryClient.invalidateQueries({ queryKey });
  }
  // A person's missing list on its first read joins that read rather than
  // starting another, so it reloads once the read lands.
  markPersonMissingStale(queryClient, "active");
}

/**
 * A scan emits one catalog event per file it touches. Running the full
 * invalidation sweep for each of them refetches every open surface hundreds of
 * times a minute for data that is still changing, so events are coalesced into
 * one sweep per window.
 */
export const CATALOG_INVALIDATION_WINDOW_MS = 2_000;

interface PendingCatalogInvalidation {
  itemIds: Set<string>;
  libraryIds: Set<number>;
  hasUnscopedEvent: boolean;
  hasItemUnscopedEvent: boolean;
  allowDashboardRefetch: boolean;
  includeLibraryLists: boolean;
}

export interface CatalogInvalidationScheduler {
  /** Invalidates now if the window is open, otherwise folds into its flush. */
  schedule: (options: CatalogInvalidationOptions) => void;
  /** Drops anything still queued. Call on teardown. */
  cancel: () => void;
}

/**
 * Throttles catalog invalidation to one sweep per window, with the first event
 * after an idle period applied immediately so an isolated change (a single
 * metadata edit) still lands without delay.
 *
 * Merging widens rather than narrows: a window that saw two libraries, or any
 * event with no library at all, flushes unscoped, and a window that saw several
 * items drops the per-item keys — the broad `items`/`catalog` invalidations
 * inside `invalidateMediaSurfaceQueries` already cover every item detail.
 */
export function createCatalogInvalidationScheduler(
  queryClient: QueryClient,
  windowMs: number = CATALOG_INVALIDATION_WINDOW_MS,
): CatalogInvalidationScheduler {
  let windowTimer: number | undefined;
  let pending: PendingCatalogInvalidation | null = null;

  const flush = () => {
    const batch = pending;
    pending = null;
    windowTimer = window.setTimeout(onWindowClosed, windowMs);
    if (batch) {
      invalidateCatalogState(queryClient, resolveBatch(batch));
    }
  };

  const onWindowClosed = () => {
    windowTimer = undefined;
    if (pending) flush();
  };

  return {
    schedule(options) {
      pending = mergeCatalogInvalidation(pending, options);
      if (windowTimer === undefined) flush();
    },
    cancel() {
      if (windowTimer !== undefined) window.clearTimeout(windowTimer);
      windowTimer = undefined;
      pending = null;
    },
  };
}

function mergeCatalogInvalidation(
  pending: PendingCatalogInvalidation | null,
  options: CatalogInvalidationOptions,
): PendingCatalogInvalidation {
  const next: PendingCatalogInvalidation = pending ?? {
    itemIds: new Set(),
    libraryIds: new Set(),
    hasUnscopedEvent: false,
    hasItemUnscopedEvent: false,
    allowDashboardRefetch: false,
    includeLibraryLists: false,
  };

  if (options.itemId) next.itemIds.add(options.itemId);
  else next.hasItemUnscopedEvent = true;
  if (options.libraryId === undefined) {
    next.hasUnscopedEvent = true;
  } else {
    next.libraryIds.add(options.libraryId);
  }
  next.allowDashboardRefetch = next.allowDashboardRefetch || options.allowDashboardRefetch;
  next.includeLibraryLists = next.includeLibraryLists || (options.includeLibraryLists ?? true);

  return next;
}

function resolveBatch(batch: PendingCatalogInvalidation): CatalogInvalidationOptions {
  const [onlyItemId] = batch.itemIds;
  const [onlyLibraryId] = batch.libraryIds;
  return {
    itemId: !batch.hasItemUnscopedEvent && batch.itemIds.size === 1 ? onlyItemId : undefined,
    libraryId: !batch.hasUnscopedEvent && batch.libraryIds.size === 1 ? onlyLibraryId : undefined,
    allowDashboardRefetch: batch.allowDashboardRefetch,
    includeLibraryLists: batch.includeLibraryLists,
  };
}

/**
 * Whether to refresh Home immediately. Progress can also move a card, and
 * coalesces with the related media reads before refreshing Home.
 */
export function userStateChangeAffectsSectionMembership(change: string | undefined): boolean {
  return change !== "progress";
}
