import { useCallback } from "react";

/**
 * Publish a pinned element's height on the document root as the CSS length
 * `property` while it is mounted, so chrome elsewhere in the tree can clear it.
 * `keepAfterUnmount` leaves the last height on the root
 * when the element unmounts, for a bar that another view covers for a while;
 * the caller then removes the property itself once the bar is gone for good.
 * Pass constants: a new value re-attaches the ref.
 */
export function useRootHeightProperty(
  property: `--${string}`,
  { keepAfterUnmount = false }: { keepAfterUnmount?: boolean } = {},
) {
  return useCallback(
    (element: HTMLElement | null) => {
      if (!element) return;
      const root = document.documentElement;
      const measure = () => {
        const { height } = element.getBoundingClientRect();
        root.style.setProperty(property, `${height}px`);
      };
      // Window resizes still re-measure where ResizeObserver is unavailable.
      const observer = typeof ResizeObserver === "undefined" ? null : new ResizeObserver(measure);
      observer?.observe(element, { box: "border-box" });
      window.addEventListener("resize", measure);
      measure();
      return () => {
        observer?.disconnect();
        window.removeEventListener("resize", measure);
        if (!keepAfterUnmount) root.style.removeProperty(property);
      };
    },
    [property, keepAfterUnmount],
  );
}
