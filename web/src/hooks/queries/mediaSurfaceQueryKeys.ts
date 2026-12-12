// Shapes of the cached query keys a media-surface refresh matches on.

export function isWatchDetailQueryKey(queryKey: readonly unknown[]) {
  return queryKey[0] === "items" && queryKey[1] === "watchDetail";
}

export function isItemDetailQueryKey(queryKey: unknown, itemId: string) {
  return (
    Array.isArray(queryKey) &&
    ((queryKey[0] === "catalog" &&
      queryKey[1] === "items" &&
      queryKey[2] === itemId &&
      queryKey[3] === "detail") ||
      (queryKey[0] === "items" && queryKey[1] === "detail" && queryKey[2] === itemId))
  );
}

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

// The item whose episodes or seasons a cached list query holds: an episode
// list belongs to its season (or series), a season list to its series.
export function listOwnerId(queryKey: readonly unknown[]): string | undefined {
  if (queryKey[0] === "catalog" && queryKey[1] === "series" && typeof queryKey[2] === "string") {
    return queryKey[2];
  }
  return getQueryKeyItemId(queryKey);
}

// A series' seasons the library has none of: catalog state, which the viewer's
// own watched state or progress never changes.
export function isSeriesUnavailableSeasonsKey(queryKey: readonly unknown[]): boolean {
  return (
    queryKey[0] === "catalog" &&
    queryKey[1] === "series" &&
    queryKey[3] === "seasons" &&
    queryKey[4] === "unavailable"
  );
}

// isItemKeyedListQuery reports a list of a series' or season's children, keyed
// by the parent: a season list, a season's detail and episodes, or an item's
// episodes. A new child can't be traced to its parent's lists from the cache.
export function isItemKeyedListQuery(queryKey: readonly unknown[]): boolean {
  return queryKey[0] === "catalog" && (queryKey[1] === "series" || queryKey[3] === "episodes");
}
