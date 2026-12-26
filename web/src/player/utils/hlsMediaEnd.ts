import type HlsType from "hls.js";
import type { BufferFlushedData, BufferFlushingData, Fragment, LevelDetails } from "hls.js";

// How much of a playlist's end may turn out to hold no media. An empty segment
// further from the end is left to hls.js: finishing there would skip a real
// part of the title and mark it watched.
const MAX_TAIL_SECONDS = 60;

const hasStreams = (frag: Fragment) => Object.values(frag.elementaryStreams).some(Boolean);

/** Whether a flush, of one source buffer or of all, takes some of `frag`. */
function isFlushed(frag: Fragment, { startOffset, endOffset, type }: BufferFlushingData) {
  const overlaps = (start: number, end: number) => start < endOffset && end > startOffset;
  // A gap has no streams left to look at. Only a combined buffer makes one.
  if (frag.gap) return (!type || type === "audiovideo") && overlaps(frag.start, frag.end);
  return Object.entries(frag.elementaryStreams).some(
    ([name, stream]) =>
      stream && (!type || type === name) && overlaps(stream.startPTS, stream.endPTS),
  );
}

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
) {
  let listedEnd: number | null = null;
  let shortened: LevelDetails | null = null;
  const appended = new Set<Fragment>();
  const flushing = new Set<Fragment>();
  const empty = new WeakSet<Fragment>();

  // The element's `buffered` can't answer this: it holds only what sound and
  // picture both cover, and either can end first. hls.js clears a segment's
  // streams when its media leaves the buffer. It also does that to a segment
  // that added nothing to `buffered`, such as an fMP4 one with a picture and no
  // sound, but marks that one as a gap and doesn't load it again.
  const isLoaded = (frag: Fragment) => appended.has(frag) && (frag.gap || hasStreams(frag));

  // Even once such a gap has left the buffer, hls.js skips it. It does load a
  // copy that isn't marked. Only the last segments can have one track alone.
  const reloadGaps = () => {
    const fragments = shortened?.fragments ?? [];
    for (let i = fragments.length - 1; i >= 0; i--) {
      const frag = fragments[i]!;
      if (!frag.gap || appended.has(frag) || empty.has(frag)) return;
      fragments[i] = Object.assign(Object.create(Object.getPrototypeOf(frag)), frag, {
        gap: false,
      });
    }
  };

  /**
   * Signals the end when the last segment was buffered before it was known to be
   * the last, which hls.js does not look at again. Call it as the playhead
   * moves, since a seek can skip the segments that were still missing.
   */
  const check = (): void => {
    if (!shortened || hls.bufferedToEnd) return;
    const { fragments } = shortened;
    const last = fragments.at(-1);
    if (!last || !isLoaded(last)) return;
    const position = video.currentTime;
    if (fragments.every((frag) => frag.end <= position || isLoaded(frag))) signalEnd();
  };

  return {
    /**
     * Drops `frag`, which hls.js found empty and marked as a gap, and all after
     * it from the playlist. hls.js then loads the segment before it if it has
     * to, and ends the stream itself once that one is buffered.
     */
    segmentEmpty(frag: Fragment | undefined): void {
      if (!frag?.gap || frag.type !== "main") return;
      empty.add(frag);
      const details = hls.levels[frag.level]?.details;
      if (!details || details.live) return;
      const index = details.fragments.findIndex((listed) => listed.sn === frag.sn);
      const last = details.fragments[index - 1];
      if (!last) return;
      listedEnd ??= details.edge;
      if (listedEnd - frag.start > MAX_TAIL_SECONDS) return;
      details.fragments.length = index;
      details.endSN = last.sn;
      last.endList = true;
      shortened = details;
      reloadGaps();
    },

    /** Call it for every buffered segment: a seek back can reopen the stream. */
    segmentBuffered(frag: Fragment): void {
      flushing.delete(frag);
      // hls.js reports an empty segment as buffered too.
      if (!frag.gap || !empty.has(frag)) appended.add(frag);
      check();
    },

    /**
     * Forgets what hls.js is about to remove. The end would otherwise be
     * signalled, and take effect, after the removal.
     */
    bufferFlushing(flush: BufferFlushingData): void {
      for (const frag of appended) {
        if (!isFlushed(frag, flush)) continue;
        appended.delete(frag);
        flushing.add(frag);
      }
      reloadGaps();
    },

    /** Takes back what hls.js kept, since it won't load that again. */
    bufferFlushed({ type }: BufferFlushedData): void {
      for (const frag of flushing) {
        if (frag.elementaryStreams[type]) appended.add(frag);
        else if (hasStreams(frag)) continue;
        flushing.delete(frag);
      }
      check();
    },

    /** The buffer is gone, as when hls.js recovers from a media error. */
    mediaDetached(): void {
      appended.clear();
      flushing.clear();
      reloadGaps();
    },

    check,
  };
}
