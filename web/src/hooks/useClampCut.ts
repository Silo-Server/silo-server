import { useLayoutEffect, useRef } from "react";

// Only browsers with scroll-state support apply the data-clamp-cut rule (app.css), so
// elsewhere there's nothing to measure.
const STYLED =
  typeof CSS !== "undefined" &&
  typeof CSS.supports === "function" &&
  CSS.supports("container-type", "scroll-state");

// Characters with strong RTL directionality (Hebrew, Arabic, Syriac, Thaana, NKo, etc.).
const HAS_RTL_CHAR = /[\u0590-\u08FF\u200F\uFB1D-\uFDFF\uFE70-\uFEFF]/;

/**
 * Fast DOM-only filter: returns false when `element` cannot possibly resolve to
 * the opposite direction of its parent (e.g., an LTR `dir="auto"` title with no
 * RTL characters inside an LTR document). Avoids ResizeObserver churn and forced
 * style/layout reads on every scrolling card.
 */
function mayBeOppositeDirection(element: HTMLElement, content: unknown): boolean {
  const dirAttr = element.getAttribute("dir");
  const parentDirAttr = element.parentElement?.closest<HTMLElement>("[dir]")?.getAttribute("dir");
  if (parentDirAttr === "auto") return true;
  const parentRtl =
    parentDirAttr === "rtl" || (parentDirAttr !== "ltr" && document.documentElement.dir === "rtl");
  if (dirAttr === "rtl") return !parentRtl;
  if (dirAttr === "ltr") return parentRtl;
  if (dirAttr !== "auto") return true;
  if (typeof content !== "string") return true;
  if (!parentRtl) return HAS_RTL_CHAR.test(content);
  return true;
}

/**
 * Whether a line-clamped element cuts text that runs the other way from the element it
 * sits in, the only text the rule restyles. Text that runs its parent's way skips the
 * layout read. Letters taller than a tight line height spill a little past the clamp and
 * still fit; a line the clamp hides adds a whole line, so half the font size tells them
 * apart.
 */
function cutsOppositeText(element: HTMLElement) {
  const parent = element.parentElement;
  const style = getComputedStyle(element);
  if (parent && style.direction === getComputedStyle(parent).direction) {
    return false;
  }
  return element.scrollHeight - element.clientHeight > parseFloat(style.fontSize) / 2;
}

// Every clamped element shares one set of observers, and each pass reads every element
// before it writes any attribute. Measuring and marking element by element would make
// each read lay out the page again after the previous element's write; a season with
// hundreds of episode cards then takes seconds to show.
// `mounted` tracks every element (and its latest content) so a runtime `dir` change on
// `<html>` can promote elements into `tracked` without keeping a ResizeObserver on every
// same-direction card during normal scrolling.
const mounted = new Map<HTMLElement, unknown>();
const tracked = new Set<HTMLElement>();
let pending: Set<HTMLElement> | null = null;
let resize: ResizeObserver | null = null;
let typography: MutationObserver | null = null;
let awaitingFonts = false;

function flush() {
  const elements = [...(pending ?? [])].filter((element) => tracked.has(element));
  pending = null;
  if (elements.length === 0) return;
  const cuts = elements.map(cutsOppositeText);
  elements.forEach((element, index) => element.toggleAttribute("data-clamp-cut", cuts[index]));
}

// The pass runs in a microtask: after the render or observer callback that asked for it,
// before the browser paints, so the attribute changes in the frame that changed the cut.
function schedule(element: HTMLElement) {
  if (!pending) {
    pending = new Set();
    queueMicrotask(flush);
  }
  pending.add(element);
}

function scheduleAll() {
  for (const [element, content] of mounted) {
    if (mayBeOppositeDirection(element, content)) {
      if (!tracked.has(element)) {
        tracked.add(element);
        ensureResizeObserver();
        resize?.observe(element);
      }
      schedule(element);
    } else if (tracked.has(element)) {
      tracked.delete(element);
      resize?.unobserve(element);
      if (element.hasAttribute("data-clamp-cut")) element.removeAttribute("data-clamp-cut");
    }
  }
}

function ensureResizeObserver() {
  if (resize || typeof ResizeObserver === "undefined") return;
  resize = new ResizeObserver((entries) => {
    for (const entry of entries) schedule(entry.target as HTMLElement);
  });
}

function track(element: HTMLElement, content: unknown) {
  if (mounted.size === 0) {
    // A web font, the text weight preference and the interface language can all reflow
    // text without resizing its box. The language also changes how text such as Japanese
    // breaks into lines, and the direction which text runs the other way.
    typography = new MutationObserver(scheduleAll);
    typography.observe(document.documentElement, {
      attributes: true,
      attributeFilter: ["data-text-weight", "lang", "dir"],
    });
    document.fonts?.addEventListener("loadingdone", scheduleAll);
  }
  mounted.set(element, content);
  if (!mayBeOppositeDirection(element, content)) {
    if (tracked.has(element)) {
      tracked.delete(element);
      resize?.unobserve(element);
    }
    if (element.hasAttribute("data-clamp-cut")) element.removeAttribute("data-clamp-cut");
    return;
  }
  tracked.add(element);
  ensureResizeObserver();
  resize?.observe(element);
  // `ready` covers a font load already under way (WebKit fires no "loadingdone"). One
  // wait serves every element tracked while it lasts.
  if (!awaitingFonts && document.fonts?.status === "loading") {
    awaitingFonts = true;
    void document.fonts.ready.then(() => {
      awaitingFonts = false;
      scheduleAll();
    });
  }
  schedule(element);
}

function untrack(element: HTMLElement) {
  mounted.delete(element);
  if (tracked.delete(element)) {
    resize?.unobserve(element);
  }
  if (tracked.size === 0 && resize) {
    resize.disconnect();
    resize = null;
  }
  if (mounted.size > 0) return;
  typography?.disconnect();
  document.fonts?.removeEventListener("loadingdone", scheduleAll);
  typography = null;
}

/**
 * The ref for a line-clamped `.bidi-text` element. While the clamp cuts text that runs the
 * other way from the element it sits in, the element carries `data-clamp-cut`, which
 * aligns it to its own start in Chromium so its "…" shows (app.css). Re-measured whenever
 * the box resizes, a web font loads, the text weight, language or direction changes, or
 * `content` changes.
 */
export function useClampCut<T extends HTMLElement>(content: unknown) {
  const ref = useRef<T>(null);
  useLayoutEffect(() => {
    const element = ref.current;
    if (!STYLED || !element) return;
    track(element, content);
    return () => untrack(element);
  }, [content]);
  return ref;
}
