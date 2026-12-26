import { useMemo, useRef, useState } from "react";
import type { TVCollection } from "@/api/v2/tv";
import { useIsNearScreen } from "@/hooks/useIsNearScreen";
import { useT } from "@/i18n";

// Cards per shelf page. Browsing loads a second page and "See all" opens the collection.
export const SHELF_SHOWN = 8;
/** Cards a shelf shows while its first ones are read: the shelf keeps its height. */
export const SHELF_PLACEHOLDERS = 4;

/** One row of cards: a collection's channels, the favorites, or the rest. */
interface Shelf {
  id: string;
  name: string;
  /** How many channels it holds. */
  count: number;
  /** What "See all" narrows the page to; none for the channels in no collection. */
  showAll?: { collection?: string; favorites?: boolean };
}

export function useOnNowShelves(
  shelved: boolean,
  collections: readonly TVCollection[] | undefined,
  favoriteCount: number | undefined,
  uncollectedCount: number | undefined,
) {
  const t = useT();
  // The shelves, from what the page knows without reading channels: the
  // favorites' count, each collection's, and that of the channels in none.
  // Each shelf reads its first cards when it comes near the screen.
  const shelves = useMemo<Shelf[]>(() => {
    if (!shelved) return [];
    const result: Shelf[] = [];
    if ((favoriteCount ?? 0) > 0) {
      result.push({
        id: "favorites",
        name: t("web.tv.guide.favorites"),
        count: favoriteCount!,
        showAll: { favorites: true },
      });
    }
    for (const collection of collections ?? []) {
      if (collection.channel_count === 0) continue;
      result.push({
        id: collection.id,
        name: collection.name,
        count: collection.channel_count,
        showAll: { collection: collection.id },
      });
    }
    const rest = uncollectedCount ?? 0;
    if (rest > 0) result.push({ id: "other", name: t("web.tv.onNow.otherChannels"), count: rest });
    return result;
  }, [collections, favoriteCount, uncollectedCount, shelved, t]);
  const otherShelf = shelves.find((shelf) => !shelf.showAll);
  // The channels in no collection are read only once their shelf comes near:
  // a page of many shelves may never be scrolled that far.
  const otherRef = useRef<HTMLUListElement>(null);
  const [otherSeen, setOtherSeen] = useState(false);
  const otherNear = useIsNearScreen(otherRef, otherShelf !== undefined && !otherSeen);
  if (otherNear && !otherSeen) setOtherSeen(true);

  return { shelves, otherShelf, otherRef, otherSeen };
}
