import type { Query, QueryClient } from "@tanstack/react-query";
import {
  adminKeys,
  calendarKeys,
  collectionKeys,
  downloadKeys,
  episodeKeys,
  libraryKeys,
  recKeys,
  requestKeys,
  sectionKeys,
  watchCompanionKeys,
} from "@/hooks/queries/keys";
import { invalidateMediaSurfaceQueries } from "@/hooks/queries/mediaSurfaceRefresh";
import {
  invalidateHouseholdProfiles,
  invalidateRequestPolicy,
} from "@/hooks/queries/requestPolicyRefresh";
import { noteAccessChange } from "@/lib/accessChanges";
import { bumpHomeRefreshSignal, refreshSectionsForCatalogEvent } from "@/pages/homeSurfaceRefresh";

export interface CatalogInvalidationOptions {
  itemId?: string;
  /** Every item a coalesced batch named, even when the sweep itself widens. */
  itemIds?: Iterable<string>;
  libraryId?: number;
  allowDashboardRefetch: boolean;
  /** Off for the event stream, whose stats refreshes are spaced further apart. */
  includeAdminStats?: boolean;
  includeLibraryLists?: boolean;
  /** Refresh catalog lists even while a list page is on its first read. */
  skipFirstReadHold?: boolean;
  /**
   * The change comes from the catalog event stream, so Home and the library
   * pages may finish loading before they refresh (refreshSectionsForCatalogEvent).
   */
  fromEventStream?: boolean;
}

/**
 * Reads the season request states of the named series and seasons again (a
 * season's key holds both ids). A read still in flight started before the
 * change: one off screen, or a season's first read (an invalidation restarts
 * only a read that already has an answer), is cancelled so its answer cannot
 * settle the state.
 */
export async function rereadSeasonStates(queryClient: QueryClient, itemIds?: ReadonlySet<string>) {
  const named = (query: Query) =>
    !itemIds || itemIds.has(String(query.queryKey[2])) || itemIds.has(String(query.queryKey[3]));
  const queryKey = requestKeys.seasonStateAll();
  await queryClient.cancelQueries({
    queryKey,
    predicate: (query) => named(query) && (!query.isActive() || query.state.data === undefined),
  });
  return queryClient.invalidateQueries({ queryKey, predicate: named });
}

export function invalidateCatalogState(
  queryClient: QueryClient,
  options: CatalogInvalidationOptions,
) {
  const {
    itemId,
    itemIds,
    libraryId,
    allowDashboardRefetch,
    includeAdminStats = true,
    includeLibraryLists = true,
    skipFirstReadHold,
    fromEventStream,
  } = options;
  // Library-scoped sweeps leave home section queries out (see
  // activeSectionQueryMatchesLibrary) so a scan cannot storm them — but the
  // refresh-signal bump below still reloads Home's rows through fetchQuery,
  // which would happily serve the fresh-but-outdated cache. Mark home data
  // stale without refetching, so only the queue reset fetches, and it
  // fetches real data.
  if (libraryId !== undefined) {
    void queryClient.invalidateQueries({ queryKey: sectionKeys.home(), refetchType: "none" });
  }
  void invalidateMediaSurfaceQueries(queryClient, {
    itemId,
    libraryId,
    itemMayBeNew: true,
    skipFirstReadHold,
  }).then(() => {
    if (fromEventStream) refreshSectionsForCatalogEvent(queryClient, libraryId);
    else bumpHomeRefreshSignal(queryClient);
  });
  // A corrected match can give a series another TMDB ID, and a season edit
  // another number, which the request its season page offers names: read the
  // request states of the series and seasons named again.
  const named = new Set(itemIds);
  if (itemId) named.add(itemId);
  if (named.size > 0) void rereadSeasonStates(queryClient, named);
  if (includeLibraryLists) {
    void queryClient.invalidateQueries({
      queryKey: adminKeys.libraries(),
      refetchType: allowDashboardRefetch ? "active" : "none",
    });
    void queryClient.invalidateQueries({ queryKey: adminKeys.libraryMatchQueueStatuses() });
    void queryClient.invalidateQueries({ queryKey: libraryKeys.all });
  }
  if (includeAdminStats) {
    void queryClient.invalidateQueries({
      queryKey: adminKeys.stats(),
      refetchType: allowDashboardRefetch ? "active" : "none",
    });
  }
}

/**
 * Drops the Watch Companion's text and reads it again: recaps, earlier episodes and Just said
 * lines quote episodes the viewer may no longer see, and a failed read then leaves none of it.
 * The capability read stays, so an open panel stays open.
 */
export function resetWatchCompanionText(queryClient: QueryClient) {
  for (const queryKey of [
    watchCompanionKeys.reads(),
    watchCompanionKeys.earlier(),
    watchCompanionKeys.justSaid(),
  ]) {
    void queryClient.resetQueries({ queryKey });
  }
}

/**
 * Refetches everything the viewer's access decides: which libraries and titles
 * they see (home, browse, search, details, people, collections, calendar) and
 * what they may do with them (requests, downloads, and the profile list that
 * carries the household manager's per-profile limits). Runs when the events
 * socket reports that the account's access group, permissions, playback
 * quality, role or a profile's access limits changed.
 */
export function invalidateAccessDependentState(
  queryClient: QueryClient,
  options: Pick<CatalogInvalidationOptions, "allowDashboardRefetch">,
) {
  // A failed refresh may otherwise keep rows from the previous access rules.
  void queryClient.resetQueries({ queryKey: recKeys.discover() });
  // A prefetched picker can still be off screen when access changes.
  void queryClient.resetQueries({ queryKey: recKeys.tasteSeedItems() });
  resetWatchCompanionText(queryClient);
  // Ask's answer lives in the player, not in a query. Not part of the reset above: a gap alone
  // does not drop an answer the viewer has paid for.
  noteAccessChange();
  // Lists showing titles the viewer may no longer see refresh now, without
  // waiting for a page still on its first read.
  invalidateCatalogState(queryClient, {
    allowDashboardRefetch: options.allowDashboardRefetch,
    includeLibraryLists: true,
    skipFirstReadHold: true,
  });
  void invalidateHouseholdProfiles(queryClient);
  void invalidateRequestPolicy(queryClient);
  for (const queryKey of [
    collectionKeys.all,
    episodeKeys.all,
    calendarKeys.all,
    downloadKeys.all,
  ]) {
    void queryClient.invalidateQueries({ queryKey });
  }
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
 *
 * The sweeps leave the admin stats to the caller: reading them recounts the
 * whole library, which can take longer than a window.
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
    includeAdminStats: false,
    itemId: !batch.hasItemUnscopedEvent && batch.itemIds.size === 1 ? onlyItemId : undefined,
    itemIds: batch.itemIds,
    libraryId: !batch.hasUnscopedEvent && batch.libraryIds.size === 1 ? onlyLibraryId : undefined,
    allowDashboardRefetch: batch.allowDashboardRefetch,
    includeLibraryLists: batch.includeLibraryLists,
    fromEventStream: true,
  };
}

/**
 * Whether to refresh Home immediately. Progress can also move a card, and
 * coalesces with the related media reads before refreshing Home.
 */
export function userStateChangeAffectsSectionMembership(change: string | undefined): boolean {
  return change !== "progress";
}
