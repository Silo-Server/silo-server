import { useCallback } from "react";
import {
  onlineManager,
  useMutation,
  useQuery,
  useQueries,
  useQueryClient,
} from "@tanstack/react-query";
import type { ItemDetail } from "@/api/types";
import {
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { v2, type V2Result } from "@/api/v2/request";
import { catalogKeys, progressKeys } from "./keys";
import { fetchCatalogItemDetail } from "./catalogRead";
import { cancelItemDetailQueries, expireEditionProgress } from "./mediaSurfaceRefresh";
import { PERSONAL_STATE_WRITE_KEY } from "./personalStateWrites";
import { applyEditionProgress, applyPlaybackProgressToCache } from "./playbackProgressCache";

interface ContinueWatchingOptions {
  enabled?: boolean;
}

/** The first page of the profile's progress list as the v2 contract returns it. */
export type ProgressList = V2Result<"GET /api/v2/progress">;
export type ProgressListEntry = ProgressList["items"][number];

export function useProgressList(libraryId?: number, options?: ContinueWatchingOptions) {
  return useQuery({
    queryKey: progressKeys.list("in_progress", libraryId),
    queryFn: () =>
      v2("GET /api/v2/progress", {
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
  detail: ItemDetail | undefined;
  isLoading: boolean;
}

export function useContinueWatching(
  libraryId?: number,
  options?: ContinueWatchingOptions,
): {
  items: ContinueWatchingItem[];
  isLoading: boolean;
} {
  const enabled = options?.enabled ?? true;
  const { data: progressData, isLoading: progressLoading } = useProgressList(libraryId, {
    enabled,
  });

  const entries = progressData?.items ?? [];

  // The player's On Deck row draws these details as cards, so it keeps its own
  // card-width copy under a longer key than the detail page's; invalidating the
  // item's detail still reaches it.
  const detailQueries = useQueries({
    queries: entries.map((entry) => ({
      queryKey: [...catalogKeys.itemDetail(entry.media_item_id), "on-deck"],
      queryFn: ({ signal }) =>
        fetchCatalogItemDetail(entry.media_item_id, undefined, { signal }, "onDeck"),
      enabled: enabled && !!entry.media_item_id,
      staleTime: 2 * 60 * 1000,
    })),
  });

  const items: ContinueWatchingItem[] = entries.map((entry, i) => ({
    progress: entry,
    detail: detailQueries[i]?.data,
    isLoading: detailQueries[i]?.isLoading ?? true,
  }));

  return {
    items,
    isLoading: enabled && progressLoading,
  };
}

interface MediaProgressReport {
  contentId: string;
  positionSeconds: number;
  durationSeconds: number;
}

interface ReportMediaProgressVars extends MediaProgressReport {
  /** When it was played, for a report made offline. */
  playedAt?: string;
}

// The mutation cache keeps a report's variables after it settles. The captured
// session holds tokens that must not stay there, so it is kept beside them.
const reportContexts = new WeakMap<ReportMediaProgressVars, ProfileRequestContextSnapshot>();

/**
 * Returns a function that saves the position a running player plays, for the
 * profile that listened, captured with the position. Null, when no session can
 * carry it, refuses the write: it must not go out as whoever is active when it
 * is sent.
 */
export function useReportMediaProgress() {
  const queryClient = useQueryClient();
  const { mutate } = useMutation({
    // A page that owes a refresh waits for the write, or it would read the position before it.
    mutationKey: PERSONAL_STATE_WRITE_KEY,
    mutationFn: async (report: ReportMediaProgressVars) => {
      const { contentId, positionSeconds, durationSeconds, playedAt } = report;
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
              // What plays now counts, also further back. A report that waited for the connection
              // counts only if no other device has played since.
              ...(playedAt ? { updated_at: playedAt } : { force_overwrite: true }),
            },
          ],
        },
      });
      const failed = result.items.find((item) => item.status === "failure");
      if (failed?.status === "failure") throw new Error(failed.failure.detail);
      return result;
    },
    onMutate: async (report) => {
      const profileContext = reportContexts.get(report);
      // After a profile switch the cache is another profile's.
      if (!profileContext || !isCapturedProfileAuthorityActive(profileContext)) return;
      const { contentId, positionSeconds, durationSeconds } = report;
      await cancelItemDetailQueries(queryClient, contentId);
      applyPlaybackProgressToCache(queryClient, { contentId, positionSeconds, durationSeconds });
      if (durationSeconds > 0) {
        const ratio = Math.min(1, positionSeconds / durationSeconds);
        applyEditionProgress(queryClient, contentId, ratio, positionSeconds);
      }
    },
    onSuccess: (_data, { contentId }) => {
      // Progress genuinely changed → refresh progress-derived surfaces
      // (continue-watching etc.). Scope the catalog invalidation to THIS item's
      // detail and its book's rather than all of `catalog`: a progress report
      // fires every ~10s during playback, and invalidating catalogKeys.all
      // refetched every active browse/detail query, including the large
      // audiobook author/narrator group lists, on every tick.
      queryClient.invalidateQueries({ queryKey: progressKeys.all });
      queryClient.invalidateQueries({ queryKey: catalogKeys.itemDetail(contentId) });
      expireEditionProgress(queryClient, contentId, "book");
    },
  });
  return useCallback(
    (report: MediaProgressReport, profileContext: ProfileRequestContextSnapshot | null) => {
      const online = onlineManager.isOnline();
      const captured = { ...report, playedAt: online ? undefined : new Date().toISOString() };
      if (profileContext) reportContexts.set(captured, profileContext);
      mutate(captured);
    },
    [mutate],
  );
}
