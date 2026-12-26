/**
 * The server's clock, as far as TV responses have shown it. The guide and
 * every tune carry `server_time`; the difference to this device's clock when
 * the answer arrived places the now-line and times slot ends, so a device
 * whose clock is minutes off still shows what is on air.
 */
let offsetMs = 0;
const listeners = new Set<() => void>();

/** A smaller difference is how long the answer took, not the clocks being apart. */
const JITTER_MS = 250;

/** Records `server_time` minus the device's clock, from a response that just arrived. */
export function noteServerClockOffset(nextOffsetMs: number) {
  if (!Number.isFinite(nextOffsetMs) || Math.abs(nextOffsetMs - offsetMs) < JITTER_MS) return;
  offsetMs = nextOffsetMs;
  for (const listener of listeners) listener();
}

export function serverClockOffsetMs(): number {
  return offsetMs;
}

export function subscribeServerClock(listener: () => void): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}
