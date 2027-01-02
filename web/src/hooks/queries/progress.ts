import { useCallback, useState } from "react";
import {
  keepPreviousData,
  useMutation,
  useQuery,
  useQueries,
  useQueryClient,
} from "@tanstack/react-query";
import type { ItemDetail } from "@/api/types";
import { StaleApiRequestContextError, type ProfileRequestContextSnapshot } from "@/api/client";
import { catalogItemFromV2, type CatalogCardItem } from "@/api/v2/catalog";
import {
  v2,
  V2ProblemError,
  isTransientV2Error,
  v2RetryDelayMs,
  V2TimeoutError,
  V2TransportError,
  type V2Result,
} from "@/api/v2/request";
import { artworkQuery } from "@/lib/artworkWidths";
import { catalogKeys, progressKeys } from "./keys";
import { fetchCatalogItemDetail } from "./catalogRead";
import { catalogSearchCapabilitiesQuery } from "./personSearch";

interface ContinueWatchingOptions {
  enabled?: boolean;
}

/** The first page of the profile's progress list as the v2 contract returns it. */
export type ProgressList = V2Result<"GET /api/v2/progress">;
export type ProgressListEntry = ProgressList["items"][number];

export function useProgressList(libraryId?: number, options?: ContinueWatchingOptions) {
  return useQuery({
    queryKey: progressKeys.list("in_progress", libraryId),
    queryFn: ({ signal }) =>
      v2("GET /api/v2/progress", {
        signal,
        query: {
          status: "in_progress",
          limit: 20,
          library_id: libraryId ? String(libraryId) : undefined,
        },
      }),
    enabled: options?.enabled ?? true,
  });
}

export interface ContinueWatchingItem {
  progress: ProgressListEntry;
  detail: CatalogCardItem | ItemDetail | undefined;
  isLoading: boolean;
}

function unsupportedRoute(error: unknown) {
  return (
    (error instanceof V2ProblemError || error instanceof V2TransportError) &&
    [404, 405, 501].includes(error.status)
  );
}

// Search discovery can depend on ranking session storage even when
// individual catalog reads work. Respect a busy server's retry hint.
function searchUnavailable(error: unknown) {
  return (
    error instanceof V2ProblemError &&
    error.status === 503 &&
    error.problemType === "dependency_unavailable" &&
    !error.headers.has("Retry-After")
  );
}

// The cards wait for the retry, so skip it when the server asks for longer.
const DISCOVERY_RETRY_MS = 1000;
const DISCOVERY_RETRY_MAX_MS = 5000;

async function fetchOnDeckCards(ids: string[], signal: AbortSignal) {
  try {
    const result = await v2("POST /api/v2/catalog/items/batch", {
      body: { ids },
      query: artworkQuery("onDeck"),
      signal,
    });
    // On episode detail the series backdrop is backdrop_url. An episode
    // card carries it separately, and its poster is a still.
    return result.items.map((item) =>
      catalogItemFromV2({ ...item, backdrop_url: item.series_backdrop_url ?? item.backdrop_url }),
    );
  } catch (error) {
    // During an upgrade the node answering the read can predate the one
    // advertising it. Don't turn overload or a timeout into 20 more reads.
    if (unsupportedRoute(error)) return null;
    throw error;
  }
}

