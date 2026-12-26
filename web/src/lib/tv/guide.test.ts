import { describe, expect, it, vi } from "vitest";
import type { TVChannel, TVGuideCell, TVGuidePage, TVGuidePageQuery } from "@/api/v2/tv";
import { guideCellKind, guideJumps, toGuideCell, type GuidePageReader } from "./guide";
import { readGuideBlock, type GuideBlockRequest } from "./guideBlocks";

const START = Date.parse("2026-01-02T18:00:00.000Z");
const HOUR = 60 * 60 * 1000;
const iso = (ms: number) => new Date(ms).toISOString();

function channel(id: string): TVChannel {
  return { id, name: `Channel ${id}`, mode: "scheduled", tags: [], favorite: false, listed: true };
}

function program(channelId: string, fromMs: number, toMs: number): TVGuideCell {
  return {
    start_at: iso(fromMs),
    end_at: iso(toMs),
    status: "program",
    program: {
      id: `${channelId}@${fromMs}`,
      channel_id: channelId,
      title: `On ${channelId}`,
      start_at: iso(fromMs),
      end_at: iso(toMs),
      categories: [],
      is_live: false,
      is_new: false,
    },
  };
}

function page(
  query: TVGuidePageQuery,
  rows: Record<string, [number, number][]>,
  extra: Partial<TVGuidePage> = {},
): TVGuidePage {
  return {
    start: query.start,
    end: query.end,
    server_time: iso(START + 10 * 60 * 1000),
    timezone: "Europe/Berlin",
    utc_offsets: [{ from: query.start, utc_offset_seconds: 3600 }],
    lineup_revision: "rev-1",
    items: Object.entries(rows).map(([id, cells]) => ({
      channel: channel(id),
      cells: cells.map(([from, to]) => program(id, from, to)),
    })),
    ...extra,
  };
}

const request = { startMs: START, endMs: START + 6 * HOUR };

/** The Full Guide's first block of rows over a window: read with no offset, as every list's first page is. */
const readBlock = (
  readPage: GuidePageReader,
  window: Omit<GuideBlockRequest, "block">,
  options?: Parameters<typeof readGuideBlock>[2],
) => readGuideBlock(readPage, { block: 0, ...window }, options);

