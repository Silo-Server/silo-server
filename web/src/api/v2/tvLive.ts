/**
 * Live channel sessions: a live channel plays through a session the server
 * makes for one player, not through a library file. The session's
 * `master_url` carries its grant in the path: it is a bearer address and is
 * never logged or shown.
 */
import type { ProfileRequestContextSnapshot } from "@/api/client";

import { v2 } from "./request";
import type { components } from "./schema";

export type TVLiveSession = components["schemas"]["TVLiveSession"];
export type TVLiveSessionStart = components["schemas"]["TVLiveSessionStart"];
export type TVLiveEndReason = NonNullable<TVLiveSession["end_reason"]>;

/** How often a session's picture stopped to wait for more, and for how long in all. */
export interface LiveStalls {
  count: number;
  ms: number;
}

interface Call {
  /** The profile the session belongs to: a session is stopped as the profile that started it. */
  profileContext?: ProfileRequestContextSnapshot;
  signal?: AbortSignal;
}

export function startTVLiveSession(
  channelId: string,
  body: TVLiveSessionStart,
  { profileContext, signal }: Call = {},
): Promise<TVLiveSession> {
  return v2("POST /api/v2/tv/channels/{channel_id}/session", {
    path: { channel_id: channelId },
    body,
    profileContext,
    signal,
  });
}

/**
 * A session as it is now. With `waitSeconds`, one that is starting is answered
 * once it no longer is, or after that long; only for a server that takes it.
 */
export function readTVLiveSession(
  sessionId: string,
  waitSeconds?: number,
  { profileContext, signal }: Call = {},
): Promise<TVLiveSession> {
  return v2("GET /api/v2/tv/sessions/{session_id}", {
    path: { session_id: sessionId },
    query: waitSeconds ? { wait_seconds: waitSeconds } : undefined,
    profileContext,
    signal,
  });
}

/** Says the player is still watching and answers the session as it is now. */
export function heartbeatTVLiveSession(
  sessionId: string,
  paused: boolean,
  /** Totals since the session began; only for a server that takes them. */
  stalls: LiveStalls | undefined,
  { profileContext, signal }: Call = {},
): Promise<TVLiveSession> {
  return v2("POST /api/v2/tv/sessions/{session_id}/heartbeat", {
    path: { session_id: sessionId },
    body: {
      is_paused: paused,
      ...(stalls && { stall_count: stalls.count, stalled_ms: Math.round(stalls.ms) }),
    },
    profileContext,
    signal,
  });
}

/**
 * Stops a session; one already gone is not an error. `keepalive` lets the
 * request outlive the page, for a tab that is closing.
 */
export async function stopTVLiveSession(
  sessionId: string,
  { profileContext, keepalive = false }: Call & { keepalive?: boolean } = {},
): Promise<void> {
  await v2("DELETE /api/v2/tv/sessions/{session_id}", {
    path: { session_id: sessionId },
    profileContext,
    keepalive,
  });
}
