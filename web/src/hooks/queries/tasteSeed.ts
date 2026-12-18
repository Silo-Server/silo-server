import { useEffect } from "react";
import {
  infiniteQueryOptions,
  useInfiniteQuery,
  useMutation,
  useQueryClient,
} from "@tanstack/react-query";
import type { QueryClient } from "@tanstack/react-query";
import { catalogItemFromV2, type CatalogCardItem } from "@/api/v2/catalog";
import { captureProfileRequestContext } from "@/api/client";
import { v2 } from "@/api/v2/request";
import { recKeys } from "./keys";
import { invalidateMediaSurfaceQueries } from "./mediaSurfaceRefresh";
import {
  PERSONAL_STATE_WRITE_TIMEOUT_MS,
  personalStateMutationOptions,
} from "./personalStateWrites";
import { bumpHomeRefreshSignal } from "@/pages/homeSurfaceRefresh";
import { storage } from "@/utils/storage";

export interface TasteSeedItemsPage {
  items: CatalogCardItem[];
  next_cursor?: string;
}

export const TASTE_SEED_PAGE_SIZE = 30;
const MAX_PICKS_PER_REQUEST = 200;

// The server shares the lineup by access scope. Cards include the active
// profile's favorites and signed artwork, so cache them per profile.
function tasteSeedOptions() {
  const profile = captureProfileRequestContext();
  return infiniteQueryOptions({
    queryKey: [
      ...recKeys.tasteSeedItems(),
      profile?.serverOrigin,
      profile?.authContextVersion,
      profile?.profileId,
      profile?.profileTokenGeneration,
    ],
    queryFn: ({ pageParam, signal }): Promise<TasteSeedItemsPage> =>
      v2("GET /api/v2/recommendations/taste-seed/items", {
        // Keep the initial load small. Later reads give the grid two
        // batches to choose from without a second round trip.
        query: {
          limit: pageParam ? 2 * TASTE_SEED_PAGE_SIZE : TASTE_SEED_PAGE_SIZE,
          cursor: pageParam || undefined,
        },
        signal,
        profileContext: profile ?? undefined,
      }).then((page) => ({
        items: page.items.map(catalogItemFromV2),
        next_cursor: page.page?.next_cursor,
      })),
    initialPageParam: "",
    getNextPageParam: (lastPage) => lastPage.next_cursor || undefined,
    staleTime: 300_000,
  });
}

export function useTasteSeedItems(enabled = true) {
  return useInfiniteQuery({ ...tasteSeedOptions(), enabled });
}

// Start just the first page when the viewer reaches an invitation to pick.
// The picker joins this read even if the viewer opens it immediately.
export function usePrefetchTasteSeedItems(enabled = true) {
  const client = useQueryClient();
  useEffect(() => {
    if (enabled) void client.prefetchInfiniteQuery({ ...tasteSeedOptions(), pages: 1 });
  }, [client, enabled]);
}

/**
 * When the recommendation surfaces are refetched again after a taste-seed
 * submission. The server answers once the profile's refresh is done or after
 * a few seconds; a slower refresh lands later, and these refetches pick it up.
 * A submission that arrives while a refresh is reading makes that refresh run
 * once more when it ends, each run within the server's two-minute timeout, so
 * the last refetch comes after two timeouts, when neither can be running.
 */
const TASTE_SEED_REFETCH_DELAYS_MS = [3_000, 15_000, 45_000, 125_000, 245_000] as const;

/** The pending delayed refetches of the latest submission. */
let tasteSeedRefetchTimers: ReturnType<typeof setTimeout>[] = [];

function cancelTasteSeedRefetches() {
  for (const timer of tasteSeedRefetchTimers) clearTimeout(timer);
  tasteSeedRefetchTimers = [];
}

