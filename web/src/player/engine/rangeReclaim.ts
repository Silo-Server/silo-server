/**
 * Which range `RangeReader` aborts to free a slot for a read made after a seek. Pure: it reads
 * the reader's state and returns the victim and the read the abort is charged to.
 */
import type { Demand, Entry, Stretch } from "./rangeReader";

export interface ReclaimState {
  seeks: number;
  stretches: readonly Stretch[];
  entries: readonly Entry[];
  demands: ReadonlySet<Demand>;
  /** The most ranges one stretch holds in flight or landed ahead of a byte it misses. */
  maxOwn: number;
  nextMissing(position: number): { start: number };
  /** The stretch's count against `maxOwn`. */
  own(stretch: Stretch): number;
}

const owed = (entry: Entry) => entry.end - entry.start - entry.received;

/**
 * The first uncharged read that waits on a byte no request covers, in the order the reads were
 * made, and the range to abort for it. A read that overlaps a charged read shares its abort. A
 * stretch that serves the byte (current, with the byte between its frontier and its target) plans
 * the request. When every such stretch holds its own maximum, the victim is one of its own ranges
 * whose abort lowers its count, since a slot freed elsewhere would not admit the request.
 * Otherwise any old range will do. The victim was planned before the latest seek, is in flight,
 * and holds no byte a waiting read still needs; the one owing the most bytes goes first, and
 * ties go to the lower file offset. Null when no read qualifies.
 */
export function chooseVictim(state: ReclaimState): { victim: Entry; read: Demand } | null {
  const charged = [...state.demands].filter((d) => d.charged);
  for (const read of state.demands) {
    if (read.charged || charged.some((c) => c.position < read.end && read.position < c.end)) {
      continue;
    }
    const at = state.nextMissing(read.position).start;
    if (at >= read.end) continue;
    const serving = state.stretches.filter(
      (s) => !s.retired && s.seek === state.seeks && s.delivered <= at && at < s.target,
    );
    const roomy = serving.some((s) => state.own(s) < state.maxOwn);
    let victim: Entry | null = null;
    for (const entry of state.entries) {
      if (!reclaimable(state, entry)) continue;
      // Without a stretch that has room, only a range that stops counting for its stretch helps.
      if (!roomy && !(serving.includes(entry.stretch) && stopsCounting(entry))) continue;
      if (!victim || owed(entry) > owed(victim)) victim = entry;
    }
    if (victim) return { victim, read };
  }
  return null;
}

/** An old range in flight, not yet aborted, whose unreceived bytes no waiting read needs. */
function reclaimable(state: ReclaimState, entry: Entry): boolean {
  if (!entry.inFlight || entry.controller.signal.aborted || entry.seek === state.seeks) {
    return false;
  }
  const from = entry.start + entry.received;
  for (const demand of state.demands) {
    if (demand.position < entry.end && from < demand.end) return false;
  }
  return true;
}

/** True when aborting the range lowers its stretch's count: it goes or lies behind the frontier. */
function stopsCounting(entry: Entry): boolean {
  return entry.received === 0 || entry.start < entry.stretch.delivered;
}
