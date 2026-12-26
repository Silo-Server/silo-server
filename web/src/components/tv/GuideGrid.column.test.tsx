// @vitest-environment jsdom
import { Profiler } from "react";
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import {
  clampGuideColumn,
  GUIDE_COLUMN,
  GUIDE_COLUMN_VAR,
  GUIDE_MIN_LANES,
  resetGuideColumnForTests,
  setGuideColumnWidth,
} from "@/lib/tv/guideColumn";
import { storage } from "@/utils/storage";

import { GuideGrid } from "./GuideGrid";
import {
  channel,
  emptyGuide,
  sheetOfWindow,
  guide,
  NOW,
  renderGrid,
  row,
  tabStops,
} from "./GuideGrid.test-support";
import { guideLaneScale } from "./guideScale";

// Every row is rendered: jsdom gives the scroller no height to window against.
vi.mock("@tanstack/react-virtual", () => ({
  defaultRangeExtractor: (range: { startIndex: number; endIndex: number }) =>
    Array.from({ length: range.endIndex - range.startIndex + 1 }, (_, i) => range.startIndex + i),
  useVirtualizer: ({ count }: { count: number }) => ({
    getVirtualItems: () =>
      Array.from({ length: count }, (_, index) => ({ index, key: index, start: index * 68 })),
    getTotalSize: () => count * 68,
    scrollToIndex: () => {},
  }),
}));

let restoreWidth: (() => void) | null = null;
beforeEach(() => {
  localStorage.clear();
  resetGuideColumnForTests();
});
afterEach(() => {
  cleanup();
  restoreWidth?.();
  restoreWidth = null;
  vi.unstubAllGlobals();
  document.documentElement.removeAttribute("dir");
});

/** The grid's frame holds the width every part is laid out from. */
const width = (grid: HTMLElement) => grid.parentElement!.style.getPropertyValue(GUIDE_COLUMN_VAR);
const handle = () => screen.getByRole("separator", { name: "Resize the channel column" });
const KEY = storage.KEYS.TV_GUIDE_CHANNEL_WIDTH;
const own = { column: null } as const;
/** A screen `px` wide, as a laid-out page would report it. */
const screenWidth = (px: number) => {
  const before = Object.getOwnPropertyDescriptor(Element.prototype, "clientWidth")!;
  Object.defineProperty(Element.prototype, "clientWidth", { configurable: true, get: () => px });
  restoreWidth = () => Object.defineProperty(Element.prototype, "clientWidth", before);
};
const phone = () =>
  vi.stubGlobal("matchMedia", (query: string) => ({
    matches: false,
    media: query,
    addEventListener: () => {},
    removeEventListener: () => {},
  }));

