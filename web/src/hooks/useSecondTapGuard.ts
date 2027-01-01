import { useCallback, useEffect, useRef } from "react";

// Longer than a double tap, shorter than reading what is on the page.
const SECOND_TAP_MS = 500;

/**
 * For a dialog's closing button: the returned function drops clicks for a
 * moment, so the second tap of a double tap doesn't press what the dialog hid.
 */
export function useSecondTapGuard(): () => void {
  const stop = useRef<() => void>(undefined);
  useEffect(() => () => stop.current?.(), []);
  return useCallback(() => {
    stop.current?.();
    const drop = (event: MouseEvent) => {
      event.preventDefault();
      event.stopImmediatePropagation();
    };
    window.addEventListener("click", drop, true);
    const timer = window.setTimeout(() => stop.current?.(), SECOND_TAP_MS);
    stop.current = () => {
      window.clearTimeout(timer);
      window.removeEventListener("click", drop, true);
      stop.current = undefined;
    };
  }, []);
}
