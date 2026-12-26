import type { TVArtworkWidths, TVProgramKind, TVProgramSummary } from "@/api/v2/tv";
import {
  appendGuideCell,
  toGuideCell,
  type GuidePageReader,
  type GuideRow,
  type GuideWindow,
} from "./guide";
import { groupKey } from "./groups";

/**
 * Rows a block holds: the most one guide page gives. A block is the unit the
 * Full Guide reads, caches and drops: one page of rows for one stretch of
 * time, so what is on screen is one or two requests at any lineup size.
 */
export const GUIDE_BLOCK_ROWS = 50;

// A row cut short in time by the response limits is read again from where it
// ended. Each pass moves forward by at least one cell, so this only bounds a
// server that keeps answering less than it was asked for.
const MAX_WINDOW_PASSES = 12;

/** Which list of channels the guide shows: the filters and the search. */
export interface GuideListFilter {
  includePersonal?: boolean;
  personalOnly?: boolean;
  collectionId?: string;
  favoritesOnly?: boolean;
  /** One of the lineup's groups, by the name the server lists it under. */
  group?: string;
  /** The kind of program on now: a list that changes as programs start and end, as a search does. */
  kind?: TVProgramKind;
  /** The server's channel search (name, call sign, number). */
  q?: string;
}

export interface GuideBlockRequest extends GuideListFilter {
  /** Which block: rows `block * GUIDE_BLOCK_ROWS` on. */
  block: number;
  startMs: number;
  endMs: number;
  summaries?: boolean;
}

/** One block: its rows over one stretch, every row tiling it. */
export interface GuideBlock extends GuideWindow {
  block: number;
  /** Where its first row is in the list. */
  offset: number;
  /** How many rows the list holds in all. */
  total: number;
  /** Search order can change as programs end, independently of the lineup. */
  searchRevision?: string;
  searchPartial?: boolean;
}

/** The lineup changed between the pages of one block's read. */
export class LineupMovedError extends Error {
  constructor() {
    super("The lineup changed while a block was read.");
    this.name = "LineupMovedError";
  }
}

/** The query parameters of a filter, as every list read sends them. */
export function guideFilterQuery(filter: GuideListFilter) {
  return {
    ...(filter.includePersonal ? { include_personal: true } : {}),
    ...(filter.personalOnly ? { personal_only: true } : {}),
    ...(filter.collectionId ? { collection_id: filter.collectionId } : {}),
    ...(filter.favoritesOnly ? { favorites_only: true } : {}),
    ...(filter.group ? { group: filter.group } : {}),
    ...(filter.kind ? { program_kind: filter.kind } : {}),
    ...(filter.q?.trim() ? { q: filter.q } : {}),
  };
}

/**
 * An On Now list: a guide list, or the listed channels that no collection the
 * profile is shown holds (On Now's "Other channels" shelf; On Now alone reads it).
 */
export interface OnNowListFilter extends GuideListFilter {
  uncollected?: boolean;
}

/** An On Now list's key: its guide list's, marked when it keeps the channels in no collection. */
export function onNowFilterKey(filter: OnNowListFilter): string {
  const key = guideFilterKey(filter);
  return filter.uncollected
    ? JSON.stringify([...(JSON.parse(key) as unknown[]), "uncollected"])
    : key;
}

/**
 * A key for a filter: two filters that read the same list have one key. A
 * search of no words is no search, as the server reads it.
 */
export function guideFilterKey(filter: GuideListFilter): string {
  return JSON.stringify([
    filter.collectionId ?? "",
    Boolean(filter.favoritesOnly),
    groupKey(filter.group ?? ""),
    (filter.q ?? "").normalize("NFC").trim().replace(/\s+/g, " ").toLowerCase(),
    ...(filter.kind ? [filter.kind] : []),
    ...(filter.includePersonal ? [filter.personalOnly ? "mine" : "with-personal"] : []),
  ]);
}

/** A list whose channels come and go with what is on: it is read again on a clock, as a whole. */
export function followsPrograms(filter: Pick<GuideListFilter, "q" | "kind">): boolean {
  return Boolean(filter.q || filter.kind);
}

/**
 * Reads one block: its page of channels over one stretch, and the rest of the
 * stretch for rows the server cut short in time.
 *
 * The first page opens at the block's offset and asks for the block's rows. A page the response limits cut to fewer channels is
 * continued with its cursor for the rows still missing, never further: the
 * next block is the next block's read. A row cut short in time is read again
 * from where it ended, at the same offset.
 */
