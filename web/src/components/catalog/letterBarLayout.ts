import { useSyncExternalStore } from "react";

export type LetterBarColumns = 1 | 2;

/**
 * The window height, less the impersonation banner, that one column of 27
 * letters needs, in root ems. The rail is the window less 14rem, so this
 * leaves each row about 0.84rem: room for the 0.6875rem letter. Measured in
 * rem, it follows the browser's text size and Silo's Text size together.
 */
const ONE_COLUMN_MIN_HEIGHT_REM = 37.5;

export interface LetterBarSpace {
  /**
   * Window height in CSS pixels, with a mobile browser's toolbar showing, so
   * the rail doesn't change layout as the toolbar hides and shows on scroll.
   */
  viewportHeight: number;
  /** The root element's font size in CSS pixels (1rem). */
  rootFontSize: number;
  /** Height of the impersonation banner in CSS pixels, 0 without one. */
  bannerHeight: number;
}

/**
 * Whether the A–Z rail fits in one column or wraps into two, from the space
 * its rows actually get. A short window or large text wraps it, so letters
 * never shrink below a readable size.
 */
export function letterBarColumns({
  viewportHeight,
  rootFontSize,
  bannerHeight,
}: LetterBarSpace): LetterBarColumns {
  return viewportHeight - bannerHeight < ONE_COLUMN_MIN_HEIGHT_REM * rootFontSize ? 2 : 1;
}

function readSpace(): LetterBarSpace {
  const root = document.documentElement;
  const style = getComputedStyle(root);
  return {
    viewportHeight: root.clientHeight,
    rootFontSize: parseFloat(style.fontSize) || 16,
    bannerHeight: parseFloat(style.getPropertyValue("--impersonation-banner-height")) || 0,
  };
}

// The window size, Silo's Text size (`data-text-scale`), and the banner height
// (an inline custom property on the root) all change the rail's space.
function subscribe(onChange: () => void) {
  window.addEventListener("resize", onChange);
  const observer = new MutationObserver(onChange);
  observer.observe(document.documentElement, {
    attributes: true,
    attributeFilter: ["data-text-scale", "style"],
  });
  return () => {
    window.removeEventListener("resize", onChange);
    observer.disconnect();
  };
}

/** {@link letterBarColumns} for the current window, kept up to date. */
export function useLetterBarColumns(): LetterBarColumns {
  return useSyncExternalStore(
    subscribe,
    () => letterBarColumns(readSpace()),
    () => 1,
  );
}
