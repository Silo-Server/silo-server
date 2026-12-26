import {
  type TVChannel,
  type TVGuideCell,
  type TVGuidePage,
  type TVGuidePageQuery,
  type TVProgram,
  type TVProgramSummary,
} from "@/api/v2/tv";

/** Personal channels can temporarily leave the guide while their schedules rebuild. */
export const isPersonalChannelId = (id: string) => id.startsWith("pc_");

/** Whether `program` stands for time no guide listing covers: its title is only the channel's name again. */
export const isUnlisted = (program: Pick<TVProgram, "listing"> | undefined): boolean =>
  program?.listing === "none";

/** The longest window one guide request may span. */
export const GUIDE_WINDOW_MS = 6 * 60 * 60 * 1000;
/** The grid starts on a half hour, so its ruler reads :00 and :30. */
export const GUIDE_STEP_MS = 30 * 60 * 1000;
/** How far the Earlier and Later buttons move the window. */
export const GUIDE_SHIFT_MS = 3 * 60 * 60 * 1000;
/** The server keeps each channel's timeline from 48 hours back to 14 days ahead. */
export const GUIDE_PAST_LIMIT_MS = 48 * 60 * 60 * 1000;
export const GUIDE_FUTURE_LIMIT_MS = 14 * 24 * 60 * 60 * 1000;

/** A guide cell with its instants parsed once. */
export interface GuideCell {
  key: string;
  startMs: number;
  endMs: number;
  cell: TVGuideCell;
}

export interface GuideRow {
  channel: TVChannel;
  cells: GuideCell[];
}

export interface GuideWindow {
  rows: GuideRow[];
  startMs: number;
  endMs: number;
  lineupRevision: string;
  /** Server time minus this device's clock when the first page arrived. */
  clockOffsetMs: number;
  /**
   * What the catalog shows the profile of the items the window's programs
   * play, keyed by `program.media_item_id`. Empty unless the request asked.
   */
  summaries: Record<string, TVProgramSummary>;
}

export type GuidePageReader = (
  query: TVGuidePageQuery,
  signal?: AbortSignal,
) => Promise<TVGuidePage>;

/** The half hour that holds `ms`, less one step so the now-line never sits on the edge. */
export function guideWindowStart(nowMs: number): number {
  return Math.floor(nowMs / GUIDE_STEP_MS) * GUIDE_STEP_MS - GUIDE_STEP_MS;
}

/** Keeps a window start inside what the server holds. */
export function clampGuideStart(startMs: number, nowMs: number): number {
  const earliest = guideWindowStart(nowMs - GUIDE_PAST_LIMIT_MS) + GUIDE_STEP_MS;
  const latest = guideWindowStart(nowMs + GUIDE_FUTURE_LIMIT_MS - GUIDE_WINDOW_MS);
  return Math.min(Math.max(startMs, earliest), latest);
}

/**
 * What a cell is known by, for the selection, keyboard focus and drawing. A
 * program is named by its id, one for each time it airs, and its own start,
 * never by the cell's: the server cuts a cell's `start_at` to the window, so
 * the same program has another `start_at` in the next read, and a key made of
 * it would not be the viewer's pick any more.
 * Time with no program has only its start.
 */
function guideCellKey(channelId: string, cell: TVGuideCell): string {
  const kind = guideCellKind(cell);
  if (kind === "program" || kind === "unlisted") {
    return `${channelId}:program:${cell.program!.id}@${cell.program!.start_at}`;
  }
  // A block has no id; the run's own start is the same in every window.
  if (kind === "block") return `${channelId}:block:${cell.block!.start_at}`;
  return `${channelId}:${cell.start_at}`;
}

/** What a guide cell holds, as this build draws it. */
export type GuideCellKind = "program" | "block" | "unlisted" | "unavailable";

/**
 * A cell's kind. A program, a block (a run of short programs the server
 * shows as one entry, with a count and no title), a live channel's time that
 * no guide listing covers (the channel plays as always), or time with nothing
 * to show. A status this build does not know is drawn as nothing rather than as
 * something specific it is not.
 */
export function guideCellKind(cell: TVGuideCell): GuideCellKind {
  if (cell.status === "program" && cell.program)
    return isUnlisted(cell.program) ? "unlisted" : "program";
  if (cell.status === "block" && cell.block) return "block";
  return "unavailable";
}

export function toGuideCell(channelId: string, cell: TVGuideCell): GuideCell {
  return {
    key: guideCellKey(channelId, cell),
    startMs: Date.parse(cell.start_at),
    endMs: Date.parse(cell.end_at),
    cell,
  };
}

