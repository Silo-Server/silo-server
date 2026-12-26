import type { Query, QueryClient } from "@tanstack/react-query";
import type { HomeSectionItemsResponse } from "@/api/types";
import { sectionKeys } from "./keys";

/**
 * The titles a change to the viewer's own state touched, or undefined when it
 * may have changed any Home row.
 */
export type ChangedTitles = ReadonlySet<string> | undefined;

/**
 * Home rows that list the same titles for every profile with the same access.
 * What the viewer plays, saves or marks changes only the cards of that title in
 * them, so a row without the title can stay as it is. The server reads these
 * rows without a user or profile (userAgnosticSectionFetcher, Editorial
 * Spotlight and Genre Roulette in internal/sections/fetcher.go).
 *
 * Any type not listed is read again, which is the safe answer for a new one.
 * Left out on purpose: trending_on_server and most_watched count the viewer's
 * own plays, and genre, custom_filter, collection and collection_posters rows
 * can hold rules about the viewer that the client is not told.
 */
const SHARED_ROW_TYPES: ReadonlySet<string> = new Set([
  "recently_added",
  "recently_released",
  "new_to_library",
  "trending_discover",
  "critically_acclaimed",
  "format_showcase",
  "seasonal_themed",
  "mood_collection",
  "admin_curated_list",
  "short_watches",
  "anniversaries",
  "editorial_spotlight",
  "genre_roulette",
]);

/**
 * Whether a query must be read again after a change to titles. Only Home rows
 * are ever spared, and never one being read: its answer may predate the change
 * and hold the title though its cached cards do not.
 */
export function mayHaveChanged(query: Query, titles: ChangedTitles): boolean {
  const [scope, page, kind] = query.queryKey;
  if (!titles || scope !== "sections" || page !== "home" || kind !== "items") return true;
  if (query.state.fetchStatus !== "idle") return true;
  const section = (query.state.data as HomeSectionItemsResponse | undefined)?.section;
  if (!section || !SHARED_ROW_TYPES.has(section.section_type)) return true;
  return section.items.some(
    ({ content_id, series_id }) =>
      titles.has(content_id) || (series_id !== undefined && titles.has(series_id)),
  );
}

export function mergeChangedTitles(a: ChangedTitles, b: ChangedTitles): ChangedTitles {
  return a && b && new Set([...a, ...b]);
}

interface PlayedItem {
  content_id: string;
  type?: string;
  series_id?: string;
}

/**
 * The titles whose cards change when item is played or marked watched: an
 * episode or season also moves its series' watched state. Some events name an
 * episode without its series, so an item that neither the caller nor the cache
 * identifies could have a series card in any row.
 *
 * Not for a change that can clear the watched state: a profile can hide watched
 * titles on Home, and then the title can return to a row that lacks it. That
 * rules out audiobooks, since playing a finished one again un-finishes it.
 */
export function titlesChangedByPlay(queryClient: QueryClient, item: PlayedItem): ChangedTitles {
  const cached = item.series_id ? undefined : cachedItem(queryClient, item.content_id);
  const seriesId = item.series_id || cached?.series_id;
  if (seriesId) return new Set([item.content_id, seriesId]);
  const type = item.type ?? cached?.type;
  return type === "movie" || type === "series" ? new Set([item.content_id]) : undefined;
}

function cachedItem(queryClient: QueryClient, itemId: string): PlayedItem | undefined {
  const details = [
    ["items", "watchDetail", itemId],
    ["items", "detail", itemId],
    ["catalog", "items", itemId, "detail"],
  ].flatMap((queryKey) => queryClient.getQueriesData<PlayedItem>({ queryKey }));
  const cards = queryClient
    .getQueriesData<HomeSectionItemsResponse>({ queryKey: sectionKeys.homeItemsRoot() })
    .flatMap(([, row]) => row?.section?.items ?? []);
  return (
    details.find(([, detail]) => detail?.type)?.[1] ??
    cards.find((card) => card.content_id === itemId)
  );
}
