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
