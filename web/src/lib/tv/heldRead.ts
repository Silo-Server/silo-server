/**
 * Reads of a session that is starting. A server that can holds the answer until there is
 * something to tell. Any other answers at once, and is asked every second.
 */
import type { TVLiveSession } from "@/api/v2/tvLive";

import {
  HELD_READ_MS,
  type Held,
  type LiveSessionDeps,
  START_POLL_MS,
  START_WAIT_SECONDS,
} from "./liveSessionRules";

/** Whether the server is asked to hold the next read of it. */
function isHeld(deps: LiveSessionDeps, { refusesHeld, session }: Held) {
  return !refusesHeld && session.state === "starting" && (deps.holdsReads?.() ?? false);
}

/** How long until it is read again. */
export const nextReadMs = (deps: LiveSessionDeps, mine: Held) =>
  isHeld(deps, mine) && !mine.notHeld ? 0 : START_POLL_MS;

/** Reads it. The answer of the read before, when that still waits for one, is given up. */
export async function readStarting(deps: LiveSessionDeps, mine: Held): Promise<TVLiveSession> {
  const askedAtMs = deps.now();
  const held = isHeld(deps, mine);
  mine.reading?.abort();
  const { signal } = (mine.reading = new AbortController());
  try {
    const next = await deps.read(mine.session.id, held ? START_WAIT_SECONDS : undefined, signal);
    // Nothing is asked in a loop: one that answers at once is asked every second.
    if (!signal.aborted) mine.notHeld = deps.now() - askedAtMs < HELD_READ_MS;
    return next;
  } catch (error) {
    // A server older than the one that said so refuses a read that is to be held: every one.
    if (held && !signal.aborted) mine.refusesHeld = true;
    throw error;
  }
}