/**
 * Whether two cells are parts of one thing: the same program, the same block
 * (one run, by its own start), or both time with nothing to show. Two
 * different blocks side by side are two cells.
 */
function sameBroadcast(a: TVGuideCell, b: TVGuideCell): boolean {
  const kind = guideCellKind(a);
  if (kind !== guideCellKind(b)) return false;
  if (kind === "program" || kind === "unlisted") return a.program!.id === b.program!.id;
  if (kind === "block") return a.block!.start_at === b.block!.start_at;
  return true;
}

/**
 * Joins a cell from a later pass onto a row. The rows of one pass do not all
 * end at the same instant: a page cut short in time ends earlier than the
 * pages read before it, so the next pass repeats time some rows already have.
 * Only the part of `next` past the row's end is new. It extends the row's
 * last cell when both are the same program (or both unavailable time), the
 * usual case of one program cut in two by a page; otherwise it starts where
 * the row ends, so the row has neither an overlap nor a hole.
 */
export function appendGuideCell(row: GuideRow, next: GuideCell) {
  const last = row.cells.at(-1);
  if (!last) {
    row.cells.push(next);
    return;
  }
  if (next.endMs <= last.endMs) return;
  if (next.startMs <= last.endMs && sameBroadcast(last.cell, next.cell)) {
    row.cells[row.cells.length - 1] = {
      ...last,
      endMs: next.endMs,
      cell: { ...last.cell, end_at: next.cell.end_at },
    };
    return;
  }
  // Two cells of a row must not share a React key. No schedule does that; a
  // schedule that changed between two passes of one read might.
  const distinct = (cell: GuideCell): GuideCell =>
    row.cells.some((held) => held.key === cell.key)
      ? { ...cell, key: `${cell.key}@${cell.cell.start_at}` }
      : cell;
  if (next.startMs >= last.endMs) {
    row.cells.push(distinct(next));
    return;
  }
  const startAt = new Date(last.endMs).toISOString();
  const cut = { ...next.cell, start_at: startAt };
  row.cells.push(
    distinct({
      key: guideCellKey(row.channel.id, cut),
      startMs: last.endMs,
      endMs: next.endMs,
      cell: cut,
    }),
  );
}

/** The cell of a row that holds `ms`, or the nearest one when `ms` is outside the row. */
export function cellIndexAt(cells: readonly GuideCell[], ms: number): number {
  if (cells.length === 0) return -1;
  let low = 0;
  let high = cells.length - 1;
  while (low < high) {
    const mid = (low + high) >> 1;
    if (cells[mid]!.endMs <= ms) low = mid + 1;
    else high = mid;
  }
  return low;
}

/** The half-open index range of the cells that overlap `[fromMs, toMs)`. */
export function cellRangeWithin(
  cells: readonly GuideCell[],
  fromMs: number,
  toMs: number,
): [number, number] {
  if (cells.length === 0) return [0, 0];
  const first = cellIndexAt(cells, fromMs);
  let last = first;
  while (last < cells.length && cells[last]!.startMs < toMs) last++;
  return [first, last];
}

/** A time the Full Guide offers to jump to. */
export interface GuideJump {
  kind: "time" | "tomorrow";
  /** Where the window starts after the jump. */
  startMs: number;
  /**
   * The instant the jump is for, which names it. In a zone three quarters of
   * an hour from UTC a window starts a quarter hour before the hour.
   */
  atMs: number;
}

const HOUR_MS = 60 * 60 * 1000;

/**
 * The times the Full Guide offers to jump to from now, earliest first: the
 * next hour, two hours after it, and the start of tomorrow. `nextHour` and `tomorrow` are
 * those instants in the zone the guide shows; each window starts on the half
 * hour that holds its instant.
 */
export function guideJumps(
  nextHour: number,
  tomorrow: number | undefined,
  nowMs: number,
): GuideJump[] {
  const startOf = (ms: number) =>
    clampGuideStart(Math.floor(ms / GUIDE_STEP_MS) * GUIDE_STEP_MS, nowMs);
  const later = nextHour + 2 * HOUR_MS;
  const jumps: GuideJump[] = [
    { kind: "time", startMs: startOf(nextHour), atMs: nextHour },
    { kind: "time", startMs: startOf(later), atMs: later },
  ];
  if (tomorrow === undefined) return jumps;
  const tomorrowStart = startOf(tomorrow);
  // Late in the evening a later hour is tomorrow's first: it is offered once,
  // as Tomorrow, and the jumps stay in the order of their times.
  return [
    ...jumps.filter((jump) => jump.startMs !== tomorrowStart),
    { kind: "tomorrow" as const, startMs: tomorrowStart, atMs: tomorrow },
  ].sort((a, b) => a.startMs - b.startMs);
}