export function useContinueWatching(
  libraryId?: number,
  options?: ContinueWatchingOptions,
): {
  items: ContinueWatchingItem[];
  isLoading: boolean;
} {
  const enabled = options?.enabled ?? true;
  const progress = useProgressList(libraryId, options);
  // Stop observing the batch on leaving post-roll, so the request is
  // cancelled even though the player stays mounted.
  const entries = enabled ? (progress.data?.items ?? []) : [];
  const ids = entries.map((entry) => entry.media_item_id);
  const capabilities = useQuery({
    ...catalogSearchCapabilitiesQuery(),
    enabled,
    // A refusal for a moment must not leave the rail empty until the next
    // post-roll. A final answer, a timeout, and one the individual reads
    // handle need no second try.
    retry: (failures, error) =>
      failures < 1 &&
      isTransientV2Error(error) &&
      !(error instanceof V2TimeoutError) &&
      !unsupportedRoute(error) &&
      !searchUnavailable(error) &&
      v2RetryDelayMs(error, DISCOVERY_RETRY_MS) <= DISCOVERY_RETRY_MAX_MS,
    retryDelay: (_, error) => v2RetryDelayMs(error, DISCOVERY_RETRY_MS),
  });
  const supportsBatch = capabilities.data?.items_batch === true;
  // A stale list is still on screen while it refreshes. Wait for the
  // current IDs before asking for their cards.
  const loadCards = !progress.isFetching && ids.length > 0;
  // Once a replica rejects the batch, keep just the individual reads active
  // for this post-roll. A catalog refresh would otherwise start both.
  const [olderReplica, setOlderReplica] = useState(false);
  if (!enabled && olderReplica) setOlderReplica(false);
  const loadBatch = loadCards && supportsBatch && !olderReplica;
  const cards = useQuery({
    queryKey: [...catalogKeys.onDeck, ids],
    queryFn: ({ signal }) => fetchOnDeckCards(ids, signal),
    enabled: loadBatch,
    // A refusal (null) holds for this post-roll only. The next one asks again.
    staleTime: ({ state }) => (state.data === null ? 0 : 2 * 60 * 1000),
    // The list changes as titles finish. Its other cards stay on screen
    // while the new batch loads.
    placeholderData: keepPreviousData,
  });
  if (
    loadBatch &&
    cards.isSuccess &&
    !cards.isPlaceholderData &&
    !cards.isFetching &&
    cards.data === null
  ) {
    setOlderReplica(true);
  }

  // On older servers, or when search discovery is unavailable, retain
  // individual reads. Never retry a missing batch ID as a detail.
  const individual = supportsBatch
    ? olderReplica
    : capabilities.isSuccess ||
      unsupportedRoute(capabilities.error) ||
      searchUnavailable(capabilities.error);
  // A cached negative capability can be refreshing on a newer node.
  const loadDetails = loadCards && !capabilities.isFetching && !cards.isFetching;
  const detailQueries = useQueries({
    queries: (individual ? entries : []).map((entry) => ({
      queryKey: catalogKeys.onDeckDetail(entry.media_item_id),
      queryFn: ({ signal }) =>
        fetchCatalogItemDetail(entry.media_item_id, undefined, { signal }, "onDeck"),
      enabled: loadDetails && !!entry.media_item_id,
      staleTime: 2 * 60 * 1000,
    })),
  });

  const byId = new Map(cards.data?.map((card) => [card.content_id, card]));
  const items: ContinueWatchingItem[] = entries.map((entry, i) => ({
    progress: entry,
    detail: individual ? detailQueries[i]?.data : byId.get(entry.media_item_id),
    isLoading: individual
      ? !!detailQueries[i]?.isLoading
      : capabilities.isLoading || cards.isLoading,
  }));

  return {
    items,
    isLoading: enabled && progress.isLoading,
  };
}

interface ReportMediaProgressVars {
  contentId: string;
  positionSeconds: number;
  durationSeconds: number;
  forceOverwrite?: boolean;
}

// The mutation cache keeps a report's variables after it settles. The captured
// session holds tokens that must not stay there, so it is kept beside them.
const reportContexts = new WeakMap<ReportMediaProgressVars, ProfileRequestContextSnapshot>();

/**
 * Returns a function that saves a position for the profile that listened,
 * captured with the position. Null, when no session can carry it, refuses the
 * write: it must not go out as whoever is active when it is sent.
 */
export function useReportMediaProgress() {
  const queryClient = useQueryClient();
  const { mutate } = useMutation({
    mutationFn: async (report: ReportMediaProgressVars) => {
      const { contentId, positionSeconds, durationSeconds, forceOverwrite = true } = report;
      const profileContext = reportContexts.get(report);
      if (!profileContext) throw new StaleApiRequestContextError();
      const result = await v2("POST /api/v2/sync/progress", {
        profileContext,
        body: {
          items: [
            {
              media_item_id: contentId,
              position_ms: Math.round(positionSeconds * 1000),
              duration_ms: Math.round(durationSeconds * 1000),
              force_overwrite: forceOverwrite,
            },
          ],
        },
      });
      const failed = result.items.find((item) => item.status === "failure");
      if (failed?.status === "failure") throw new Error(failed.failure.detail);
      return result;
    },
    onSuccess: (_data, variables) => {
      // Progress genuinely changed → refresh progress-derived surfaces
      // (continue-watching etc.). Scope the catalog invalidation to THIS item's
      // detail rather than all of `catalog`: a progress report fires every ~10s
      // during playback, and invalidating catalogKeys.all refetched every active
      // browse/detail query — including the large audiobook author/narrator
      // group lists — on every tick.
      queryClient.invalidateQueries({ queryKey: progressKeys.all });
      queryClient.invalidateQueries({
        queryKey: catalogKeys.itemDetail(variables.contentId),
      });
    },
  });
  return useCallback(
    (report: ReportMediaProgressVars, profileContext: ProfileRequestContextSnapshot | null) => {
      if (profileContext) reportContexts.set(report, profileContext);
      mutate(report);
    },
    [mutate],
  );
}
