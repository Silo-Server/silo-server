import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { GuideCell, GuideRow } from "@/lib/tv/guide";
import type { GuideSheet, SheetBlock } from "@/lib/tv/guideSheet";
import { setGuideColumnWidth } from "@/lib/tv/guideColumn";
import { GuideGrid, type GuideFailedPart } from "./GuideGrid";
import { channel, giveElementsWidth, HOUR, iso, NOW, START } from "./GuideGrid.test-support";

/**
 * jsdom lays nothing out, so the rows on screen are the test's to say. The rows
 * drawn are those and a block either side, as a virtualizer's overscan would.
 */
const view = vi.hoisted(() => ({
  range: { startIndex: 0, endIndex: 19 },
  scrolledTo: [] as number[],
}));
vi.mock("@tanstack/react-virtual", () => ({
  defaultRangeExtractor: (range: { startIndex: number; endIndex: number }) =>
    Array.from({ length: range.endIndex - range.startIndex + 1 }, (_, i) => range.startIndex + i),
  useVirtualizer: ({
    count,
    rangeExtractor,
  }: {
    count: number;
    rangeExtractor?: (range: { startIndex: number; endIndex: number }) => number[];
  }) => ({
    getVirtualItems: () => {
      const from = Math.max(0, view.range.startIndex - 50);
      const to = Math.min(count - 1, view.range.endIndex + 50);
      if (to < from) return [];
      // The grid's own extractor, which keeps the tab stop's row drawn.
      const indexes = rangeExtractor?.({ startIndex: from, endIndex: to }) ?? [];
      return indexes.map((index) => ({ index, key: index, start: index * 68 }));
    },
    getTotalSize: () => count * 68,
    scrollToIndex: (index: number) => void view.scrolledTo.push(index),
    measure: () => {},
    range: view.range,
  }),
}));

const ROWS = 50;
/** Row `at` of the list: one program an hour over the six hours from `fromMs`. */
function rowAt(at: number, fromMs: number): GuideRow {
  const cells: GuideCell[] = Array.from({ length: 6 }, (_, hour) => {
    const startMs = fromMs + hour * HOUR;
    return {
      key: `ch-${at}:${iso(startMs)}`,
      startMs,
      endMs: startMs + HOUR,
      cell: {
        start_at: iso(startMs),
        end_at: iso(startMs + HOUR),
        status: "program",
        program: {
          id: `p-${at}-${startMs}`,
          channel_id: `ch-${at}`,
          title: `Show ${at} at ${new Date(startMs).getUTCHours()}`,
          start_at: iso(startMs),
          end_at: iso(startMs + HOUR),
          categories: [],
          is_live: false,
          is_new: false,
        },
      },
    };
  });
  return { channel: channel(`ch-${at}`, `Channel ${at}`, String(at + 1)), cells };
}
function block(offset: number, fromMs: number): SheetBlock {
  return {
    offset,
    rows: Array.from({ length: ROWS }, (_, i) => rowAt(offset + i, fromMs)),
    startMs: fromMs,
    endMs: fromMs + 6 * HOUR,
    lineupRevision: "rev",
    clockOffsetMs: 0,
    summaries: {},
  };
}
function sheet(blocks: SheetBlock[], total = 400): GuideSheet {
  return {
    total,
    blocks,
    lineupRevision: "rev",
    summaries: {},
    startMs: blocks[0]?.startMs ?? START,
    endMs: blocks[0]?.endMs ?? START + 6 * HOUR,
  };
}
const EARLIER = START - 6 * HOUR;
const span = { fromMs: EARLIER, toMs: START + 12 * HOUR };

function draw(
  guide: GuideSheet,
  onSelect = vi.fn(),
  failed: GuideFailedPart[] = [],
  list?: { key: string; row: number },
  more: Partial<Parameters<typeof GuideGrid>[0]> = {},
) {
  return (
    <GuideGrid
      {...more}
      guide={guide}
      failed={failed}
      list={list}
      nowMs={NOW}
      timeZone="UTC"
      selection={null}
      onSelect={onSelect}
      onTune={vi.fn()}
      onToggleFavorite={vi.fn()}
      span={span}
    />
  );
}
/**
 * The cell of row `at` at `hour`, by the label that names it. Every row is
 * drawn here, so a search of accessible names over all cells is too slow.
 */
