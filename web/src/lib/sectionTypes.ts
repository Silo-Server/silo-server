import type { ResolvedSectionLayout } from "@/api/types";

export const FILTER_SECTION_TYPES = new Set(["genre", "custom_filter"]);

/** A row of collections: its cards are collections, not titles. */
export const COLLECTION_POSTERS_TYPE = "collection_posters";

/**
 * The row editor's kind for an On Now row. On Now rows are not sections and
 * the server never sends this as a section type; the editors list them among
 * the sections under this kind.
 */
export const TV_ON_NOW_TYPE = "tv_on_now";

/** Whether rows of this kind carry no items from the server: the web reads their cards itself. */
export function fillsItself(sectionType: string): boolean {
  return sectionType === TV_ON_NOW_TYPE;
}

const TITLED_WITH_ITEMS_TYPES: ReadonlySet<string> = new Set([
  "because_you_watched",
  "seasonal_themed",
  "editorial_spotlight",
  "genre_roulette",
]);
const RECOMMENDATION_TYPES: ReadonlySet<string> = new Set(["recommended_for_you", "taste_match"]);
/** The names the server gives recommendation rows; it keeps any other name. */
const DEFAULT_RECOMMENDATION_TITLES: ReadonlySet<string> = new Set([
  "",
  "recommended for you",
  "top picks today",
]);

/**
 * Whether the server may title this row after the items it picks for it:
 * "Because You Watched" becomes "Because You Watched Dune", and a new
 * profile's "Recommended for You" becomes "Popular on This Server". Until the
 * items arrive, the layout's title may not be the one the row ends up with.
 */
export function titledWithItems(
  section: Pick<ResolvedSectionLayout, "section_type" | "title">,
): boolean {
  if (RECOMMENDATION_TYPES.has(section.section_type)) {
    return DEFAULT_RECOMMENDATION_TITLES.has(section.title.trim().toLowerCase());
  }
  return TITLED_WITH_ITEMS_TYPES.has(section.section_type);
}

/** Whether rows of this type show collections rather than titles. */
export function holdsCollections(sectionType: string): boolean {
  return sectionType === COLLECTION_POSTERS_TYPE;
}

/**
 * Whether a row of this type may be a page's hero banner, which shows one
 * title: not a row of collections, nor a row the web fills itself.
 */
export function canBeHero(sectionType: string): boolean {
  return !holdsCollections(sectionType) && !fillsItself(sectionType);
}
