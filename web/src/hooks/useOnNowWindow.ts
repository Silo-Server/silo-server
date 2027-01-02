import { useWindowVirtualizer } from "@tanstack/react-virtual";
import { useCallback, useLayoutEffect, useMemo, useState } from "react";
import { GUIDE_BLOCK_ROWS } from "@/lib/tv/guideBlocks";

/**
 * Keep the natural CSS layout for short lists. Further down the page, draw
 * the visible rows and a margin for scrolling or tabbing in either direction.
 * Each grid row is measured by its first cell, which stretches to match its
 * tallest sibling. The same range determines which blocks follow the schedule.
 */
export function useOnNowWindow(count: number, listed: boolean) {
  const [element, setElement] = useState<HTMLUListElement | null>(null);
  const [layout, setLayout] = useState({
    columns: 1,
    height: listed ? 64 : 304,
    gap: 0,
    hasWidth: false,
  });
  const [measuredMargin, setMeasuredMargin] = useState(0);
  const { columns, height, gap, hasWidth } = layout;
  const enabled = count > 3 * GUIDE_BLOCK_ROWS;
  const scrollMargin = enabled && element ? measuredMargin : 0;
  useLayoutEffect(() => {
    if (!element) return;
    // A height change as new rows come in must not reset all measurements.
    let width = 0;
    const measure = () => {
      if (!element.clientWidth || width === element.clientWidth) return;
      const style = getComputedStyle(element);
      const columns = listed ? 1 : style.gridTemplateColumns.split(" ").length;
      const gap = parseFloat(style.rowGap) || 0;
      const height = element.querySelector("li:not([aria-hidden])")?.getBoundingClientRect().height;
      if (!height) return;
      width = element.clientWidth;
      setLayout((before) =>
        before.columns === columns &&
        before.gap === gap &&
        before.height === height &&
        before.hasWidth
          ? before
          : { columns, height, gap, hasWidth: true },
      );
    };
    measure();
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(measure);
    observer.observe(element);
    return () => observer.disconnect();
  }, [element, listed]);

  // Measure the list's document offset only on mount, enable, or resize of
  // preceding sections (Continue Watching / shelves), never during scroll renders.
  useLayoutEffect(() => {
    if (!enabled || !element) return;
    const updateMargin = () => {
      const next = Math.round(element.getBoundingClientRect().top + window.scrollY);
      setMeasuredMargin((before) => (before === next ? before : next));
    };
    updateMargin();
    window.addEventListener("resize", updateMargin, { passive: true });
    if (typeof ResizeObserver === "undefined") {
      return () => window.removeEventListener("resize", updateMargin);
    }
    const observer = new ResizeObserver(updateMargin);
    // Watch preceding siblings up to the view root so height changes above the
    // list update scrollMargin without reacting to the list's own growth.
    let branch: Element | null = element;
    for (let depth = 0; depth < 3 && branch?.parentElement; depth++) {
      let sibling = branch.previousElementSibling;
      while (sibling) {
        observer.observe(sibling);
        sibling = sibling.previousElementSibling;
      }
      branch = branch.parentElement;
    }
    return () => {
      window.removeEventListener("resize", updateMargin);
      observer.disconnect();
    };
  }, [element, enabled]);

  const rows = useWindowVirtualizer<HTMLLIElement>({
    enabled,
    count: Math.ceil(count / columns),
    estimateSize: () => height,
    gap,
    scrollMargin,
    overscan: listed ? 20 : 5,
    // Avoid synchronous ReactDOM.flushSync inside scroll events so scrolling
    // stays smooth instead of forcing synchronous layout passes every tick.
    useFlushSync: false,
  });
  useLayoutEffect(() => rows.measure(), [columns, height, gap, rows]);
  const drawn = rows.getVirtualItems();
  const first = drawn[0];
  const last = drawn.at(-1);
  const from = first ? first.index * columns : 0;
  const to = last
    ? Math.min(count, (last.index + 1) * columns)
    : Math.min(count, 3 * GUIDE_BLOCK_ROWS);
  const start = Math.floor(from / GUIDE_BLOCK_ROWS);
  const end = Math.ceil(to / GUIDE_BLOCK_ROWS);
  const blocks = useMemo(
    () => Array.from({ length: Math.max(1, end - start) }, (_, i) => start + i),
    [end, start],
  );
  const totalSize = rows.getTotalSize();
  const paddingTop = first ? Math.max(0, first.start - scrollMargin) : undefined;
  const paddingBottom = last ? Math.max(0, totalSize - last.end + scrollMargin) : undefined;
  const style = useMemo(
    () =>
      paddingTop !== undefined && paddingBottom !== undefined
        ? { paddingTop, paddingBottom }
        : undefined,
    [paddingBottom, paddingTop],
  );
  const measure = useCallback(
    (index: number) =>
      enabled && index % columns === 0 && hasWidth
        ? { ref: rows.measureElement, "data-index": index / columns }
        : undefined,
    [columns, enabled, hasWidth, rows.measureElement],
  );
  return {
    from,
    to,
    blocks,
    setList: setElement,
    style,
    measure,
  };
}
