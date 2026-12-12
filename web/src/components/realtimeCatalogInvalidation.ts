import { matchQuery, type Query, type QueryClient, type QueryKey } from "@tanstack/react-query";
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
  // (PersonMissingTitles turns focus refetching on for it). Reading another
  // page marks the list fresh again, so a title the library gained may stay
  // offered for up to the list's stale time after its last page loaded; the
  // server refuses its request as already available.
  void queryClient.invalidateQueries({
    queryKey: requestKeys.personMissingAll(),
    refetchType: "none",
  });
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
    void queryClient.invalidateQueries({
      queryKey,
      predicate: (query) => !isPersonMissingState(query),
    });
  }
  void refreshPersonMissingCapability(queryClient);
  void restartPersonMissingLists(queryClient);
}

/** The missing lists and the check deciding whether the profile may use them. */
export const isPersonMissingState = (query: Query) =>
  matchQuery({ queryKey: requestKeys.personMissingAll() }, query) ||
  matchQuery({ queryKey: requestKeys.personMissingCapability() }, query);

/**
 * After a socket gap, or a person read that finds the person hidden, an
 * access change may have gone unannounced. The lists
 * restart at once, so titles above a lowered rating limit leave the screen
 * without waiting on other reads; whether the profile may use them at all
 * (its request block, cached for the session) and whether requests are on,
 * which decides what the cards offer, are read again alongside.
 */
export async function recoverPersonMissingState(queryClient: QueryClient) {
  const lists = queryClient.getQueryCache().findAll({ queryKey: requestKeys.personMissingAll() });
  await Promise.all([
    restartPersonMissingLists(queryClient),
    refreshPersonMissingCapability(queryClient),
    lists.length > 0 ? readAgain(queryClient, requestKeys.status()) : undefined,
  ]);
}

/**
 * Reads a query again for the access after a change. A read still in flight
 * answers for the access before it, and a refetch would join it, so it is
 * cancelled first.
 */
async function readAgain(queryClient: QueryClient, queryKey: QueryKey) {
  const filters = { queryKey, exact: true };
  if (queryClient.getQueryCache().findAll(filters).length === 0) return;
  await queryClient.cancelQueries(filters);
  await queryClient.invalidateQueries(filters);
}

/** Reads the request-block check for the missing lists again. */
function refreshPersonMissingCapability(queryClient: QueryClient) {
  return readAgain(queryClient, requestKeys.personMissingCapability());
}

/**
 * A person's missing list answers for the profile's rating limit, so after
 * an access change its pages (and any read still in flight, which a refetch
 * would join rather than replace) are dropped, and shown lists load again
 * from the first page. A list whose reload fails shows the load error rather
 * than titles the profile may no longer see.
 */
async function restartPersonMissingLists(queryClient: QueryClient) {
  const filters = { queryKey: requestKeys.personMissingAll() };
  if (queryClient.getQueryCache().findAll(filters).length === 0) return;
  await queryClient.cancelQueries(filters);
  await queryClient.resetQueries(filters);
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
