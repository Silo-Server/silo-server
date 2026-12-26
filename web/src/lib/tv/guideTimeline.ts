import {
  appendGuideCell,
  clampGuideStart,
  guideCellKind,
  GUIDE_STEP_MS,
  GUIDE_WINDOW_MS,
  guideWindowStart,
  toGuideCell,
  type GuideCell,
  type GuideRow,
  type GuideWindow,
} from "./guide";

/**
 * The Full Guide's timeline is read in stretches of this length, the longest
 * one request may span: a lineup costs the same pages of channels whatever
 * the length, so longer stretches are fewer requests.
 */
export const GUIDE_STRETCH_MS = GUIDE_WINDOW_MS;
/**
 * A stretch is read once what is on screen comes this close to it: sooner
 * ahead, where a guide is mostly scrolled, than behind.
 */
export const GUIDE_NEED_AHEAD_MS = 60 * 60 * 1000;
export const GUIDE_NEED_BEHIND_MS = 30 * 60 * 1000;
/**
 * A stretch that was read is held until what is on screen is this far from
 * it. Wider than the distance it is read at, so a viewer going back and forth
 * near a stretch's edge does not drop and read it again.
 */
export const GUIDE_KEEP_MS = 3 * 60 * 60 * 1000;

/** A span of time, half open. */
export interface GuideSpan {
  fromMs: number;
  toMs: number;
}

/** An inclusive run of stretch numbers. */
export interface StretchRange {
  from: number;
  to: number;
}

/**
 * Where the stretches sit: stretch `n` starts `n` stretches after `anchorMs`.
 * `minMs` and `maxMs` are the first and last instants the server keeps, on a
 * half hour; the stretches at the two ends are cut there.
 */
export interface GuideFrame {
  anchorMs: number;
  minMs: number;
  maxMs: number;
}

/** What the server keeps around `nowMs`, on half hours. */
export function guideLimits(nowMs: number): { minMs: number; maxMs: number } {
  return {
    minMs: clampGuideStart(Number.NEGATIVE_INFINITY, nowMs),
    maxMs: clampGuideStart(Number.POSITIVE_INFINITY, nowMs) + GUIDE_WINDOW_MS,
  };
}

/**
 * The frame for a guide opened at `nowMs`. The first stretch starts far
 * enough before where the guide opens that the one before it is not needed
 * yet, so a screen whose lanes show up to four hours opens on one stretch.
 */
export function guideFrame(nowMs: number): GuideFrame {
  return {
    anchorMs: clampGuideStart(guideWindowStart(nowMs) - GUIDE_STEP_MS, nowMs),
    ...guideLimits(nowMs),
  };
}

/** The number of the stretch that holds `ms`, kept inside what the server keeps. */
export function stretchAt(frame: GuideFrame, ms: number): number {
  const inside = Math.min(Math.max(ms, frame.minMs), frame.maxMs - 1);
  return Math.floor((inside - frame.anchorMs) / GUIDE_STRETCH_MS);
}

/** The time stretch `index` covers. */
export function stretchSpan(frame: GuideFrame, index: number): GuideSpan {
  const fromMs = frame.anchorMs + index * GUIDE_STRETCH_MS;
  return {
    fromMs: Math.max(fromMs, frame.minMs),
    toMs: Math.min(fromMs + GUIDE_STRETCH_MS, frame.maxMs),
  };
}

/** The stretches to read for `view`: the ones on screen and the ones it is close to. */
export function neededStretches(frame: GuideFrame, view: GuideSpan): StretchRange {
  const from = stretchAt(frame, view.fromMs - GUIDE_NEED_BEHIND_MS);
  return { from, to: Math.max(from, stretchAt(frame, view.toMs + GUIDE_NEED_AHEAD_MS - 1)) };
}

function isGap(cell: GuideCell): boolean {
  return guideCellKind(cell.cell) === "unavailable";
}

/**
 * Gives time with nothing to show the key it had in `before`. Such a cell has
 * only its start to be known by, and its start is wherever the held time
 * begins: without this, a row with nothing scheduled would be a new cell each
 * time a stretch is added or dropped, and lose the viewer's pick and focus.
 */
function keepGapKeys(row: GuideRow, before: GuideRow) {
  const gaps = before.cells.filter(isGap);
  if (gaps.length === 0) return;
  const taken = new Set(row.cells.map((cell) => cell.key));
  let next = 0;
  row.cells.forEach((cell, index) => {
    if (!isGap(cell)) return;
    while (next < gaps.length && gaps[next]!.endMs <= cell.startMs) next++;
    const same = gaps[next];
    if (!same || same.startMs >= cell.endMs) return;
    next++;
    if (same.key === cell.key || taken.has(same.key)) return;
    taken.delete(cell.key);
    taken.add(same.key);
    row.cells[index] = { ...cell, key: same.key };
  });
}

/**
 * Joins stretches that follow one another into one window. The rows are
 * those of `lead`, the stretch the view is at (the first, when none is
 * given): the lineup as last read where the viewer is looking. A program, a block or empty time that crosses from one
 * stretch into the next is one cell, as it is inside one read. A channel a
 * later stretch does not have (the lineup changed between the reads, and a
 * reload is on its way) shows that time as unavailable.
 */
export function joinGuideWindows(
  parts: readonly GuideWindow[],
  before?: GuideWindow,
  lead: GuideWindow = parts[0]!,
): GuideWindow {
  const first = parts[0]!;
  if (parts.length === 1 && !before) return first;
  const rows: GuideRow[] = lead.rows.map((row) => ({ channel: row.channel, cells: [] }));
  for (const part of parts) {
    const byChannel = new Map(part.rows.map((row) => [row.channel.id, row]));
    for (const row of rows) {
      const cells = byChannel.get(row.channel.id)?.cells ?? [
        toGuideCell(row.channel.id, {
          start_at: new Date(part.startMs).toISOString(),
          end_at: new Date(part.endMs).toISOString(),
          status: "unavailable",
          reason: "no_program",
        }),
      ];
      let from = 0;
      // What starts at or before the row's end can continue its last cell,
      // or repeat time it has: those are joined with care. The rest follow.
      while (
        from < cells.length &&
        row.cells.length > 0 &&
        cells[from]!.startMs <= row.cells.at(-1)!.endMs
      ) {
        appendGuideCell(row, cells[from]!);
        from++;
      }
      for (const cell of cells.slice(from)) row.cells.push(cell);
    }
  }
  if (before) {
    const rowsBefore = new Map(before.rows.map((row) => [row.channel.id, row]));
    for (const row of rows) {
      const rowBefore = rowsBefore.get(row.channel.id);
      if (rowBefore) keepGapKeys(row, rowBefore);
    }
  }
  return {
    ...lead,
    startMs: first.startMs,
    rows,
    endMs: parts.at(-1)!.endMs,
    summaries: Object.assign({}, ...parts.map((part) => part.summaries)),
  };
}

/** The half hour that holds `ms`. */
export function guideStepStart(ms: number): number {
  return Math.floor(ms / GUIDE_STEP_MS) * GUIDE_STEP_MS;
}
