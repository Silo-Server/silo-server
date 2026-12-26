import { useLayoutEffect, useRef, useState, type RefObject } from "react";

const fillViewportCount = new WeakMap<Element, number>();

/**
 * The height that takes an element from where it starts to the bottom of the
 * viewport, so a pane with its own scrolling fills the screen and the page
 * around it does not scroll as well.
 *
 * What is under the element is its ancestors' bottom padding; the element must
 * be the last thing in the page's flow. A viewport too short for `minHeight`
 * gets that height, and the page scrolls. Null until the first measure.
 */
export function useFillViewport<T extends HTMLElement>(
  minHeight = 320,
): { ref: RefObject<T | null>; height: number | null } {
  const ref = useRef<T>(null);
  const [height, setHeight] = useState<number | null>(null);

  useLayoutEffect(() => {
    const element = ref.current;
    if (!element) return;
    const main = element.closest("main");
    if (main) {
      const nextCount = (fillViewportCount.get(main) ?? 0) + 1;
      fillViewportCount.set(main, nextCount);
      if (nextCount === 1) main.setAttribute("data-has-fill-viewport", "");
    }
    const measure = () => {
      const top = element.getBoundingClientRect().top + window.scrollY;
      let below = 0;
      for (
        let node = element.parentElement;
        node && node !== document.documentElement;
        node = node.parentElement
      ) {
        const style = getComputedStyle(node);
        below +=
          (parseFloat(style.paddingBottom) || 0) + (parseFloat(style.borderBottomWidth) || 0);
      }
      const next = Math.max(minHeight, Math.floor(window.innerHeight - top - below));
      setHeight((current) => (current === next ? current : next));
    };
    measure();
    window.addEventListener("resize", measure);
    // Where the element starts follows what sits above it, and what is under
    // it follows its ancestors: both are watched.
    const observer = typeof ResizeObserver === "undefined" ? null : new ResizeObserver(measure);
    if (observer) {
      for (
        let node: Element | null = element;
        node && node !== document.documentElement;
        node = node.parentElement
      ) {
        if (node !== element) observer.observe(node);
        for (let above = node.previousElementSibling; above; above = above.previousElementSibling) {
          observer.observe(above);
        }
      }
    }
    return () => {
      window.removeEventListener("resize", measure);
      observer?.disconnect();
      if (main) {
        const remaining = (fillViewportCount.get(main) ?? 1) - 1;
        if (remaining <= 0) {
          fillViewportCount.delete(main);
          main.removeAttribute("data-has-fill-viewport");
        } else {
          fillViewportCount.set(main, remaining);
        }
      }
    };
  }, [minHeight]);

  return { ref, height };
}
