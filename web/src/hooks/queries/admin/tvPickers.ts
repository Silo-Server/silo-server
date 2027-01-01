import { useInfiniteQuery } from "@tanstack/react-query";

import { captureProfileRequestContext } from "@/api/client";
import { adminTvScope, captureAdminTvAuthority, listAdminTvChannelPage } from "@/api/v2/adminTv";
import { listAdminTvSourceGroups } from "@/api/v2/adminTvLive";

const STALE_TIME = 30_000;

/** A live source's groups whose name holds `search`, fifty at a time. */
export function useAccessSourceGroups(sourceId: string, search: string, enabled: boolean) {
  const context = captureProfileRequestContext();
  return useInfiniteQuery({
    queryKey: [
      "admin",
      "tv",
      adminTvScope(context),
      "picker",
      "sourceGroups",
      sourceId,
      search,
    ] as const,
    queryFn: ({ pageParam, signal }) =>
      listAdminTvSourceGroups(
        sourceId,
        { q: search || undefined, cursor: pageParam },
        context ?? captureAdminTvAuthority(),
        signal,
      ),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.nextCursor,
    enabled: enabled && context !== null && sourceId !== "",
    retry: false,
    staleTime: STALE_TIME,
  });
}

/** The channels whose name or number holds `search`, twenty at a time, in lineup order. */
export function useAccessChannels(
  search: string,
  enabled: boolean,
  /** Only the channels of a collection, or of a source's group. */
  inside?: { collectionId: string } | { sourceId: string; group: string },
) {
  const context = captureProfileRequestContext();
  return useInfiniteQuery({
    queryKey: [
      "admin",
      "tv",
      adminTvScope(context),
      "picker",
      "channels",
      search,
      inside ?? null,
    ] as const,
    queryFn: ({ pageParam, signal }) =>
      listAdminTvChannelPage(
        {
          q: search || undefined,
          sort: "number",
          limit: 20,
          cursor: pageParam,
          ...(inside === undefined
            ? {}
            : "collectionId" in inside
              ? { collection_id: inside.collectionId }
              : { source_id: inside.sourceId, source_group: inside.group }),
        },
        context ?? captureAdminTvAuthority(),
        signal,
      ),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.nextCursor,
    enabled: enabled && context !== null,
    retry: false,
    staleTime: STALE_TIME,
  });
}