/**
 * Schedules the delayed refetches for the current profile, replacing those of
 * an earlier submission. Each refetches only the recommendation reads, which
 * reload just the queries on screen; Home, which reloads every section on a
 * bump, is bumped once more with the last. A profile or account switch
 * cancels what is left: the refetches would only reload the new profile's
 * rows.
 */
function scheduleTasteSeedRefetches(queryClient: QueryClient) {
  cancelTasteSeedRefetches();
  const profileId = storage.get(storage.KEYS.PROFILE_ID);
  const last = TASTE_SEED_REFETCH_DELAYS_MS.length - 1;
  tasteSeedRefetchTimers = TASTE_SEED_REFETCH_DELAYS_MS.map((delay, i) =>
    setTimeout(() => {
      if (storage.get(storage.KEYS.PROFILE_ID) !== profileId) {
        cancelTasteSeedRefetches();
        return;
      }
      void queryClient.invalidateQueries({ queryKey: recKeys.all });
      if (i === last) {
        bumpHomeRefreshSignal(queryClient);
        tasteSeedRefetchTimers = [];
      }
    }, delay),
  );
}

/** What the picker changed: titles to add to favourites and favourites to remove. */
export interface TasteSeedChanges {
  add: string[];
  remove: string[];
}

export interface TasteSeedSaveResult {
  /** Favourites the server actually created; titles already favourited don't count. */
  added: number;
  removed: number;
}

/**
 * Submit additions in batches up to the API limit. Most sessions need just
 * one refresh. Then remove the favorites the viewer unselected.
 *
 * The batch goes first because the server waits for its refresh before
 * answering, and only when no refresh is already queued or running for the
 * profile; a removal sent before it would queue one and cut that wait short.
 * Each removal asks for a further refresh, which the delayed refetches pick up.
 * The batch endpoint needs at least one title, so a save that only removes
 * favourites skips it. Adding and removing are both idempotent, so a save that
 * failed partway can simply be sent again.
 *
 * Every request carries the profile captured when the save started, so a
 * profile switch partway through (in another tab, say) cannot send the rest of
 * the save as the newly active profile.
 */
export function useSubmitTasteSeed() {
  const queryClient = useQueryClient();
  // Favourites and recommendation surfaces. The server waits for the
  // profile's refresh before answering the batch, so the rows usually already
  // reflect the picks; the delayed refetches cover a refresh that took longer
  // than that wait, and the ones the removals asked for.
  const refreshSurfaces = () => {
    // Includes favorites and recommendations. Leave the picker as soon as
    // the write completes, even if a refresh is still reading its pages.
    void invalidateMediaSurfaceQueries(queryClient);
    bumpHomeRefreshSignal(queryClient);
    scheduleTasteSeedRefetches(queryClient);
  };
  return useMutation({
    // Run even while the browser reports itself offline. A paused save would
    // only capture its profile once it resumed, so a profile switch in
    // another tab meanwhile would send these removals as that profile; this
    // way an offline save fails at once and the page shows the error.
    ...personalStateMutationOptions,
    mutationFn: async ({ add, remove }: TasteSeedChanges): Promise<TasteSeedSaveResult> => {
      const profileContext = captureProfileRequestContext() ?? undefined;
      let added = 0;
      for (let i = 0; i < add.length; i += MAX_PICKS_PER_REQUEST) {
        const result = await v2("POST /api/v2/recommendations/taste-seed", {
          body: { item_ids: add.slice(i, i + MAX_PICKS_PER_REQUEST) },
          profileContext,
        });
        added += result.added;
      }
      // One at a time: each removal also notifies connected watch providers,
      // and the save stops at the first failure.
      for (const itemId of remove) {
        await v2("DELETE /api/v2/favorites/{item_id}", {
          path: { item_id: itemId },
          timeoutMs: PERSONAL_STATE_WRITE_TIMEOUT_MS,
          profileContext,
        });
      }
      return { added, removed: remove.length };
    },
    // A partially failed save can also have changed favorites.
    onSettled: refreshSurfaces,
  });
}
