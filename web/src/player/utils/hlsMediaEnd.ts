import type HlsType from "hls.js";
import type {
  BufferCreatedData,
  BufferFlushedData,
  BufferFlushingData,
  FragLoadedData,
  Fragment,
  InitPTSFoundData,
  LevelDetails,
} from "hls.js";

// The server sets this to 1 on a segment past the end of the media
// (StreamEndHeader in internal/playback/past_end_segment.go).
export const STREAM_END_HEADER = "X-Silo-Stream-End";

export function hasStreamEndMarker(networkDetails: unknown): boolean {
  // hls.js loads segments with XMLHttpRequest.
  const request = networkDetails as Partial<XMLHttpRequest> | null;
  return request?.getResponseHeader?.(STREAM_END_HEADER) === "1";
}

// How much of a playlist's end may turn out to hold no media. Further from the
// end the server's mark is left alone: if it were ever wrong, finishing there
// would skip a real part of the title and mark it watched.
const MAX_TAIL_SECONDS = 60;

// How often hls.js is given a removed gap again before all is loaded up to the
// end. Loading it can lead to the next removal: hls.js goes back for a keyframe
// that way, and only the mark on a gap has it stop.
const MAX_GAP_RELOADS = 10;

type TimeOffset = InitPTSFoundData["timestampOffsets"][number];
const seconds = ({ baseTime, timescale }: TimeOffset) => baseTime / timescale;

type SourceBufferName = NonNullable<BufferFlushingData["type"]>;

// Where a removal starts that takes nothing: hls.js reports one past the end of
// the media as done without touching the buffer.
const NOWHERE = Infinity;

/**
 * Ends an hls.js stream whose playlist outlasts its media.
 *
 * The server lists segments up to a file's stored duration and answers those
 * past the real end with a segment that holds no media and is marked as the
 * end. hls.js never counts such a segment as the end of the stream, so the
 * element would wait at the last frame forever. An empty segment without the
 * mark is a gap, which hls.js steps over.
 */
