import type HlsType from "hls.js";
import type {
  BufferCreatedData,
  BufferFlushedData,
  BufferFlushingData,
  Fragment,
  LevelDetails,
} from "hls.js";

// How much of a playlist's end may turn out to hold no media. An empty segment
// further from the end is left to hls.js: finishing there would skip a real
// part of the title and mark it watched.
const MAX_TAIL_SECONDS = 60;

interface Removal {
  type: string;
  start: number;
  end: number;
}

// hls.js reports a failed removal without its range. It does one at a time.
const isDone = (removal: Removal, { type, start, end, error }: BufferFlushedData) =>
  removal.type === type && (!!error || (removal.start === start && removal.end === end));

/**
 * Ends an hls.js stream whose playlist outlasts its media.
 *
 * The server lists segments up to a file's stored duration and answers those
 * past the real end with a segment that holds no media. hls.js never counts
 * such a segment as the end of the stream, so the element would wait at the
 * last frame forever.
 */
export function createHlsMediaEnd(
  hls: Pick<HlsType, "levels" | "bufferedToEnd">,
  video: Pick<HTMLVideoElement, "currentTime">,
  signalEnd: () => void,
  removeFrom: (startOffset: number, type: BufferFlushingData["type"]) => void,
) {
  let listedEnd: number | null = null;
  let shortened: LevelDetails | null = null;
  let buffers: string[] = [];
  let removals: Removal[] = [];
  // The latest report for each buffer that no removal here was waiting for.
  const unmatched = new Map<string, BufferFlushedData>();
  // The element's `buffered` can't tell what is loaded: it holds only what sound
  // and picture both cover, and either can end first.
  const loaded = new Set<Fragment>();
  const empty = new WeakSet<Fragment>();

  /** Forgets segments that left the buffer, given the range a flush removed. */
  const forget = (start = 0, end = 0) => {
    for (const frag of loaded) {
      // hls.js clears a segment's streams once any of its media is gone. A gap
      // has none to begin with: hls.js marks a segment as one when it added
      // nothing to `buffered`, such as an fMP4 one with a picture and no sound.
      const gone = frag.gap
        ? frag.start < end && frag.end > start
        : !Object.values(frag.elementaryStreams).some(Boolean);
      if (gone) loaded.delete(frag);
    }
  };

  // Even once a gap has left the buffer, hls.js skips it. It does load a copy
  // that isn't marked, but only if that doesn't come with the retries so far.
  const reloadGaps = () => {
    shortened?.fragments.forEach((frag, index, fragments) => {
      if (!frag.gap || loaded.has(frag) || empty.has(frag)) return;
      fragments[index] = Object.assign(Object.create(Object.getPrototypeOf(frag)), frag, {
        gap: false,
        stats: null,
        elementaryStreams: null,
      });
    });
  };

  /**
   * Signals the end once all from the playhead on is loaded. Call it as the
   * playhead moves, since a seek can skip the segments that were still missing.
   */
  const check = (): void => {
    // A signal given before a queued removal would take effect after it, when
    // the buffer may have a hole.
    if (!shortened || hls.bufferedToEnd || removals.length > 0) return;
    const { fragments } = shortened;
    const last = fragments.at(-1);
    if (!last || !loaded.has(last)) return;
    const position = video.currentTime;
    if (fragments.every((frag) => frag.end <= position || loaded.has(frag))) signalEnd();
  };

  return {
    /** Call it when hls.js has made its source buffers, which start empty. */
    buffersCreated({ tracks }: BufferCreatedData): void {
      buffers = Object.keys(tracks);
      removals = [];
    },

    /**
     * Drops `frag`, which hls.js found empty and marked as a gap, and all after
     * it from the playlist. hls.js then loads the segment before it if it has
     * to. It isn't told that this one is the last, because it would signal the
     * end itself then, also with a removal under way.
     */
    segmentEmpty(frag: Fragment | undefined): void {
      if (!frag?.gap || frag.type !== "main") return;
      empty.add(frag);
      const level = hls.levels[frag.level];
      const details = level?.details;
      if (!details || details.live) return;
      const index = details.fragments.findIndex((listed) => listed.sn === frag.sn);
      const last = details.fragments[index - 1];
      if (!last) return;
      listedEnd ??= details.edge;
      if (listedEnd - frag.start > MAX_TAIL_SECONDS) return;
      details.fragments.length = index;
      details.endSN = last.sn;
      shortened = details;
      level.fragmentError = 0;
      reloadGaps();
    },

    /** Call it for every buffered segment: a seek back can reopen the stream. */
    segmentBuffered(frag: Fragment): void {
      // hls.js reports an empty segment as buffered too.
      if (!frag.gap || !empty.has(frag)) {
        loaded.add(frag);
        // hls.js counts every gap as an error, and after two it doesn't mark an
        // empty segment as a gap at once. This one has media.
        const level = hls.levels[frag.level];
        if (frag.gap && level) level.fragmentError = 0;
      }
      forget();
      check();
    },

    /** Call it when hls.js queues a removal, from one source buffer or all. */
    bufferFlushing({ type, startOffset, endOffset }: BufferFlushingData): void {
      for (const name of type ? [type] : buffers) {
        const removal = { type: name, start: startOffset, end: endOffset };
        // One that hls.js refused at once was reported just before this event. A
        // report is used up here: the next removal in this turn has its own.
        const report = unmatched.get(name);
        unmatched.delete(name);
        if (!report || !isDone(removal, report)) removals.push(removal);
      }
      // After an empty fMP4 segment hls.js can place what it loads again more
      // than a second early. What stayed behind the removal would then come
      // after a hole, and Chromium never ends past one.
      const ahead = endOffset > Math.max(startOffset, video.currentTime);
      if (shortened && ahead && endOffset < Infinity) removeFrom(endOffset, type);
    },

    /**
     * Call it when a removal is done or has failed, which hls.js reports for
     * each source buffer. A browser can remove media by itself as well.
     */
    bufferFlushed(report: BufferFlushedData): void {
      forget(report.start, report.end);
      reloadGaps();
      const done = removals.findIndex((removal) => isDone(removal, report));
      if (done >= 0) {
        removals.splice(done, 1);
        check();
        return;
      }
      // Not the time to check: if this one was refused at once, its event is
      // still to come and can bring a removal from the other buffer.
      unmatched.set(report.type, report);
      queueMicrotask(() => unmatched.clear());
    },

    /** The buffer is gone, as when hls.js recovers from a media error. */
    mediaDetached(): void {
      removals = [];
      loaded.clear();
      reloadGaps();
    },

    check,
  };
}