describe("the channel column's width", () => {
  it("is wider than it was, and every part of the grid is laid out from the one value", () => {
    const { grid } = renderGrid(own);
    expect(GUIDE_COLUMN.default).toBeGreaterThan(208);
    expect(guideLaneScale(true, false).channelWidth).toBe(GUIDE_COLUMN.default);
    expect(width(grid)).toBe(`${GUIDE_COLUMN.default}px`);
    expect(within(grid).getAllByRole("rowheader")[0]!.style.width).toBe(`var(${GUIDE_COLUMN_VAR})`);
    expect(screen.getByTestId("guide-now-line").style.left).toBe(
      `calc(var(${GUIDE_COLUMN_VAR}) + ${90 * 5}px)`,
    );
    expect(handle()).toHaveAttribute("aria-orientation", "vertical");
    expect(handle()).toHaveAttribute("aria-valuenow", String(GUIDE_COLUMN.default));
    expect(handle()).toHaveAttribute("aria-valuemin", String(GUIDE_COLUMN.min));
    expect(handle()).toHaveAttribute("aria-valuemax", String(GUIDE_COLUMN.max));
    expect(handle().title).toMatch(/arrow keys/i);
    expect(handle().title).toMatch(/Enter/);
  });

  it("leaves the grid one tab stop: the handle stands beside it, and is the next", () => {
    const { grid } = renderGrid(own);
    expect(grid.contains(handle())).toBe(false);
    expect(tabStops(grid)).toHaveLength(1);
    expect(tabStops(grid)[0]).toHaveAttribute("data-guide-id");
    expect([...grid.parentElement!.querySelectorAll('[tabindex="0"]')]).toEqual([
      tabStops(grid)[0],
      handle(),
    ]);
  });

  it("is resized with the arrow keys, inside its limits, and remembered", () => {
    const { grid, onSelect } = renderGrid(own);
    fireEvent.keyDown(handle(), { key: "ArrowRight" });
    expect(width(grid)).toBe(`${GUIDE_COLUMN.default + GUIDE_COLUMN.step}px`);
    expect(handle()).toHaveAttribute(
      "aria-valuenow",
      String(GUIDE_COLUMN.default + GUIDE_COLUMN.step),
    );
    fireEvent.keyDown(handle(), { key: "ArrowLeft" });
    fireEvent.keyDown(handle(), { key: "ArrowLeft" });
    expect(width(grid)).toBe(`${GUIDE_COLUMN.default - GUIDE_COLUMN.step}px`);
    expect(storage.get(KEY)).toBe(String(GUIDE_COLUMN.default - GUIDE_COLUMN.step));
    fireEvent.keyDown(handle(), { key: "Home" });
    fireEvent.keyDown(handle(), { key: "ArrowLeft" });
    expect(width(grid)).toBe(`${GUIDE_COLUMN.min}px`);
    fireEvent.keyDown(handle(), { key: "End" });
    fireEvent.keyDown(handle(), { key: "ArrowRight" });
    expect(width(grid)).toBe(`${GUIDE_COLUMN.max}px`);
    fireEvent.keyDown(handle(), { key: "ArrowRight", ctrlKey: true });
    expect(onSelect).not.toHaveBeenCalled();

    cleanup();
    resetGuideColumnForTests();
    expect(width(renderGrid(own).grid)).toBe(`${GUIDE_COLUMN.max}px`);
  });

  it("goes back to its usual width on Enter and on a double click", () => {
    const { grid } = renderGrid(own);
    fireEvent.keyDown(handle(), { key: "End" });
    fireEvent.keyDown(handle(), { key: "Enter" });
    expect(width(grid)).toBe(`${GUIDE_COLUMN.default}px`);
    expect(storage.get(KEY)).toBeNull();
    fireEvent.keyDown(handle(), { key: "Home" });
    fireEvent.doubleClick(handle());
    expect(width(grid)).toBe(`${GUIDE_COLUMN.default}px`);
  });

  it("follows a drag without drawing any row again, and keeps the width where the drag ends", () => {
    let commits = 0;
    render(
      <Profiler id="grid" onRender={() => (commits += 1)}>
        <GuideGrid
          guide={sheetOfWindow(guide)}
          nowMs={NOW}
          timeZone="UTC"
          selection={null}
          onSelect={() => {}}
          onTune={() => {}}
          onToggleFavorite={() => {}}
        />
      </Profiler>,
    );
    const grid = screen.getByRole("grid");
    commits = 0;
    fireEvent.pointerDown(handle(), { button: 0, clientX: 300, pointerId: 1 });
    for (const x of [310, 340, 380]) fireEvent.pointerMove(handle(), { clientX: x, pointerId: 1 });
    expect(width(grid)).toBe(`${GUIDE_COLUMN.default + 80}px`);
    expect(handle()).toHaveAttribute("aria-valuenow", String(GUIDE_COLUMN.default + 80));
    expect(commits).toBe(0);
    fireEvent.pointerMove(handle(), { clientX: 5000, pointerId: 1 });
    expect(width(grid)).toBe(`${GUIDE_COLUMN.max}px`);
    fireEvent.pointerMove(handle(), { clientX: -5000, pointerId: 1 });
    expect(width(grid)).toBe(`${GUIDE_COLUMN.min}px`);
    fireEvent.pointerMove(handle(), { clientX: 340, pointerId: 1 });
    expect(storage.get(KEY)).toBeNull();
    fireEvent.pointerUp(handle(), { clientX: 340, pointerId: 1 });
    expect(width(grid)).toBe(`${GUIDE_COLUMN.default + 40}px`);
    expect(storage.get(KEY)).toBe(String(GUIDE_COLUMN.default + 40));
    expect(commits).toBeGreaterThan(0);
  });

  it.each(["pointerCancel", "lostPointerCapture"] as const)(
    "puts the column back, keeps nothing and can be dragged again after %s",
    (ending) => {
      const { grid } = renderGrid(own);
      fireEvent.pointerDown(handle(), { button: 0, clientX: 300, pointerId: 4 });
      fireEvent.pointerMove(handle(), { clientX: 400, pointerId: 4 });
      expect(width(grid)).toBe(`${GUIDE_COLUMN.default + 100}px`);
      fireEvent[ending](handle(), { pointerId: 4 });
      expect(width(grid)).toBe(`${GUIDE_COLUMN.default}px`);
      expect(handle()).toHaveAttribute("aria-valuenow", String(GUIDE_COLUMN.default));
      expect(storage.get(KEY)).toBeNull();
      fireEvent.pointerDown(handle(), { button: 0, clientX: 300, pointerId: 5 });
      fireEvent.pointerMove(handle(), { clientX: 320, pointerId: 5 });
      fireEvent.pointerUp(handle(), { clientX: 320, pointerId: 5 });
      expect(width(grid)).toBe(`${GUIDE_COLUMN.default + 20}px`);
    },
  );

  it("takes no key while a pointer holds it: the width shown is the one that is kept", () => {
    const { grid } = renderGrid(own);
    fireEvent.pointerDown(handle(), { button: 0, clientX: 300, pointerId: 7 });
    fireEvent.keyDown(handle(), { key: "End" });
    expect(width(grid)).toBe(`${GUIDE_COLUMN.default}px`);
    expect(storage.get(KEY)).toBeNull();
    fireEvent.keyDown(handle(), { key: "ArrowLeft" });
    expect(width(grid)).toBe(`${GUIDE_COLUMN.default}px`);
    fireEvent.pointerUp(handle(), { clientX: 300, pointerId: 7 });
    expect(width(grid)).toBe(`${GUIDE_COLUMN.default}px`);
    expect(storage.get(KEY)).toBeNull();
    // Let go, the keys are its own again.
    fireEvent.keyDown(handle(), { key: "End" });
    expect(width(grid)).toBe(`${GUIDE_COLUMN.max}px`);
    expect(storage.get(KEY)).toBe(String(GUIDE_COLUMN.max));
  });

  it("puts the column back when the handle goes away in the middle of a drag", () => {
    const { grid, unmount } = renderGrid(own);
    const frame = grid.parentElement!;
    fireEvent.pointerDown(handle(), { button: 0, clientX: 300, pointerId: 6 });
    fireEvent.pointerMove(handle(), { clientX: 400, pointerId: 6 });
    unmount();
    expect(frame.style.getPropertyValue(GUIDE_COLUMN_VAR)).toBe(`${GUIDE_COLUMN.default}px`);
  });

  it("works when nothing can be remembered, and ignores a remembered width that is no width", () => {
    const set = vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
      throw new Error("denied");
    });
    const { grid } = renderGrid(own);
    fireEvent.keyDown(handle(), { key: "ArrowRight" });
    expect(width(grid)).toBe(`${GUIDE_COLUMN.default + GUIDE_COLUMN.step}px`);
    set.mockRestore();
    cleanup();
    for (const [stored, shown] of [
      ["wide", GUIDE_COLUMN.default],
      ["200px", GUIDE_COLUMN.default],
      ["NaN", GUIDE_COLUMN.default],
      ["-300", GUIDE_COLUMN.default],
      [" 300 ", 300],
      ["9999", GUIDE_COLUMN.max],
      ["3", GUIDE_COLUMN.min],
    ] as const) {
      localStorage.setItem(KEY, stored);
      resetGuideColumnForTests();
      expect([stored, width(renderGrid(own).grid)]).toEqual([stored, `${shown}px`]);
      cleanup();
    }
    expect(clampGuideColumn(Number.NaN)).toBe(GUIDE_COLUMN.default);
    setGuideColumnWidth(Number.NaN);
    expect(storage.get(KEY)).toBe(String(GUIDE_COLUMN.default));
  });

  it("never takes the lanes' room on a narrower screen, keeps the handle in reach, and keeps the choice", () => {
    localStorage.setItem(KEY, "480");
    screenWidth(640);
    const { grid } = renderGrid(own);
    // 640 px of grid less the room the lanes keep.
    const most = 640 - GUIDE_MIN_LANES;
    expect(width(grid)).toBe(`${most}px`);
    expect(handle()).toHaveAttribute("aria-valuemax", String(most));
    expect(handle()).toHaveAttribute("aria-valuenow", String(most));
    fireEvent.pointerDown(handle(), { button: 0, clientX: 300, pointerId: 1 });
    fireEvent.pointerMove(handle(), { clientX: 900, pointerId: 1 });
    expect(width(grid)).toBe(`${most}px`);
    fireEvent.pointerUp(handle(), { clientX: 900, pointerId: 1 });
    fireEvent.keyDown(handle(), { key: "End" });
    fireEvent.keyDown(handle(), { key: "ArrowRight" });
    expect(width(grid)).toBe(`${most}px`);
    cleanup();
    // The choice made on the wide screen was not written over by the look at a narrow one.
    localStorage.setItem(KEY, "480");
    resetGuideColumnForTests();
    screenWidth(360);
    expect(width(renderGrid(own).grid)).toBe(`${GUIDE_COLUMN.min}px`);
    expect(storage.get(KEY)).toBe("480");
    cleanup();
    restoreWidth?.();
    screenWidth(1600);
    resetGuideColumnForTests();
    expect(width(renderGrid(own).grid)).toBe("480px");
  });

  it("has no handle at phone width, and the phone's own column whatever was chosen on a desktop", () => {
    localStorage.setItem(KEY, "400");
    phone();
    const { grid } = renderGrid(own);
    expect(screen.queryByRole("separator")).toBeNull();
    expect(width(grid)).toBe("104px");
    const name = within(within(grid).getAllByRole("rowheader")[0]!).getByText("Movies");
    expect(name).toHaveClass("line-clamp-2", "text-xs");
    cleanup();
    expect(width(renderGrid({ ...own, compact: true }).grid)).toBe("136px");
    expect(storage.get(KEY)).toBe("400");
  });

  it("goes the same way in a right-to-left language: the column is on the left, right is wider", () => {
    document.documentElement.setAttribute("dir", "rtl");
    const { grid } = renderGrid(own);
    expect(grid.parentElement).toHaveAttribute("dir", "ltr");
    expect(handle().style.left).toBe(`calc(var(${GUIDE_COLUMN_VAR}) - 7px)`);
    fireEvent.keyDown(handle(), { key: "ArrowRight" });
    expect(width(grid)).toBe(`${GUIDE_COLUMN.default + GUIDE_COLUMN.step}px`);
    fireEvent.keyDown(handle(), { key: "ArrowLeft" });
    fireEvent.pointerDown(handle(), { button: 0, clientX: 300, pointerId: 1 });
    fireEvent.pointerMove(handle(), { clientX: 350, pointerId: 1 });
    fireEvent.pointerUp(handle(), { clientX: 350, pointerId: 1 });
    expect(width(grid)).toBe(`${GUIDE_COLUMN.default + 50}px`);
  });
});

