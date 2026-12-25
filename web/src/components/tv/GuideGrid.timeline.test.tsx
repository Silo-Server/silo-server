import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { setDateTimeFormatPreferences } from "@/lib/datetime";
import type { GuideWindow } from "@/lib/tv/guide";
import {
  focusFirstChannel,
  focusLastHeldCell,
  guide,
  HOUR,
  longer,
  press,
  renderGrid,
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

const described = vi.hoisted(() => ({ cells: 0 }));
vi.mock("./guideCell", async (importOriginal) => {
  const actual = await importOriginal<typeof import("./guideCell")>();
  return {
    ...actual,
    describeGuideCell: (...args: Parameters<typeof actual.describeGuideCell>) => {
      described.cells += 1;
      return actual.describeGuideCell(...args);
    },
  };
});

giveElementsWidth();
afterEach(() => setDateTimeFormatPreferences({ dateFormat: "auto", timeFormat: "auto" }));

describe("the grid over a schedule longer than what it holds", () => {
  /** A schedule from six hours before what the guide holds to twelve after its start. */
  const SCHEDULE = { fromMs: START - 6 * HOUR, toMs: START + 12 * HOUR };

  it("lays the lanes out over the whole schedule, and says what they show", () => {
    const { grid, onView } = renderGrid({ span: SCHEDULE });

    // Eighteen hours at 5px a minute, the channel column, and the tail past the end.
    expect((grid.firstElementChild as HTMLElement).style.width).toBe(fromColumn(5400 + 176));
    // It opened with now half an hour in from the lanes' left edge: 19:00, seven hours in.
    expect(grid.scrollLeft).toBe(7 * 300);
    // 1280px less the channel column is 1072px of lanes: 214.4 minutes.
    expect(onView).toHaveBeenLastCalledWith(START + HOUR, START + HOUR + (1072 / 5) * 60_000);
    // The now-line is placed in the schedule, not in what is held.
    expect(screen.getByTestId("guide-now-line").style.left).toBe(fromColumn(7.5 * 300));
  });

  it("shows its cells' times in the clock format as it changes", () => {
    const { grid } = renderGrid({ span: SCHEDULE });
    const cell = within(grid).getByRole("gridcell", { name: /^Movies 2/ });
    expect(cell).toHaveAccessibleName("Movies 2, 8:00 PM to 9:00 PM");
    act(() => setDateTimeFormatPreferences({ dateFormat: "auto", timeFormat: "24h" }));
    expect(cell).toHaveAccessibleName("Movies 2, 20:00 to 21:00");
  });

  it("draws only the cell cut by the channel column again for a step sideways", async () => {
    const { grid } = renderGrid({ span: SCHEDULE });
    const drawn = within(grid).getAllByRole("gridcell").length;
    described.cells = 0;
    grid.scrollLeft += 1;
    fireEvent.scroll(grid);
    await act(() => new Promise<void>((done) => requestAnimationFrame(() => done())));
    // One in each of the three rows, of the many there are.
    expect(described.cells).toBe(3);
    expect(drawn).toBeGreaterThan(9);
  });

  it("moves nothing on screen when held time is added after or before, or dropped", () => {
    const withKeys: GuideWindow = {
      ...guide,
      rows: guide.rows.map((entry) => ({
        ...entry,
        cells: entry.cells.map((cell) => ({
          ...cell,
          key: `${entry.channel.id}:program:${cell.cell.program!.id}`,
        })),
      })),
    };
    const { grid, rerender, draw } = renderGrid(
      { guide: withKeys, span: SCHEDULE },
      { channelId: "b", cellKey: "b:program:b-2" },
    );
    const cell = within(grid).getByRole("gridcell", { name: /^Voyage · S2:E3/ });
    act(() => cell.focus());
    grid.scrollLeft = 2220;
    const left = cell.style.left;
    const width = (grid.firstElementChild as HTMLElement).style.width;
    const still = () => {
      const after = within(grid).getByRole("gridcell", { name: /^Voyage · S2:E3/ });
      expect(after).toBe(cell);
      expect(after).toHaveFocus();
      expect(after).toHaveAttribute("aria-selected", "true");
      expect(tabStops(grid)).toEqual([after]);
      // Not the scroll, not the cell's place, not the lanes' width.
      expect(grid.scrollLeft).toBe(2220);
      expect(after.style.left).toBe(left);
      expect((grid.firstElementChild as HTMLElement).style.width).toBe(width);
    };

    // Six more hours after.
    const after: GuideWindow = {
      ...longer(6, "after"),
      rows: longer(6, "after").rows.map((entry, index) => ({
        ...entry,
        cells: [...withKeys.rows[index]!.cells, ...entry.cells.slice(6)],
      })),
    };
    rerender(draw({ guide: after }));
    still();

    // Six more hours before.
    const before: GuideWindow = {
      ...after,
      startMs: START - 6 * HOUR,
      rows: after.rows.map((entry, index) => ({
        ...entry,
        cells: [...longer(6, "before").rows[index]!.cells.slice(0, 6), ...entry.cells],
      })),
    };
    rerender(draw({ guide: before }));
    still();

    // The first six hours are dropped again.
    rerender(draw({ guide: after }));
    still();
  });

  it("draws time on screen that is not held as loading, and no label for hours far away", async () => {
    const { grid, rerender, draw } = renderGrid({ span: SCHEDULE });
    // Open at 19:00; the guide holds 18:00 to midnight, and the screen runs to 22:34.
    expect(screen.queryByTestId("guide-loading")).toBeNull();

    // Scrolled to 23:00: the hour and a half past midnight on screen is not held.
    grid.scrollLeft = 11 * 300;
    fireEvent.scroll(grid);
    const loading = await screen.findByTestId("guide-loading");
    expect(loading).toHaveTextContent("Loading more…");
    // From midnight, twelve hours into the schedule.
    expect(loading.style.left).toBe(fromColumn(12 * 300));

    // It arrives: the loading goes, the rows are drawn.
    rerender(draw({ guide: longer(6, "after") }));
    expect(screen.queryByTestId("guide-loading")).toBeNull();
    expect(within(grid).getByRole("gridcell", { name: /^Movies 6/ })).toBeInTheDocument();
    // Labels only near the screen: none for the schedule's first hours.
    const ticks = screen.getAllByTestId("guide-tick").map((tick) => tick.textContent);
    expect(ticks).toContain("11:00 PM");
    expect(ticks).not.toContain("1:00 PM");
  });

  it("steps right off the last held cell into the time that is read next", () => {
    const { grid, rerender, draw, onSelect } = renderGrid({ span: SCHEDULE });
    focusLastHeldCell();
    expect(document.activeElement).toHaveAccessibleName("Movies 5, 11:00 PM to 12:00 AM");
    onSelect.mockClear();

    // The schedule goes on: the key is taken, and the step waits for the read.
    expect(fireEvent.keyDown(document.activeElement!, { key: "ArrowRight" })).toBe(false);
    expect(document.activeElement).toHaveAccessibleName("Movies 5, 11:00 PM to 12:00 AM");
    expect(onSelect).not.toHaveBeenCalled();
    // The end of what is held is brought near the screen's right edge, which asks for more.
    expect(grid.scrollLeft).toBe(12 * 300 - 1072 + 120);

    const next = longer(6, "after");
    rerender(draw({ guide: next }));

    expect(document.activeElement).toHaveAccessibleName("Movies 6, 12:00 AM to 1:00 AM");
    expect(onSelect).toHaveBeenLastCalledWith(next.rows[0], next.rows[0]!.cells[6], "keyboard");
    expect(tabStops(grid)).toEqual([document.activeElement]);
    // And on from there, as inside one stretch.
    press("ArrowRight");
    expect(document.activeElement).toHaveAccessibleName("Movies 7, 1:00 AM to 2:00 AM");
  });

  it("steps left off the first held cell into earlier time, and to the star where the schedule starts", () => {
    const span = { fromMs: START - 2 * HOUR, toMs: START + 6 * HOUR };
    const { grid, rerender, draw } = renderGrid({ span });
    focusFirstChannel();
    press("ArrowRight");
    press("ArrowRight");
    press("ArrowLeft");
    expect(document.activeElement).toHaveAccessibleName("Movies 0, 6:00 PM to 7:00 PM");

    expect(fireEvent.keyDown(document.activeElement!, { key: "ArrowLeft" })).toBe(false);
    expect(document.activeElement).toHaveAccessibleName("Movies 0, 6:00 PM to 7:00 PM");
    expect(grid.scrollLeft).toBe(2 * 300 - 120);
    rerender(draw({ guide: longer(2, "before") }));
    expect(document.activeElement).toHaveAccessibleName("Movies -1, 5:00 PM to 6:00 PM");

    press("ArrowLeft");
    expect(document.activeElement).toHaveAccessibleName("Movies -2, 4:00 PM to 5:00 PM");
    // Nothing is kept before this: the star is next.
    press("ArrowLeft");
    expect(document.activeElement).toHaveAccessibleName("Add 5 Movies to favorites");
  });

  it("does not take a step it was waiting for once the viewer moved elsewhere", () => {
    const { rerender, draw } = renderGrid({ span: SCHEDULE });
    focusLastHeldCell();
    press("ArrowRight");
    press("ArrowDown");
    expect(document.activeElement).toHaveAccessibleName(
      "Voyage · S2:E6 · Part 6, 11:00 PM to 12:00 AM",
    );

    rerender(draw({ guide: longer(6, "after") }));

    expect(document.activeElement).toHaveAccessibleName(
      "Voyage · S2:E6 · Part 6, 11:00 PM to 12:00 AM",
    );
  });

  it("keeps moving between stations when the end marker fills a narrow phone", async () => {
    const width = vi.spyOn(Element.prototype, "clientWidth", "get").mockReturnValue(264);
    vi.stubGlobal("matchMedia", (media: string) => ({
      media,
      matches: false,
      addEventListener() {},
      removeEventListener() {},
    }));
    try {
      const { grid, onSelect, onView } = renderGrid();
      focusFirstChannel();
      // The 176px end marker is wider than the 160px visible schedule.
      grid.scrollLeft = 6 * 60 * 4 + 16;
      fireEvent.scroll(grid);
      await waitFor(() => expect(onView.mock.lastCall?.[0]).toBeGreaterThan(guide.endMs));
      press("ArrowDown");
      expect(document.activeElement).toHaveAccessibleName("Watch Voyage");
      expect(onSelect).toHaveBeenLastCalledWith(guide.rows[1], guide.rows[1]!.cells[5], "keyboard");
    } finally {
      width.mockRestore();
      vi.unstubAllGlobals();
    }
  });

  it("marks where the schedule starts and ends", () => {
    renderGrid();

    expect(screen.getByTestId("guide-schedule-start")).toHaveTextContent("Start of the schedule");
    expect(screen.getByTestId("guide-schedule-tail")).toHaveTextContent("End of the schedule");
    // The start's label stands in for the first half hour's.
    expect(screen.getAllByTestId("guide-tick")).toHaveLength(11);
    // At the end there is nowhere to step: the key is left alone.
    focusLastHeldCell();
    expect(fireEvent.keyDown(document.activeElement!, { key: "ArrowRight" })).toBe(true);
  });
});
