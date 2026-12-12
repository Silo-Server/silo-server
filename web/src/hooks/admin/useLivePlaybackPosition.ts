import { useEffect, useState } from "react";

import type { AdminSession } from "@/api/types";

/**
 * Longest stretch the estimate runs past the last observed position. Players
 * report about every 10s and the server shares positions every 15s, so a
 * healthy session is corrected well inside this; past it the player has
 * probably stalled or gone, and the estimate holds instead of drifting.
 */
export const MAX_EXTRAPOLATION_SECONDS = 60;

const TICK_MS = 1_000;

type PositionFields = Pick<
  AdminSession,
  "position_seconds" | "position_updated_at" | "is_paused" | "file_duration"
>;

function observedAtMs(session: PositionFields): number | null {
  if (session.is_paused || !session.position_updated_at) return null;
  const at = Date.parse(session.position_updated_at);
  return Number.isFinite(at) ? at : null;
}

/**
 * Where a live session's player probably is at `nowMs`: the observed position
 * plus the time since it was observed, while playing. A paused session, or one
 * the server gave no observation time for, stays at the observed position.
 */
export function estimateLivePlaybackPosition(session: PositionFields, nowMs: number): number {
  const base = session.position_seconds;
  const at = observedAtMs(session);
  if (at === null) return base;
  // A browser clock behind the server's would make the elapsed time negative.
  const elapsed = Math.min(Math.max(0, (nowMs - at) / 1000), MAX_EXTRAPOLATION_SECONDS);
  const estimate = base + elapsed;
  const duration = session.file_duration;
  if (duration == null || duration <= 0) return estimate;
  // Stop at the end of the file, but never pull back a position already past it.
  return Math.min(estimate, Math.max(base, duration));
}

/**
 * The estimated position of a live admin session, re-read once a second while
 * the session plays. Each server read replaces the anchor, so the estimate
 * only bridges the gap between reads.
 */
export function useLivePlaybackPosition(session: PositionFields): number {
  const [nowMs, setNowMs] = useState(() => Date.now());
  const live = observedAtMs(session) !== null;

  useEffect(() => {
    if (!live) return;
    const id = window.setInterval(() => setNowMs(Date.now()), TICK_MS);
    return () => window.clearInterval(id);
  }, [live]);

  return estimateLivePlaybackPosition(session, nowMs);
}
