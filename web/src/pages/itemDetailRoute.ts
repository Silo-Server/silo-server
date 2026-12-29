import type { ItemDetail } from "@/api/types";
import { ensureExtraMessages } from "@/i18n";

/**
 * Loads the ItemDetail route chunk. App.tsx lazy-loads the route through this
 * factory, and item links warm it, with the item's own view, when the user
 * shows intent to open one.
 */
export function importItemDetail() {
  return import("@/pages/ItemDetail/index");
}

/**
 * Each item type's view is its own chunk; ItemDetail lazy-loads them through
 * these factories so a prefetch and the page share one download.
 */
export const ITEM_CONTENT_IMPORTS = {
  movie: () => import("@/pages/ItemDetail/MovieContent"),
  series: () => import("@/pages/ItemDetail/SeriesContent"),
  season: () => import("@/pages/ItemDetail/SeriesContent"),
  episode: () => import("@/pages/ItemDetail/SeriesContent"),
  book: () => import("@/pages/ItemDetail/BookContent"),
  audiobook: () => import("@/pages/ItemDetail/BookContent"),
  ebook: () => import("@/pages/ItemDetail/BookContent"),
  manga: () => import("@/pages/ItemDetail/MangaContent"),
} as const;

type ItemType = ItemDetail["type"];

/** Imports the view for `type`; nothing for a type with no page (podcasts). */
function importItemContent(type: ItemType | undefined): Promise<unknown> {
  const load = ITEM_CONTENT_IMPORTS[type as keyof typeof ITEM_CONTENT_IMPORTS];
  return load ? load() : Promise.resolve();
}

/**
 * Starts everything an item page needs besides its data: the route chunk, the
 * view for `type` when the link knows it, and the lazy-route text. Settles once
 * all three have, so a caller holding a slot until then never overlaps them.
 * Nothing to report on failure: the page imports them again and reports there.
 */
export function prefetchItemDetail(type?: ItemType): Promise<unknown> {
  return Promise.allSettled([importItemDetail(), importItemContent(type), ensureExtraMessages()]);
}
