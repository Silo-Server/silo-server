import { useMutation, useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import type { HomeLayoutResponse, ItemDetail, LibraryLayoutResponse } from "@/api/types";
import type { components } from "@/api/v2/schema";
import { isNotFoundProblem, v2, V2ProblemError, type V2Result } from "@/api/v2/request";
import { artworkQuery } from "@/lib/artworkWidths";
import { catalogKeys, progressKeys, sectionKeys } from "./keys";
import { fetchCatalogItemDetail } from "./catalogRead";

interface ContinueWatchingOptions {
  enabled?: boolean;
}

/** The server's default continue-watching section identifiers (internal/sections/defaults.go). */
const DEFAULT_CONTINUE_WATCHING_SECTION_ID = "default-continue-watching";
const NON_VIDEO_CONTINUE_SECTION_IDS = new Set([
  "default-continue-listening",
  "default-continue-reading",
]);
const NON_VIDEO_CONTINUE_TITLE_KEYS = new Set([
  "home.section.continueListening",
  "home.section.continueReading",
]);
const ON_DECK_ITEM_LIMIT = 20;

interface ContinueSectionEntry {
  id: string;
  section_type: string;
  title_key?: string;
}

function findHomeContinueWatchingSectionId(
  sections: readonly ContinueSectionEntry[],
): string | undefined {
  const candidates = sections.filter((section) => section.section_type === "continue_watching");
  return (
    candidates.find((section) => section.id === DEFAULT_CONTINUE_WATCHING_SECTION_ID)?.id ??
    candidates.find((section) => section.title_key === "home.section.continueWatching")?.id ??
    candidates.find(
      (section) =>
        !NON_VIDEO_CONTINUE_SECTION_IDS.has(section.id) &&
        !(section.title_key && NON_VIDEO_CONTINUE_TITLE_KEYS.has(section.title_key)),
    )?.id
  );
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
          limit: ON_DECK_ITEM_LIMIT,
          library_id: libraryId ? String(libraryId) : undefined,
        },
      }),
    enabled: options?.enabled ?? true,
  });
}

/** Card fields On Deck reads from each hydrated continue-watching item. */
export type ContinueWatchingDetail = Pick<
  ItemDetail,
  | "content_id"
  | "title"
  | "series_id"
  | "series_title"
  | "season_number"
  | "episode_number"
  | "episode_labels"
  | "air_date"
> & {
  backdrop_url?: string;
  poster_url?: string;
};

export interface ContinueWatchingItem {
  progress: ProgressListEntry;
  detail: ContinueWatchingDetail | undefined;
  isLoading: boolean;
}

type CatalogItemV2 = components["schemas"]["CatalogItem"];

function continueWatchingFromSectionItem(item: CatalogItemV2): ContinueWatchingItem {
  const contentId = item.play_content_id || item.content_id;
  return {
    progress: {
      media_item_id: contentId,
      position_seconds: item.position_seconds ?? 0,
      duration_seconds: item.duration_seconds ?? 0,
      completed: item.user_state?.played ?? false,
      updated_at: item.progress_updated_at ?? "",
    },
    detail: {
      content_id: contentId,
      title: item.title,
      series_id: item.series_id,
      series_title: item.series_title,
      season_number: item.season_number,
      episode_number: item.episode_number,
      episode_labels: item.episode_labels,
      air_date: item.air_date,
      backdrop_url: item.backdrop_url || undefined,
      poster_url: item.poster_url || undefined,
    },
    isLoading: false,
  };
}

async function fetchHomeContinueWatchingSection(
  sectionId: string,
  signal?: AbortSignal,
): Promise<CatalogItemV2[]> {
  const read = (itemLimit?: number) =>
    v2("GET /api/v2/home/sections/{id}/items", {
      path: { id: sectionId },
      query: {
        ...artworkQuery("onDeck"),
        ...(itemLimit === undefined ? {} : { item_limit: itemLimit }),
      },
      signal,
    }).then((section) => section.items);
  try {
    return await read(ON_DECK_ITEM_LIMIT);
  } catch (error) {
    const rejected = error instanceof V2ProblemError && error.status === 422;
    if (!rejected) throw error;
    return read();
  }
}

async function fetchLibraryContinueWatchingSection(
  libraryId: number,
  sectionId: string,
  signal?: AbortSignal,
): Promise<CatalogItemV2[]> {
  const section = await v2("GET /api/v2/library/{id}/sections/{section_id}/items", {
    path: { id: String(libraryId), section_id: sectionId },
    query: artworkQuery("onDeck"),
    signal,
  });
  return section.items;
}

/**
 * Fallback used only when the viewer's resolved Home or Library layout hides or
 * removes the `continue_watching` section, so post-roll On Deck still renders
 * in-progress items without regressing layout customization.
 */
