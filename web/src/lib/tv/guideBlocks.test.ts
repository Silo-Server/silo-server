import { describe, expect, it, vi } from "vitest";
import type { TVGuidePage, TVGuidePageQuery } from "@/api/v2/tv";
import type { GuidePageReader } from "./guide";
import {
  GUIDE_BLOCK_ROWS,
  LineupMovedError,
  blocksOfRows,
  guideFilterKey,
  readGuideBlock,
} from "./guideBlocks";

const START = Date.parse("2026-01-02T18:00:00.000Z");
const HOUR = 60 * 60 * 1000;
const iso = (ms: number) => new Date(ms).toISOString();
type Query = TVGuidePageQuery & { offset?: number };

/**
 * A lineup of `total` channels, opened at an offset or a cursor. `cut` cuts a
 * page to that many channels, as the response limits do.
 */
function lineup(total: number, cut = Infinity): GuidePageReader {
  return async (query) => {
    const { offset = 0, cursor, limit } = query as Query;
    const from = cursor ? Number(cursor) : offset;
    const to = Math.min(total, from + Math.min(limit, cut));
    const page: TVGuidePage = {
      start: query.start,
      end: query.end,
      server_time: iso(START),
      timezone: "UTC",
      utc_offsets: [{ from: query.start, utc_offset_seconds: 0 }],
      lineup_revision: "rev",
      items: Array.from({ length: to - from }, (_, i) => ({
        channel: {
          id: `ch-${from + i}`,
          name: `Channel ${from + i}`,
          mode: "live" as const,
          tags: [],
          favorite: false,
          listed: true,
        },
        cells: [{ start_at: query.start, end_at: query.end, status: "unavailable" as const }],
      })),
      page: to < total ? { has_more: true, next_cursor: String(to) } : { has_more: false },
      position: { offset: from, total },
    };
    return page;
  };
}

const window = { startMs: START, endMs: START + 6 * HOUR };

describe("readGuideBlock", () => {
  it("opens a block at its offset, and the first block at none", async () => {
    const readPage = vi.fn(lineup(16_000));
    const first = await readGuideBlock(readPage, { ...window, block: 0 });
    const far = await readGuideBlock(readPage, { ...window, block: 160 });

    const queries = readPage.mock.calls.map(([query]) => query as Query);
    expect(queries[0]!.offset).toBeUndefined();
    expect(queries[1]).toMatchObject({ offset: 160 * GUIDE_BLOCK_ROWS, limit: GUIDE_BLOCK_ROWS });
    expect(first.rows.map((row) => row.channel.id).slice(0, 2)).toEqual(["ch-0", "ch-1"]);
    expect(far).toMatchObject({ offset: 8_000, total: 16_000, block: 160 });
    expect(far.rows).toHaveLength(GUIDE_BLOCK_ROWS);
    expect(far.rows[0]!.channel.id).toBe("ch-8000");
  });

  it("continues a page cut short for the block's missing rows only, never into the next block", async () => {
    const readPage = vi.fn(lineup(16_000, 20));
    const block = await readGuideBlock(readPage, { ...window, block: 2 });

    expect(block.rows.map((row) => row.channel.id).at(-1)).toBe("ch-149");
    expect(readPage.mock.calls.map(([query]) => [(query as Query).cursor, query.limit])).toEqual([
      [undefined, 50],
      ["120", 30],
      ["140", 10],
    ]);
  });

  it("holds the rows that are left at the end of the list", async () => {
    const block = await readGuideBlock(lineup(120), { ...window, block: 2 });
    expect(block.rows).toHaveLength(20);
    expect(block.total).toBe(120);
  });

  it("sends the list's filters and search on every page", async () => {
    const readPage = vi.fn(lineup(16_000, 20));
    await readGuideBlock(readPage, {
      ...window,
      block: 1,
      collectionId: "kids",
      favoritesOnly: true,
      group: "Harbor News",
      q: "news",
    });
    for (const [query] of readPage.mock.calls) {
      expect(query).toMatchObject({
        collection_id: "kids",
        favorites_only: true,
        group: "Harbor News",
        q: "news",
      });
    }
  });
});

describe("a block read while the lineup changes", () => {
  it("rejects a block when a later pass answers for another lineup", async () => {
    const cut = START + 2 * HOUR;
    let revision = "rev-1";
    const row = (id: string, from: string, to: string) => ({
      channel: { id, name: id, mode: "live" as const, tags: [], favorite: false, listed: true },
      cells: [{ start_at: from, end_at: to, status: "unavailable" as const }],
    });
    const readPage = vi.fn<GuidePageReader>(async (query) => {
      const from = query.start;
      const first = revision === "rev-1";
      // The first read is cut at two hours; the lineup changes before the rest is read.
      const end = first && Date.parse(from) === START ? iso(cut) : query.end;
      const items = first
        ? [row("a", from, end), row("b", from, end)]
        : [row("a", from, end), row("c", from, end)];
      if (first && Date.parse(from) === START) revision = "rev-2";
      return {
        start: from,
        end,
        server_time: iso(START),
        timezone: "UTC",
        utc_offsets: [{ from, utc_offset_seconds: 0 }],
        lineup_revision: first ? "rev-1" : revision,
        items,
        page: { has_more: false },
        position: { offset: 0, total: 2 },
      };
    });

    await expect(readGuideBlock(readPage, { ...window, block: 0 })).rejects.toBeInstanceOf(
      LineupMovedError,
    );
  });
});

describe("a block's place and key", () => {
  it("names the blocks that hold a run of rows", () => {
    expect(blocksOfRows(0, 9)).toEqual({ from: 0, to: 0 });
    expect(blocksOfRows(45, 60)).toEqual({ from: 0, to: 1 });
    expect(blocksOfRows(8_000, 8_010)).toEqual({ from: 160, to: 160 });
  });

  it("keys a list by its filters: a group to the letter, a search as the server reads it", () => {
    expect(guideFilterKey({ group: "News" })).not.toBe(guideFilterKey({ group: "news" }));
    expect(guideFilterKey({ q: "  Harbor   News " })).toBe(guideFilterKey({ q: "harbor news" }));
    expect(guideFilterKey({ q: "   " })).toBe(guideFilterKey({}));
    expect(guideFilterKey({ collectionId: "a" })).not.toBe(guideFilterKey({ favoritesOnly: true }));
    // A separator inside a name or a search is no separator.
    expect(guideFilterKey({ group: "News|foo" })).not.toBe(
      guideFilterKey({ group: "News", q: "foo|" }),
    );
    // A group is keyed as the rest of the app keys it: spacing aside, case kept.
    expect(guideFilterKey({ group: "  Harbor   News " })).toBe(
      guideFilterKey({ group: "Harbor News" }),
    );
  });
});