export function createHlsMediaEnd(
  hls: Pick<
    HlsType,
    "levels" | "bufferedToEnd" | "hasEnoughToStart" | "startPosition" | "startLoad"
  >,
  video: Pick<HTMLVideoElement, "buffered" | "currentTime" | "seeking">,
  signalEnd: () => void,
  queueRemoval: (removal: BufferFlushingData) => void,
) {
  let listedEnd: number | null = null;
  // Where the playlist had each segment before hls.js moved any.
  let listedStarts: Map<Fragment["sn"], number> | null = null;
  let timeOffset: TimeOffset | null = null;
  // The segment last loaded, if the server marked it as past the end.
  let markedEnd: Fragment | null = null;
  let shortened: LevelDetails | null = null;
  let buffers: SourceBufferName[] = [];
  // How many removals each buffer still has queued.
  const removals = new Map<SourceBufferName, number>();
  // The element's `buffered` can't tell what is loaded: it holds only what sound
  // and picture both cover, and either can end first.
  const loaded = new Set<Fragment>();
  // The segments that had no media when they were last loaded.
  const empty = new WeakSet<Fragment>();
  // The numbers of the gaps before the end that hls.js was given once more.
  const retried = new Set<Fragment["sn"]>();
  // The gaps that were loaded and left the buffer. hls.js skips them.
  const removedGaps = new Set<Fragment>();
  // How often each was given to hls.js again since the end was last signalled.
  const reloads = new Map<Fragment["sn"], number>();
  // While `buffered` is empty: the earlier segment being `loading` so that
  // playback can start at `to`, and where the playhead was left meanwhile. It is
  // `moved` there, or hls.js was told to load.
  let detour: {
    loading: Fragment["sn"] | null;
    from: number;
    to: number;
    moved: boolean;
  } | null = null;
  // Whether `buffered` has held anything since the source buffers were made.
  let started = false;

  /** Forgets segments that left the buffer, given the range a flush removed. */
  const forget = (start = 0, end = 0) => {
    for (const frag of loaded) {
      // hls.js clears a segment's streams once any of its media is gone. A gap
      // has none to begin with: hls.js marks a segment as one when it added
      // nothing to `buffered`, such as an fMP4 one with a picture and no sound.
      const gone = frag.gap
        ? frag.start < end && frag.end > start
        : !Object.values(frag.elementaryStreams).some(Boolean);
      if (gone) remove(frag);
    }
  };

  const remove = (frag: Fragment) => {
    loaded.delete(frag);
    if (frag.gap) removedGaps.add(frag);
  };

  // hls.js skips a gap, even once it has left the buffer. It does load a copy
  // that isn't marked, but only if that doesn't come with the retries so far.
  const unmarkedCopy = (frag: Fragment) =>
    Object.assign(Object.create(Object.getPrototypeOf(frag)), frag, {
      gap: false,
      stats: null,
      elementaryStreams: null,
    });

  // With picture and sound in one source buffer, a segment with only one of them
  // is a gap to hls.js. With two buffers a gap that was loaded is one where
  // hls.js looks for a keyframe, and the mark has to stay.
  const gapsHoldMedia = () => buffers.includes("audiovideo");

  const reloadGaps = () => {
    if (!gapsHoldMedia()) return;
    shortened?.fragments.forEach((frag, index, fragments) => {
      const count = reloads.get(frag.sn) ?? 0;
      if (!removedGaps.has(frag) || count >= MAX_GAP_RELOADS) return;
      reloads.set(frag.sn, count + 1);
      removedGaps.delete(frag);
      fragments[index] = unmarkedCopy(frag);
    });
  };

  // There is nothing to wait for in a gap that was empty again when hls.js last
  // loaded it, nor in one that hls.js skips from now on.
  const isSettled = (frag: Fragment) =>
    loaded.has(frag) || empty.has(frag) || removedGaps.has(frag);

  const settledFrom = (position: number, fragments: Fragment[]) =>
    fragments.every((frag) => frag.end <= position || isSettled(frag));

  /** Whether the playhead is right where it was moved, and no later seek changed that. */
  const isMoved = () =>
    detour !== null && detour.moved && Math.abs(video.currentTime - detour.from) < 0.001;

  /** Where playback is to go on: at the playhead, unless it isn't there yet. */
  const target = () => {
    const { currentTime, seeking } = video;
    if (detour) {
      // It may have played on a little, but not during a seek. Anything else was
      // the viewer.
      const left = seeking ? isMoved() : Math.abs(currentTime - detour.from) < 0.5;
      if (left) return detour.to;
      detour = null;
    }
    // The playhead is at 0 until hls.js has made its first seek, also after it
    // recovered from a media error.
    return started || currentTime > 0 ? currentTime : hls.startPosition;
  };

  /**
   * Has hls.js load an earlier segment, for a start at `to` where only picture
   * or only sound is left. With nothing of the other in an fMP4 stream's one
   * source buffer, `buffered` stays empty and the element never starts. Once it
   * holds any of both, the browser stretches the shorter one to the end.
   */
  const loadEarlier = (fragments: Fragment[], to: number) => {
    const last = fragments.length - 1;
    let back = 1;
    while (back < last && isSettled(fragments[last - back]!)) back *= 2;
    const earlier = fragments[Math.max(0, last - back)]!;
    if (isSettled(earlier) || detour?.loading === earlier.sn) return;
    // hls.js then loads what is at the playhead. Before, it has to be told. The
    // place is an odd one, so that it tells this seek from the viewer's.
    const moved = hls.hasEnoughToStart;
    if (moved) video.currentTime = (earlier.start + earlier.end) / 2 + 0.0137;
    else hls.startLoad(earlier.start, true);
    detour = { loading: earlier.sn, from: video.currentTime, to, moved };
  };

  // Not later, also if more is missing or being removed: hls.js goes on at the
  // playhead now, and so does the viewer.
  const endDetour = (end: number) => {
    const position = target();
    if (detour) video.currentTime = Math.min(position, end);
    detour = null;
  };

  /**
   * Moves the playhead over a gap once the end is signalled. If only sound or
   * only picture comes after the gap, Chromium doesn't stop in front of it, as
   * hls.js needs to step over it: the clock runs on to the end with no picture,
   * and the element never ends.
   */
  const skipGap = (fragments: Fragment[]) => {
    const { buffered, currentTime, seeking } = video;
    const inGap = fragments.some(
      (frag) => empty.has(frag) && frag.start <= currentTime && currentTime < frag.end,
    );
    if (!inGap || seeking) return;
    for (let index = 0; index < buffered.length; index++) {
      if (buffered.end(index) < currentTime) continue;
      if (buffered.start(index) > currentTime) video.currentTime = buffered.start(index);
      return;
    }
  };

  /**
   * Signals the end once all from the playhead on is loaded. Call it as the
   * playhead moves, since a seek can skip the segments that were still missing.
   */
  const check = (): void => {
    const nothingBuffered = video.buffered.length === 0;
    if (!nothingBuffered) started = true;
    const last = shortened?.fragments.at(-1);
    if (!shortened || !last) return;
    if (detour && !nothingBuffered) endDetour(last.end);
    // A signal given before a queued removal would take effect after it, when
    // the buffer may have a hole.
    if (removals.size > 0) return;
    const { fragments } = shortened;
    if (hls.bufferedToEnd) return skipGap(fragments);
    if (!(loaded.has(last) || removedGaps.has(last))) return;
    const position = target();
    if (nothingBuffered) {
      // Otherwise hls.js still loads what is missing there, as after a seek back.
      if (settledFrom(position, fragments)) loadEarlier(fragments, position);
      return;
    }
    if (!settledFrom(position, fragments)) return;
    // hls.js has nothing left to load, so these didn't lead to more removals.
    for (const { sn } of loaded) reloads.delete(sn);
    signalEnd();
  };

  return {
    /** Call it when hls.js has made its source buffers, which start empty. */
    buffersCreated({ tracks }: BufferCreatedData): void {
      buffers = Object.keys(tracks) as SourceBufferName[];
      removals.clear();
      started = false;
      detour = null;
    },

    /**
     * Call it when hls.js takes a new time offset from an fMP4 segment, which it
     * does when the segment's own times are a second or more off its place. But
     * it moves what follows a short segment up to that one's end, so the place
     * can be what is wrong. All that is loaded later would then be off as well.
     */
    timeOffsetFound({ frag, timestampOffsets }: InitPTSFoundData): void {
      const found = timestampOffsets[frag.cc];
      const details = hls.levels[frag.level]?.details;
      if (frag.type !== "main" || !found || !details || details.live) return;
      listedStarts ??= new Map(details.fragments.map(({ sn, start }) => [sn, start]));
      const moved = (listedStarts.get(frag.sn) ?? frag.start) - frag.start;
      if (timeOffset && moved >= 1) {
        const change = seconds(found) - seconds(timeOffset);
        // hls.js itself goes by this object.
        if (Math.abs(change - moved) < 1) Object.assign(found, timeOffset);
      }
      timeOffset = found;
    },

    /** Call it for every loaded segment, before hls.js reports it as empty. */
    segmentLoaded({ frag, networkDetails }: FragLoadedData): void {
      if (frag.type !== "main") return;
      empty.delete(frag);
      removedGaps.delete(frag);
      markedEnd = hasStreamEndMarker(networkDetails) ? frag : null;
    },

    /**
     * Drops `frag`, which hls.js found empty, and all after it from the
     * playlist if the server marked it as past the end. hls.js then loads the
     * segment before it if it has to. It isn't told that this one is the last,
     * because it would signal the end itself then, also with a removal under
     * way.
     *
     * Gaps right before the end have hls.js load them once more, since they may
     * have media after all. One that is empty again goes too: hls.js can't end
     * on a gap.
     */
    segmentEmpty(frag: Fragment | undefined): void {
      if (!frag || frag.type !== "main") return;
      const marked = markedEnd?.sn === frag.sn;
      // hls.js doesn't mark every one as a gap, such as one that soon follows
      // another, and doesn't always load that again either.
      empty.add(frag);
      const level = hls.levels[frag.level];
      const details = level?.details;
      if (!details || details.live) return;
      const { fragments } = details;
      if (!marked && (details !== shortened || fragments.at(-1)?.sn !== frag.sn)) return;
      listedEnd ??= details.edge;
      const tailStart = listedEnd - MAX_TAIL_SECONDS;
      if (frag.start < tailStart) return;
      if (marked) {
        const kept = fragments.filter((it) => it.start < frag.start).length;
        if (kept === 0) return;
        fragments.length = kept;
      }
      const lastIsGap = (sentAgain: boolean, index: number) => {
        const last = fragments[index];
        if (!last || !empty.has(last) || last.start < tailStart) return false;
        return retried.has(last.sn) === sentAgain;
      };
      while (fragments.length > 1 && lastIsGap(true, fragments.length - 1)) fragments.pop();
      for (let index = fragments.length - 1; lastIsGap(false, index); index--) {
        const gap = fragments[index]!;
        retried.add(gap.sn);
        fragments[index] = unmarkedCopy(gap);
      }
      details.endSN = fragments.at(-1)!.sn;
      shortened = details;
      level.fragmentError = 0;
      reloadGaps();
    },

    /** Call it for every buffered segment: a seek back can reopen the stream. */
    segmentBuffered(frag: Fragment): void {
      // hls.js reports an empty segment as buffered too.
      if (!empty.has(frag)) loaded.add(frag);
      // hls.js counts every gap as an error, and after two it doesn't mark an
      // empty segment as a gap at once. This one has media, or was loaded again
      // with the next one.
      const level = hls.levels[frag.level];
      const expected = retried.has(frag.sn) || (gapsHoldMedia() && loaded.has(frag));
      if (level && frag.gap && expected) level.fragmentError = 0;
      // It has to be asked for again if it leaves the buffer before it helped.
      if (detour?.loading === frag.sn) detour.loading = null;
      forget();
      check();
    },

    /**
     * Call it when hls.js queues a removal, from one source buffer or all.
     *
     * The report that a removal is done can't be told from others: hls.js and
     * the browser also make room by themselves, maybe in the same range, and a
     * failure comes without a range. So one that takes nothing is queued right
     * behind it. Each buffer does its operations in order, and hls.js puts its
     * own removals first, so once that one is reported the real one is over.
     */
    bufferFlushing({ type, startOffset }: BufferFlushingData): void {
      if (startOffset === NOWHERE) return;
      // A removal from a buffer the stream doesn't have, such as sound in a file
      // without any, fails at once, and so would the one queued behind it.
      const names = type ? buffers.filter((name) => name === type) : buffers;
      // hls.js may report the first at once, before the second is queued.
      for (const name of names) removals.set(name, (removals.get(name) ?? 0) + 1);
      for (const name of names)
        queueRemoval({ type: name, startOffset: NOWHERE, endOffset: NOWHERE });
    },

    /** Call it when hls.js reports a removal, also one that failed. */
    bufferFlushed({ type, start, end }: BufferFlushedData): void {
      if (start !== NOWHERE) {
        forget(start, end);
        reloadGaps();
        return;
      }
      const left = (removals.get(type) ?? 0) - 1;
      if (left > 0) removals.set(type, left);
      else removals.delete(type);
      check();
    },

    /** The buffer is gone, as when hls.js recovers from a media error. */
    mediaDetached(): void {
      removals.clear();
      // What was being loaded is dropped, and hls.js starts anew.
      detour = null;
      loaded.forEach(remove);
      reloadGaps();
    },

    /**
     * Call it when a seek starts, and `check` once hls.js has dealt with it. The
     * event comes late, so one for an earlier seek of the viewer can find the
     * playhead already moved here. Only the place tells whose seek counts.
     */
    seeking(): void {
      if (!isMoved()) detour = null;
    },

    check,
  };
}
