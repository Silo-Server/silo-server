import { useLayoutEffect } from "react";
import { hashKey, useQuery, useQueryClient } from "@tanstack/react-query";
import { catalogItemFromV2, type CatalogCardItem } from "@/api/v2/catalog";
import {
  type RecommendationSectionResponse,
  discoverFromV2,
  recommendationSectionFromV2,
} from "@/api/v2/recommendations";
import { captureProfileRequestContext } from "@/api/client";
import {
  isTransientV2Error,
  V2ProblemError,
  v2,
  type V2PathParams,
  type V2Result,
} from "@/api/v2/request";
import { artworkQuery } from "@/lib/artworkWidths";
import { recKeys } from "./keys";

const SIMILAR_ITEMS_LIMIT = 12;

/** A recommendation list: the recommended cards, best first. */
export interface RecommendationResponse {
  items: CatalogCardItem[];
}

export type TasteProfileResponse = V2Result<"GET /api/v2/recommendations/taste-profile">;

function cardList(body: {
  items: Parameters<typeof catalogItemFromV2>[0][];
}): RecommendationResponse {
  return { items: body.items.map(catalogItemFromV2) };
}

export function useSimilarItems(itemId: string) {
  return useQuery({
    queryKey: recKeys.similar(itemId),
    queryFn: ({ signal }): Promise<RecommendationResponse> =>
      v2("GET /api/v2/recommendations/similar/{item_id}", {
        path: { item_id: itemId },
        query: { limit: SIMILAR_ITEMS_LIMIT, ...artworkQuery("row") },
        signal,
      }).then(cardList),
    staleTime: 3600_000,
    enabled: !!itemId,
  });
}

export function useTasteProfile() {
  return useQuery({
    queryKey: recKeys.tasteProfile(),
    queryFn: ({ signal }): Promise<TasteProfileResponse> =>
      v2("GET /api/v2/recommendations/taste-profile", { signal }),
    staleTime: 300_000,
  });
}

const scopeHeader = "X-Silo-Discover-Scope";

export function useDiscover() {
  const client = useQueryClient();
  const profile = captureProfileRequestContext();
  // Scope cached rows to the viewer without putting credentials in the key.
  const queryKey = [
    ...recKeys.discover(),
    profile?.serverOrigin,
    profile?.authContextVersion,
    profile?.profileId,
    profile?.profileTokenGeneration,
  ] as const;
  const query = useQuery({
    queryKey,
    queryFn: async ({ signal }) => {
      try {
        let scope: string | null = null;
        const result = await v2("GET /api/v2/recommendations/discover", {
          onResponse: (response) => {
            scope = response.headers.get(scopeHeader);
          },
          signal,
          profileContext: profile ?? undefined,
        });
        return { ...discoverFromV2(result), scope };
      } catch (error) {
        // An open socket cannot confirm this request's access. Keep rows only
        // when the failed read independently resolved the same viewer policy.
        const current =
          error instanceof V2ProblemError && isTransientV2Error(error)
            ? error.headers.get(scopeHeader)
            : null;
        const cached = client.getQueryData<{ scope?: string | null }>(queryKey);
        if (!signal.aborted && cached && (!current || current !== cached.scope)) {
          // Cancelling a retry restores the last manual write. It must remain
          // stale so returning to For You starts a read instead of staying empty.
          client.setQueryData(queryKey, { rows: [] }, { updatedAt: 0 });
        }
        throw error;
      }
    },
    staleTime: 300_000,
  });
  // Reconnect can happen before React renders the paused state. Clear rows
  // at the cache transition so cancellation and resume cannot restore them.
  const queryHash = hashKey(queryKey);
  useLayoutEffect(() => {
    const cache = client.getQueryCache();
    const clearPaused = () => {
      const entry = cache.get(queryHash);
      if (entry?.state.fetchStatus === "paused" && entry.state.dataUpdatedAt > 0) {
        client.setQueryData(entry.queryKey, { rows: [] }, { updatedAt: 0 });
      }
    };
    clearPaused();
    return cache.subscribe((event) => {
      if (event.type === "updated" && event.query.queryHash === queryHash) clearPaused();
    });
  }, [client, queryHash]);
  return query;
}

/** The section kinds the contract serves; a discover row's `section_kind` is one of these. */
export type RecommendationSectionKind =
  V2PathParams<"GET /api/v2/recommendations/section/{kind}">["kind"];

const RECOMMENDATION_SECTION_KINDS: readonly RecommendationSectionKind[] = [
  "for-you-main",
  "cluster",
  "similar-users",
  "popular",
  "recently-added",
  "top-rated",
  "genre",
];

export function isRecommendationSectionKind(
  kind: string | undefined,
): kind is RecommendationSectionKind {
  return (RECOMMENDATION_SECTION_KINDS as readonly string[]).includes(kind ?? "");
}

/** Reads one section; an unknown `kind` (a hand-typed URL) leaves the query disabled. */
export function useRecommendationSection(kind: string | undefined, key?: string) {
  const sectionKind = isRecommendationSectionKind(kind) ? kind : undefined;
  return useQuery({
    queryKey: recKeys.section(kind ?? "", key),
    queryFn: ({ signal }): Promise<RecommendationSectionResponse> =>
      v2("GET /api/v2/recommendations/section/{kind}", {
        path: { kind: sectionKind ?? "for-you-main" },
        query: { key },
        signal,
      }).then(recommendationSectionFromV2),
    staleTime: 300_000,
    enabled: sectionKind !== undefined,
  });
}

export function useRecentlyAdded(days?: number) {
  return useQuery({
    queryKey: [...recKeys.all, "recently-added", days ?? 14],
    queryFn: ({ signal }): Promise<RecommendationResponse> =>
      v2("GET /api/v2/recommendations/recently-added", { query: { days }, signal }).then(cardList),
    staleTime: 600_000,
  });
}
