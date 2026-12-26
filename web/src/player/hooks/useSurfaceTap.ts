import { useEffect, useRef, type MouseEvent } from "react";

import { useCoarsePointer } from "./useCoarsePointer";

// A click or tap on the picture waits this long for a second one.
const DOUBLE_CLICK_WINDOW_MS = 250;

/**
 * What a press on the picture does, in the library player and the live one.
 *
 * Mouse: a click plays or pauses, a double click toggles fullscreen. Touch: a
 * tap shows or hides the controls; a double tap skips back on the left third
 * of the picture, forward on the right third, and plays or pauses between.
 */
export function useSurfaceTap({
  isPaused,
  setPlayback,
  toggleFullscreen,
  toggleControls,
  skip,
}: {
  /** Read when a click takes effect, not when it is made. */
  isPaused: () => boolean;
  setPlayback: (action: "play" | "pause" | "toggle") => void;
  toggleFullscreen: () => void;
  toggleControls: () => void;
  skip: (direction: "back" | "forward") => void;
}): (event?: MouseEvent<HTMLElement>) => void {
  const isCoarsePointer = useCoarsePointer();
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null);
  // Inverse of the play/pause a fired single-click timer applied, so a
  // browser-recognized second click (event.detail === 2) can undo it.
  const singleClickRevert = useRef<"play" | "pause" | null>(null);
  const clearTimer = () => {
    const pending = timer.current !== null;
    if (timer.current) clearTimeout(timer.current);
    timer.current = null;
    return pending;
  };
  const later = (act: () => void) => {
    timer.current = setTimeout(() => {
      timer.current = null;
      act();
    }, DOUBLE_CLICK_WINDOW_MS);
  };
  useEffect(
    () => () => {
      if (timer.current) clearTimeout(timer.current);
    },
    [],
  );

  return (event) => {
    // A tablet can have a mouse too. A browser whose clicks don't say what made
    // them leaves it to the device's main pointer.
    const { pointerType } = (event?.nativeEvent ?? {}) as Partial<PointerEvent>;
    if (!isCoarsePointer || pointerType === "mouse") {
      // The browser's click count (event.detail) is the only double-click
      // signal, so the user's OS interval and positional tolerance apply.
      // Play/pause is deferred for a short window so a fast double click
      // doesn't pause and immediately resume before entering fullscreen; a
      // slower double click undoes the play/pause that already fired by
      // sending the explicit inverse action. Clicks beyond the second in one
      // sequence are ignored.
      const clickCount = event?.detail ?? 1;
      if (clickCount >= 3) return;
      const pending = clearTimer();
      if (clickCount === 2) {
        if (!pending && singleClickRevert.current) setPlayback(singleClickRevert.current);
        singleClickRevert.current = null;
        toggleFullscreen();
        return;
      }
      // A second single click (different spot, so the browser did not
      // count it as a double) restarts the window; one toggle results.
      singleClickRevert.current = null;
      later(() => {
        const willPlay = isPaused();
        singleClickRevert.current = willPlay ? "pause" : "play";
        setPlayback(willPlay ? "play" : "pause");
      });
      return;
    }
    if (!clearTimer()) {
      later(toggleControls);
      return;
    }
    const rect = event?.currentTarget.getBoundingClientRect();
    const relativeX = rect && event ? (event.clientX - rect.left) / rect.width : 0.5;
    if (relativeX < 1 / 3) skip("back");
    else if (relativeX > 2 / 3) skip("forward");
    else setPlayback("toggle");
  };
}
