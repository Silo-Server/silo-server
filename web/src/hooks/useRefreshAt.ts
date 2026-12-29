import { useEffect, useRef } from "react";
import { serverClockOffsetMs } from "@/lib/tv/serverClock";

// A moment past the instant, so the server has moved on when it is asked.
const SLACK_MS = 1_000;
// Programs can be seconds long. What is on screen is read again at most this
// often for having run out, however short they are: a channel of short clips
// on screen must not turn into a request every few seconds.
const MIN_GAP_MS = 20_000;
// Timers past about 24 days overflow; a long wait is taken in steps.
const MAX_WAIT_MS = 60 * 60 * 1000;

/**
 * How often a view with nothing to wait for asks anyway: cards that name no
 * program and nothing next (nothing playable soon, or a profile that may not
 * play what is on) give no instant to wait for.
 */
export const ON_NOW_IDLE_REFRESH_MS = 5 * 60 * 1000;

/**
 * Calls `refresh` once the server's clock passes `dueMs`: the moment what is
 * on screen goes out of date. A hidden tab waits, and asks when it is back if
 * the moment has passed. If the answer names the same moment again, it asks
 * again no sooner than the gap above.
 *
 * With `dueMs` null nothing is asked, unless `idleMs` is given: then it asks
 * every `idleMs` while the tab is visible. `enabled: false` asks nothing.
 */
export function useRefreshAt(
  dueMs: number | null,
  refresh: () => void,
  options: { idleMs?: number; enabled?: boolean; minGapMs?: number } = {},
) {
  // `minGapMs` is the least time between two askings; the usual floor otherwise.
  const { idleMs, enabled = true, minGapMs = MIN_GAP_MS } = options;
  const refreshRef = useRef(refresh);
  useEffect(() => {
    refreshRef.current = refresh;
  });
  const lastRef = useRef(0);
  useEffect(() => {
    if (!enabled || (dueMs === null && idleMs === undefined)) return;
    let timer: ReturnType<typeof setTimeout> | undefined;
    // With no instant to wait for, the idle wait counts from when this was armed.
    const idleFrom = Date.now();
    // Set by the cleanup: a refresh that re-renders at once must not leave
    // this effect's timer armed behind the next one's.
    let stopped = false;
    const arm = () => {
      clearTimeout(timer);
      if (stopped || document.visibilityState === "hidden") return;
      const now = Date.now();
      const untilDue =
        dueMs === null
          ? Math.max(idleFrom, lastRef.current) + (idleMs ?? 0) - now
          : dueMs + SLACK_MS - (now + serverClockOffsetMs());
      const untilAllowed = lastRef.current + minGapMs - now;
      const wait = Math.max(untilDue, untilAllowed, 0);
      timer = setTimeout(
        () => {
          if (wait > MAX_WAIT_MS) return arm();
          lastRef.current = Date.now();
          refreshRef.current();
          arm();
        },
        Math.min(wait, MAX_WAIT_MS),
      );
    };
    arm();
    document.addEventListener("visibilitychange", arm);
    return () => {
      stopped = true;
      clearTimeout(timer);
      document.removeEventListener("visibilitychange", arm);
    };
  }, [dueMs, enabled, idleMs, minGapMs]);
}
