import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import type { GuideCell, GuideRow, GuideWindow } from "@/lib/tv/guide";
import { GuideGrid } from "./GuideGrid";
import {
  channel,
  emptyGuide,
  sheetOfWindow,
  focusFirstChannel,
  guide,
  HOUR,
  iso,
  NOW,
  press,
  renderGrid,
  row,
  START,
  tabStops,
  giveElementsWidth,
  fromColumn,
} from "./GuideGrid.test-support";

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

giveElementsWidth();

describe("GuideGrid", () => {
  it("pans across stations and time without selecting or tuning on release", () => {
    const { grid, onSelect, onTune } = renderGrid();
    const cell = within(grid).getByRole("gridcell", { name: /^Movies 1, on now/ });
    const mouse = { pointerType: "mouse", pointerId: 3, button: 0, buttons: 1 };
    const start = grid.scrollLeft;
    focusFirstChannel();
    fireEvent.pointerDown(cell, { ...mouse, clientX: 500, clientY: 300 });
    act(() => cell.focus());
    fireEvent.pointerMove(cell, { ...mouse, clientX: 430, clientY: 255 });
    fireEvent.pointerUp(cell, { ...mouse, buttons: 0 });
    fireEvent.click(cell, { detail: 1 });

    expect(grid.scrollLeft).toBe(start + 70);
    expect(grid.scrollTop).toBe(45);
    expect(onSelect).not.toHaveBeenCalled();
    expect(onTune).not.toHaveBeenCalled();

    // A little movement on a new press still counts as a click.
    fireEvent.pointerDown(cell, { ...mouse, clientX: 430, clientY: 255 });
    fireEvent.pointerMove(cell, { ...mouse, clientX: 428, clientY: 256 });
    fireEvent.pointerUp(cell, { ...mouse, buttons: 0 });
    fireEvent.click(cell, { detail: 1 });
    expect(onSelect).toHaveBeenCalledOnce();
  });

  it("carries a faster flick farther for the same distance dragged", () => {
    vi.useFakeTimers();
    try {
      const { grid } = renderGrid();
      // jsdom timestamps pointer events independently of the animation clock.
      const mouse = { bubbles: true, pointerType: "mouse" };
      const pointer = (type: string, clientX: number, timeStamp: number) => {
        const buttons = type === "pointerup" ? 0 : 1;
        const event = new PointerEvent(type, { ...mouse, buttons, clientX });
        fireEvent(grid, Object.defineProperty(event, "timeStamp", { value: timeStamp }));
      };
      const flick = (ms: number) => {
        pointer("pointerdown", 500, 0);
        pointer("pointermove", 404, ms);
        pointer("pointerup", 404, ms);
        const released = grid.scrollLeft;
        act(() => vi.advanceTimersByTime(500));
        return grid.scrollLeft - released;
      };
      const brisk = flick(60);
      expect(brisk).toBeGreaterThan(0);
      const fast = flick(48);
      expect(fast).toBeGreaterThan(brisk);
      expect(flick(32)).toBeGreaterThan(fast);
    } finally {
      vi.useRealTimers();
    }
  });

  it("coasts in the final pull direction until the viewer grabs the guide again", () => {
    vi.useFakeTimers();
    try {
      const { grid } = renderGrid();
      const mouse = { pointerType: "mouse", pointerId: 3, button: 0, buttons: 1 };
      fireEvent.pointerDown(grid, { ...mouse, clientX: 500, clientY: 300 });
      act(() => vi.advanceTimersByTime(32));
      fireEvent.pointerMove(grid, { ...mouse, clientX: 380, clientY: 220 });
      act(() => vi.advanceTimersByTime(32));
      // Correct the direction just before letting go.
      fireEvent.pointerMove(grid, { ...mouse, clientX: 420, clientY: 240 });
      fireEvent.pointerUp(grid, { ...mouse, buttons: 0, clientX: 420, clientY: 240 });
      const { scrollLeft, scrollTop } = grid;
      act(() => vi.advanceTimersByTime(48));
      expect(grid.scrollLeft).toBeLessThan(scrollLeft);
      expect(grid.scrollTop).toBeLessThan(scrollTop);

      fireEvent.pointerDown(grid, { ...mouse, clientX: 420, clientY: 240 });
      const stopped = [grid.scrollLeft, grid.scrollTop];
      act(() => vi.advanceTimersByTime(500));
      expect([grid.scrollLeft, grid.scrollTop]).toEqual(stopped);
      fireEvent.pointerUp(grid, { ...mouse, buttons: 0 });
    } finally {
      vi.useRealTimers();
    }
  });

  it("draws the now-line where the given time falls in the window", () => {
    // 90 minutes in, at 5px a minute, after the 208px channel column.
    renderGrid({ guide: emptyGuide });

    expect(screen.getByTestId("guide-now-line").style.left).toBe(fromColumn(90 * 5));
    expect(screen.getByText("Now 7:30 PM")).toBeInTheDocument();
  });

  it("keeps the now-line under the programs, and marks now inside the one on air", () => {
    const { grid } = renderGrid();
    const line = screen.getByTestId("guide-now-line");
    const onNow = within(grid).getByRole("gridcell", { name: /^Movies 1, on now/ });

    // Drawn before the rows, so every cell and its title sits over it.
    expect(line.compareDocumentPosition(onNow) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    // Half an hour into the hour: the line along its foot is half as long as the cell.
    const elapsed = within(onNow).getByTestId("guide-cell-elapsed");
    expect(elapsed.style.width).toBe("50%");
    // No other cell marks it.
    expect(within(grid).getAllByTestId("guide-cell-elapsed")).toHaveLength(3);
  });

  it("drops the ruler labels the Now pill would cover, and keeps the rest", () => {
    renderGrid();

    const label = (time: string) =>
      screen.getAllByTestId("guide-tick").find((tick) => tick.textContent === time)!;
    // Now is 7:30 PM: the pill sits on that tick and says the time itself.
    expect(label("7:30 PM")).toHaveAttribute("data-under-now", "true");
    expect(label("7:30 PM").firstElementChild).toHaveClass("invisible");
    expect(label("7:00 PM")).not.toHaveAttribute("data-under-now");
    expect(label("8:00 PM")).not.toHaveAttribute("data-under-now");
  });

  it.each([
    { minute: 15, marker: 6, covered: "7:30 PM" },
    { minute: 28, marker: 238, covered: "7:00 PM" },
  ])(
    "keeps Now readable when its line is at $marker px in a 244 px lane",
    async ({ minute, marker, covered }) => {
      // A 100 px label plus padding at 125% text size.
      const width = vi.spyOn(Element.prototype, "clientWidth", "get").mockReturnValue(208 + 244);
      const label = vi.spyOn(HTMLElement.prototype, "offsetWidth", "get").mockReturnValue(100);
      try {
        const { grid } = renderGrid({ nowMs: START + HOUR + minute * 60_000 });
        const markerLeft = (60 + minute) * 5;
        grid.scrollLeft = markerLeft - marker;
        fireEvent.scroll(grid);
        await act(() => new Promise<void>((done) => requestAnimationFrame(() => done())));

        const pill = screen.getByTestId("guide-now-pill");
        const left = parseFloat(pill.style.left) - grid.scrollLeft;
        expect(left).toBeGreaterThanOrEqual(0);
        expect(left + parseFloat(pill.style.width)).toBeLessThanOrEqual(244);
        expect(screen.getByTestId("guide-now-line").style.left).toBe(fromColumn(markerLeft));
        const tick = screen
          .getAllByTestId("guide-tick")
          .find((item) => item.textContent === covered);
        expect(tick).toHaveAttribute("data-under-now", "true");
      } finally {
        width.mockRestore();
        label.mockRestore();
      }
    },
  );

  it("shows only the time when the translated Now label would overflow", () => {
    const width = vi.spyOn(Element.prototype, "clientWidth", "get").mockReturnValue(168 + 166);
    const label = vi.spyOn(HTMLElement.prototype, "offsetWidth", "get").mockReturnValue(166);
    try {
      renderGrid();
      const pill = within(screen.getByTestId("guide-now-pill"));
      expect(pill.getByText("Now 7:30 PM")).toBeInTheDocument();
      expect(pill.getByText("7:30 PM")).toHaveAttribute("aria-hidden", "true");
    } finally {
      width.mockRestore();
      label.mockRestore();
    }
  });

  it("lets the Now pill cover a new day's label, as it does a tick's", () => {
    // 20:00 to 02:00 in Berlin, with now two minutes past midnight.
    const midnight = START + 5 * HOUR;
    const window = { ...guide, startMs: START + HOUR, endMs: START + 7 * HOUR };
    const near = renderGrid({
      guide: window,
      timeZone: "Europe/Berlin",
      nowMs: midnight + 120_000,
    });
    const marker = screen.getByTestId("guide-day-start");
    expect(marker).toHaveAttribute("data-under-now", "true");
    expect(marker.firstElementChild).toHaveClass("invisible");
    // The day is still said to a screen reader.
    expect(marker).toHaveTextContent("Saturday, January 3 starts here");
    near.unmount();

    // Three hours earlier the pill is nowhere near it.
    renderGrid({ guide: window, timeZone: "Europe/Berlin", nowMs: midnight - 3 * HOUR });
    expect(screen.getByTestId("guide-day-start")).not.toHaveAttribute("data-under-now");
    expect(screen.getByTestId("guide-day-start").firstElementChild).not.toHaveClass("invisible");
  });

  it("keeps the pick, the focus and the scroll when the start of what is held moves under a program on air", () => {
    /** A film on air from before the window, as the server cuts it to a window's start. */
    const windowAt = (startMs: number): GuideWindow => {
      const startAt = iso(startMs);
      const endAt = iso(START + 4 * HOUR);
      return {
        ...emptyGuide,
        startMs,
        endMs: startMs + 6 * HOUR,
        rows: [
          {
            channel: channel("a", "Movies", "5"),
            cells: [
              {
                // What a block keys a program by: itself, not the cut.
                key: "a:program:film",
                startMs,
                endMs: START + 4 * HOUR,
                cell: {
                  start_at: startAt,
                  end_at: endAt,
                  status: "program",
                  program: {
                    id: "film",
                    channel_id: "a",
                    title: "Long Film",
                    start_at: iso(START - HOUR),
                    end_at: endAt,
                    categories: [],
                    is_live: false,
                    is_new: false,
                  },
                },
              },
            ],
          },
        ],
      };
    };
    const picked = { channelId: "a", cellKey: "a:program:film" };
    const draw = (startMs: number, nowMs: number, jumpTo?: number) => (
      <GuideGrid
        guide={sheetOfWindow(windowAt(startMs))}
        span={{ fromMs: START, toMs: START + 12 * HOUR }}
        nowMs={nowMs}
        timeZone="UTC"
        selection={picked}
        position={jumpTo === undefined ? undefined : { ms: jumpTo, seq: 1 }}
        onSelect={vi.fn()}
        onTune={vi.fn()}
        onToggleFavorite={vi.fn()}
      />
    );
    const view = render(draw(START, NOW));
    const grid = screen.getByRole("grid");
    const cell = within(grid).getByRole("gridcell", { name: /^Long Film/ });
    act(() => cell.focus());
    grid.scrollLeft = 600;

    // Half an hour on, the window starts half an hour later and the server
    // cuts the same film there.
    view.rerender(draw(START + HOUR / 2, NOW + HOUR / 2));

    const after = within(grid).getByRole("gridcell", { name: /^Long Film/ });
    expect(after).toBe(cell);
    expect(after).toHaveFocus();
    expect(after).toHaveAttribute("aria-selected", "true");
    expect(tabStops(grid)).toEqual([after]);
    // Nothing moved: the lanes are laid out over the schedule, not over what is held.
    expect(grid.scrollLeft).toBe(600);

    // A time the viewer jumped to is put at the lanes' left edge.
    view.rerender(draw(START + 3 * HOUR, NOW + HOUR / 2, START + 4 * HOUR));
    expect(grid.scrollLeft).toBe(4 * 300);
  });

  it("offers the whole label of a narrow program cell on hover, with or without an episode", () => {
    const { grid } = renderGrid();
    // An hour at 5px a minute is 300px: wide enough for its line.
    const wideCell = within(grid).getByRole("gridcell", { name: /^News 3/ });
    expect(within(wideCell).getByTestId("guide-cell-text")).not.toHaveAttribute("title");
    // Never on the cell itself, where it would be read aloud after the name it copies.
    for (const cell of within(grid).getAllByRole("gridcell")) {
      expect(cell).not.toHaveAttribute("title");
    }

    const short: GuideRow = {
      channel: channel("m", "Films"),
      cells: [
        {
          key: "m:program:long",
          startMs: START + 80 * 60_000,
          endMs: START + 110 * 60_000,
          cell: {
            start_at: iso(START + 80 * 60_000),
            end_at: iso(START + 110 * 60_000),
            status: "program",
            program: {
              id: "long",
              channel_id: "m",
              title: "A Film With A Very Long Title Indeed",
              start_at: iso(START + 80 * 60_000),
              end_at: iso(START + 110 * 60_000),
              categories: [],
              is_live: false,
              is_new: false,
            },
          },
        },
      ],
    };
    cleanup();
    const narrow = renderGrid({ guide: { ...emptyGuide, rows: [short] } });
    expect(
      within(within(narrow.grid).getByRole("gridcell")).getByTestId("guide-cell-text"),
    ).toHaveAttribute("title", "A Film With A Very Long Title Indeed, on now, 7:20 PM to 7:50 PM");
  });

  it("gives a program too short for any text its info mark, and a press there still picks it", () => {
    const start = START + 80 * 60_000;
    const end = start + 5 * 60_000;
    const row: GuideRow = {
      channel: channel("m", "Films"),
      cells: [
        {
          key: "m:program:short",
          startMs: start,
          endMs: end,
          cell: {
            start_at: iso(start),
            end_at: iso(end),
            status: "program",
            program: {
              id: "short",
              channel_id: "m",
              title: "A Trailer",
              start_at: iso(start),
              end_at: iso(end),
              categories: [],
              is_live: false,
              is_new: false,
            },
          },
        },
      ],
    };
    const onHover = vi.fn();
    const { grid, onSelect } = renderGrid({ guide: { ...emptyGuide, rows: [row] }, onHover });
    const mark = within(within(grid).getByRole("gridcell")).getByTestId("guide-cell-info");
    fireEvent.pointerMove(mark, { pointerType: "mouse" });
    expect(onHover).toHaveBeenCalledWith(
      expect.objectContaining({ cell: expect.objectContaining({ key: "m:program:short" }) }),
    );
    fireEvent.click(mark);
    expect(onSelect).toHaveBeenCalledTimes(1);
  });

  /** A run of short programs from `fromMs` to `toMs`, as a window starting at `windowStart` cuts it. */
  const blockCell = (
    fromMs: number,
    toMs: number,
    windowStart = fromMs,
    count = 12,
  ): GuideCell => ({
    key: `s:block:${iso(fromMs)}`,
    startMs: Math.max(fromMs, windowStart),
    endMs: toMs,
    cell: {
      start_at: iso(Math.max(fromMs, windowStart)),
      end_at: iso(toMs),
      status: "block",
      block: { start_at: iso(fromMs), end_at: iso(toMs), program_count: count },
    },
  });
  const shortsRow = (cells: GuideCell[]): GuideRow => ({
    channel: channel("s", "Short Cuts", "6"),
    cells,
  });

  it("draws a run of short programs as one cell with a count, its own times and no picture", () => {
    const rows = [
      shortsRow([
        blockCell(START + HOUR, START + 2 * HOUR, START + HOUR, 18),
        blockCell(START + 2 * HOUR, START + 2 * HOUR + 30 * 60_000, START, 1),
      ]),
    ];
    const { grid } = renderGrid({ guide: { ...emptyGuide, rows } });

    const onAir = within(grid).getByRole("gridcell", { name: /^18 short programs/ });
    expect(onAir).toHaveAccessibleName("18 short programs, on now, 7:00 PM to 8:00 PM");
    expect(onAir).toHaveAttribute("data-status", "block");
    expect(onAir).toHaveTextContent("18 short programs");
    expect(onAir).toHaveTextContent("7:00 PM – 8:00 PM · 1h");
    expect(onAir.querySelector("img")).toBeNull();
    // On air like a program: it marks how much has played.
    expect(within(onAir).getByTestId("guide-cell-elapsed").style.width).toBe("50%");
    // Half an hour at 5px a minute is too narrow for its line: the label is offered on hover.
    const later = within(grid).getByRole("gridcell", { name: /^1 short program,/ });
    expect(within(later).getByTestId("guide-cell-text")).toHaveAttribute(
      "title",
      "1 short program, 8:00 PM to 8:30 PM",
    );
  });

  it("moves through blocks with the arrow keys like any cell, and watches or opens them", () => {
    const rows = [
      row("a", "Movies"),
      shortsRow([
        blockCell(START, START + HOUR),
        blockCell(START + HOUR, START + 2 * HOUR),
        blockCell(START + 2 * HOUR, START + 6 * HOUR),
      ]),
    ];
    const { grid, onSelect, onDetails, onTune } = renderGrid({ guide: { ...emptyGuide, rows } });
    focusFirstChannel();
    press("ArrowRight");
    press("ArrowRight");
    press("ArrowDown");

    // Under now, on the shorts channel: the block that holds 7:30 PM.
    const focused = document.activeElement as HTMLElement;
    expect(focused).toHaveAccessibleName("12 short programs, on now, 7:00 PM to 8:00 PM");
    expect(tabStops(grid)).toEqual([focused]);
    expect(onSelect).toHaveBeenLastCalledWith(rows[1], rows[1]!.cells[1], "keyboard");
    press("ArrowRight");
    expect(document.activeElement).toHaveAccessibleName("12 short programs, 8:00 PM to 12:00 AM");
    press(" ");
    expect(onDetails).toHaveBeenCalledExactlyOnceWith(rows[1], rows[1]!.cells[2]);
    press("Enter");
    expect(onTune).toHaveBeenCalledExactlyOnceWith(rows[1]!.channel);
  });

  it("keeps a block's pick, focus and scroll when the start of what is held moves", () => {
    // A run from before the window, cut at each window's start.
    const from = START - 10 * 60_000;
    const windowAt = (startMs: number): GuideWindow => ({
      ...emptyGuide,
      startMs,
      endMs: startMs + 6 * HOUR,
      rows: [shortsRow([blockCell(from, START + 4 * HOUR, startMs)])],
    });
    const picked = { channelId: "s", cellKey: `s:block:${iso(from)}` };
    const draw = (startMs: number, nowMs: number) => (
      <GuideGrid
        guide={sheetOfWindow(windowAt(startMs))}
        span={{ fromMs: START, toMs: START + 12 * HOUR }}
        nowMs={nowMs}
        timeZone="UTC"
        selection={picked}
        onSelect={vi.fn()}
        onTune={vi.fn()}
        onToggleFavorite={vi.fn()}
      />
    );
    const view = render(draw(START, NOW));
    const grid = screen.getByRole("grid");
    const cell = within(grid).getByRole("gridcell", { name: /^12 short programs/ });
    act(() => cell.focus());
    grid.scrollLeft = 600;

    view.rerender(draw(START + HOUR / 2, NOW + HOUR / 2));

    const after = within(grid).getByRole("gridcell", { name: /^12 short programs/ });
    expect(after).toBe(cell);
    expect(after).toHaveFocus();
    expect(after).toHaveAttribute("aria-selected", "true");
    expect(tabStops(grid)).toEqual([after]);
    expect(grid.scrollLeft).toBe(600);
    // Its label is still the run's own times, not the cut's.
    expect(after).toHaveAccessibleName("12 short programs, on now, 5:50 PM to 10:00 PM");
  });

  it("draws a cell of a kind it does not know as time with nothing scheduled", () => {
    const strange = {
      key: "s:x",
      startMs: START,
      endMs: START + 6 * HOUR,
      cell: { start_at: iso(START), end_at: iso(START + 6 * HOUR), status: "intermission" },
    } as unknown as GuideCell;
    const { grid } = renderGrid({ guide: { ...emptyGuide, rows: [shortsRow([strange])] } });

    const cell = within(grid).getByRole("gridcell");
    expect(cell).toHaveAccessibleName("Nothing scheduled, 6:00 PM to 12:00 AM");
    expect(cell).toHaveAttribute("data-status", "unavailable");
    expect(cell).toHaveTextContent("Nothing scheduled");
  });

  it("gives a program that starts and ends inside one minute its seconds", () => {
    const startAt = iso(START + 90 * 60_000);
    const endAt = iso(START + 90 * 60_000 + 20_000);
    const clip: GuideRow = {
      channel: channel("s", "Shorts"),
      cells: [
        {
          key: `s:${startAt}`,
          startMs: Date.parse(startAt),
          endMs: Date.parse(endAt),
          cell: {
            start_at: startAt,
            end_at: endAt,
            status: "program",
            program: {
              id: "s-1",
              channel_id: "s",
              title: "Paper Lanterns",
              start_at: startAt,
              end_at: endAt,
              categories: [],
              is_live: false,
              is_new: false,
            },
          },
        },
      ],
    };
    const { grid } = renderGrid({ guide: { ...emptyGuide, rows: [clip] } });

    expect(within(grid).getByRole("gridcell")).toHaveAccessibleName(
      "Paper Lanterns, on now, 7:30:00 PM to 7:30:20 PM",
    );
  });

  it("draws shorter rows with one line of text when compact", () => {
    const roomy = renderGrid();
    const rowOf = (grid: HTMLElement) => within(grid).getAllByRole("row")[1]!;
    expect(rowOf(roomy.grid).style.height).toBe("76px");
    expect(within(roomy.grid).getByRole("gridcell", { name: /^Voyage.*on now/ })).toHaveTextContent(
      "S2:E2 · Part 2",
    );
    roomy.unmount();

    const compact = renderGrid({ compact: true });
    expect(compact.grid).toHaveAttribute("data-compact", "true");
    expect(rowOf(compact.grid).style.height).toBe("44px");
    // The keyboard and the labels are the same grid.
    expect(
      within(compact.grid).getByRole("gridcell", { name: /^Voyage.*on now/ }),
    ).toHaveAccessibleName("Voyage · S2:E2 · Part 2, on now, 7:00 PM to 8:00 PM");
  });

  it("draws no now-line for a window that does not hold the current time", () => {
    renderGrid({ guide: emptyGuide, nowMs: START - HOUR });

    expect(screen.queryByTestId("guide-now-line")).toBeNull();
  });

  it("names the day its hours are on", () => {
    const { grid } = renderGrid();

    expect(grid).toHaveAccessibleName("Program guide for Friday, January 2");
    // Read aloud: the time on screen (the grid opened at 7:00 PM, 1072px of lanes wide).
    expect(screen.getByText("Programs on Friday, January 2 from 7:00 PM to 11:00 PM")).toBeTruthy();
    // This window ends at midnight; no new day starts inside it.
    expect(screen.queryByTestId("guide-day-start")).toBeNull();
  });

  it("marks midnight inside the window, in the zone the times are shown in", () => {
    // 18:00 UTC is 03:00 the next day in Tokyo and 13:00 in New York.
    const tokyo = renderGrid({ timeZone: "Asia/Tokyo" });
    expect(tokyo.grid).toHaveAccessibleName("Program guide for Saturday, January 3");
    expect(screen.queryByTestId("guide-day-start")).toBeNull();
    tokyo.unmount();

    // 20:00 to 02:00 in Berlin: Saturday starts four hours in.
    const berlin = renderGrid({
      guide: { ...guide, startMs: START + HOUR, endMs: START + 7 * HOUR },
      timeZone: "Europe/Berlin",
    });
    expect(berlin.grid).toHaveAccessibleName("Program guide for Friday, January 2");
    const marker = screen.getByTestId("guide-day-start");
    expect(marker).toHaveTextContent("Saturday, January 3 starts here");
    expect(marker.style.left).toBe(`${4 * 60 * 5}px`);
  });

  it("tells consecutive episodes of a series apart", () => {
    const { grid } = renderGrid();

    const cells = within(grid).getAllByRole("gridcell", { name: /^Voyage/ });
    expect(cells[0]).toHaveTextContent("S2:E1 · Part 1");
    expect(cells[1]).toHaveTextContent("S2:E2 · Part 2");
    expect(cells[1]).toHaveAccessibleName("Voyage · S2:E2 · Part 2, on now, 7:00 PM to 8:00 PM");
  });

  it("leaves the tile out of a compact row at phone width, so the name has the room", () => {
    // A screen narrower than every breakpoint the grid asks about.
    vi.stubGlobal(
      "matchMedia",
      (query: string) =>
        ({
          matches: false,
          media: query,
          addEventListener: () => {},
          removeEventListener: () => {},
        }) as unknown as MediaQueryList,
    );
    try {
      const roomy = renderGrid();
      const firstHeader = (grid: HTMLElement) => within(grid).getAllByRole("rowheader")[0]!;
      expect(firstHeader(roomy.grid).querySelector(".tv-channel-tile")).not.toBeNull();
      roomy.unmount();

      const compact = renderGrid({ compact: true });
      expect(firstHeader(compact.grid).querySelector(".tv-channel-tile")).toBeNull();
      expect(within(firstHeader(compact.grid)).getByText("Movies")).toBeInTheDocument();
    } finally {
      vi.unstubAllGlobals();
    }
  });
});
