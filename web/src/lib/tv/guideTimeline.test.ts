import { describe, expect, it } from "vitest";
import type { TVChannel, TVGuideCell, TVGuidePage, TVGuidePageQuery } from "@/api/v2/tv";
import type { GuideWindow } from "./guide";
import { readGuideBlock } from "./guideBlocks";
import {
  guideFrame,
  GUIDE_STRETCH_MS,
  joinGuideWindows,
  neededStretches,
  stretchSpan,
} from "./guideTimeline";

const HOUR = 60 * 60 * 1000;
const MINUTE = 60 * 1000;
const NOW = Date.parse("2026-01-02T18:10:00.000Z");
const iso = (ms: number) => new Date(ms).toISOString();

function channel(id: string): TVChannel {
  return { id, name: `Channel ${id}`, mode: "scheduled", tags: [], favorite: false, listed: true };
}

/** What a channel shows over a span of its timeline, whole. */
type Entry =
  | { kind: "program"; id: string; fromMs: number; toMs: number }
  | { kind: "block"; fromMs: number; toMs: number; count: number };

const program = (id: string, fromMs: number, toMs: number): Entry => ({
  kind: "program",
  id,
  fromMs,
  toMs,
});
const block = (fromMs: number, toMs: number, count: number): Entry => ({
  kind: "block",
  fromMs,
  toMs,
  count,
});

/**
 * Reads a window of timelines the way the server answers it: each entry cut
 * to the window, and the time between entries as unavailable.
 */
async function read(
  timelines: Record<string, Entry[]>,
  startMs: number,
  endMs: number,
): Promise<GuideWindow> {
  const reader = async (query: TVGuidePageQuery): Promise<TVGuidePage> => {
    const from = Date.parse(query.start);
    const to = Date.parse(query.end);
    return {
      start: query.start,
      end: query.end,
      server_time: iso(NOW),
      timezone: "UTC",
      utc_offsets: [{ from: query.start, utc_offset_seconds: 0 }],
      lineup_revision: "rev",
      items: Object.entries(timelines).map(([id, entries]) => {
        const cells: TVGuideCell[] = [];
        let at = from;
        const gapTo = (ms: number) => {
          if (ms > at) {
            cells.push({
              start_at: iso(at),
              end_at: iso(ms),
              status: "unavailable",
              reason: "no_program",
            });
          }
        };
        for (const entry of entries) {
          if (entry.toMs <= from || entry.fromMs >= to) continue;
          const cellFrom = Math.max(entry.fromMs, from);
          const cellTo = Math.min(entry.toMs, to);
          gapTo(cellFrom);
          cells.push(
            entry.kind === "program"
              ? {
                  start_at: iso(cellFrom),
                  end_at: iso(cellTo),
                  status: "program",
                  program: {
                    id: entry.id,
                    channel_id: id,
                    title: entry.id,
                    start_at: iso(entry.fromMs),
                    end_at: iso(entry.toMs),
                    categories: [],
                    is_live: false,
                    is_new: false,
                  },
                }
              : {
                  start_at: iso(cellFrom),
                  end_at: iso(cellTo),
                  status: "block",
                  block: {
                    start_at: iso(entry.fromMs),
                    end_at: iso(entry.toMs),
                    program_count: entry.count,
                  },
                },
          );
          at = cellTo;
        }
        gapTo(to);
        return { channel: channel(id), cells };
      }),
    };
  };
  return readGuideBlock(reader, { block: 0, startMs, endMs });
}

const frame = guideFrame(NOW);
const T0 = frame.anchorMs;

/** The stretches `from` to `to` of the timelines, each its own read, joined. */
async function joined(timelines: Record<string, Entry[]>, from: number, to: number) {
  const parts: GuideWindow[] = [];
  for (let index = from; index <= to; index++) {
    const span = stretchSpan(frame, index);
    parts.push(await read(timelines, span.fromMs, span.toMs));
  }
  return { parts, guide: joinGuideWindows(parts) };
}

/** Every cell starts where the one before it ends, from the window's start to its end. */
function expectTiled(guide: GuideWindow) {
  for (const row of guide.rows) {
    expect(row.cells[0]!.startMs).toBe(guide.startMs);
    expect(row.cells.at(-1)!.endMs).toBe(guide.endMs);
    row.cells.slice(1).forEach((cell, index) => expect(cell.startMs).toBe(row.cells[index]!.endMs));
    expect(new Set(row.cells.map((cell) => cell.key)).size).toBe(row.cells.length);
  }
}

