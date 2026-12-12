import type { EpisodeListItem } from "@/api/types";
import { parseCalendarDate } from "./datetime";

/**
 * Splits a season's fileless episodes by the viewer's local date: those airing
 * today or later are upcoming, those that aired before today are missing.
 * Episodes the season already lists (a file arrived since), as a row or as an
 * episode a multi-episode row plays, and undated ones are left out.
 */
export function splitUnavailableEpisodes(
  unavailable: EpisodeListItem[],
  listed: EpisodeListItem[],
  today: Date = new Date(),
): { upcoming: EpisodeListItem[]; missing: EpisodeListItem[] } {
  const startOfToday = new Date(today.getFullYear(), today.getMonth(), today.getDate());
  const listedIds = new Set(
    listed.flatMap((episode) => [
      episode.content_id,
      ...(episode.spanned_episodes ?? []).map((spanned) => spanned.content_id),
    ]),
  );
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

/** An image to show, and what to show instead if it fails to load. */
export type UnavailableArtwork =
  | {
      kind: "still" | "season" | "series";
      url: string;
      fallback: UnavailableArtwork;
      /** Called when this image fails to load, before the card moves to its fallback. */
      onFail?: () => void;
    }
  | { kind: "blank" };

/**
 * The art an upcoming or missing episode's card shows: the episode's own
 * still, then the season poster, then the show poster, then nothing. Each
 * image carries the next one as its fallback, because a still the server
 * could not cache loads from the metadata provider, which a viewer's network
 * may block. A still the server filled in from series artwork
 * (still_is_episode_still false) does not count as the episode's own.
 * `hideStills` is the profile's spoiler preference for unwatched episode
 * images, which every episode without a file is: the card then starts at the
 * season poster. `onSeasonPosterFail` lets the page fetch the series poster
 * only once a season poster has failed.
 */
export function unavailableArtwork(
  episode: EpisodeListItem,
  seasonPosterUrl: string | undefined,
  seriesPosterUrl: string | undefined,
  {
    hideStills = false,
    onSeasonPosterFail,
  }: { hideStills?: boolean; onSeasonPosterFail?: () => void } = {},
): UnavailableArtwork {
  const candidates: {
    kind: "still" | "season" | "series";
    url: string | undefined | null;
    onFail?: () => void;
  }[] = [
    {
      kind: "still",
      url: !hideStills && episode.still_is_episode_still !== false ? episode.still_url : undefined,
    },
    { kind: "season", url: seasonPosterUrl, onFail: onSeasonPosterFail },
    { kind: "series", url: seriesPosterUrl },
  ];
  return candidates.reduceRight<UnavailableArtwork>(
    (fallback, { kind, url, onFail }) => (url ? { kind, url, fallback, onFail } : fallback),
    { kind: "blank" },
  );
}
