import { act, fireEvent, render, screen, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import type { GuideWindow } from "@/lib/tv/guide";
import { GuideGrid, type GuideSelection } from "./GuideGrid";
import {
  sheetOfWindow,
  focusFirstChannel,
  guide,
  HOUR,
  NOW,
  press,
  renderGrid,
  START,
  tabStops,
  giveElementsWidth,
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

describe("GuideGrid by keyboard", () => {
  it("is one tab stop, starting at the first channel", () => {
    const { grid } = renderGrid();

    expect(tabStops(grid)).toEqual([screen.getByRole("button", { name: "Watch 5 Movies" })]);
  });

  it("makes the selected program the tab stop when nothing in the grid has focus", () => {
    const selected = guide.rows[1]!.cells[3]!;
    const { grid } = renderGrid({}, { channelId: "b", cellKey: selected.key });

    expect(tabStops(grid)).toEqual([
      within(grid).getByRole("gridcell", { name: /S2:E4/, selected: true }),
    ]);
  });

  it("moves through channel, star and programs with the arrow keys, keeping one tab stop", () => {
    const { grid, onSelect } = renderGrid();
    const focused = () => document.activeElement as HTMLElement;
    const expectOneTabStop = () => expect(tabStops(grid)).toEqual([focused()]);

    focusFirstChannel();
    press("ArrowRight");
    expect(focused()).toHaveAccessibleName("Add 5 Movies to favorites");
    expectOneTabStop();

    // Into the lane at what is on now, not at the window's start.
    press("ArrowRight");
    expect(focused()).toHaveAccessibleName("Movies 1, on now, 7:00 PM to 8:00 PM");
    expect(onSelect).toHaveBeenLastCalledWith(guide.rows[0], guide.rows[0]!.cells[1], "keyboard");
    expectOneTabStop();

    press("ArrowRight");
    expect(focused()).toHaveAccessibleName("Movies 2, 8:00 PM to 9:00 PM");
    press("ArrowLeft");
    expect(focused()).toHaveAccessibleName("Movies 1, on now, 7:00 PM to 8:00 PM");

    // Down keeps the time, and Up comes back to the same program.
    press("ArrowDown");
    expect(focused()).toHaveAccessibleName("Voyage · S2:E2 · Part 2, on now, 7:00 PM to 8:00 PM");
    press("ArrowDown");
    expect(focused()).toHaveAccessibleName("News 1, on now, 7:00 PM to 8:00 PM");
    expectOneTabStop();
    press("ArrowUp");
    press("ArrowUp");
    expect(focused()).toHaveAccessibleName("Movies 1, on now, 7:00 PM to 8:00 PM");

    // End is the last cell on screen: the lanes show 7:00 PM to 10:34 PM.
    press("End");
    expect(focused()).toHaveAccessibleName("Movies 4, 10:00 PM to 11:00 PM");
    // Home is the row's first cell: its channel.
    press("Home");
    expect(focused()).toHaveAccessibleName("Watch 5 Movies");
    press("ArrowRight");
    press("ArrowRight");
    press("ArrowLeft");
    expect(focused()).toHaveAccessibleName("Movies 0, 6:00 PM to 7:00 PM");

    // Where the schedule starts, left of the first program are the star, then the channel.
    press("ArrowLeft");
    expect(focused()).toHaveAccessibleName("Add 5 Movies to favorites");
    press("ArrowDown");
    expect(focused()).toHaveAccessibleName("Add Voyage to favorites");
    press("ArrowLeft");
    expect(focused()).toHaveAccessibleName("Watch Voyage");
    expectOneTabStop();
  });

  it("keeps a tab stop when the focused program leaves the window", () => {
    const { grid, rerender, onSelect, onTune, onToggleFavorite } = renderGrid();
    focusFirstChannel();
    press("ArrowRight");
    press("ArrowRight");
    expect(document.activeElement).toHaveAccessibleName("Movies 1, on now, 7:00 PM to 8:00 PM");

    // The window moves on: the same channels, without the first two hours.
    const later: GuideWindow = {
      ...guide,
      startMs: START + 2 * HOUR,
      endMs: START + 8 * HOUR,
      rows: guide.rows.map((entry) => ({ ...entry, cells: entry.cells.slice(2) })),
    };
    rerender(
      <GuideGrid
        guide={sheetOfWindow(later)}
        nowMs={NOW}
        timeZone="UTC"
        selection={null}
        onSelect={onSelect}
        onTune={onTune}
        onToggleFavorite={onToggleFavorite}
      />,
    );

    // Tab can still enter the grid.
    expect(tabStops(grid)).toEqual([screen.getByRole("button", { name: "Watch 5 Movies" })]);
  });

  it("moves focus to the selected cell when the focused one is gone, and leaves focus that went elsewhere alone", () => {
    const view = render(<button type="button">Elsewhere</button>);
    const handlers = { onSelect: vi.fn(), onTune: vi.fn(), onToggleFavorite: vi.fn() };
    const draw = (next: GuideWindow, selection: GuideSelection) => (
      <>
        <button type="button">Elsewhere</button>
        <GuideGrid
          guide={sheetOfWindow(next)}
          nowMs={NOW}
          timeZone="UTC"
          selection={selection}
          {...handlers}
        />
      </>
    );
    const first = guide.rows[0]!.cells[1]!;
    view.rerender(draw(guide, { channelId: "a", cellKey: first.key }));
    const grid = screen.getByRole("grid");
    act(() =>
      within(grid)
        .getByRole("gridcell", { name: /^Movies 1/ })
        .focus(),
    );

    // The schedule changed under it: the same hour is another program now.
    const replaced = (title: string): GuideWindow => ({
      ...guide,
      rows: guide.rows.map((entry, index) =>
        index === 0
          ? {
              ...entry,
              cells: entry.cells.map((cell, hour) =>
                hour === 1
                  ? {
                      ...cell,
                      key: `a:program:${title}`,
                      cell: { ...cell.cell, program: { ...cell.cell.program!, id: title, title } },
                    }
                  : cell,
              ),
            }
          : entry,
      ),
    });
    view.rerender(draw(replaced("Swapped"), { channelId: "a", cellKey: "a:program:Swapped" }));

    const swapped = within(grid).getByRole("gridcell", { name: /^Swapped/ });
    expect(swapped).toHaveFocus();
    expect(tabStops(grid)).toEqual([swapped]);

    // The viewer has moved on to something outside the grid: focus stays there.
    const elsewhere = screen.getByRole("button", { name: "Elsewhere" });
    act(() => elsewhere.focus());
    view.rerender(draw(replaced("Again"), { channelId: "a", cellKey: "a:program:Again" }));
    expect(elsewhere).toHaveFocus();
    expect(tabStops(grid)).toEqual([within(grid).getByRole("gridcell", { name: /^Again/ })]);
  });

  it("pages by visible rows and keeps the selection and Watch on the focused station", () => {
    const { grid, onSelect, onTune } = renderGrid();
    // Space for two rows and part of a third below the ruler.
    Object.defineProperty(grid, "clientHeight", { value: 200 });
    focusFirstChannel();
    press("PageDown");
    expect(document.activeElement).toHaveAccessibleName("Watch News");
    expect(onSelect).toHaveBeenLastCalledWith(guide.rows[2], guide.rows[2]!.cells[1], "keyboard");
    press("Enter");
    expect(onTune).toHaveBeenLastCalledWith(guide.rows[2]!.channel);

    press("ArrowRight");
    press("ArrowRight");
    press("ArrowRight");
    press("PageUp");
    expect(document.activeElement).toHaveAccessibleName("Movies 2, 8:00 PM to 9:00 PM");
    expect(onSelect).toHaveBeenLastCalledWith(guide.rows[0], guide.rows[0]!.cells[2], "keyboard");
  });

  it("leaves a key alone when there is nowhere to go, so the page can scroll", () => {
    renderGrid();
    focusFirstChannel();

    // fireEvent returns false when the handler prevented the default.
    expect(fireEvent.keyDown(document.activeElement!, { key: "ArrowUp" })).toBe(true);
    expect(fireEvent.keyDown(document.activeElement!, { key: "ArrowDown" })).toBe(false);
  });

  it("watches with Enter, shows details with Space and toggles the star with either", () => {
    const { onTune, onSelect, onDetails, onToggleFavorite } = renderGrid();
    const [movies, voyage] = guide.rows;

    focusFirstChannel();
    press("ArrowRight");
    press("Enter");
    press(" ");
    expect(onToggleFavorite).toHaveBeenCalledTimes(2);
    expect(onToggleFavorite).toHaveBeenLastCalledWith(movies!.channel);

    press("ArrowRight");
    press("ArrowDown");
    onSelect.mockClear();
    press(" ");
    expect(onSelect).toHaveBeenCalledExactlyOnceWith(voyage, voyage!.cells[1], "pointer");
    expect(onDetails).toHaveBeenCalledExactlyOnceWith(voyage, voyage!.cells[1]);
    press("Enter");
    expect(onTune).toHaveBeenCalledExactlyOnceWith(voyage!.channel);
  });
});
