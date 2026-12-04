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
  nextMissing(position: number): { start: number };
}

const owed = (entry: Entry) => entry.end - entry.start - entry.received;

/**
 * The first uncharged read that waits on a byte no request covers, in the order the reads were
 * made, and the range to abort for it. A read that overlaps a charged read shares its abort. A
 * stretch that serves the byte (current, with the byte between its frontier and its target) plans
 * the request in whichever slot frees: a stretch held at its range limit by ranges from before the
 * seek plans one more for a waiting read (`RangeReader.stuck()`). The victim was planned before
 * the latest seek, is in flight, and holds no byte a waiting read still needs; the one owing the
 * most bytes goes first, and ties go to the lower file offset. Null when no read qualifies.
 */
export function chooseVictim(state: ReclaimState): { victim: Entry; read: Demand } | null {
  const charged = [...state.demands].filter((d) => d.charged);
  for (const read of state.demands) {
    if (read.charged || charged.some((c) => c.position < read.end && read.position < c.end)) {
      continue;
    }
    const at = state.nextMissing(read.position).start;
    if (at >= read.end) continue;
    const served = state.stretches.some(
      (s) => !s.retired && s.seek === state.seeks && s.delivered <= at && at < s.target,
    );
    if (!served) continue;
    let victim: Entry | null = null;
    for (const entry of state.entries) {
      if (!reclaimable(state, entry)) continue;
      if (!victim || owed(entry) > owed(victim)) victim = entry;
    }
    if (victim) return { victim, read };
  }
  return null;
}

/**
 * An old range in flight, not yet aborted, whose unreceived bytes no waiting read needs. A range
 * from byte 0 stays: its stretch would ask for byte 0 again, which starts a play in the activity
 * log.
 */
function reclaimable(state: ReclaimState, entry: Entry): boolean {
  if (
    !entry.inFlight ||
    entry.controller.signal.aborted ||
    entry.seek === state.seeks ||
    entry.start === 0
  ) {
    return false;
  }
  const from = entry.start + entry.received;
  for (const demand of state.demands) {
    if (demand.position < entry.end && from < demand.end) return false;
  }
  return true;
}
