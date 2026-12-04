/**
 * How `RangeReader` counts a stretch's ranges against its limit, and which range it aborts to free
 * a slot for a read made after a seek. Pure: these read the reader's state.
 */
import type { Demand, Entry, Stretch } from "./rangeReader";

export interface ReclaimState {
  seeks: number;
  stretches: readonly Stretch[];
  entries: readonly Entry[];
  demands: ReadonlySet<Demand>;
  /** The most ranges one stretch holds in flight or landed ahead of it (`ownRanges()`). */
  maxOwn: number;
  nextMissing(position: number): { start: number };
}

/**
 * A landed entry its stretch will still read: past both its next missing byte and its furthest
 * read. One the reads have moved past no longer counts, so a hole under a range that never ends
 * cannot hold the stretch's count, or the store, for good.
 */
export function ahead(entry: Entry): boolean {
  return entry.start >= entry.stretch.delivered && entry.end > entry.stretch.read;
}

/** The stretch's own ranges in flight or landed ahead of it. */
export function ownRanges(entries: readonly Entry[], stretch: Stretch): number {
  let own = 0;
  for (const entry of entries) {
    if (entry.stretch === stretch && (entry.inFlight || ahead(entry))) own++;
  }
  return own;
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
    const roomy = serving.some((s) => ownRanges(state.entries, s) < state.maxOwn);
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

/**
 * An old range in flight, not yet aborted, whose unreceived bytes no waiting read needs. A current
 * stretch's range from byte 0 that has sent nothing stays: the stretch would ask for byte 0 again,
 * and the server's activity log starts a play for a range from byte 0.
 */
function reclaimable(state: ReclaimState, entry: Entry): boolean {
  if (!entry.inFlight || entry.controller.signal.aborted || entry.seek === state.seeks) {
    return false;
  }
  const from = entry.start + entry.received;
  if (from === 0 && entry.stretch.seek === state.seeks) return false;
  for (const demand of state.demands) {
    if (demand.position < entry.end && from < demand.end) return false;
  }
  return true;
}

/** True when aborting the range lowers its stretch's count: it goes, or what it keeps is behind. */
function stopsCounting(entry: Entry): boolean {
  const kept = entry.start + entry.received;
  return (
    entry.received === 0 || entry.start < entry.stretch.delivered || kept <= entry.stretch.read
  );
}
