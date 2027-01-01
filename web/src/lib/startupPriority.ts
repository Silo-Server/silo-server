import { useSyncExternalStore } from "react";

/**
 * On HTTP/1.1 a browser typically has six connections per origin. Badges can
 * start after the first cards, but the admin activity modules alone can fill
 * all six connections while Home is still reading the rest of its rows.
 */
type Milestone = "first-content" | "rows-settled";

/** Both milestones share the original deadline, even if a row stalls. */
const STARTUP_DEFER_FALLBACK_MS = 1500;

let reached: Milestone | undefined;
let fallbackTimer: ReturnType<typeof setTimeout> | undefined;
const listeners = new Set<() => void>();

function releaseAll() {
  markCriticalContentLoaded("rows-settled");
}

// The picker can stay open past the original fallback. Give the chosen
// profile its own window, including when an earlier profile already loaded.
export function beginHomeLoad() {
  if (fallbackTimer !== undefined) clearTimeout(fallbackTimer);
  fallbackTimer = setTimeout(releaseAll, STARTUP_DEFER_FALLBACK_MS);
  if (!reached) return;
  reached = undefined;
  for (const listener of listeners) listener();
}

/** Advance once per milestone. Refreshes leave mounted widgets in place. */
export function markCriticalContentLoaded(milestone: Milestone = "first-content") {
  if (reached === milestone || reached === "rows-settled") return;
  reached = milestone;
  if (milestone === "rows-settled") {
    if (fallbackTimer !== undefined) clearTimeout(fallbackTimer);
    fallbackTimer = undefined;
  }
  for (const listener of listeners) listener();
}

function subscribe(listener: () => void) {
  listeners.add(listener);
  if (reached !== "rows-settled" && fallbackTimer === undefined) {
    fallbackTimer = setTimeout(releaseAll, STARTUP_DEFER_FALLBACK_MS);
  }
  return () => {
    listeners.delete(listener);
  };
}

/** True after the requested milestone or the startup deadline. */
export function useCriticalContentLoaded(milestone: Milestone = "first-content"): boolean {
  const ready = () => reached === "rows-settled" || reached === milestone;
  return useSyncExternalStore(subscribe, ready, ready);
}
