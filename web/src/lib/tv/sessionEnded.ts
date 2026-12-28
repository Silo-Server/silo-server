/**
 * `tv.session_ended` from the events channel: the server ended one of this
 * profile's live sessions for a reason other than the player's own stop. A
 * hint to stop at once; a player that misses it learns the same from its
 * next heartbeat.
 */
type SessionEndedListener = (sessionId: string, reason: string) => void;
const listeners = new Set<SessionEndedListener>();

export function onTVSessionEnded(listener: SessionEndedListener) {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

/** Called by the events channel's handler for each such event. */
export function tellTVSessionEnded(sessionId: string, reason: string) {
  for (const listener of listeners) listener(sessionId, reason);
}