describe("the stretches a view needs", () => {
  it("opens on one stretch while the lanes show up to four hours", () => {
    // 18:10: the grid opens at 17:40, and the first stretch at 17:00.
    expect(iso(T0)).toBe("2026-01-02T17:00:00.000Z");
    const left = NOW - 30 * MINUTE;
    expect(neededStretches(frame, { fromMs: left, toMs: left + 4 * HOUR })).toEqual({
      from: 0,
      to: 0,
    });
  });

  it("asks for two stretches where one does not reach the screen's edge", () => {
    // About 2,000 px of lanes at 5 px a minute.
    const left = NOW - 30 * MINUTE;
    const view = { fromMs: left, toMs: left + 6.7 * HOUR };
    const need = neededStretches(frame, view);
    expect(need).toEqual({ from: 0, to: 1 });
    // What is read covers the screen and an hour past it.
    expect(stretchSpan(frame, need.to).toMs).toBeGreaterThanOrEqual(view.toMs + HOUR);
  });

  it("reads the next stretch an hour before its start comes on screen, and the one before at half an hour", () => {
    const end = T0 + GUIDE_STRETCH_MS;
    expect(neededStretches(frame, { fromMs: end - 3 * HOUR, toMs: end - 61 * MINUTE }).to).toBe(0);
    expect(neededStretches(frame, { fromMs: end - 3 * HOUR, toMs: end - 59 * MINUTE }).to).toBe(1);
    expect(neededStretches(frame, { fromMs: T0 + 31 * MINUTE, toMs: T0 + 2 * HOUR }).from).toBe(0);
    expect(neededStretches(frame, { fromMs: T0 + 29 * MINUTE, toMs: T0 + 2 * HOUR }).from).toBe(-1);
  });

  it("cuts the stretches at the two ends to what the server keeps", () => {
    const last = neededStretches(frame, { fromMs: frame.maxMs - HOUR, toMs: frame.maxMs }).to;
    expect(stretchSpan(frame, last).toMs).toBe(frame.maxMs);
    // Nothing is asked for past the end, however far the view says it reaches.
    expect(neededStretches(frame, { fromMs: frame.maxMs, toMs: frame.maxMs + 9 * HOUR }).to).toBe(
      last,
    );
    const first = neededStretches(frame, { fromMs: frame.minMs, toMs: frame.minMs + HOUR }).from;
    expect(stretchSpan(frame, first).fromMs).toBe(frame.minMs);
    // 48 hours back and 14 days ahead, on half hours.
    expect(NOW - frame.minMs).toBeGreaterThan(47 * HOUR);
    expect(frame.maxMs - NOW).toBeGreaterThan(13.9 * 24 * HOUR);
  });
});

