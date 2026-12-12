import { useState, useCallback, useRef, useEffect, useLayoutEffect } from "react";

const RESIZE_SETTLE_DELAY_MS = 120;

interface GridLayout {
  width: number;
  columnCount: number;
  rowHeight: number;
}

interface UseGridLayoutOptions {
  /** The real grid replaces the loading placeholders and the empty state. */
  enabled: boolean;
  gap: number;
  textAreaHeight: number;
  /** Poster height over width: 1.5 for 2:3 posters, 1 for square covers. */
  posterRatio?: number;
  /** Re-measure when the grid's responsive class set changes at the same width. */
  layoutKey?: string;
}

/** Column count as the browser currently renders it, before any coalescing. */
function countColumns(el: HTMLElement): number {
  return getComputedStyle(el).gridTemplateColumns.split(" ").length;
}

export function useGridLayout({
  enabled,
  gap,
  textAreaHeight,
  posterRatio = 1.5,
  layoutKey = "",
}: UseGridLayoutOptions) {
  const containerRef = useRef<HTMLDivElement | null>(null);
  const resizeTimerRef = useRef<number | null>(null);
  const columnCountRef = useRef<number | null>(null);
  const [layout, setLayout] = useState<GridLayout>({
    width: 0,
    columnCount: 8,
    rowHeight: 300,
  });

  const measure = useCallback(() => {
    const el = containerRef.current;
    if (!el) return;

    const columns = countColumns(el);
    columnCountRef.current = columns;
    const containerWidth = el.clientWidth;
    const totalGap = gap * (columns - 1);
    const cardWidth = (containerWidth - totalGap) / columns;
    const posterHeight = cardWidth * posterRatio;
    const rowHeight = posterHeight + textAreaHeight + gap;

    setLayout({ width: containerWidth, columnCount: columns, rowHeight });
  }, [gap, textAreaHeight, posterRatio]);

  useEffect(() => {
    const el = containerRef.current;
    if (!enabled || !el) return;
    // CSS grid responds to every viewport step without React's help. Re-running
    // the virtualizer measurement for every ResizeObserver notification does
    // not: it forces a computed-style read and a React render on each frame of
    // browser chrome animations (for example Brave's hover sidebar). Keep the
    // existing virtual row geometry during that short animation, then reconcile
    // it once the viewport has settled.
    const scheduleMeasure = () => {
      // Leading edge: the virtualizer positions absolute rows from rowHeight
      // and columnCount, so deferring the first measurement of a gesture
      // leaves rows overlapping the reflowed grid for the whole settle window.
      const isFirstNotification = resizeTimerRef.current === null;
      // A breakpoint crossing is not coalescable. `columnCount` slices the
      // item list — `startIndex = row * columnCount` — so holding a stale
      // count while CSS has already reflowed to a different number of columns
      // omits or duplicates cards for the rest of the drag. Reading the count
      // is a style read; it is the React render that the coalescing protects.
      const crossedBreakpoint =
        columnCountRef.current !== null && countColumns(el) !== columnCountRef.current;

      if (!isFirstNotification) window.clearTimeout(resizeTimerRef.current!);
      if (isFirstNotification || crossedBreakpoint) measure();
      // Trailing edge: one reconcile once the viewport stops moving, instead
      // of a React render on every resize frame.
      resizeTimerRef.current = window.setTimeout(() => {
        resizeTimerRef.current = null;
        measure();
      }, RESIZE_SETTLE_DELAY_MS);
    };
    const observer = new ResizeObserver(scheduleMeasure);
    observer.observe(el);
    return () => {
      observer.disconnect();
      if (resizeTimerRef.current !== null) {
        window.clearTimeout(resizeTimerRef.current);
        resizeTimerRef.current = null;
      }
    };
  }, [enabled, measure]);

  useLayoutEffect(() => {
    if (enabled) measure();
  }, [enabled, layoutKey, measure]);

  return { containerRef, layout };
}
