/**
 * Bars fixed to the bottom of the window whose buttons a toast must not
 * cover. Toasts are drawn outside the page (`components/ui/sonner.tsx`), so
 * what they keep clear of is published on the document.
 */
const bars = new Set<HTMLElement>();

function publish() {
  // A place kept for a bar that is not shown has padding and nothing in it.
  const tops = [...bars]
    .filter((bar) => bar.childElementCount > 0)
    .map((bar) => bar.getBoundingClientRect().top);
  const clear = Math.max(0, ...tops.map((top) => window.innerHeight - top));
  const root = document.documentElement.style;
  const value = clear > 0 ? `${Math.round(clear)}px` : "";
  // Written only when it changed: the write is itself a change of the root's style.
  if (root.getPropertyValue("--toast-clearance") !== value)
    root.setProperty("--toast-clearance", value);
}

/** A player bar publishes its height on the root and lifts the other bars, whose size stays. */
let lifted: MutationObserver | null = null;

/** A callback ref: while its element is on screen, toasts are drawn above it. */
export function keepToastsAbove(bar: HTMLElement | null) {
  if (!bar) return;
  bars.add(bar);
  // The bar grows when its message wraps, and appears empty where another fills it.
  const observer = typeof ResizeObserver === "undefined" ? null : new ResizeObserver(publish);
  observer?.observe(bar);
  window.addEventListener("resize", publish);
  if (!lifted) {
    lifted = new MutationObserver(publish);
    lifted.observe(document.documentElement, { attributes: true, attributeFilter: ["style"] });
  }
  publish();
  return () => {
    bars.delete(bar);
    observer?.disconnect();
    window.removeEventListener("resize", publish);
    if (bars.size === 0) {
      lifted?.disconnect();
      lifted = null;
    }
    publish();
  };
}
