import { createRef } from "react";
import { act, cleanup, render } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { BrowseItem } from "@/api/types";
import { resetScrollRestoration } from "@/lib/scrollRestoration";
import ItemGrid, { type ItemGridHandle } from "./ItemGrid";

// The real window virtualizer, with two 300px columns: a touch grid's window
// holds 1,200,000 / 300 = 4,000 rows, a desktop grid's 5,000,000 / 300 =
// 16,666.
const gridLayout = vi.hoisted(() => ({ columnCount: 2, rowHeight: 300 }));
vi.mock("@/hooks/useGridLayout", async () => {
  const { useRef } = await import("react");
  return {
    useGridLayout: () => ({
      containerRef: useRef<HTMLDivElement | null>(null),
      layout: { ...gridLayout },
    }),
  };
});
vi.mock("@/hooks/useOverlayPrefs", () => ({
  useOverlayPrefs: () => ({ prefs: {}, quickActionMode: "none" }),
}));
vi.mock("@/hooks/useUICustomization", () => ({
  useUICustomization: () => ({ cardPresentation: { poster_size: "standard" } }),
}));
vi.mock("./ItemCard", () => ({
  default: ({ item }: { item: BrowseItem }) => <div data-id={item.content_id}>card</div>,
}));

const PAGE_SIZE = 100;

function pagesAround(...pageIndexes: number[]) {
  return new Map(
    pageIndexes.map((page) => [
      page,
      Array.from(
        { length: PAGE_SIZE },
        (_, i) => ({ content_id: `item-${page * PAGE_SIZE + i}` }) as BrowseItem,
      ),
    ]),
  );
}

function setScrollY(top: number) {
  Object.defineProperty(window, "scrollY", { configurable: true, value: top });
}

// The viewer scrolls: the page moves and the browser reports it.
function userScroll(top: number) {
  setScrollY(top);
  window.dispatchEvent(new Event("scroll"));
}

// The scroll position rests long enough for the row window to move.
function settle() {
  vi.advanceTimersByTime(1000);
}

function usePointer(touch: boolean) {
  vi.stubGlobal("matchMedia", (query: string) => ({
    matches: touch && query === "(any-pointer: coarse)",
    media: query,
    onchange: null,
    addEventListener: () => undefined,
    removeEventListener: () => undefined,
    addListener: () => undefined,
    removeListener: () => undefined,
    dispatchEvent: () => false,
  }));
}

function renderGrid(totalItems: number, pages: Map<number, BrowseItem[]>) {
  const gridRef = createRef<ItemGridHandle>();
  const onTopRowChange = vi.fn();
  const onVisibleRangeChange = vi.fn();
  const props = {
    gridRef,
    pageSize: PAGE_SIZE,
    onVisibleRangeChange,
    onTopRowChange,
  };
  const view = render(<ItemGrid {...props} totalItems={totalItems} pages={pages} />);
  const extent = () => (view.getByRole("list").parentElement as HTMLElement).style.height;
  const rendered = (id: number) => view.container.querySelector(`[data-id="item-${id}"]`) !== null;
  const rerender = (nextTotal: number) =>
    view.rerender(<ItemGrid {...props} totalItems={nextTotal} pages={pages} />);
  return { ...view, gridRef, onTopRowChange, onVisibleRangeChange, extent, rendered, rerender };
}

describe("ItemGrid row window", () => {
  let programmaticScrolls: number[];

  beforeEach(() => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    programmaticScrolls = [];
    // A programmatic scroll moves the page at once; as in a browser, its
    // scroll event comes later, so nothing here delivers it.
    vi.spyOn(window, "scrollTo").mockImplementation(
      (options: ScrollToOptions | number, y?: number) => {
        const top = typeof options === "number" ? y : options.top;
        if (top === undefined) return;
        programmaticScrolls.push(top);
        setScrollY(top);
      },
    );
    // The virtualizer clamps a scroll to the document's height.
    vi.spyOn(document.documentElement, "scrollHeight", "get").mockReturnValue(100_000_000);
    vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(
      () => ({ top: -window.scrollY, height: 0 }) as DOMRect,
    );
    // Cards fill the 300px pitch exactly, so measuring never changes it.
    vi.spyOn(HTMLElement.prototype, "offsetHeight", "get").mockImplementation(function (
      this: HTMLElement,
    ) {
      return this.dataset.id ? 287 : 0;
    });
    userScroll(0);
    settle();
  });
  afterEach(() => {
    cleanup();
    vi.clearAllTimers();
    vi.useRealTimers();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    resetScrollRestoration();
    setScrollY(0);
    gridLayout.columnCount = 2;
  });

  it("jumps deep into a touch grid without scrolling the page deep", () => {
    usePointer(true);
    const { gridRef, extent, onTopRowChange, onVisibleRangeChange, rendered } = renderGrid(
      100_000,
      pagesAround(0, 799, 800, 801),
    );
    expect(extent()).toBe(`${4_000 * 300}px`);

    act(() => gridRef.current?.scrollToItem(80_001));

    // Row 40,000 lands in the middle of a window starting at row 38,000,
    // drawn before the jump's scroll event arrives.
    expect(window.scrollY).toBe(2_000 * 300);
    expect(rendered(80_000)).toBe(true);
    expect(onTopRowChange).toHaveBeenLastCalledWith(80_000, 80_001);
    expect(onVisibleRangeChange.mock.lastCall?.[0]).toBeLessThanOrEqual(80_000);
    expect(onVisibleRangeChange.mock.lastCall?.[1]).toBeGreaterThan(80_001);
    expect(extent()).toBe(`${4_000 * 300}px`);
  });

  it("moves the window once a scroll settles near its end, keeping the row in place", () => {
    usePointer(true);
    const { gridRef, onTopRowChange, rendered } = renderGrid(100_000, pagesAround(821, 822, 823));
    act(() => gridRef.current?.scrollToItem(80_000));

    // 17px into the window's row 3,100 (row 41,100), in its last quarter.
    act(() => userScroll(3_100 * 300 + 17));
    expect(window.scrollY).toBe(3_100 * 300 + 17);

    act(() => settle());

    // The window now starts at row 40,000: the same row is its row 1,100,
    // and its cards are drawn without waiting for the scroll event.
    expect(window.scrollY).toBe(1_100 * 300 + 17);
    expect(rendered(82_200)).toBe(true);
    expect(onTopRowChange).toHaveBeenLastCalledWith(82_200, 82_201);
  });

  it("keeps the viewer's item when the column count changes", () => {
    usePointer(true);
    const { gridRef, onTopRowChange, rerender } = renderGrid(100_000, pagesAround(800));
    act(() => gridRef.current?.scrollToItem(80_000));

    // Four columns: item 80,000 is now row 20,000, which a window starting
    // at row 18,000 holds in its middle.
    gridLayout.columnCount = 4;
    act(() => rerender(100_000));

    expect(window.scrollY).toBe(2_000 * 300);
    expect(onTopRowChange).toHaveBeenLastCalledWith(80_000, 80_003);
  });
});