describe("joining stretches into one timeline", () => {
  const edge = T0 + GUIDE_STRETCH_MS;

  it("makes one cell of a program that crosses from one stretch into the next", async () => {
    const timelines = {
      a: [
        program("early", T0, edge - HOUR),
        program("across", edge - HOUR, edge + 2 * HOUR),
        program("late", edge + 2 * HOUR, edge + 6 * HOUR),
      ],
    };
    const { guide } = await joined(timelines, 0, 1);

    expect(guide.startMs).toBe(T0);
    expect(guide.endMs).toBe(edge + GUIDE_STRETCH_MS);
    expect(guide.rows[0]!.cells.map((cell) => [cell.key, cell.startMs, cell.endMs])).toEqual([
      [`a:program:early@${iso(T0)}`, T0, edge - HOUR],
      [`a:program:across@${iso(edge - HOUR)}`, edge - HOUR, edge + 2 * HOUR],
      [`a:program:late@${iso(edge + 2 * HOUR)}`, edge + 2 * HOUR, edge + 6 * HOUR],
    ]);
    expectTiled(guide);
  });

  it("joins a block cut by the boundary, and keeps two blocks that meet there apart", async () => {
    const timelines = {
      // One run that spills three minutes past the boundary, then another.
      spill: [
        block(edge - 30 * MINUTE, edge + 3 * MINUTE, 14),
        block(edge + 3 * MINUTE, edge + 30 * MINUTE, 9),
      ],
      // Two runs that end and start exactly on it.
      meet: [block(edge - 30 * MINUTE, edge, 12), block(edge, edge + 30 * MINUTE, 11)],
    };
    const { guide } = await joined(timelines, 0, 1);
    const blocks = (id: string) =>
      guide.rows
        .find((row) => row.channel.id === id)!
        .cells.filter((cell) => cell.cell.status === "block")
        .map((cell) => [cell.startMs, cell.endMs, cell.cell.block!.program_count]);

    expect(blocks("spill")).toEqual([
      [edge - 30 * MINUTE, edge + 3 * MINUTE, 14],
      [edge + 3 * MINUTE, edge + 30 * MINUTE, 9],
    ]);
    expect(blocks("meet")).toEqual([
      [edge - 30 * MINUTE, edge, 12],
      [edge, edge + 30 * MINUTE, 11],
    ]);
    expectTiled(guide);
  });

  it("makes one cell of a row with nothing scheduled, and tiles every row", async () => {
    const timelines = { empty: [], a: [program("only", edge + HOUR, edge + 2 * HOUR)] };
    const { guide } = await joined(timelines, -1, 1);

    expect(guide.rows[0]!.cells).toHaveLength(1);
    expect(guide.rows[0]!.cells[0]).toMatchObject({ startMs: guide.startMs, endMs: guide.endMs });
    expect(guide.rows[1]!.cells.map((cell) => cell.cell.status)).toEqual([
      "unavailable",
      "program",
      "unavailable",
    ]);
    expectTiled(guide);
  });

  it("keeps the key of empty time when a stretch is added before it or dropped", async () => {
    const timelines = { empty: [], a: [program("only", edge + HOUR, edge + 2 * HOUR)] };
    const first = await joined(timelines, 0, 1);
    const emptyKey = first.guide.rows[0]!.cells[0]!.key;
    const gapKeys = first.guide.rows[1]!.cells.map((cell) => cell.key);

    // A stretch is added before: the empty time now starts six hours earlier.
    const before = await joined(timelines, -1, -1);
    const grown = joinGuideWindows([...before.parts, ...first.parts], first.guide);
    expect(grown.rows[0]!.cells[0]!.startMs).toBe(T0 - GUIDE_STRETCH_MS);
    expect(grown.rows[0]!.cells[0]!.key).toBe(emptyKey);
    expect(grown.rows[1]!.cells.map((cell) => cell.key)).toEqual(gapKeys);

    // The first two are dropped: what is left of each gap is still the same cell.
    const shrunk = joinGuideWindows([first.parts[1]!], grown);
    expect(shrunk.rows[0]!.cells[0]!.startMs).toBe(edge);
    expect(shrunk.rows[0]!.cells[0]!.key).toBe(emptyKey);
    expect(shrunk.rows[1]!.cells.map((cell) => cell.key)).toEqual(gapKeys);
    expectTiled(shrunk);
  });

  it("takes its rows from the stretch the view is at, not from one read earlier", async () => {
    // The lineup lost channel b after the first stretch was read.
    const stale = await read({ a: [], b: [] }, T0, edge);
    const fresh = await read({ a: [], c: [] }, edge, edge + 6 * HOUR);
    const guide = joinGuideWindows([stale, fresh], undefined, fresh);

    expect(guide.rows.map((row) => row.channel.id)).toEqual(["a", "c"]);
    expect(guide.startMs).toBe(T0);
    expectTiled(guide);
  });

  it("shows a channel a later stretch does not have as unavailable there", async () => {
    const first = await read({ a: [program("p", T0, edge)], b: [] }, T0, edge);
    // The lineup lost channel b between the two reads.
    const second = await read({ a: [program("q", edge, edge + 6 * HOUR)] }, edge, edge + 6 * HOUR);
    const guide = joinGuideWindows([first, second]);

    expect(guide.rows.map((row) => row.channel.id)).toEqual(["a", "b"]);
    expect(guide.rows[1]!.cells).toHaveLength(1);
    expectTiled(guide);
  });

  it("keeps each stretch's summaries", async () => {
    const first = { ...(await read({ a: [] }, T0, edge)), summaries: { one: { title: "One" } } };
    const second = {
      ...(await read({ a: [] }, edge, edge + 6 * HOUR)),
      summaries: { two: { title: "Two" } },
    };
    const guide = joinGuideWindows([first, second] as unknown as GuideWindow[]);

    expect(Object.keys(guide.summaries)).toEqual(["one", "two"]);
  });
});
