import { catalogKeys } from "./keys";

export function queryKeyStartsWith(queryKey: readonly unknown[], prefix: readonly unknown[]) {
  return (
    prefix.length <= queryKey.length &&
    prefix.every((part, index) => {
      const candidate = queryKey[index];
      if (Object.is(part, candidate)) return true;
      if (
        typeof part !== "object" ||
        part === null ||
        typeof candidate !== "object" ||
        candidate === null
      ) {
        return false;
      }
      return JSON.stringify(part) === JSON.stringify(candidate);
    })
  );
}

// Only these shapes are narrowed by itemId. episodeKeys.byItem is left out on
// purpose: it is invalidated only through watchedKeys, and mapping it here
// would change which episode lists a refresh touches.
export function getQueryKeyItemId(queryKey: readonly unknown[]): string | undefined {
  if (!Array.isArray(queryKey) || queryKey.length < 2) return undefined;
  if (
    queryKey[0] === "items" &&
    (queryKey[1] === "detail" || queryKey[1] === "watchDetail" || queryKey[1] === "markers") &&
    typeof queryKey[2] === "string"
  ) {
    return queryKey[2];
  }
  // A series' season list, season detail and episodes are keyed by series.
  if (
    queryKey[0] === "catalog" &&
    (queryKey[1] === "items" || queryKey[1] === "series") &&
    typeof queryKey[2] === "string"
  ) {
    return queryKey[2];
  }
  // ratingKeys.list() shares the ["ratings", x] shape; "list" is not an item ID.
  if (queryKey[0] === "ratings" && typeof queryKey[1] === "string" && queryKey[1] !== "list") {
    return queryKey[1];
  }
  return undefined;
}

// isSharedCatalogView reports a catalog query that isn't keyed by one item: a
// browse page, its letter index or count, audiobook groups, a box set.
export function isSharedCatalogView(queryKey: readonly unknown[]): boolean {
  return queryKeyStartsWith(queryKey, catalogKeys.all) && getQueryKeyItemId(queryKey) === undefined;
}