describe("a channel's row header", () => {
  const LONG = "(ZZTV 815) | Another long name";
  const withNames = {
    ...emptyGuide,
    rows: [
      {
        ...row("a", "Movies"),
        channel: channel("a", "(ZZTV 815) | A long name that will not fit", "12"),
      },
      { ...row("b", "Voyage"), channel: channel("b", LONG) },
    ],
  };
  const second = () => {
    const header = screen.getAllByRole("rowheader")[1]!;
    return {
      header,
      name: within(header).getByText(LONG),
      button: within(header).getByRole("button", { name: /^Watch / }),
    };
  };
  const cut = (name: HTMLElement, is = true) => {
    Object.defineProperty(name, "scrollHeight", { configurable: true, value: is ? 60 : 40 });
    Object.defineProperty(name, "clientHeight", { configurable: true, value: 40 });
  };

  it("is named by the channel's number and whole name, or by the name alone", () => {
    renderGrid({ guide: withNames, ...own });
    const headers = screen.getAllByRole("rowheader");
    expect(headers[0]).toHaveAccessibleName("12 (ZZTV 815) | A long name that will not fit");
    expect(headers[1]).toHaveAccessibleName(LONG);
  });

  it("shows the number beside the name when there is one, and nothing in its place when there is none", () => {
    renderGrid({ guide: withNames, ...own });
    const [first, other] = screen.getAllByRole("rowheader");
    expect(within(first!).getByTestId("channel-number")).toHaveTextContent("12");
    expect(within(other!).queryByTestId("channel-number")).toBeNull();
    // One channel has a number: the other keeps its place, so both names start together.
    expect(screen.getByRole("grid")).toHaveAttribute("data-numbered");
    expect(other!.querySelector("[data-channel-number-place]")).not.toBeNull();
    expect(first!.querySelector("[data-channel-number-place]")).toBeNull();
    cleanup();
    // No channel has a number: the grid says so, and no place is kept for one.
    renderGrid({
      guide: {
        ...emptyGuide,
        rows: [withNames.rows[1]!, { ...row("c", "News"), channel: channel("c", "Harbour") }],
      },
      ...own,
    });
    expect(screen.getByRole("grid")).not.toHaveAttribute("data-numbered");
    expect(screen.queryByTestId("channel-number")).toBeNull();
  });

  /** Whether `first` comes before `second` in the row, as it is read. */
  const before = (first: Element | null, second: Element | null) =>
    first !== null &&
    second !== null &&
    Boolean(first.compareDocumentPosition(second) & Node.DOCUMENT_POSITION_FOLLOWING);
  const parts = (header: HTMLElement) => ({
    number:
      within(header).queryByTestId("channel-number") ??
      header.querySelector("[data-channel-number-place]"),
    logo: header.querySelector(".tv-channel-tile"),
    name: header.querySelector("[dir=auto]"),
  });

  it("puts the number first, then the logo, then the name", () => {
    renderGrid({ guide: withNames, ...own });
    for (const header of screen.getAllByRole("rowheader")) {
      const { number, logo, name } = parts(header);
      // A channel with no number keeps the number's place, at the same far edge.
      expect(before(number, logo)).toBe(true);
      expect(before(logo, name)).toBe(true);
    }
    // The numbers stand in one column, set to its right edge.
    expect(screen.getByTestId("channel-number")).toHaveClass("text-end", "shrink-0");
    cleanup();

    // Compact rows keep the order.
    renderGrid({ guide: withNames, compact: true, ...own });
    const compact = parts(screen.getAllByRole("rowheader")[0]!);
    expect(before(compact.number, compact.logo)).toBe(true);
    expect(before(compact.logo, compact.name)).toBe(true);
  });

  it("keeps the number first at phone width, where the logo goes above the name or away", () => {
    phone();
    renderGrid({ guide: withNames, ...own });
    const roomy = parts(screen.getAllByRole("rowheader")[0]!);
    expect(before(roomy.number, roomy.logo)).toBe(true);
    expect(before(roomy.logo, roomy.name)).toBe(true);
    cleanup();
    // A compact row at that width has no room for the logo: the number, then the name.
    renderGrid({ guide: withNames, compact: true, ...own });
    const compact = parts(screen.getAllByRole("rowheader")[0]!);
    expect(compact.logo).toBeNull();
    expect(before(compact.number, compact.name)).toBe(true);
  });

  it("lets the name run to two lines in a roomy row and keeps it to one in a compact row", () => {
    renderGrid({ guide: withNames, ...own });
    expect(second().name).toHaveClass("line-clamp-2");
    cleanup();
    renderGrid({ guide: withNames, compact: true, ...own });
    expect(second().name).toHaveClass("truncate");
    expect(second().name).not.toHaveClass("line-clamp-2");
  });

  it("has a tooltip with the whole name only when the name is cut", () => {
    renderGrid({ guide: withNames, ...own });
    const { name, button } = second();
    expect(name).not.toHaveAttribute("title");
    fireEvent.mouseEnter(button);
    expect(name).not.toHaveAttribute("title");
    cut(name);
    fireEvent.mouseEnter(button);
    expect(name).toHaveAttribute("title", LONG);
    // The column was made wider meanwhile: the name fits.
    cut(name, false);
    fireEvent.mouseEnter(button);
    expect(name).not.toHaveAttribute("title");
  });

  it("shows the whole name beside the row while a name that is cut has keyboard focus", () => {
    renderGrid({ guide: withNames, ...own });
    const { header, name, button } = second();
    const bubble = () => within(header).queryByTestId("guide-channel-full-name");
    // Not cut: nothing more to show.
    act(() => button.focus());
    expect(bubble()).toBeNull();
    act(() => button.blur());
    cut(name);
    act(() => button.focus());
    expect(bubble()).toHaveTextContent(LONG);
    // Under the header in the second row; pinned to the row's top in the first, which the header would cover.
    expect(bubble()).toHaveClass("top-1/2");
    expect(bubble()!.className).toMatch(/max-w-\[min\(20rem,calc\(100vw-/);
    // Escape puts it away and does nothing else; the next one is the page's.
    expect(fireEvent.keyDown(button, { key: "Escape" })).toBe(false);
    expect(bubble()).toBeNull();
    expect(fireEvent.keyDown(button, { key: "Escape" })).toBe(true);
    act(() => button.blur());
    act(() => button.focus());
    expect(bubble()).not.toBeNull();
    // A press on the handle takes focus: the bubble goes with it.
    act(() => handle().focus());
    expect(bubble()).toBeNull();

    const first = screen.getAllByRole("rowheader")[0]!;
    const firstName = within(first).getByText("(ZZTV 815) | A long name that will not fit");
    cut(firstName);
    act(() =>
      within(first)
        .getByRole("button", { name: /^Watch / })
        .focus(),
    );
    expect(within(first).getByTestId("guide-channel-full-name")).toHaveClass("top-1");
  });
});

describe("the grid's rows", () => {
  it("are roomy by default and short when compact, of fixed heights", async () => {
    const { GUIDE_ROW_HEIGHT, GUIDE_COMPACT_ROW_HEIGHT } = await import("./GuideGrid");
    expect(GUIDE_ROW_HEIGHT).toBe(76);
    expect(GUIDE_COMPACT_ROW_HEIGHT).toBe(44);
    renderGrid(own);
    const roomy = screen.getAllByRole("row")[1]!;
    expect(roomy.style.height).toBe("76px");
    // A cell stands 8 px in from its row's edges and 2 px from its neighbours.
    const cell = within(roomy).getAllByRole("gridcell")[0]!;
    expect([cell.style.top, cell.style.bottom]).toEqual(["8px", "8px"]);
    cleanup();
    renderGrid({ ...own, compact: true });
    expect(screen.getAllByRole("row")[1]!.style.height).toBe("44px");
  });

  it("show a programme's picture only in the cell that is selected", () => {
    const pictured = {
      ...guide,
      summaries: Object.fromEntries(
        guide.rows.flatMap((each) =>
          each.cells.map((cell) => [
            cell.cell.program!.id,
            {
              title: cell.cell.program!.title,
              type: "movie",
              genres: [],
              backdrop_url: `/art/${cell.cell.program!.id}.jpg`,
            },
          ]),
        ),
      ),
      rows: guide.rows.map((each) => ({
        ...each,
        cells: each.cells.map((cell) => ({
          ...cell,
          cell: {
            ...cell.cell,
            program: { ...cell.cell.program!, media_item_id: cell.cell.program!.id },
          },
        })),
      })),
    } as unknown as typeof guide;
    const first = pictured.rows[0]!.cells[1]!;
    renderGrid({ guide: pictured, ...own });
    expect(screen.getByRole("grid").querySelectorAll('[role="gridcell"] img')).toHaveLength(0);
    cleanup();
    renderGrid({ guide: pictured, ...own }, { channelId: "a", cellKey: first.key });
    const pictures = screen.getByRole("grid").querySelectorAll('[role="gridcell"] img');
    expect(pictures).toHaveLength(1);
    expect(pictures[0]!.closest('[role="gridcell"]')).toHaveAttribute("aria-selected", "true");
  });
});

describe("a program cell's kind", () => {
  it("is on the cell for a guide tinted by type, and absent where nothing says it", () => {
    const match = row("a", "Match");
    const sports = {
      ...match,
      cells: match.cells.map((cell) => ({
        ...cell,
        cell: { ...cell.cell, program: { ...cell.cell.program!, kind: "sports" as const } },
      })),
    };
    const plain = row("b", "Voyage");
    renderGrid({
      guide: {
        ...emptyGuide,
        rows: [
          { ...sports, channel: { ...sports.channel, mode: "live" } },
          { ...plain, channel: { ...plain.channel, mode: "live" } },
        ],
      },
      ...own,
    });
    const [first, second] = screen.getAllByRole("row").slice(1);
    for (const cell of within(first!).getAllByRole("gridcell"))
      expect(cell).toHaveAttribute("data-kind", "sports");
    for (const cell of within(second!).getAllByRole("gridcell"))
      expect(cell).not.toHaveAttribute("data-kind");
  });
});
