import { act, cleanup, render } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { BrowseItem } from "@/api/types";
import {
  awaitingGridRestore,
  enterHistoryEntry,
  isRestorePending,
  recordGridAnchor,
  resetScrollRestoration,
} from "@/lib/scrollRestoration";
import ItemGrid from "./ItemGrid";

// Keep the real window virtualizer: taller cards must be discovered only
// when they enter its rendered range, rather than all being measured at mount.
vi.mock("@/hooks/useGridLayout", async () => {
  const { useRef } = await import("react");
  return {
    useGridLayout: () => ({
      containerRef: useRef<HTMLDivElement | null>(null),
      layout: { columnCount: 2, rowHeight: 300 },
    }),
  };
});
vi.mock("@/hooks/useOverlayPrefs", () => ({
  useOverlayPrefs: () => ({ prefs: {}, quickActionMode: "none" }),
}));
vi.mock("@/hooks/useUICustomization", () => ({
  useUICustomization: () => ({
    cardPresentation: { poster_size: "standard" },
  }),
}));
vi.mock("./ItemCard", () => ({
  default: ({ item }: { item: BrowseItem }) => <div data-id={item.content_id}>card</div>,
}));

const items = Array.from({ length: 400 }, (_, i) => ({ content_id: `item-${i}` }) as BrowseItem);

function scrollTo(top: number) {
  Object.defineProperty(window, "scrollY", { configurable: true, value: top });
  window.dispatchEvent(new Event("scroll"));
}

describe("ItemGrid scroll anchoring", () => {
  beforeEach(() => {
    // Every scroll arms the virtualizer's is-scrolling reset timer, which
    // unmounting does not clear. A real one can fire after the file's DOM is
    // torn down and fail the run with "window is not defined".
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    vi.spyOn(window, "scrollTo").mockImplementation(
      (options: ScrollToOptions | number, y?: number) => {
        const top = typeof options === "number" ? y : options.top;
        if (top !== undefined && top !== window.scrollY) scrollTo(top);
      },
    );
    vi.spyOn(document.documentElement, "scrollHeight", "get").mockReturnValue(100_000);
    vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(
      () => ({ top: -window.scrollY }) as DOMRect,
    );
    scrollTo(0);
    vi.spyOn(HTMLElement.prototype, "offsetHeight", "get").mockImplementation(function (
      this: HTMLElement,
    ) {
      const id = this.dataset.id;
      if (!id) return 0;
      return Number(id.slice("item-".length)) >= 150 ? 327 : 287;
    });
  });
  afterEach(() => {
    cleanup();
    vi.clearAllTimers();
    vi.useRealTimers();
    vi.restoreAllMocks();
    resetScrollRestoration();
    scrollTo(0);
  });

  it("returns to the row it left after remounting at the estimated pitch", () => {
    enterHistoryEntry("list", false);
    const first = render(<ItemGrid items={items} />);
    // Taller cards in overscan grow the pitch to 340px; leave 19px into row 80.
    act(() => scrollTo(24_019));
    act(() => scrollTo(80 * 340 + 19));
    first.unmount();
    scrollTo(0);

    // Back to the list: the new mount starts again from the 300px estimate,
    // where the same pixel offset would be row 90.
    enterHistoryEntry("detail", false);
    enterHistoryEntry("list", true);
    const { getByRole } = render(<ItemGrid items={items} />);

    expect(getByRole("list").style.gridAutoRows).toBe("328px");
    expect(window.scrollY).toBe(80 * 340 + 19);
    expect(getByRole("list").querySelector('[data-id="item-160"]')).not.toBeNull();
    act(() => vi.advanceTimersByTime(1000));
    expect(isRestorePending()).toBe(false);
  });

  describe("restoring a row past the list's current extent", () => {
    // Row 150, 19px in; the list's total first covers rows 0-99.
    function returnToRow150() {
      enterHistoryEntry("list", false);
      recordGridAnchor(150 * 340 + 19, { index: 300, offset: 19 });
      enterHistoryEntry("detail", false);
      enterHistoryEntry("list", true);
    }
    const firstPage = new Map([[0, items.slice(0, 100)]]);

    it("asks for the row's page and waits for it while the total is estimated", () => {
      returnToRow150();
      const onVisibleRangeChange = vi.fn();
      const props = { pageSize: 100, onVisibleRangeChange };
      const { rerender } = render(
        <ItemGrid {...props} totalItems={200} knownItems={100} pages={firstPage} />,
      );

      expect(awaitingGridRestore()).toBe(true);
      expect(onVisibleRangeChange).toHaveBeenLastCalledWith(300, 399);

      rerender(
        <ItemGrid
          {...props}
          totalItems={500}
          knownItems={400}
          pages={new Map([...firstPage, [3, items.slice(300, 400)]])}
        />,
      );

      expect(awaitingGridRestore()).toBe(false);
      expect(window.scrollY).toBe(150 * 340 + 19);
    });
  });
});
