import { describe, expect, it } from "vitest";
import type { GuideRow } from "./guide";
import { indexSheet, summariesOfRow, type GuideSheet, type SheetBlock } from "./guideSheet";

const row = (at: number): GuideRow => ({
  channel: {
    id: `ch-${at}`,
    name: `Channel ${at}`,
    mode: "live",
    tags: [],
    favorite: false,
    listed: true,
  },
  cells: [],
});
const block = (offset: number, count: number, startMs = 0): SheetBlock => ({
  offset,
  rows: Array.from({ length: count }, (_, i) => row(offset + i)),
  startMs,
  endMs: startMs + 1,
  lineupRevision: "rev",
  clockOffsetMs: 0,
  summaries: {},
});
const sheet = (blocks: SheetBlock[], total: number): GuideSheet => ({
  total,
  blocks,
  lineupRevision: "rev",
  summaries: {},
  startMs: 0,
  endMs: 1,
});

describe("indexSheet", () => {
  it("finds a row by its place and by its channel in a list read in far-apart blocks", () => {
    const index = indexSheet(sheet([block(0, 50), block(8_000, 50, 5)], 200_000));

    expect(index.rowAt(8_010)?.channel.id).toBe("ch-8010");
    expect(index.rowAt(60)).toBeUndefined();
    expect(index.indexOf("ch-8049")).toBe(8_049);
    expect(index.indexOf("ch-60")).toBeUndefined();
    expect(index.blockAt(8_001)?.startMs).toBe(5);
    expect(index.rows).toHaveLength(100);
  });

  it("finds rows of a short lineup read in one page longer than a block", () => {
    const index = indexSheet(sheet([block(0, 120)], 120));
    expect(index.rowAt(119)?.channel.id).toBe("ch-119");
    expect(index.indexOf("ch-75")).toBe(75);
  });
});

describe("summariesOfRow", () => {
  it("keeps the summaries of the row's programs and no other", () => {
    const summary = (id: string) => ({
      media_item_id: id,
      type: "movie" as const,
      title: id,
      genres: [],
    });
    const withItem = (at: number, item: string): GuideRow => {
      const base = row(at);
      return {
        ...base,
        cells: [
          {
            key: `k-${at}`,
            startMs: 0,
            endMs: 1,
            cell: {
              start_at: "2026-01-02T18:00:00.000Z",
              end_at: "2026-01-02T19:00:00.000Z",
              status: "program",
              program: {
                id: `p-${at}`,
                channel_id: base.channel.id,
                title: item,
                media_item_id: item,
                start_at: "2026-01-02T18:00:00.000Z",
                end_at: "2026-01-02T19:00:00.000Z",
                categories: [],
                is_live: false,
                is_new: false,
              },
            },
          },
        ],
      };
    };
    const all = { "item-a": summary("item-a"), "item-b": summary("item-b") };
    expect(summariesOfRow(withItem(1, "item-a"), all)).toEqual({ "item-a": all["item-a"] });
  });
});
