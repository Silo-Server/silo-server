import type { TVProgramSummary } from "@/api/v2/tv";
import type { GuideRow, GuideWindow } from "./guide";
import { GUIDE_BLOCK_ROWS } from "./guideBlocks";
import type { GuideSpan } from "./guideTimeline";

/**
 * A block of rows as the grid draws it: its rows over the time held for them,
 * every row tiling `[startMs, endMs)`. `offset` is where its first row is in
 * the list.
 */
export interface SheetBlock extends GuideWindow {
  offset: number;
}

/**
 * What the Full Guide draws: a list of `total` rows of which only some are
 * read. The grid lays out every row from the count alone and draws a row it
 * has no channel for as a placeholder; nothing walks the list to learn it.
 * Rows are read in blocks, and each block holds its own span of time.
 */
export interface GuideSheet {
  /** Rows in the list. */
  total: number;
  /** The read blocks, by where they start in the list; in list order. */
  blocks: readonly SheetBlock[];
  lineupRevision: string;
  /** The summaries of every block's programs, by `media_item_id`. */
  summaries: Record<string, TVProgramSummary>;
  /** The time held for the rows on screen: the span the grid says is read. */
  startMs: number;
  endMs: number;
}

/** Finds rows in a sheet by position and by channel, in time independent of the lineup's size. */
export interface SheetIndex {
  rowAt(index: number): GuideRow | undefined;
  /** The block that holds row `index`. */
  blockAt(index: number): SheetBlock | undefined;
  indexOf(channelId: string): number | undefined;
  /** Every row read, in list order. */
  rows: readonly GuideRow[];
}

const sheetIndexCache = new WeakMap<GuideSheet, SheetIndex>();

export function indexSheet(sheet: GuideSheet): SheetIndex {
  const cached = sheetIndexCache.get(sheet);
  if (cached) return cached;
  const byChannel = new Map<string, number>();
  const rows: GuideRow[] = [];
  // Blocks are found by the block number of a row; a block that is longer
  // than a block (a short lineup read in one page) is found by its start.
  const byBlock = new Map<number, SheetBlock>();
  for (const block of sheet.blocks) {
    block.rows.forEach((row, index) => {
      if (!byChannel.has(row.channel.id)) byChannel.set(row.channel.id, block.offset + index);
      rows.push(row);
    });
    const first = Math.floor(block.offset / GUIDE_BLOCK_ROWS);
    const last = Math.floor((block.offset + Math.max(block.rows.length, 1) - 1) / GUIDE_BLOCK_ROWS);
    for (let number = first; number <= last; number++) {
      if (!byBlock.has(number)) byBlock.set(number, block);
    }
  }
  const blockAt = (index: number) => {
    const block = byBlock.get(Math.floor(index / GUIDE_BLOCK_ROWS));
    return block && index >= block.offset && index < block.offset + block.rows.length
      ? block
      : undefined;
  };
  const indexed: SheetIndex = {
    rows,
    blockAt,
    rowAt: (index) => {
      const block = blockAt(index);
      return block?.rows[index - block.offset];
    },
    indexOf: (channelId) => byChannel.get(channelId),
  };
  sheetIndexCache.set(sheet, indexed);
  return indexed;
}

/** The time a row's block holds, or null when its block is not read. */
export function heldOfRow(index: SheetIndex, row: number): GuideSpan | null {
  const block = index.blockAt(row);
  return block ? { fromMs: block.startMs, toMs: block.endMs } : null;
}

/**
 * The summaries a row's programs name, out of a sheet's: what a pick kept
 * after its blocks are dropped holds, and no more.
 */
export function summariesOfRow(
  row: GuideRow,
  all: Record<string, TVProgramSummary>,
): Record<string, TVProgramSummary> {
  const out: Record<string, TVProgramSummary> = {};
  for (const cell of row.cells) {
    const id = cell.cell.program?.media_item_id;
    if (id && all[id]) out[id] = all[id];
  }
  return out;
}