describe("reading a block of the guide", () => {
  it("follows the cursor while a page holds fewer rows than the block", async () => {
    const readPage = vi.fn<GuidePageReader>(async (query) =>
      query.cursor === undefined
        ? page(
            query,
            { a: [[START, START + 6 * HOUR]] },
            {
              page: { has_more: true, next_cursor: "c1" },
            },
          )
        : page(query, { b: [[START, START + 6 * HOUR]] }, { page: { has_more: false } }),
    );

    const guide = await readBlock(readPage, request);

    expect(guide.rows.map((row) => row.channel.id)).toEqual(["a", "b"]);
    expect(readPage.mock.calls.map(([query]) => query.cursor)).toEqual([undefined, "c1"]);
  });

  it("reads one group's rows by the server's filter, on every page of the read", async () => {
    const readPage = vi.fn<GuidePageReader>(async (query) =>
      query.cursor
        ? page(query, { b: [[START, START + 6 * HOUR]] }, { page: { has_more: false } })
        : page(
            query,
            { a: [[START, START + 6 * HOUR]] },
            { page: { has_more: true, next_cursor: "c1" } },
          ),
    );

    await readBlock(readPage, { ...request, group: "Harbor", collectionId: "kids" });

    expect(readPage.mock.calls.length).toBeGreaterThan(1);
    // A cursor is good for its own group only, so each page names it.
    for (const [query] of readPage.mock.calls)
      expect(query).toMatchObject({ group: "Harbor", collection_id: "kids" });
  });

  it("reads the rest of a window the server cut short, and joins it row by row", async () => {
    const cut = START + 2 * HOUR;
    const readPage = vi.fn<GuidePageReader>(async (query) => {
      const from = Date.parse(query.start);
      if (from === START && query.cursor === undefined) {
        // A full-length row, then the page ends: the next channel is too dense.
        return page(
          query,
          { a: [[START, START + 6 * HOUR]] },
          {
            page: { has_more: true, next_cursor: "dense" },
          },
        );
      }
      if (from === START) {
        // The dense channel alone, cut at two hours; `end` says so.
        return page(
          query,
          {
            dense: [
              [START, START + HOUR],
              [START + HOUR, cut],
            ],
          },
          { end: iso(cut) },
        );
      }
      // The remainder, asked for from the reported end.
      return page(query, {
        a: [[cut, START + 6 * HOUR]],
        dense: [[cut, START + 6 * HOUR]],
      });
    });

    const guide = await readBlock(readPage, request);

    expect(readPage.mock.calls.at(-1)?.[0].start).toBe(iso(cut));
    const rows = Object.fromEntries(guide.rows.map((row) => [row.channel.id, row.cells]));
    // The row that already reached the end is not given the same time twice.
    expect(rows.a?.map((cell) => [cell.startMs, cell.endMs])).toEqual([[START, START + 6 * HOUR]]);
    expect(rows.dense?.map((cell) => cell.startMs)).toEqual([START, START + HOUR, cut]);
    expect(rows.dense?.at(-1)?.endMs).toBe(START + 6 * HOUR);
  });

  it("leaves no hole when two dense channels are cut at different times", async () => {
    const cutA = START + 3 * HOUR;
    const cutB = START + 2 * HOUR;
    // One program on each channel runs across both cuts; the server reports
    // the part of it each page's window holds, under the same program id.
    const across = (id: string, fromMs: number, toMs: number): TVGuideCell => {
      const cell = program(id, fromMs, toMs);
      return { ...cell, program: { ...cell.program!, id: `${id}-long` } };
    };
    const readPage = vi.fn<GuidePageReader>(async (query) => {
      const from = Date.parse(query.start);
      const base = { ...page(query, {}), items: [] as TVGuidePage["items"] };
      if (from === START && query.cursor === undefined) {
        // Channel a alone, cut at three hours.
        return {
          ...base,
          end: iso(cutA),
          items: [{ channel: channel("a"), cells: [across("a", START, cutA)] }],
          page: { has_more: true, next_cursor: "b" },
        };
      }
      if (from === START) {
        // Channel b alone, cut earlier: the pass ends at two hours.
        return {
          ...base,
          end: iso(cutB),
          items: [{ channel: channel("b"), cells: [across("b", START, cutB)] }],
        };
      }
      // The second pass starts at two hours, inside the time row a already has.
      return {
        ...base,
        items: [
          {
            channel: channel("a"),
            cells: [
              across("a", cutB, START + 4 * HOUR),
              program("a", START + 4 * HOUR, START + 6 * HOUR),
            ],
          },
          {
            channel: channel("b"),
            cells: [program("b", cutB, START + 6 * HOUR)],
          },
        ],
      };
    });

    const guide = await readBlock(readPage, request);

    const spans = (id: string) =>
      guide.rows
        .find((row) => row.channel.id === id)
        ?.cells.map((cell) => [cell.startMs - START, cell.endMs - START]);
    // Row a's long program is one cell to four hours, not a cell to three and a gap.
    expect(spans("a")).toEqual([
      [0, 4 * HOUR],
      [4 * HOUR, 6 * HOUR],
    ]);
    expect(spans("b")).toEqual([
      [0, 2 * HOUR],
      [2 * HOUR, 6 * HOUR],
    ]);
  });

  it("starts a different program where the row ends when a later pass overlaps it", async () => {
    const cut = START + 2 * HOUR;
    const readPage = vi.fn<GuidePageReader>(async (query) => {
      const from = Date.parse(query.start);
      if (from === START && query.cursor === undefined) {
        return page(
          query,
          { a: [[START, START + 3 * HOUR]] },
          { end: iso(START + 3 * HOUR), page: { has_more: true, next_cursor: "b" } },
        );
      }
      if (from === START) return page(query, { b: [[START, cut]] }, { end: iso(cut) });
      // Unavailable time on row a from two hours on, where the row already
      // holds a program to three hours.
      return {
        ...page(query, { b: [[cut, START + 6 * HOUR]] }),
        items: [
          {
            channel: channel("a"),
            cells: [
              {
                start_at: iso(cut),
                end_at: iso(START + 6 * HOUR),
                status: "unavailable" as const,
                reason: "no_program" as const,
              },
            ],
          },
          { channel: channel("b"), cells: [program("b", cut, START + 6 * HOUR)] },
        ],
      };
    });

    const guide = await readBlock(readPage, request);

    const a = guide.rows.find((row) => row.channel.id === "a")!.cells;
    expect(a.map((cell) => [cell.startMs - START, cell.endMs - START, cell.cell.status])).toEqual([
      [0, 3 * HOUR, "program"],
      [3 * HOUR, 6 * HOUR, "unavailable"],
    ]);
    // Cells are keyed by where they start; the trimmed one must not collide.
    expect(new Set(a.map((cell) => cell.key)).size).toBe(2);
  });

  it("shows time it could not read as unavailable, so every row tiles the window", async () => {
    // A server that answers less than the window and never says more.
    const guide = await readBlock(
      async (query) => page(query, { a: [[START, START + 2 * HOUR]] }),
      request,
    );

    expect(
      guide.rows[0]!.cells.map((cell) => [
        cell.startMs - START,
        cell.endMs - START,
        cell.cell.status,
      ]),
    ).toEqual([
      [0, 2 * HOUR, "program"],
      [2 * HOUR, 6 * HOUR, "unavailable"],
    ]);
  });

  it("measures the server's clock against this device's, for the now-line", async () => {
    const deviceNow = START + 4 * 60 * 1000;
    const guide = await readBlock(async (query) => page(query, {}), request, {
      now: () => deviceNow,
    });

    // The server says 18:10 while this device believes 18:04.
    expect(guide.clockOffsetMs).toBe(6 * 60 * 1000);
  });
});

