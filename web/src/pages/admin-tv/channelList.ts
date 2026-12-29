/** The filters and sort the server applies, and the bulk edit of selected rows. */
import type {
  AdminTvBulkItem,
  AdminTvChannel,
  AdminTvChannelSort,
  AdminTvChannelSwitchFilter,
} from "@/api/v2/adminTv";

export type ChannelSort = "number" | "name" | "newest" | "oldest";
export const CHANNEL_SORTS: readonly ChannelSort[] = ["number", "name", "newest", "oldest"];

/**
 * The bulk edit that turns channels on or off: one item per channel that is
 * not already in that state, each with the etag its row was listed with.
 */
export function bulkEnabledItems(
  channels: readonly AdminTvChannel[],
  enabled: boolean,
): AdminTvBulkItem[] {
  return channels
    .filter((channel) => channel.enabled !== enabled)
    .map((channel) => ({ id: channel.id, etag: channel.etag, enabled }));
}

/** The order of the lineup: by number, 5.2 before 5.10, and those without one last. */
export function byNumber(a: AdminTvChannel, b: AdminTvChannel): number {
  if (!a.number || !b.number) return Number(!a.number) - Number(!b.number);
  return a.number.localeCompare(b.number, "en", { numeric: true });
}

/**
 * Where a row dragged from one place of the list to another goes: beside the
 * row it was let go on, past it in the direction it came. That row may move
 * too, or have no number to go by: then beside the nearest one that stays,
 * looked for onwards first. Null when none does.
 */
export function dropPlace<Row extends { number?: string | null }>(
  rows: readonly Row[],
  from: number,
  to: number,
  moves: (row: Row) => boolean,
): { side: "before" | "after"; anchor: Row } | null {
  const stays = (row: Row) => Boolean(row.number) && !moves(row);
  const down = to > from;
  const above = rows.slice(0, to).filter(stays).at(-1);
  const below = rows.slice(to + 1).find(stays);
  const at = rows[to];
  if (at && stays(at)) return { side: down ? "after" : "before", anchor: at };
  const before = below && ({ side: "before", anchor: below } as const);
  const after = above && ({ side: "after", anchor: above } as const);
  return (down ? (before ?? after) : (after ?? before)) ?? null;
}

export type ChannelState = "all" | "on" | "off" | "noRule" | "sourceOff" | "shared";
export const CHANNEL_STATES: readonly ChannelState[] = [
  "all",
  "on",
  "off",
  "noRule",
  "sourceOff",
  "shared",
];

/** Which collection the list is narrowed to: every channel, one collection's, or those in none. */
export type CollectionFilter = "all" | "none" | { id: string };

/** Each sort of the channel list as the server names it. */
export const SORT_PARAM: Record<ChannelSort, AdminTvChannelSort> = {
  number: "number",
  name: "name",
  newest: "-created_at",
  oldest: "created_at",
};

/**
 * Whether a channel that is deleted stays away: a scheduled one, or a live one
 * its source no longer lists. One it still lists comes back, as a new
 * channel, at the next refresh, so it is turned off instead: a refresh keeps that.
 */
export function staysDeleted(channel: AdminTvChannel): boolean {
  return !channel.live?.present;
}

/** Where the listed channels come from: anywhere, the schedules, live sources, or one source. */
export type ChannelOrigin = "all" | "scheduled" | "live" | { sourceId: string };

/** The list's choices as the filter the server applies: one a switch takes too, so it never carries ids. */
export function channelFilter(choice: {
  search: string;
  state: ChannelState;
  collection: CollectionFilter;
  origin: ChannelOrigin;
  /** A live source's group, by name: of that source, or of any. */
  group?: string | null;
}): AdminTvChannelSwitchFilter {
  const { search, state, collection, origin, group } = choice;
  return {
    ...(search.trim() ? { q: search.trim() } : {}),
    // On, and of a source that is on: what viewers can be shown.
    ...(state === "on" ? { available: true } : {}),
    ...(state === "off" ? { enabled: false } : {}),
    // A live channel plays its source: only a scheduled one can have nothing to play.
    ...(state === "noRule" ? { has_rule: false } : {}),
    // A live channel in no lineup because its source is off, on or off itself.
    ...(state === "sourceOff" ? { source_enabled: false } : {}),
    ...(state === "shared" ? { shares_number: true } : {}),
    ...(collection === "none" ? { uncollected: true } : {}),
    ...(typeof collection === "object" ? { collection_id: collection.id } : {}),
    ...(origin === "scheduled" || origin === "live" ? { kind: origin } : {}),
    ...(typeof origin === "object" ? { source_id: origin.sourceId } : {}),
    // A scheduled channel is in no group.
    ...(group && origin !== "scheduled" ? { source_group: group } : {}),
  };
}