export async function readGuideBlock(
  readPage: GuidePageReader,
  request: GuideBlockRequest,
  {
    signal,
    now = Date.now,
    artwork,
  }: { signal?: AbortSignal; now?: () => number; artwork?: TVArtworkWidths } = {},
): Promise<GuideBlock> {
  const offset = request.block * GUIDE_BLOCK_ROWS;
  const rows = new Map<string, GuideRow>();
  const summaries: Record<string, TVProgramSummary> = {};
  let lineupRevision = "";
  let searchRevision: string | undefined;
  let searchPartial = false;
  let clockOffsetMs: number | null = null;
  let total: number | undefined;
  let passStartMs = request.startMs;
  let firstOffset = offset;

  for (let pass = 0; pass < MAX_WINDOW_PASSES && passStartMs < request.endMs; pass++) {
    // A later pass reads the rows the first one found, no more.
    const wanted = pass === 0 ? GUIDE_BLOCK_ROWS : rows.size;
    if (wanted === 0) break;
    let got = 0;
    let cursor: string | undefined;
    let passEndMs = request.endMs;
    do {
      signal?.throwIfAborted();
      const opening = cursor ? { cursor } : offset > 0 ? { offset } : {};
      const page = await readPage(
        {
          start: new Date(passStartMs).toISOString(),
          end: new Date(request.endMs).toISOString(),
          limit: wanted - got,
          ...opening,
          ...(request.summaries ? { include: ["summary" as const], ...artwork } : {}),
          ...guideFilterQuery(request),
        },
        signal,
      );
      clockOffsetMs ??= Date.parse(page.server_time) - now();
      // Every page of a block is of one lineup: a row read under two would
      // hold another channel's time.
      if (
        lineupRevision &&
        (page.lineup_revision !== lineupRevision || page.search_revision !== searchRevision)
      )
        throw new LineupMovedError();
      searchRevision = page.search_revision;
      searchPartial ||= !!page.search_partial;
      lineupRevision = page.lineup_revision;
      passEndMs = Math.min(passEndMs, Date.parse(page.end));
      Object.assign(summaries, page.summaries);
      if (pass === 0 && got === 0) firstOffset = page.position?.offset ?? offset;
      if (pass === 0) total = page.position?.total;
      for (const item of page.items) {
        const row = rows.get(item.channel.id);
        if (!row) {
          if (pass > 0) continue;
          rows.set(item.channel.id, {
            channel: item.channel,
            cells: item.cells.map((cell) => toGuideCell(item.channel.id, cell)),
          });
          continue;
        }
        for (const cell of item.cells) appendGuideCell(row, toGuideCell(item.channel.id, cell));
      }
      got += page.items.length;
      const more = page.page?.has_more ? (page.page.next_cursor ?? undefined) : undefined;
      cursor = got < wanted && page.items.length > 0 ? more : undefined;
    } while (cursor);
    if (!(passEndMs > passStartMs)) break;
    passStartMs = passEndMs;
  }

  // Time no pass reached is shown as nothing to show, so every row tiles the stretch.
  const out: GuideRow[] = [];
  for (const row of rows.values()) {
    out.push(row);
    const coveredMs = row.cells.at(-1)?.endMs ?? request.startMs;
    if (coveredMs >= request.endMs) continue;
    appendGuideCell(
      row,
      toGuideCell(row.channel.id, {
        start_at: new Date(coveredMs).toISOString(),
        end_at: new Date(request.endMs).toISOString(),
        status: "unavailable",
        reason: "no_program",
      }),
    );
  }
  return {
    block: request.block,
    offset: firstOffset,
    total: total ?? firstOffset + out.length,
    rows: out,
    startMs: request.startMs,
    endMs: request.endMs,
    lineupRevision,
    searchRevision,
    searchPartial,
    clockOffsetMs: clockOffsetMs ?? 0,
    summaries,
  };
}

/** The blocks that hold rows `from` to `to`, inclusive. */
export function blocksOfRows(from: number, to: number): { from: number; to: number } {
  return {
    from: Math.max(0, Math.floor(from / GUIDE_BLOCK_ROWS)),
    to: Math.max(0, Math.floor(Math.max(from, to) / GUIDE_BLOCK_ROWS)),
  };
}