async function fetchContinueWatchingFallback(
  libraryId: number | undefined,
  signal?: AbortSignal,
): Promise<ContinueWatchingItem[]> {
  const progress = await v2("GET /api/v2/progress", {
    query: {
      status: "in_progress",
      limit: ON_DECK_ITEM_LIMIT,
      library_id: libraryId ? String(libraryId) : undefined,
    },
    signal,
  });
  const entries = progress.items.filter((entry) => Boolean(entry.media_item_id));
  if (entries.length === 0) return [];
  const details = await Promise.all(
    entries.map((entry) =>
      fetchCatalogItemDetail(entry.media_item_id, undefined, { signal }, "onDeck").catch(
        (error) => {
          if (signal?.aborted) throw error;
          return undefined;
        },
      ),
    ),
  );
  return entries.map((entry, i) => ({
    progress: entry,
    detail: details[i],
    isLoading: false,
  }));
}

/**
 * Hydrates On Deck cards in a single section read instead of issuing a
 * progress list request followed by up to 20 per-item detail fetches. Falls
 * back to `/api/v2/progress` + per-item detail only when the profile or admin
 * hid the `continue_watching` section from the resolved layout.
 */
async function fetchContinueWatchingItems(
  queryClient: QueryClient,
  libraryId?: number,
  signal?: AbortSignal,
): Promise<ContinueWatchingItem[]> {
  if (libraryId !== undefined) {
    const cachedLayout = queryClient.getQueryData<LibraryLayoutResponse>(
      sectionKeys.libraryLayout(libraryId),
    );
    const cachedSectionId = cachedLayout?.sections.find(
      (section) => section.section_type === "continue_watching",
    )?.id;
    if (cachedLayout && !cachedSectionId) {
      return fetchContinueWatchingFallback(libraryId, signal);
    }
    const targetId = cachedSectionId ?? DEFAULT_CONTINUE_WATCHING_SECTION_ID;
    try {
      const items = await fetchLibraryContinueWatchingSection(libraryId, targetId, signal);
      return items.map(continueWatchingFromSectionItem);
    } catch (error) {
      if (!isNotFoundProblem(error)) throw error;
      const layout = await v2("GET /api/v2/library/{id}/layout", {
        path: { id: String(libraryId) },
        signal,
      });
      const resolvedId = layout.sections.find(
        (section) => section.section_type === "continue_watching",
      )?.id;
      if (!resolvedId || resolvedId === targetId) {
        return fetchContinueWatchingFallback(libraryId, signal);
      }
      try {
        const items = await fetchLibraryContinueWatchingSection(libraryId, resolvedId, signal);
        return items.map(continueWatchingFromSectionItem);
      } catch (retryError) {
        if (!isNotFoundProblem(retryError)) throw retryError;
        return fetchContinueWatchingFallback(libraryId, signal);
      }
    }
  }

  const cachedLayout = queryClient.getQueryData<HomeLayoutResponse>(sectionKeys.homeLayout());
  const cachedSectionId = cachedLayout
    ? findHomeContinueWatchingSectionId(cachedLayout.sections)
    : undefined;
  if (cachedLayout && !cachedSectionId) {
    return fetchContinueWatchingFallback(undefined, signal);
  }
  const targetId = cachedSectionId ?? DEFAULT_CONTINUE_WATCHING_SECTION_ID;
  try {
    const items = await fetchHomeContinueWatchingSection(targetId, signal);
    return items.map(continueWatchingFromSectionItem);
  } catch (error) {
    if (!isNotFoundProblem(error)) throw error;
    const layout = await v2("GET /api/v2/home/layout", { signal });
    const resolvedId = findHomeContinueWatchingSectionId(layout.sections);
    if (!resolvedId || resolvedId === targetId) {
      return fetchContinueWatchingFallback(undefined, signal);
    }
    try {
      const items = await fetchHomeContinueWatchingSection(resolvedId, signal);
      return items.map(continueWatchingFromSectionItem);
    } catch (retryError) {
      if (!isNotFoundProblem(retryError)) throw retryError;
      return fetchContinueWatchingFallback(undefined, signal);
    }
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
  const queryClient = useQueryClient();
  const query = useQuery({
    queryKey: progressKeys.onDeck(libraryId),
    queryFn: ({ signal }) => fetchContinueWatchingItems(queryClient, libraryId, signal),
    enabled,
    staleTime: 2 * 60 * 1000,
  });

  return {
    items: query.data ?? [],
    isLoading: enabled && query.isLoading,
  };
}

interface ReportMediaProgressVars {
  contentId: string;
  positionSeconds: number;
  durationSeconds: number;
  forceOverwrite?: boolean;
}

export function useReportMediaProgress() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async ({
      contentId,
      positionSeconds,
      durationSeconds,
      forceOverwrite = true,
    }: ReportMediaProgressVars) => {
      const result = await v2("POST /api/v2/sync/progress", {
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
}
