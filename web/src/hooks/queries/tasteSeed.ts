import { useEffect } from "react";
import {
  infiniteQueryOptions,
  useInfiniteQuery,
  useMutation,
  useQueryClient,
} from "@tanstack/react-query";
import type { InfiniteData, QueryClient } from "@tanstack/react-query";
import { catalogItemFromV2, type CatalogCardItem } from "@/api/v2/catalog";
import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  type ProfileRequestContextSnapshot,
  StaleApiRequestContextError,
} from "@/api/client";
import { v2, V2ProblemError } from "@/api/v2/request";
import { useRealtimeConnectionState } from "@/components/realtimeEventsContext";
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
export function tasteSeedItemsKey(profile: ProfileRequestContextSnapshot | null) {
  return [
    ...recKeys.tasteSeedItems(),
    profile?.serverOrigin,
    profile?.authContextVersion,
    profile?.profileId,
    profile?.profileTokenGeneration,
  ] as const;
}

function tasteSeedOptions(profile: ProfileRequestContextSnapshot | null) {
  return infiniteQueryOptions({
    queryKey: tasteSeedItemsKey(profile),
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

export function useTasteSeedItems(profile: ProfileRequestContextSnapshot | null, enabled: boolean) {
  return useInfiniteQuery({ ...tasteSeedOptions(profile), enabled: enabled && !!profile });
}

// Start just the first page when the viewer reaches an invitation to pick.
// The picker joins this read even if the viewer opens it immediately.
export function usePrefetchTasteSeedItems(enabled = true) {
  const client = useQueryClient();
  const connection = useRealtimeConnectionState();
  useEffect(() => {
    if (!enabled || connection !== "live") return;
    const profile = captureProfileRequestContext();
    if (profile) void client.prefetchInfiniteQuery({ ...tasteSeedOptions(profile), pages: 1 });
  }, [client, connection, enabled]);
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

export class TasteSeedSaveError extends Error {
  constructor(
    cause: unknown,
    readonly added: number,
    readonly removed: number,
    readonly confirmed: ReadonlyMap<string, boolean>,
    readonly unconfirmed: readonly string[],
    readonly interrupted: boolean,
    readonly unsaved: number,
  ) {
    super("Incomplete taste seed save", { cause });
  }
}

// Reflect acknowledged writes even if the following refresh is slow or offline.
function reconcileFavorites(
  data: InfiniteData<TasteSeedItemsPage> | undefined,
  confirmed: ReadonlyMap<string, boolean>,
) {
  if (!data) return;
  return {
    ...data,
    pages: data.pages.map((page) => ({
      ...page,
      items: page.items.map((item) => {
        const saved = confirmed.get(item.content_id);
        if (saved === undefined) return item;
        const state = item.user_state ?? { played: false, in_watchlist: false };
        return { ...item, user_state: { ...state, is_favorite: saved } };
      }),
    })),
  };
}

// A ranked page can move or omit user state. Read current membership
// directly, without assuming the original write has finished.
export function useCheckTasteSeedFavorites(profile: ProfileRequestContextSnapshot | null) {
  const client = useQueryClient();
  return useMutation({
    networkMode: "always",
    retry: false,
    mutationFn: async (ids: readonly string[]) => {
      if (!profile || !isCapturedProfileAuthorityActive(profile)) {
        throw new StaleApiRequestContextError();
      }
      const membership = new Map<string, boolean>();
      // Newly added favorites normally fit in the newest page. Presence
      // proves membership, but absence from this page proves nothing.
      const concurrency = 4;
      if (ids.length > concurrency) {
        const page = await v2("GET /api/v2/favorites", {
          profileContext: profile,
          query: { limit: MAX_PICKS_PER_REQUEST },
        });
        const favorites = new Set(page.items.map((item) => item.content_id));
        for (const id of ids) if (favorites.has(id)) membership.set(id, true);
      }
      const remaining = ids.filter((id) => !membership.has(id));
      if (remaining.length) {
        const capability = await v2("GET /api/v2/capabilities/personal-lists", {
          profileContext: profile,
        });
        if (!capability.membership_supported) throw new TypeError("Membership unavailable");
      }
      for (let start = 0; start < remaining.length; start += concurrency) {
        if (!isCapturedProfileAuthorityActive(profile)) throw new StaleApiRequestContextError();
        await Promise.all(
          remaining.slice(start, start + concurrency).map(async (id) => {
            try {
              const result = await v2("GET /api/v2/favorites/{item_id}/membership", {
                profileContext: profile,
                path: { item_id: id },
              });
              if (result.item_id !== id || typeof result.is_member !== "boolean") {
                throw new TypeError("Missing favorite membership");
              }
              membership.set(id, result.is_member);
            } catch (error) {
              // A title outside the catalog has no readable membership.
              // Leave it out of the map, preserving the other answers.
              if (!(error instanceof V2ProblemError && error.status === 404)) throw error;
            }
          }),
        );
      }
      if (!isCapturedProfileAuthorityActive(profile)) throw new StaleApiRequestContextError();
      client.setQueryData<InfiniteData<TasteSeedItemsPage>>(tasteSeedItemsKey(profile), (data) =>
        reconcileFavorites(data, membership),
      );
      return membership;
    },
  });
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
 * favourites skips it. A missing response leaves membership uncertain.
 * The viewer can check membership by ID or repeat the interrupted request.
 *
 * Bind every write to the profile that rendered the picks. Another tab
 * can switch the active profile before Done or between batches.
 */
export function useSubmitTasteSeed(profileContext = captureProfileRequestContext()) {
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
    // Show offline failures immediately so the viewer can retry.
    ...personalStateMutationOptions,
    mutationFn: async ({ add, remove }: TasteSeedChanges): Promise<TasteSeedSaveResult> => {
      if (!profileContext || !isCapturedProfileAuthorityActive(profileContext)) {
        throw new StaleApiRequestContextError();
      }
      let added = 0;
      let removed = 0;
      let pending: string[] = [];
      let answered = false;
      const confirmed = new Map<string, boolean>();
      try {
        for (let i = 0; i < add.length; i += MAX_PICKS_PER_REQUEST) {
          const batch = add.slice(i, i + MAX_PICKS_PER_REQUEST);
          pending = batch;
          answered = false;
          const result = await v2("POST /api/v2/recommendations/taste-seed", {
            body: { item_ids: batch },
            profileContext,
          });
          answered = true;
          if (!Number.isInteger(result?.added) || result.added < 0 || result.added > batch.length) {
            throw new TypeError("Invalid taste seed count");
          }
          added += result.added;
          // A short count can mean either existing favorites or skipped
          // writes. Resolve this batch before continuing to other edits.
          if (result.added !== batch.length) throw new TypeError("Incomplete taste seed batch");
          for (const id of batch) confirmed.set(id, true);
        }
        // Each removal also notifies connected watch providers.
        for (const itemId of remove) {
          pending = [itemId];
          answered = false;
          await v2("DELETE /api/v2/favorites/{item_id}", {
            path: { item_id: itemId },
            timeoutMs: PERSONAL_STATE_WRITE_TIMEOUT_MS,
            profileContext,
          });
          removed++;
          confirmed.set(itemId, false);
        }
      } catch (cause) {
        // A rejected request has a definite outcome. A lost or malformed
        // response can follow a committed write, even on the first batch.
        const unconfirmed =
          cause instanceof V2ProblemError || cause instanceof StaleApiRequestContextError
            ? []
            : pending;
        if (!added && !removed && !unconfirmed.length) throw cause;
        queryClient.setQueryData<InfiniteData<TasteSeedItemsPage>>(
          tasteSeedItemsKey(profileContext),
          (data) => reconcileFavorites(data, confirmed),
        );
        throw new TasteSeedSaveError(
          cause,
          added,
          removed,
          confirmed,
          unconfirmed,
          !answered,
          add.length + remove.length - confirmed.size - unconfirmed.length,
        );
      }
      return { added, removed };
    },
    // A partially failed save can also have changed favorites.
    onSettled: refreshSurfaces,
  });
}
