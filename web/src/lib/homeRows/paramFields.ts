import { LIBRARY_FILTER_SECTION_TYPES } from "@/lib/sectionLibraryFilter";
import type { MessageKey } from "@/i18n";
import { variantOf } from "./variants";

type Config = Record<string, unknown>;

/**
 * The config keys each kind's fields edit, per slot. VariantChoice owns the
 * variant keys; the only overlaps are the holiday list, which refines the
 * Holidays variant, and a spotlight's subject (a test pins both).
 */
const FIELD_KEYS: Record<string, { primary?: string[]; more?: string[] }> = {
  recently_added: { primary: ["filter_library_ids", "filter_library_id", "library_ids"] },
  recently_released: { primary: ["filter_library_ids", "filter_library_id", "library_ids"] },
  watchlist: { more: ["filter_type", "filter_library_ids", "sort", "order"] },
  favorites: { more: ["filter_type", "filter_library_ids", "sort", "order"] },
  returning_shows: { more: ["lookback_days"] },
  short_watches: { more: ["max_minutes"] },
  anniversaries: { more: ["milestone_years"] },
  taste_match: { more: ["genre"] },
  trending_discover: { primary: ["filter_type"] },
  editorial_spotlight: { more: ["auto_rotate", "rotation_cadence", "subject"] },
  seasonal_themed: {
    primary: [
      "enabled_themes",
      "theme_titles",
      "vibes",
      "theme_dates",
      "source",
      "custom_holidays",
      "theme",
      "mode",
    ],
  },
};

export const MEDIA_TYPES: ReadonlyArray<{ value: string; label: MessageKey }> = [
  { value: "all", label: "web.home.addRow.params.mediaEverything" },
  { value: "movie", label: "web.home.addRow.params.mediaMovies" },
  { value: "series", label: "web.home.addRow.params.mediaShows" },
  { value: "audiobook", label: "web.home.addRow.params.mediaAudiobooks" },
];

// "default" keeps the list's stored order: provider sync order, newest added first.
export const LIST_ORDERS: ReadonlyArray<{ value: string; label: MessageKey }> = [
  { value: "default", label: "web.home.addRow.params.orderList" },
  { value: "added_at:desc", label: "web.home.addRow.params.orderAddedDesc" },
  { value: "added_at:asc", label: "web.home.addRow.params.orderAddedAsc" },
  { value: "title:asc", label: "web.home.addRow.params.orderTitleAsc" },
  { value: "title:desc", label: "web.home.addRow.params.orderTitleDesc" },
  { value: "release_date:desc", label: "web.home.addRow.params.orderReleaseDesc" },
  { value: "release_date:asc", label: "web.home.addRow.params.orderReleaseAsc" },
  { value: "rating_imdb:desc", label: "web.home.addRow.params.orderImdbDesc" },
];

export function listOrderValue(config: Config): string {
  const sort = typeof config.sort === "string" ? config.sort : "";
  if (!sort) return "default";
  // The server's per-field default: titles A to Z, everything else descending.
  const order =
    typeof config.order === "string" && config.order
      ? config.order
      : sort === "title"
        ? "asc"
        : "desc";
  const value = `${sort}:${order}`;
  return LIST_ORDERS.some((option) => option.value === value) ? value : "default";
}

export const CADENCES: ReadonlyArray<{ value: string; label: MessageKey }> = [
  { value: "daily", label: "web.home.addRow.params.everyDay" },
  { value: "weekly", label: "web.home.addRow.params.everyWeek" },
  { value: "monthly", label: "web.home.addRow.params.everyMonth" },
];

export interface NumberParam {
  key: string;
  label: MessageKey;
  hint: MessageKey;
  /** What the server uses while the setting is empty. */
  fallback: number;
}

/** The whole-number setting of the kinds that have one. */
export const NUMBER_PARAMS: Partial<Record<string, NumberParam>> = {
  returning_shows: {
    key: "lookback_days",
    label: "web.home.addRow.params.lookBack",
    hint: "web.home.addRow.params.lookBackHint",
    fallback: 30,
  },
  short_watches: {
    key: "max_minutes",
    label: "web.home.addRow.params.maxMinutes",
    hint: "web.home.addRow.params.maxMinutesHint",
    fallback: 95,
  },
  anniversaries: {
    key: "milestone_years",
    label: "web.home.addRow.params.milestone",
    hint: "web.home.addRow.params.milestoneHint",
    fallback: 5,
  },
};

/**
 * A spotlight with a pinned subject and no auto_rotate is pinned, as the
 * server reads it; reading it as rotating would hide the subject.
 */
export function spotlightRotates(config: Config): boolean {
  return typeof config.auto_rotate === "boolean" ? config.auto_rotate : !config.subject;
}

export function paramFieldKeys(sectionType: string): string[] {
  const keys = FIELD_KEYS[sectionType];
  return [...(keys?.primary ?? []), ...(keys?.more ?? [])];
}

/** Whether this kind has fields in a slot on this page. */
export function hasParamFields(
  sectionType: string,
  slot: "primary" | "more",
  config: Config,
  onLibraryPage: boolean,
): boolean {
  if (slot === "primary") {
    if (LIBRARY_FILTER_SECTION_TYPES.has(sectionType)) return !onLibraryPage;
    if (sectionType === "seasonal_themed") {
      // Holidays (or a legacy single-holiday row, whose list starts from that
      // holiday) and Family movie night, which picks a vibe.
      const variant = variantOf(sectionType, config);
      return (
        variant === "se_auto" ||
        variant === "se_family_movie_night" ||
        (variant === null && typeof config.theme === "string")
      );
    }
  }
  return Boolean(FIELD_KEYS[sectionType]?.[slot]);
}
