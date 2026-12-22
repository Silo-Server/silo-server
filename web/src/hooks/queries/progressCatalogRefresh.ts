import type { Query, QueryClient } from "@tanstack/react-query";
import type { CatalogResponse } from "@/api/types";
import type { CatalogParams } from "./keys";
import { isSharedCatalogView } from "./mediaQueryKeys";

// How long catalog views on screen may show an older resume position. The same
// wait Home gives ordinary progress.
const PROGRESS_CATALOG_REFRESH_MS = 30_000;
// Rule and sort fields whose answer moves with a profile's plays: the watch
// related "personalized" fields of the server's query definitions
// (internal/catalog/query_definition.go).
const PROGRESS_QUERY_FIELDS: ReadonlySet<unknown> = new Set([
  "watched",
  "in_progress",
  "last_watched",
  "progress",
  "date_viewed",
  "plays",
]);

function queryFingerprintUsesProgress(fingerprint: string | undefined): boolean {
  if (!fingerprint) return false;
  let found = false;
  JSON.parse(fingerprint, (key, value: unknown) => {
    if (key === "field" && PROGRESS_QUERY_FIELDS.has(value)) found = true;
    return value;
  });
  return found;
}

// progressMayChangeCatalogView reports whether new resume positions for
// itemIds can change what a shared catalog view shows. A browse whose rules
// and order ignore plays keeps its titles, letters and count, so only a page
// holding one of the items (its card draws the position) can change. A source
// the server resolves, such as a section or collection, may have such rules
// itself, and so may any view not named here (audiobook groups count the books
// in progress), so those always count as changed.
export function progressMayChangeCatalogView(query: Query, itemIds: ReadonlySet<string>): boolean {
  const kind = query.queryKey[1];
  if (kind === "facetValues" || kind === "ruleLanguages" || kind === "customTags") return false;
  if (kind !== "list" && kind !== "letters" && kind !== "count" && kind !== "filters") return true;
  const params = query.queryKey[2] as Partial<CatalogParams> | undefined;
  if (params?.source !== undefined && params.source !== "query") return true;
  if (kind === "filters") return false;
  if (queryFingerprintUsesProgress(params?.query_fingerprint)) return true;
  if (kind !== "list") return false;
  // A page still on its first read may have read the older position.
  const page = query.state.data as CatalogResponse | undefined;
  return page === undefined || page.items.some((item) => itemIds.has(item.content_id));
}

const positionReports = new WeakMap<QueryClient, Map<string, number>>();

// isRepeatedPositionReport records a progress event for a profile's item and
// reports whether it is one more save of a play already being followed, whose
// catalog refresh can wait. The first save doesn't wait: clearing a resume
// position or one edit from another app sends the same event as a player does.
// Neither does a finish or a stop, nor the next save after it, which can be
// the final position landing just behind the stop.
export function isRepeatedPositionReport(
  queryClient: QueryClient,
  profileId: string | undefined,
  itemId: string,
  finishedOrStopped: boolean,
): boolean {
  const reports = positionReports.get(queryClient) ?? new Map<string, number>();
  positionReports.set(queryClient, reports);
  const key = `${profileId ?? ""}:${itemId}`;
  const now = Date.now();
  for (const [reported, at] of reports) {
    if (now - at >= PROGRESS_CATALOG_REFRESH_MS) reports.delete(reported);
  }
  if (finishedOrStopped) {
    reports.delete(key);
    return false;
  }
  const repeated = reports.has(key);
  reports.set(key, now);
  return repeated;
}

const progressCatalogRefreshes = new WeakMap<QueryClient, Set<string>>();

// scheduleProgressCatalogRefresh refreshes the catalog views on screen that new
// resume positions can change, once per PROGRESS_CATALOG_REFRESH_MS for every
// item reported meanwhile. The timer isn't re-armed: a playing book would put
// it off for as long as it plays.
export function scheduleProgressCatalogRefresh(
  queryClient: QueryClient,
  itemIds: ReadonlySet<string>,
  sweep: (queryClient: QueryClient, matches: (query: Query) => boolean) => Promise<void>,
) {
  const pending = progressCatalogRefreshes.get(queryClient);
  if (pending) {
    itemIds.forEach((id) => pending.add(id));
    return;
  }
  const reported = new Set(itemIds);
  progressCatalogRefreshes.set(queryClient, reported);
  setTimeout(() => {
    progressCatalogRefreshes.delete(queryClient);
    void sweep(
      queryClient,
      (query) =>
        isSharedCatalogView(query.queryKey) && progressMayChangeCatalogView(query, reported),
    ).catch(() => {});
  }, PROGRESS_CATALOG_REFRESH_MS);
}
