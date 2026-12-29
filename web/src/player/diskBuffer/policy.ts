/** One segment of the stream, in player time. */
export interface Segment {
  /** Names the segment within its stream. Never its URL, which can carry a token. */
  key: string;
  start: number;
  end: number;
}

export interface StoredSegment extends Segment {
  bytes: number;
}

/** The share of the limit that media already watched keeps while the download needs room. */
const PAST_SHARE = 0.25;
/** This much past the playhead downloads at full speed; the rest is paced. */
const FULL_SPEED_SECONDS = 120;
/** The paced download runs at this many times playback speed. */
const PACED_SPEED = 4;

/** The first segment at or after the playhead that is not held, within `maxAheadSeconds`. */
export function nextSegment(
  segments: readonly Segment[],
  held: { has(key: string): boolean },
  playhead: number,
  maxAheadSeconds: number,
): Segment | null {
  for (const segment of segments) {
    if (segment.end <= playhead) continue;
    if (segment.start - playhead > maxAheadSeconds) return null;
    if (!held.has(segment.key)) return segment;
  }
  return null;
}

/**
 * What to delete so `bytes` more fit in `limit` for a segment starting at
 * `start`, or null when nothing may go. Media farthest behind the playhead goes
 * first, down to its share; then media farther ahead than the new segment,
 * farthest first.
 */
export function segmentsToEvict(
  stored: ReadonlyMap<string, StoredSegment>,
  playhead: number,
  start: number,
  bytes: number,
  limit: number,
): string[] | null {
  const all = [...stored.values()];
  const sum = (list: StoredSegment[]) => list.reduce((total, one) => total + one.bytes, 0);
  let excess = sum(all) + bytes - limit;
  if (excess <= 0) return [];
  const evicted: string[] = [];
  const past = all.filter((one) => one.end <= playhead).sort((a, b) => a.start - b.start);
  let pastBytes = sum(past);
  for (const one of past) {
    if (excess <= 0 || pastBytes <= limit * PAST_SHARE) break;
    evicted.push(one.key);
    pastBytes -= one.bytes;
    excess -= one.bytes;
  }
  const beyond = all
    .filter((one) => one.start > start && one.end > playhead)
    .sort((a, b) => b.start - a.start);
  for (const one of beyond) {
    if (excess <= 0) break;
    evicted.push(one.key);
    excess -= one.bytes;
  }
  return excess <= 0 ? evicted : null;
}

/**
 * How long to rest after a download. The pause falls between segments, never
 * inside one, so each download still measures the link's real speed.
 */
export function pauseAfterDownloadMs(
  segment: Segment,
  playhead: number,
  playbackRate: number,
  tookMs: number,
): number {
  if (segment.start - playhead < FULL_SPEED_SECONDS) return 0;
  const speed = PACED_SPEED * Math.max(1, playbackRate);
  return Math.max(0, ((segment.end - segment.start) / speed) * 1000 - tookMs);
}

/** Sorted ranges, joined where they touch or overlap. */
export function joinRanges(ranges: readonly (readonly [number, number])[]): [number, number][] {
  const joined: [number, number][] = [];
  for (const [start, end] of [...ranges].sort((a, b) => a[0] - b[0])) {
    const last = joined.at(-1);
    if (last && start <= last[1] + 0.1) last[1] = Math.max(last[1], end);
    else joined.push([start, end]);
  }
  return joined;
}