function cell(at: number, hour: number): HTMLElement {
  const found = document.querySelector<HTMLElement>(
    `[role="gridcell"][aria-label^="Show ${at} at ${hour},"]`,
  );
  if (!found) throw new Error(`no cell for row ${at} at ${hour}`);
  return found;
}

giveElementsWidth();
beforeEach(() => {
  setGuideColumnWidth(208);
  view.range = { startIndex: 0, endIndex: 19 };
  view.scrolledTo = [];
});
afterEach(() => vi.restoreAllMocks());

describe("the grid over rows read in blocks", () => {
  it("does not step down into a row whose block holds other time, and takes the step once it holds it", () => {
    // Block 0 is read at the time on screen; block 1 still holds the stretch before it.
    const first = sheet([block(0, START), block(ROWS, EARLIER)]);
    const grid = render(draw(first));
    const from = cell(49, 19);
    fireEvent.click(from);
    act(() => from.focus());
    const left = screen.getByRole("grid").scrollLeft;

    fireEvent.keyDown(from, { key: "ArrowDown" });

    // Nothing of the earlier stretch is taken for the time the viewer is at.
    expect(from).toHaveFocus();
    expect(screen.getByRole("grid").scrollLeft).toBe(left);
    expect(view.scrolledTo).toContain(ROWS);

    // Block 1 is read at that time: the step is taken, at the same hour.
    grid.rerender(draw(sheet([block(0, START), block(ROWS, START)])));
    expect(cell(50, 19)).toHaveFocus();
  });

  it("brings the time a step down waits for on screen when the view was scrolled away from it", () => {
    const grid = render(draw(sheet([block(0, START)])));
    const from = cell(49, 19);
    fireEvent.click(from);
    act(() => from.focus());
    // The viewer scrolls the lanes far to the right; the focused cell stays focused.
    const scroller = screen.getByRole("grid");
    const away = scroller.scrollWidth > 0 ? scroller.scrollWidth : 40_000;
    act(() => {
      scroller.scrollLeft = away;
      fireEvent.scroll(scroller);
    });

    // Row 50 is not read: it is read at the time on screen, so that time is the step's.
    fireEvent.keyDown(from, { key: "ArrowDown" });
    expect(scroller.scrollLeft).toBeLessThan(away);
    expect(cell(49, 19)).toHaveFocus();

    grid.rerender(draw(sheet([block(0, START), block(ROWS, START)])));
    expect(cell(50, 19)).toHaveFocus();
  });

  it("moves focus to a row on screen when the focused one's block is no longer drawn", () => {
    const grid = render(draw(sheet([block(0, START)])));
    const from = cell(3, 19);
    fireEvent.click(from);
    act(() => from.focus());

    // Scrolled far down: the first block is no longer drawn, the one on screen is.
    view.range = { startIndex: 300, endIndex: 319 };
    grid.rerender(draw(sheet([block(300, START)])));

    const focused = document.activeElement as HTMLElement;
    expect(focused).not.toBe(document.body);
    expect(focused.closest('[role="row"]')?.getAttribute("aria-rowindex")).toBe(String(300 + 2));
  });

  it("brings focus back into the grid when the rows on screen arrive after none was drawn", () => {
    const grid = render(draw(sheet([block(0, START)])));
    const from = cell(3, 19);
    fireEvent.click(from);
    act(() => from.focus());

    view.range = { startIndex: 300, endIndex: 319 };
    grid.rerender(draw(sheet([])));
    grid.rerender(draw(sheet([block(300, START)])));

    const focused = document.activeElement as HTMLElement;
    expect(focused.closest('[role="row"]')?.getAttribute("aria-rowindex")).toBe(String(300 + 2));
  });

  it("does not take a step it was waiting for once the viewer clicked elsewhere", () => {
    const onSelect = vi.fn();
    const grid = render(draw(sheet([block(0, START)]), onSelect));
    const from = cell(49, 19);
    fireEvent.click(from);
    act(() => from.focus());
    fireEvent.keyDown(from, { key: "ArrowDown" });

    // Row 50 is not read yet; the viewer clicks another program meanwhile.
    const other = cell(10, 20);
    fireEvent.click(other);
    act(() => other.focus());
    onSelect.mockClear();
    grid.rerender(draw(sheet([block(0, START), block(ROWS, START)]), onSelect));

    expect(other).toHaveFocus();
    expect(onSelect).not.toHaveBeenCalled();
  });

  it("does not take a step it was waiting for in the list it was pressed in once another list is shown", () => {
    const onSelect = vi.fn();
    const all = { key: "all", row: 0 };
    const grid = render(draw(sheet([block(0, START)]), onSelect, [], all));
    const from = cell(49, 19);
    fireEvent.click(from);
    act(() => from.focus());
    fireEvent.keyDown(from, { key: "ArrowDown" });
    onSelect.mockClear();

    // Row 50 is not read yet; the viewer turns to a collection, whose row 50 is.
    const collection = { key: "collection", row: 0 };
    grid.rerender(draw(sheet([block(0, START), block(ROWS, START)]), onSelect, [], collection));

    expect(onSelect).not.toHaveBeenCalled();
    expect(cell(50, 19)).not.toHaveFocus();
  });

  it("draws loading only over the rows drawn, not every row between a far tab stop and the screen", () => {
    const grid = render(draw(sheet([block(0, START)])));
    const from = cell(3, 19);
    fireEvent.click(from);
    act(() => from.focus());
    act(() => from.blur());

    // Scrolled far down: row 3 stays drawn as the tab stop; rows 250 to 369 are drawn, unread.
    view.range = { startIndex: 300, endIndex: 319 };
    grid.rerender(draw(sheet([block(0, START)])));

    // One band per unread block drawn (5, 6 and 7), none for the blocks in between.
    expect(screen.getAllByTestId("guide-loading")).toHaveLength(3);
  });

  it("scrolls to a moved channel's row only once the list holds it, and asks for no rows meanwhile", () => {
    const onRows = vi.fn();
    view.range = { startIndex: 80, endIndex: 99 };
    const old = sheet([block(50, START)], 100);
    const grid = render(draw(old, vi.fn(), [], undefined, { onRows }));
    onRows.mockClear();

    // The lineup grew: the viewer's channel is row 180 now, but the rows drawn are the old 100.
    grid.rerender(
      draw(old, vi.fn(), [], undefined, { onRows, scrollToRow: { index: 180, seq: 1 } }),
    );
    view.range = { startIndex: 81, endIndex: 100 };
    grid.rerender(
      draw(old, vi.fn(), [], undefined, { onRows, scrollToRow: { index: 180, seq: 1 } }),
    );
    expect(view.scrolledTo).not.toContain(180);
    expect(onRows).not.toHaveBeenCalled();

    // The new lineup's rows arrive: the grid goes to the row, and reports where it is.
    const grown = sheet([block(150, START)], 200);
    grid.rerender(
      draw(grown, vi.fn(), [], undefined, { onRows, scrollToRow: { index: 180, seq: 1 } }),
    );
    expect(view.scrolledTo).toContain(180);
    view.range = { startIndex: 180, endIndex: 199 };
    grid.rerender(
      draw(grown, vi.fn(), [], undefined, { onRows, scrollToRow: { index: 180, seq: 1 } }),
    );
    expect(onRows).toHaveBeenLastCalledWith(180, 199);
  });

  it("says a part failed only over its own block's rows, once each, when the rows around it are not read", () => {
    const error = vi.spyOn(console, "error").mockImplementation(() => {});
    const time = { fromMs: START, toMs: START + 6 * HOUR };
    // Rows 0 to 99 not read; block 1's read failed.
    render(draw(sheet([], 100), vi.fn(), [{ fromRow: ROWS, toRow: 2 * ROWS, span: time }]));
    const failed = screen.getAllByTestId("guide-failed");
    const loading = screen.getAllByTestId("guide-loading");
    expect(failed).toHaveLength(1);
    // The failure is drawn from block 1's first row down, below the rows still loading.
    const top = (element: HTMLElement) => parseFloat(element.style.top);
    expect(top(failed[0]!)).toBeGreaterThan(Math.min(...loading.map(top)));

    // Both blocks failed: one alert each, and no two of one key.
    cleanup();
    render(
      draw(sheet([], 100), vi.fn(), [
        { fromRow: 0, toRow: ROWS, span: time },
        { fromRow: ROWS, toRow: 2 * ROWS, span: time },
      ]),
    );
    expect(screen.getAllByTestId("guide-failed")).toHaveLength(2);
    expect(error.mock.calls.some((call) => String(call[0]).includes("same key"))).toBe(false);
  });

  it("opens another list at its own row, not where the last one was scrolled", () => {
    const grid = render(draw(sheet([block(0, START)]), vi.fn(), [], { key: "all", row: 0 }));
    const scroller = screen.getByRole("grid");
    scroller.scrollTop = 100 * 76;

    // A collection of the same length, its first block read already.
    grid.rerender(draw(sheet([block(0, START)]), vi.fn(), [], { key: "collection", row: 0 }));
    expect(scroller.scrollTop).toBe(0);

    // Back to the whole list after a search: where the viewer was.
    view.scrolledTo = [];
    grid.rerender(draw(sheet([block(0, START)]), vi.fn(), [], { key: "all", row: 120 }));
    expect(view.scrolledTo).toContain(120);
  });

  it("advances across multiple unloaded rows on repeated ArrowDown presses instead of stalling at the first boundary", () => {
    const grid = render(draw(sheet([block(0, START)])));
    const from = cell(49, 19);
    fireEvent.click(from);
    act(() => from.focus());

    // Three presses into unread block 1 while it is still loading: target advances to row 52.
    fireEvent.keyDown(from, { key: "ArrowDown" });
    fireEvent.keyDown(from, { key: "ArrowDown" });
    fireEvent.keyDown(from, { key: "ArrowDown" });
    expect(view.scrolledTo).toEqual([50, 51, 52]);

    // Once block 1 arrives, focus lands on row 52, not stuck on row 50.
    grid.rerender(draw(sheet([block(0, START), block(ROWS, START)])));
    expect(cell(52, 19)).toHaveFocus();
  });

  it("recycles placeholder rows with updated row indexes and reports scrollbar drag start/end", () => {
    const onScrollDrag = vi.fn();
    view.range = { startIndex: 100, endIndex: 109 };
    const grid = render(draw(sheet([block(0, START)]), vi.fn(), [], undefined, { onScrollDrag }));
    const firstPlaceholder = document.querySelector<HTMLElement>("[data-guide-loading]");
    expect(firstPlaceholder).not.toBeNull();

    // Jumping to another unloaded region reuses placeholder DOM nodes while updating aria-rowindex.
    view.range = { startIndex: 250, endIndex: 259 };
    grid.rerender(draw(sheet([block(0, START)]), vi.fn(), [], undefined, { onScrollDrag }));
    const rowIndexes = [...document.querySelectorAll<HTMLElement>("[data-guide-loading]")].map(
      (el) => Number(el.getAttribute("aria-rowindex")),
    );
    expect(rowIndexes).toContain(250 + 2);
    expect(rowIndexes).toContain(259 + 2);

    // Native scrollbar drag (pointerdown in the vertical scrollbar gutter) signals drag start/end.
    const scroller = screen.getByRole("grid");
    vi.spyOn(scroller, "offsetWidth", "get").mockReturnValue(800);
    vi.spyOn(scroller, "clientWidth", "get").mockReturnValue(784);
    vi.spyOn(scroller, "getBoundingClientRect").mockReturnValue({
      left: 10,
      top: 0,
      right: 810,
      bottom: 600,
      width: 800,
      height: 600,
      x: 10,
      y: 0,
      toJSON: () => {},
    });

    fireEvent.pointerDown(scroller, { button: 0, clientX: 800, clientY: 100 });
    expect(onScrollDrag).toHaveBeenLastCalledWith(true);

    fireEvent.pointerUp(window);
    expect(onScrollDrag).toHaveBeenLastCalledWith(false);
  });
});