describe("guideJumps", () => {
  const now = START + 10 * 60_000;

  it("offers the next hour, two hours after it, and the start of tomorrow", () => {
    expect(guideJumps(START + HOUR, START + 6 * HOUR, now)).toEqual([
      { kind: "time", startMs: START + HOUR, atMs: START + HOUR },
      { kind: "time", startMs: START + 3 * HOUR, atMs: START + 3 * HOUR },
      { kind: "tomorrow", startMs: START + 6 * HOUR, atMs: START + 6 * HOUR },
    ]);
  });

  it("starts each window on the half hour that holds its time, and names the jump by the hour asked for", () => {
    // An hour that starts at a quarter to, as in a zone 5:45 from UTC: the
    // window opens a quarter hour before it, and the chip still says the hour.
    expect(guideJumps(START + 45 * 60_000, undefined, now)[0]).toEqual({
      kind: "time",
      startMs: START + 30 * 60_000,
      atMs: START + 45 * 60_000,
    });
  });

  it("offers a later hour that is already tomorrow once", () => {
    expect(guideJumps(START + HOUR, START + 3 * HOUR, now)).toEqual([
      { kind: "time", startMs: START + HOUR, atMs: START + HOUR },
      { kind: "tomorrow", startMs: START + 3 * HOUR, atMs: START + 3 * HOUR },
    ]);
  });

  it("keeps the jumps in the order of their times late in the evening", () => {
    // The next hour is midnight: Tomorrow comes first, then two hours into it.
    expect(guideJumps(START + HOUR, START + HOUR, now)).toEqual([
      { kind: "tomorrow", startMs: START + HOUR, atMs: START + HOUR },
      { kind: "time", startMs: START + 3 * HOUR, atMs: START + 3 * HOUR },
    ]);
  });
});

describe("a guide cell's key", () => {
  /** One film from an hour before START to three hours after, cut to the window asked for. */
  const film = (query: TVGuidePageQuery): TVGuidePage => {
    const startMs = Date.parse(query.start);
    const cut = (fromMs: number, toMs: number, cell: Partial<TVGuideCell>): TVGuideCell => ({
      start_at: iso(Math.max(fromMs, startMs)),
      end_at: iso(toMs),
      status: "unavailable",
      ...cell,
    });
    return {
      ...page(query, {}),
      items: [
        {
          channel: channel("a"),
          cells: [
            cut(START - HOUR, START + 3 * HOUR, {
              status: "program",
              program: {
                ...program("a", START - HOUR, START + 3 * HOUR).program!,
                id: "film",
              },
            }),
            cut(START + 3 * HOUR, startMs + 6 * HOUR, { reason: "no_program" }),
          ],
        },
      ],
    };
  };

  it("names a program by itself, so the next window's cut of it is the same cell", async () => {
    const readPage: GuidePageReader = async (query) => film(query);
    const first = await readBlock(readPage, request);
    const later = await readBlock(readPage, {
      startMs: START + HOUR / 2,
      endMs: START + HOUR / 2 + 6 * HOUR,
    });

    // The server cut the film's cell at each window's start.
    expect(first.rows[0]!.cells[0]!.startMs).toBe(START);
    expect(later.rows[0]!.cells[0]!.startMs).toBe(START + HOUR / 2);
    expect(later.rows[0]!.cells[0]!.key).toBe(first.rows[0]!.cells[0]!.key);
    // Time with no program has only its start to go by.
    expect(first.rows[0]!.cells[1]!.key).toBe(`a:${iso(START + 3 * HOUR)}`);
    expect(new Set(first.rows[0]!.cells.map((cell) => cell.key)).size).toBe(2);
  });

  it("names time without listings the same way, however long it runs and wherever it is cut", () => {
    const night = program("a", START, START + 40 * HOUR);
    night.program!.listing = "none";
    const cut = { ...night, start_at: iso(START + 30 * HOUR) };
    expect(guideCellKind(cut)).toBe("unlisted");
    expect(toGuideCell("a", cut).key).toBe(toGuideCell("a", night).key);
  });
});

