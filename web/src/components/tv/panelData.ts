import type { TVChannel, TVOnNowItem, TVProgram, TVProgramSummary } from "@/api/v2/tv";
import { guideCellKind, type GuideCell, type GuideRow } from "@/lib/tv/guide";

/**
 * A control drawn over a program's picture, which can be any brightness: it
 * carries its own dark backing and a light edge, on every theme.
 */
export const OVER_ARTWORK_BUTTON =
  "flex size-9 items-center justify-center rounded-full bg-black/70 text-white ring-1 ring-white/30 outline-none hover:bg-black/85 focus-visible:ring-2 focus-visible:ring-white";

/** What follows on the channel after what a details panel shows: a program, or a block. */
export type PanelUpNext = { key: string; startMs: number } & (
  | { program: TVProgram; summary: TVProgramSummary | undefined; blockCount?: undefined }
  | { program?: undefined; summary?: undefined; blockCount: number }
);

/** A program playing now, as On Now or a tune names it. */
export interface PanelPlaying {
  program: TVProgram;
  summary: TVProgramSummary | undefined;
}

/** What a details panel shows: a stretch of one channel's time, and what is on in it. */
export interface PanelData {
  channel: TVChannel;
  /** The program in that time; none when nothing is scheduled, and none for a block. */
  program: TVProgram | undefined;
  summary: TVProgramSummary | undefined;
  /**
   * How many programs the time holds when it is a block: a run of short
   * programs the guide shows as one entry, with no title of its own.
   */
  blockCount?: number;
  /**
   * What is playing inside a block that is on air, when the page has asked
   * (the guide does not say). Absent until then, and for anything else.
   */
  playing?: PanelPlaying;
  /** A live channel's time that no guide listing covers. */
  unlisted?: boolean;
  /** The program's own start and end, or the block's. */
  startMs: number;
  endMs: number;
  /** The channel is showing this now. */
  onNow: boolean;
  upNext: PanelUpNext[];
}

const UP_NEXT_SHOWN = 3;

/** The panel for a guide cell, with the programs that follow it on its row. */
export function panelOfCell(
  row: GuideRow,
  cell: GuideCell,
  summaries: Record<string, TVProgramSummary>,
  nowMs: number,
): PanelData {
  const kind = guideCellKind(cell.cell);
  const program = kind === "program" ? cell.cell.program : undefined;
  const block = kind === "block" ? cell.cell.block : undefined;
  const summaryOf = (candidate: TVProgram | undefined) =>
    candidate?.media_item_id ? summaries[candidate.media_item_id] : undefined;
  const upNext: PanelUpNext[] = [];
  for (const candidate of row.cells) {
    if (kind === "unlisted" || upNext.length === UP_NEXT_SHOWN) break;
    if (candidate.startMs < cell.endMs) continue;
    const { key, startMs } = candidate;
    const nextKind = guideCellKind(candidate.cell);
    if (nextKind === "program") {
      const next = candidate.cell.program!;
      upNext.push({ key, startMs, program: next, summary: summaryOf(next) });
    } else if (nextKind === "block") {
      upNext.push({ key, startMs, blockCount: candidate.cell.block!.program_count });
    }
  }
  // A program's and a block's own times, which a cell cut by the window does not share.
  const own = program ?? block;
  return {
    channel: row.channel,
    program,
    summary: summaryOf(program),
    ...(block ? { blockCount: block.program_count } : {}),
    ...(kind === "unlisted" ? { unlisted: true } : {}),
    startMs: own ? Date.parse(own.start_at) : cell.startMs,
    endMs: own ? Date.parse(own.end_at) : cell.endMs,
    onNow: cell.startMs <= nowMs && nowMs < cell.endMs,
    upNext,
  };
}

/**
 * What a channel's own read says is playing, when it belongs to the block in
 * `cell`: a program that starts inside the block, while the block is on air.
 * The read follows its own clock to the second, and in the moments after a
 * block ends it already names what comes after. The block's own times decide,
 * not those of a cell the held time cuts short.
 */
export function playingInBlock<T extends { program: { start_at: string } }>(
  cell: GuideCell,
  playing: T | undefined,
  nowMs: number,
): T | undefined {
  const block = guideCellKind(cell.cell) === "block" ? cell.cell.block : undefined;
  if (!block || !playing) return undefined;
  const fromMs = Date.parse(block.start_at);
  const toMs = Date.parse(block.end_at);
  const startMs = Date.parse(playing.program.start_at);
  return fromMs <= nowMs && nowMs < toMs && startMs >= fromMs && startMs < toMs
    ? playing
    : undefined;
}

/** The panel for what a channel shows now, from its On Now item. Null when nothing is on. */
export function panelOfOnNow(item: TVOnNowItem): PanelData | null {
  if (!item.now) return null;
  const { program, summary } = item.now;
  return {
    channel: item.channel,
    program,
    summary,
    startMs: Date.parse(program.start_at),
    endMs: Date.parse(program.end_at),
    onNow: true,
    // The programs after it: the list a channel's own read gives, else the
    // one program a lineup's item names.
    upNext: (item.upcoming ?? (item.next ? [item.next] : []))
      .slice(0, UP_NEXT_SHOWN)
      .map((next) => ({
        key: next.program.id,
        startMs: Date.parse(next.program.start_at),
        program: next.program,
        summary: next.summary,
      })),
  };
}
