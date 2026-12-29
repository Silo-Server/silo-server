import { useCallback, useRef } from "react";

const scrolls = (el: HTMLElement) => /^(auto|scroll)$/.test(getComputedStyle(el).overflowY);

/**
 * A list that scrolls in a details pane on wide screens and with the whole
 * body on narrow ones: `scrollElement` is whichever of the two scrolls, for a
 * virtual list to follow. When neither does (a phone, where the whole dialog
 * scrolls as one page), it is the nearest ancestor of the body that scrolls.
 */
export function usePaneScrollElement() {
  const paneRef = useRef<HTMLElement>(null);
  const bodyRef = useRef<HTMLDivElement>(null);
  const scrollElement = useCallback(() => {
    const pane = paneRef.current;
    if (pane && getComputedStyle(pane).overflowY !== "visible") return pane;
    let el: HTMLElement | null = bodyRef.current;
    while (el && !scrolls(el)) el = el.parentElement;
    return el ?? bodyRef.current;
  }, []);
  return { paneRef, bodyRef, scrollElement };
}
