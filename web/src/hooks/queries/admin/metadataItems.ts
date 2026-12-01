import { useInfiniteQuery } from "@tanstack/react-query";

import { listAdminMetadataItems, type AdminMetadataItemsQuery } from "@/api/v2/adminMetadataItems";
import { adminKeys } from "../keys";

const ADMIN_METADATA_ITEMS_STALE_TIME = 30_000;

/**
 * The Metadata Manager's movie and series rows in title order, one page at a
 * time. The server binds each cursor to the query that produced it, so a new
 * query starts again from its first page.
 */
export function useAdminMetadataItems(query: AdminMetadataItemsQuery) {
  // Filters are a set: sorted so the same selection shares one cache entry.
  const filters = [...new Set(query.filters ?? [])].sort();
  const normalized: AdminMetadataItemsQuery = {
    libraryId: query.libraryId || undefined,
    q: query.q?.trim() || undefined,
    type: query.type,
    filters: filters.length ? filters : undefined,
  };
  return useInfiniteQuery({
    queryKey: adminKeys.metadataItems({ ...normalized }),
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam, signal }) => listAdminMetadataItems(normalized, pageParam, signal),
    // A cursor the list already visited would loop; stop there.
    getNextPageParam: (last, _pages, _lastParam, params) =>
      last.nextCursor && !params.includes(last.nextCursor) ? last.nextCursor : undefined,
    // A new search keeps the rows on screen until its first page arrives.
    placeholderData: (previous) => previous,
    staleTime: ADMIN_METADATA_ITEMS_STALE_TIME,
  });
}
