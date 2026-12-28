import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { GuideGrid, GUIDE_ROW_HEIGHT } from "./GuideGrid";
import { emptyGuide, giveElementsWidth, NOW, row, sheetOfWindow } from "./GuideGrid.test-support";
import { RULER_HEIGHT } from "./GuideRuler";

giveElementsWidth(844);
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

it.each([
  { offset: 0, total: 60, height: 136 },
  { offset: 8_000, total: 16_000, height: 136 },
  { offset: 0, total: 60, height: 800 },
])(
  "keeps the tuned station in view in a dock starting at $height px with $total channels",
  ({ offset, total, height }) => {
    // Use the real virtualizer with a phone's measured dock heights.
    const clientHeight = vi.spyOn(Element.prototype, "clientHeight", "get").mockReturnValue(height);
    vi.spyOn(Element.prototype, "scrollHeight", "get").mockReturnValue(
      RULER_HEIGHT + total * GUIDE_ROW_HEIGHT,
    );
    const previous = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "scrollTo");
    HTMLElement.prototype.scrollTo = function (
      this: HTMLElement,
      options: ScrollToOptions | number,
    ) {
      if (typeof options === "object" && options.top !== undefined) this.scrollTop = options.top;
    } as typeof HTMLElement.prototype.scrollTo;
    try {
      const rows = Array.from({ length: 50 }, (_, index) =>
        row(String(offset + index + 1), "Station"),
      );
      const sheet = sheetOfWindow({ ...emptyGuide, rows });
      const stationId = offset + 9;
      const draw = (short: boolean) => (
        <GuideGrid
          short={short}
          guide={{ ...sheet, total, blocks: [{ ...sheet.blocks[0]!, offset }] }}
          nowMs={NOW}
          timeZone="UTC"
          initialChannelId={String(stationId)}
          selection={
            height === 800
              ? { channelId: String(stationId), cellKey: rows[8]!.cells[1]!.key }
              : null
          }
          onSelect={vi.fn()}
          onTune={vi.fn()}
          onToggleFavorite={vi.fn()}
        />
      );
      const { rerender } = render(draw(false));
      const grid = screen.getByRole("grid");
      fireEvent.scroll(grid);
      if (height === 800) {
        // A selected station at the bottom of a tall screen must survive rotation.
        clientHeight.mockReturnValue(190);
        rerender(draw(true));
        fireEvent.scroll(grid);
      }
      const station = grid.querySelector<HTMLElement>(`[aria-rowindex="${stationId + 1}"]`)!;
      const top = parseFloat(station.style.top) - grid.scrollTop;
      expect(top).toBeGreaterThanOrEqual(RULER_HEIGHT);
      expect(top + parseFloat(station.style.height)).toBeLessThanOrEqual(grid.clientHeight);
    } finally {
      if (previous) Object.defineProperty(HTMLElement.prototype, "scrollTo", previous);
      else Reflect.deleteProperty(HTMLElement.prototype, "scrollTo");
    }
  },
);
