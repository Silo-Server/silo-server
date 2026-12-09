import type { EpisodeListItem } from "@/api/types";
import { parseCalendarDate } from "./datetime";

/**
 * Splits a season's fileless episodes by the viewer's local date: those airing
 * today or later are upcoming, those that aired before today are missing.
 * Episodes the season already lists (a file arrived since) and undated ones
 * are left out.
 */
export function splitUnavailableEpisodes(
  unavailable: EpisodeListItem[],
  listed: EpisodeListItem[],
  today: Date = new Date(),
): { upcoming: EpisodeListItem[]; missing: EpisodeListItem[] } {
  const startOfToday = new Date(today.getFullYear(), today.getMonth(), today.getDate());
  const listedIds = new Set(listed.map((episode) => episode.content_id));
  const upcoming: EpisodeListItem[] = [];
  const missing: EpisodeListItem[] = [];
  for (const episode of unavailable) {
    const airs = parseCalendarDate(episode.air_date);
    if (airs === null || listedIds.has(episode.content_id)) continue;
    (airs >= startOfToday ? upcoming : missing).push(episode);
  }
  return { upcoming, missing };
}

/** Runs longer than this many missing episodes fold into one stack card. */
export const MISSING_STACK_THRESHOLD = 3;

export type MissingGroup<T extends { episode_number: number } = EpisodeListItem> =
  | { kind: "single"; episode: T }
  | { kind: "stack"; episodes: [T, ...T[]] };

/**
 * Groups missing episodes into the cards the season shows: a run of more than
 * three missing episodes with nothing shown between them (no episode with a
 * file, no upcoming card) becomes one stack, so a long gap does not push the
 * next watchable episode far down the list. `shownNumbers` are the episode
 * numbers of every other card in the season.
 */
export function groupMissingRuns<T extends { episode_number: number }>(
  missing: T[],
  shownNumbers: number[],
): MissingGroup<T>[] {
  const shown = [...shownNumbers].sort((a, b) => a - b);
  const sorted = [...missing].sort((a, b) => a.episode_number - b.episode_number);
  const runs: [T, ...T[]][] = [];
  for (const episode of sorted) {
    const run = runs[runs.length - 1];
    const previous = run?.[run.length - 1];
    const broken =
      !previous || shown.some((n) => n > previous.episode_number && n < episode.episode_number);
    if (broken) runs.push([episode]);
    else run.push(episode);
  }
  return runs.flatMap((run): MissingGroup<T>[] =>
    run.length > MISSING_STACK_THRESHOLD
      ? [{ kind: "stack", episodes: run }]
      : run.map((episode) => ({ kind: "single", episode })),
  );
}

export interface GhostImage {
  url?: string;
  thumbhash?: string;
}

export type GhostArtwork =
  | { kind: "still" | "season" | "series"; url: string; thumbhash: string }
  | { kind: "blank" };

/**
 * The art a ghost card shows: the episode's own still, then the season poster,
 * then the show poster, then nothing. A still the server filled in from series
 * artwork (still_is_episode_still false) does not count as the episode's own.
 */
export function ghostArtwork(
  episode: EpisodeListItem,
  seasonPoster: GhostImage,
  seriesPoster: GhostImage,
): GhostArtwork {
  if (episode.still_url && episode.still_is_episode_still !== false) {
    return { kind: "still", url: episode.still_url, thumbhash: episode.still_thumbhash ?? "" };
  }
  if (seasonPoster.url) {
    return { kind: "season", url: seasonPoster.url, thumbhash: seasonPoster.thumbhash ?? "" };
  }
  if (seriesPoster.url) {
    return { kind: "series", url: seriesPoster.url, thumbhash: seriesPoster.thumbhash ?? "" };
  }
  return { kind: "blank" };
}
