import type { QueryClient } from "@tanstack/react-query";
import { catalogKeys } from "@/hooks/queries/keys";
import { createCatalogSearchState } from "@/hooks/queries/catalog";

/**
 * Fills the cache as Explore all of a Home row, a library page's row and a
 * plain catalog page do, and answers which of them were marked stale since.
 */
export function cacheCatalogPages(queryClient: QueryClient) {
  const row = { source: "section", section_id: "recent" } as const;
  const homeRow = { ...row, scope: "home" } as const;
  const libraryRow = { ...row, scope: "library", library_id: 7 } as const;
  const keys = {
    "home titles": catalogKeys.list({ ...homeRow, limit: 60, offset: 60, snapshot: "s" }),
    "home filters": catalogKeys.filters(homeRow),
    "home filter search": [
      "catalogFacetSearch",
      "genre",
      "dra",
      20,
      createCatalogSearchState("section", homeRow),
    ],
    "library row": catalogKeys.list({ ...libraryRow, limit: 60, offset: 0 }),
    "catalog page": catalogKeys.list({ source: "query", limit: 60, offset: 0 }),
  };
  for (const key of Object.values(keys)) queryClient.setQueryData(key, {});
  return () =>
    Object.entries(keys)
      .filter(([, key]) => queryClient.getQueryState(key)?.isInvalidated)
      .map(([name]) => name);
}

export const HOME_CATALOG_PAGES = ["home titles", "home filters", "home filter search"];
