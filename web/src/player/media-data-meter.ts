import { MAX_PROBE_KBPS, MIN_PROBE_KBPS } from "./probe-meter";

/**
 * The least receiving time a request needs to count toward the plan's
 * throughput. A short request on a warm connection, such as one HLS segment,
 * arrives at the connection's burst rate, which can be twice what the link
 * sustains.
 */
const MIN_THROUGHPUT_SAMPLE_MS = 1_000;
/**
 * A completed media segment counts toward post-stall headroom when it is at
 * least this large and its own receiving span, first byte to last, is at
 * least MIN_HEADROOM_SEGMENT_MS: a shorter span is clock quantization.
 */
export const MIN_HEADROOM_SEGMENT_BYTES = 262_144;
const MIN_HEADROOM_SEGMENT_MS = 10;
/**
 * Segment headroom needs this many counted segments, receiving for at least
 * MIN_HEADROOM_UNION_MS together (overlapping time counted once).
 */
export const MIN_HEADROOM_SEGMENTS = 8;
const MIN_HEADROOM_UNION_MS = 100;
/** Continuous stall-free playing time required before emitting headroom. */
export const MIN_HEADROOM_CLEAN_PLAYED_MS = 120_000;
/** Short segments arrive at burst rate, so their rate counts at 0.4x (4 / 10, in integers). */
const HEADROOM_BURST_NUMERATOR = 4;
const HEADROOM_BURST_DENOMINATOR = 10;

/**
 * The length of the union of `spans`, sorted in place by start. A long plan
 * keeps thousands of segment requests, so the count is one pass over the
 * sorted spans.
 */
function coveredMs(spans: [number, number][]): number {
  spans.sort((a, b) => a[0] - b[0]);
  let ms = 0;
  let end = -Infinity;
  for (const [first, last] of spans) {
    if (last <= end) continue;
    ms += last - Math.max(first, end);
    end = last;
  }
  return ms;
}

/** How a request is doing: its bytes so far and when its first one arrived. */
export interface MediaRequestProgress {
  bytes: number;
  first: number;
  /** The request ended, completed or not; it is read no more. */
  done: boolean;
}

/**
 * What a player sees of one plan's media requests: video and audio segments,
 * or the reads of a progressive file, never subtitles. It answers when media
 * data last arrived, for the outage rule, and the rate the plan's long
 * requests received data at, for plan_summary `throughput_kbps` and a
 * lowering's `observed_throughput_kbps` (docs/design/2026-10-17-buffering-quality.md,
 * Playback samples). Times are `performance.now()` milliseconds.
 */
export class MediaDataMeter {
  private dataAt: number;
  private requests = new Map<unknown, { bytes: number; spans: [number, number][] }>();
  private cleanRequests = new Map<unknown, { bytes: number; spans: [number, number][] }>();
  private cleanRequestBaseline = new Map<
    unknown,
    { bytes: number; lastKnownEnd: number; anchorAt: number; anchored: boolean }
  >();
  private recoveryResetAt = -Infinity;
  private cleanSegmentBytes = 0;
  private cleanSegmentSpans: [number, number][] = [];
  private cleanSegmentCount = 0;
  private watched = new Map<unknown, () => MediaRequestProgress>();

  /** Until its first byte, silence counts from `startedAt`, when the plan's loading began. */
  constructor(startedAt: number) {
    this.dataAt = startedAt;
  }

  /**
   * `request` has received `bytes` in all, the first of them at `first` and
   * the latest at `last`. A request reports again as more arrives. `spans` is
   * the time it was receiving, as `[first, last]` pairs; without it the
   * request was receiving from `first` to `last`. The browser engine's striped read
   * reports as one request with its spans, so the time between its ranges
   * is not receiving time.
   */
  received(
    request: unknown,
    bytes: number,
    first: number,
    last: number,
    spans: [number, number][] = [[first, last]],
  ) {
    if (bytes <= 0) return;
    this.requests.set(request, { bytes, spans });
    if (this.recoveryResetAt === -Infinity) {
      this.cleanRequests.set(request, { bytes, spans });
    } else {
      let anchor = this.cleanRequestBaseline.get(request);
      if (!anchor) {
        if (first >= this.recoveryResetAt) {
          this.cleanRequests.set(request, { bytes, spans });
        } else {
          // A request that started before the reset but reported after it
          // carries pre-reset bytes in its first cumulative report; anchor
          // recovery accounting to this post-reset byte/time checkpoint.
          this.cleanRequestBaseline.set(request, {
            bytes,
            lastKnownEnd: latestSpanEnd(spans),
            anchorAt: Math.max(this.recoveryResetAt, last),
            anchored: true,
          });
        }
      } else {
        if (
          !anchor.anchored &&
          spans.some(([start, end]) => start < anchor!.anchorAt && end > anchor!.lastKnownEnd)
        ) {
          // Batched progress reports (e.g. engine 250 ms coalescing) can arrive
          // after resetRecovery carrying bytes received just before the reset;
          // re-anchor once to a post-reset checkpoint instead of counting those
          // pre-reset bytes over a clipped post-reset span.
          anchor = {
            bytes,
            lastKnownEnd: latestSpanEnd(spans),
            anchorAt: Math.max(anchor.anchorAt, last),
            anchored: true,
          };
          this.cleanRequestBaseline.set(request, anchor);
          this.cleanRequests.delete(request);
        } else {
          const cleanBytes = bytes - anchor.bytes;
          const cleanSpans: [number, number][] = [];
          for (const [start, end] of spans) {
            if (end <= anchor.anchorAt) continue;
            cleanSpans.push([Math.max(start, anchor.anchorAt), end]);
          }
          if (cleanBytes > 0 && cleanSpans.length > 0) {
            this.cleanRequests.set(request, { bytes: cleanBytes, spans: cleanSpans });
          }
        }
      }
    }
    this.dataAt = Math.max(this.dataAt, last);
  }

