import { useQuery } from "@tanstack/react-query";
import type { QueryClient } from "@tanstack/react-query";
import { catalogKeys, mediaSurfaceKeys } from "@/hooks/queries/keys";

export function useSectionRefreshSignal() {
  return useQuery({
    queryKey: mediaSurfaceKeys.refreshSignal(),
    queryFn: () => 0,
    initialData: 0,
    staleTime: Number.POSITIVE_INFINITY,
    gcTime: Number.POSITIVE_INFINITY,
  });
}

export function bumpHomeRefreshSignal(queryClient: QueryClient) {
  queryClient.setQueryData<number>(
    mediaSurfaceKeys.refreshSignal(),
    (current) => (current ?? 0) + 1,
  );
}

/**
 * Marks what the Explore all pages of Home's rows have cached as stale: their
 * titles, filters and filter searches. For a change to the libraries a row
 * draws from; other catalog pages don't follow those.
 */
export function invalidateHomeRowCatalogQueries(queryClient: QueryClient) {
  return queryClient.invalidateQueries({
    predicate: ({ queryKey }) =>
      (queryKey[0] === catalogKeys.all[0] || queryKey[0] === "catalogFacetSearch") &&
      queryKey.some((part) => {
        const params = part as { source?: string; scope?: string } | null | undefined;
        return params?.source === "section" && params.scope === "home";
      }),
  });
}
