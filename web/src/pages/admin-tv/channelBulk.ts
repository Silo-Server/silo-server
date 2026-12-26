/**
 * "One channel per genre": the drafts a bulk creation sends, and what the
 * review table shows of the server's dry run.
 */
import {
  bulkCreateAdminTvChannels,
  TV_BULK_CREATE_LIMIT,
  type AdminTvBulkCreateItem,
  type AdminTvChannel,
  type AdminTvChannelCreate,
} from "@/api/v2/adminTv";
import { V2ProblemError, V2TransportError } from "@/api/v2/request";

import { emptyRuleDraft, wireRule, type TvOrdering } from "./channelRule";
import { numberStartOf } from "./live/liveLogic";

/** Whether the server refused a request, so that nothing of it was done. */
export const wasRefused = (error: unknown) =>
  (error instanceof V2ProblemError || error instanceof V2TransportError) &&
  error.status >= 400 &&
  error.status < 500;

/**
 * A bulk creation, or its dry run, of any length: as many requests as the
 * server's limit makes of it, each numbered on from the one before. The server
 * makes all of one request or none of it, so `onSent` is told of each whose
 * channels are there: one refused later does not take them back. It is told
 * without `made` of one that failed and may have made them all the same (no
 * answer, or a server error), and not at all of one that was refused.
 */
export async function bulkCreateInBatches(
  drafts: readonly AdminTvChannelCreate[],
  options: Parameters<typeof bulkCreateAdminTvChannels>[1],
  onSent?: (drafts: AdminTvChannelCreate[], made?: AdminTvBulkCreateItem[]) => void,
): Promise<AdminTvBulkCreateItem[]> {
  const items: AdminTvBulkCreateItem[] = [];
  let { startNumber } = options;
  for (let from = 0; from < drafts.length; from += TV_BULK_CREATE_LIMIT) {
    const batch = drafts.slice(from, from + TV_BULK_CREATE_LIMIT);
    let made: AdminTvBulkCreateItem[];
    try {
      made = await bulkCreateAdminTvChannels(batch, { ...options, startNumber });
    } catch (err) {
      if (!wasRefused(err)) onSent?.(batch);
      throw err;
    }
    onSent?.(batch, made);
    items.push(...made);
    const last = numberStartOf(made.at(-1)?.number ?? "");
    if (last !== null) startNumber = last + 1;
  }
  return items;
}

/**
 * A channel that plays one genre: named for it, on, and numbered by the
 * server (the drafts count on from each other in the order sent). Each gets
 * its own shuffle order.
 */
export function genreDraft(
  genre: string,
  ordering: TvOrdering,
  seed: number,
): AdminTvChannelCreate {
  return {
    name: genre,
    auto_number: true,
    enabled: true,
    schedule_rule: { ...genreRule(genre, ordering), seed },
  };
}

export function genreRule(genre: string, ordering: TvOrdering) {
  const rule = emptyRuleDraft();
  return wireRule({
    ...rule,
    ordering,
    filter: {
      ...rule.filter,
      groups: [{ match: "all", rules: [{ field: "genre", op: "is", value: genre }] }],
    },
  });
}

export interface BulkRow {
  genre: string;
  /** A channel that already has the genre's name: making another would be a duplicate. */
  existing?: { id: string; name: string; number?: string };
  /** Titles the genre selects now; undefined when the dry run gave none. */
  titles: number | undefined;
  movies: number;
  series: number;
}

/** The review table's rows: each genre with what the dry run counted for it, and its channel if it has one. */
export function bulkRows(
  genres: readonly string[],
  dryRun: readonly AdminTvBulkCreateItem[] | undefined,
  channels: readonly Pick<AdminTvChannel, "id" | "name" | "number">[],
): BulkRow[] {
  const named = new Map(channels.map((channel) => [channel.name.trim().toLowerCase(), channel]));
  return genres.map((genre, index) => {
    const existing = named.get(genre.trim().toLowerCase());
    return {
      genre,
      ...(existing
        ? { existing: { id: existing.id, name: existing.name, number: existing.number } }
        : {}),
      titles: dryRun?.[index]?.title_count,
      movies: dryRun?.[index]?.movie_count ?? 0,
      series: dryRun?.[index]?.series_count ?? 0,
    };
  });
}

/** The genres ticked to begin with: every one that has something to play and no channel yet. */
export function defaultTicks(rows: readonly BulkRow[]): Set<string> {
  return new Set(
    rows.filter((row) => (row.titles ?? 0) > 0 && !row.existing).map((row) => row.genre),
  );
}
