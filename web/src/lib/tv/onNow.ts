import type { TVOnNowItem, TVProgram, TVProgramSummary } from "@/api/v2/tv";
import { t } from "@/i18n";

/**
 * The title a program is known by: its series for an episode, else its own,
 * with its year: the catalog's, or the guide's for a live channel's program.
 * The summary is in the profile's metadata language; the program's own text
 * stands in when the catalog gave none.
 */
export function programHeading(
  program: Pick<TVProgram, "title"> & Partial<Pick<TVProgram, "year">>,
  summary: TVProgramSummary | undefined,
): string {
  return titleWithYear(
    summary?.series_title || summary?.title || program.title,
    summary?.year ?? program.year,
  );
}

/**
 * A title with its release year after it: "The Glass Horizon (2024)". The
 * year is the movie's, or the year the series began, as the program's summary
 * gives it. A title is left as it is when no year is known, and when it
 * already ends with that year in brackets.
 */
export function titleWithYear(title: string, year: number | undefined): string {
  if (year === undefined || !Number.isInteger(year) || year <= 0) return title;
  const text = String(year);
  if (new RegExp(`\\(\\s*${text}\\s*\\)\\s*$`).test(title)) return title;
  return t("web.tv.program.titleYear", { title, year: text });
}

type OnNowSlot = NonNullable<TVOnNowItem["now"]>;

/** What an On Now item says is on at an instant, and what follows from there. */
export interface PlayingAt {
  /** The program on air at the instant; none between programs, or when none may be played. */
  now: OnNowSlot | undefined;
  /** The programs after that instant, in time order, as far as the item lists them. */
  upcoming: OnNowSlot[];
}

/**
 * Steps an On Now item on to `atMs`: an item is for the instant it was read,
 * and its programs each carry their own start and end, so between reads the
 * list is walked by the clock. On a channel of short clips that is what
 * keeps "now" and "next" right for longer than one clip. Programs that have
 * ended are dropped; when the list runs out, nothing is known, and nothing
 * is said.
 */
export function playingAt(
  item: Pick<TVOnNowItem, "now" | "next" | "upcoming"> | undefined,
  atMs: number,
): PlayingAt {
  if (!item) return { now: undefined, upcoming: [] };
  const listed = item.upcoming ?? (item.next ? [item.next] : []);
  let now: OnNowSlot | undefined;
  const upcoming: OnNowSlot[] = [];
  for (const slot of [...(item.now ? [item.now] : []), ...listed]) {
    if (Date.parse(slot.program.end_at) <= atMs) continue;
    if (Date.parse(slot.program.start_at) > atMs) upcoming.push(slot);
    else now ??= slot;
  }
  return { now, upcoming };
}

/**
 * The next instant after `atMs` at which what `playingAt` answers changes:
 * a program of the item starts or ends. Null when none does.
 */
export function nextPlayingChangeMs(
  item: Pick<TVOnNowItem, "now" | "next" | "upcoming"> | undefined,
  atMs: number,
): number | null {
  if (!item) return null;
  const listed = item.upcoming ?? (item.next ? [item.next] : []);
  let next: number | null = null;
  for (const slot of [...(item.now ? [item.now] : []), ...listed]) {
    for (const at of [Date.parse(slot.program.start_at), Date.parse(slot.program.end_at)]) {
      if (at > atMs && (next === null || at < next)) next = at;
    }
  }
  return next;
}

/** An episode's own title, when the program is an episode that has one. */
export function episodeTitle(
  program: Pick<TVProgram, "subtitle">,
  summary: TVProgramSummary | undefined,
): string | undefined {
  return (summary?.type === "episode" ? summary.title : undefined) || program.subtitle || undefined;
}

/** How far through `[startMs, endMs)` the instant `nowMs` is, from 0 to 1. */
export function progressThrough(startMs: number, endMs: number, nowMs: number): number {
  if (!(endMs > startMs)) return 0;
  return Math.min(1, Math.max(0, (nowMs - startMs) / (endMs - startMs)));
}

/**
 * When what `items` show is next out of date: the earliest end of a program
 * on air, or the start of what follows on a channel with nothing on. Null when
 * no item names such an instant.
 */
export function nextOnNowChangeMs(items: readonly TVOnNowItem[]): number | null {
  let earliest: number | null = null;
  for (const item of items) {
    const at = item.now ? item.now.program.end_at : item.next?.program.start_at;
    const ms = at ? Date.parse(at) : NaN;
    if (Number.isFinite(ms) && (earliest === null || ms < earliest)) earliest = ms;
  }
  return earliest;
}