  /** Records one completed main media segment (e.g. HLS fragment) for post-stall headroom. */
  completedSegment(bytes: number, first: number, last: number) {
    if (bytes < MIN_HEADROOM_SEGMENT_BYTES || last - first < MIN_HEADROOM_SEGMENT_MS) return;
    if (first < this.recoveryResetAt) return;
    this.cleanSegmentBytes += bytes;
    this.cleanSegmentSpans.push([first, last]);
    this.cleanSegmentCount += 1;
    this.dataAt = Math.max(this.dataAt, last);
  }

  /**
   * Starts the recovery tallies over, segments and sustained requests alike,
   * when the clean window does: what arrived before `now` no longer counts.
   */
  resetRecovery(now: number) {
    this.lastDataAt(now);
    this.recoveryResetAt = now;
    this.cleanRequests.clear();
    this.cleanRequestBaseline.clear();
    for (const [request, entry] of this.requests) {
      this.cleanRequestBaseline.set(request, {
        bytes: entry.bytes,
        lastKnownEnd: latestSpanEnd(entry.spans),
        anchorAt: now,
        anchored: false,
      });
    }
    this.cleanSegmentBytes = 0;
    this.cleanSegmentSpans = [];
    this.cleanSegmentCount = 0;
  }

  /**
   * Follows a request whose progress is read rather than reported, as hls.js
   * fills in a fragment's stats while it loads. Data a read finds arrived by
   * the time of that read.
   */
  watch(request: unknown, progress: () => MediaRequestProgress) {
    this.watched.set(request, progress);
  }

  /** When media data last arrived, after reading the requests it follows. */
  lastDataAt(now: number): number {
    for (const [request, progress] of this.watched) {
      const { bytes, first, done } = progress();
      if (bytes > (this.requests.get(request)?.bytes ?? 0))
        this.received(request, bytes, first, now);
      if (done) this.watched.delete(request);
    }
    return this.dataAt;
  }

  /**
   * The rate the requests that spent at least a second receiving got their
   * data at, with time in which several were receiving counted once; capped
   * at 1,000,000 kbps. Only receiving time counts: a request's time is the
   * union of its spans. Undefined when nothing counts or the rate is under the
   * 100 kbps a measurement needs.
   */
  throughputKbps(now: number): number | undefined {
    this.lastDataAt(now);
    return sustainedThroughput(this.requests);
  }

  /**
   * Conservative post-stall link headroom once `cleanPlayedMs` reaches
   * MIN_HEADROOM_CLEAN_PLAYED_MS, from what arrived since the clean window
   * began: the higher of the sustained (>= 1 s) throughput and the segment
   * rate, floor(0.4 * bytes * 8 / union_ms) over the counted segments,
   * clamped to 100..1,000,000.
   */
  headroomKbps(now: number, cleanPlayedMs: number): number | undefined {
    if (cleanPlayedMs < MIN_HEADROOM_CLEAN_PLAYED_MS) return undefined;
    this.lastDataAt(now);
    const sustained = sustainedThroughput(this.cleanRequests);
    let segments: number | undefined;
    const ms = coveredMs([...this.cleanSegmentSpans]);
    if (this.cleanSegmentCount >= MIN_HEADROOM_SEGMENTS && ms >= MIN_HEADROOM_UNION_MS) {
      const kbps = Math.floor(
        (this.cleanSegmentBytes * 8 * HEADROOM_BURST_NUMERATOR) / (ms * HEADROOM_BURST_DENOMINATOR),
      );
      segments = Math.min(Math.max(kbps, MIN_PROBE_KBPS), MAX_PROBE_KBPS);
    }
    if (sustained === undefined) return segments;
    if (segments === undefined) return sustained;
    return Math.max(sustained, segments);
  }
}

function latestSpanEnd(spans: readonly [number, number][]): number {
  let maxEnd = -Infinity;
  for (const [, end] of spans) {
    if (end > maxEnd) maxEnd = end;
  }
  return maxEnd;
}

function sustainedThroughput(
  requests: Map<unknown, { bytes: number; spans: [number, number][] }>,
): number | undefined {
  let bytes = 0;
  const spans: [number, number][] = [];
  for (const { spans: own, bytes: received } of requests.values()) {
    if (coveredMs([...own]) < MIN_THROUGHPUT_SAMPLE_MS) continue;
    bytes += received;
    spans.push(...own);
  }
  const ms = coveredMs(spans);
  if (ms < MIN_THROUGHPUT_SAMPLE_MS) return undefined;
  const kbps = Math.min(Math.floor((bytes * 8) / ms), MAX_PROBE_KBPS);
  return kbps >= MIN_PROBE_KBPS ? kbps : undefined;
}
