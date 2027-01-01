import { useLayoutEffect, useState, type RefObject } from "react";

/**
 * Whether a line clamp hides part of an element's text, for a More button and
 * `data-clamp-cut` (app.css). It is measured while `clamped`, and again
 * whenever something can change the lines: the box's size, a web font that
 * loads, the text weight and the language, which changes how text such as
 * Japanese breaks. While it is not clamped the last answer stands, so the way
 * back stays.
 */
export function useClampOverflow(
  ref: RefObject<HTMLElement | null>,
  clamped: boolean,
  content: string,
): boolean {
  const [overflowing, setOverflowing] = useState(false);
  useLayoutEffect(() => {
    const element = ref.current;
    if (!clamped || !element) return;
    let active = true;
    const measure = () => {
      if (active) setOverflowing(element.scrollHeight > element.clientHeight + 1);
    };
    measure();
    // A font that loads can change the lines while the clamped box keeps its
    // height. `ready` covers a load under way (WebKit fires no "loadingdone").
    const fonts = "fonts" in document ? document.fonts : undefined;
    void fonts?.ready.then(measure);
    fonts?.addEventListener("loadingdone", measure);
    const typography = new MutationObserver(measure);
    typography.observe(document.documentElement, {
      attributes: true,
      attributeFilter: ["data-text-weight", "lang"],
    });
    const observer = typeof ResizeObserver === "undefined" ? null : new ResizeObserver(measure);
    observer?.observe(element);
    return () => {
      active = false;
      observer?.disconnect();
      typography.disconnect();
      fonts?.removeEventListener("loadingdone", measure);
    };
  }, [clamped, content, ref]);
  return overflowing;
}