describe("blocks of short programs", () => {
  const HALF = HOUR / 2;
  /** A run of short programs from `fromMs` to `toMs`, as the server cuts it to `[cutFrom, cutTo)`. */
  const block = (fromMs: number, toMs: number, cutFrom = fromMs, cutTo = toMs): TVGuideCell => ({
    start_at: iso(Math.max(fromMs, cutFrom)),
    end_at: iso(Math.min(toMs, cutTo)),
    status: "block",
    block: { start_at: iso(fromMs), end_at: iso(toMs), program_count: 12 },
  });
  const rowOf = (query: TVGuidePageQuery, cells: TVGuideCell[], end?: number): TVGuidePage => ({
    ...page(query, {}, end === undefined ? {} : { end: iso(end) }),
    items: [{ channel: channel("a"), cells }],
  });

  it("keeps two blocks side by side as two cells when a read cut in time ends between them", async () => {
    // The first answer stops where the first block ends; the next starts with the second.
    const readPage: GuidePageReader = async (query) =>
      Date.parse(query.start) === START
        ? rowOf(query, [block(START, START + HALF)], START + HALF)
        : rowOf(query, [
            block(START + HALF, START + HOUR),
            program("a", START + HOUR, START + 6 * HOUR),
          ]);

    const guide = await readBlock(readPage, request);

    const cells = guide.rows[0]!.cells;
    expect(cells.map((cell) => [guideCellKind(cell.cell), cell.startMs, cell.endMs])).toEqual([
      ["block", START, START + HALF],
      ["block", START + HALF, START + HOUR],
      ["program", START + HOUR, START + 6 * HOUR],
    ]);
    // Each keeps its own span and count, and its own key.
    expect(cells[0]!.cell.block).toEqual(block(START, START + HALF).block);
    expect(cells[1]!.cell.block).toEqual(block(START + HALF, START + HOUR).block);
    expect(cells[0]!.key).not.toBe(cells[1]!.key);
  });

  it("joins a block cut by a read in time with its own continuation", async () => {
    const cut = START + HALF / 2;
    const readPage: GuidePageReader = async (query) =>
      Date.parse(query.start) === START
        ? rowOf(query, [block(START, START + HALF, START, cut)], cut)
        : rowOf(query, [
            block(START, START + HALF, cut),
            program("a", START + HALF, START + 6 * HOUR),
          ]);

    const guide = await readBlock(readPage, request);

    const cells = guide.rows[0]!.cells;
    expect(cells).toHaveLength(2);
    expect([cells[0]!.startMs, cells[0]!.endMs]).toEqual([START, START + HALF]);
    expect(cells[0]!.cell.end_at).toBe(iso(START + HALF));
  });

  it("names a block by its own start, which no window cuts", async () => {
    const run = (query: TVGuidePageQuery) =>
      rowOf(query, [
        block(START - HALF / 2, START + HALF, Date.parse(query.start)),
        program("a", START + HALF, Date.parse(query.end)),
      ]);
    const first = await readBlock(async (query) => run(query), request);
    const later = await readBlock(async (query) => run(query), {
      startMs: START + HALF / 3,
      endMs: START + HALF / 3 + 6 * HOUR,
    });

    expect(later.rows[0]!.cells[0]!.startMs).not.toBe(first.rows[0]!.cells[0]!.startMs);
    expect(later.rows[0]!.cells[0]!.key).toBe(first.rows[0]!.cells[0]!.key);
    expect(first.rows[0]!.cells[0]!.key).toBe(`a:block:${iso(START - HALF / 2)}`);
  });

  it("takes a status it does not know for time with nothing to show", () => {
    const unknown = {
      ...block(START, START + HALF),
      status: "intermission",
    } as unknown as TVGuideCell;
    expect(guideCellKind(unknown)).toBe("unavailable");
    expect(guideCellKind(block(START, START + HALF))).toBe("block");
    // A block without its body is not drawn as one.
    expect(guideCellKind({ ...block(START, START + HALF), block: undefined })).toBe("unavailable");
  });
});
