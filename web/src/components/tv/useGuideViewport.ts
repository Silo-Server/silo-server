import { useLayoutEffect, useRef, useState, type RefObject } from "react";

import { setGuideColumnRoom } from "@/lib/tv/guideColumn";

/** The viewport before the grid has been measured. */
export const UNMEASURED = { startMs: 0, width: 1280 };

/**
 * The Full Guide's horizontal viewport: the instant at its left edge and its
 * width in pixels, kept as the grid scrolls sideways and changes size.
 * `readViewRef` reads it at once, for where the grid was just put.
 */
export function useGuideViewport(
  scrollRef: RefObject<HTMLDivElement | null>,
  originMs: number,
  pxPerMs: number,
) {
  const [view, setView] = useState(UNMEASURED);
  // What turns a scroll offset into an instant, for reads outside a render.
  const scaleRef = useRef({ startMs: originMs, pxPerMs });
  useLayoutEffect(() => {
    scaleRef.current = { startMs: originMs, pxPerMs };
  });
  const readViewRef = useRef<() => void>(() => {});

  // Track the horizontal viewport, at most once a frame. The offset is read
  // as the scroll event arrives, when the layout is still clean, and the
  // width only when the grid's size changes: read a frame later, after the
  // rows of a vertical scroll were drawn, either one costs a whole layout,
  // on every step of scrolling through a long lineup. The first reading is
  // taken before the grid is painted.
  useLayoutEffect(() => {
    const element = scrollRef.current;
    if (!element) return;
    let frame = 0;
    let left = element.scrollLeft;
    let width = element.clientWidth;
    const apply = () => {
      frame = 0;
      setGuideColumnRoom(width);
      const scale = scaleRef.current;
      const startMs = scale.startMs + left / scale.pxPerMs;
      setView((current) =>
        current.startMs === startMs && current.width === width ? current : { startMs, width },
      );
    };
    const schedule = () => {
      if (frame === 0) frame = requestAnimationFrame(apply);
    };
    const onScroll = () => {
      // A vertical scroll leaves the offset as it was: nothing to do.
      const next = element.scrollLeft;
      if (next === left) return;
      left = next;
      schedule();
    };
    const onResize = () => {
      width = element.clientWidth;
      left = element.scrollLeft;
      schedule();
    };
    // Where the grid was just put: read and taken in at once.
    readViewRef.current = () => {
      left = element.scrollLeft;
      width = element.clientWidth;
      if (frame !== 0) cancelAnimationFrame(frame);
      apply();
    };
    apply();
    element.addEventListener("scroll", onScroll, { passive: true });
    const observer = typeof ResizeObserver === "undefined" ? null : new ResizeObserver(onResize);
    observer?.observe(element);
    return () => {
      if (frame !== 0) cancelAnimationFrame(frame);
      element.removeEventListener("scroll", onScroll);
      observer?.disconnect();
    };
  }, [scrollRef]);

  return { view, readViewRef };
}
