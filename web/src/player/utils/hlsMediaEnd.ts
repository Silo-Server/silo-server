import type HlsType from "hls.js";
import type { Fragment, LevelDetails } from "hls.js";
import { bufferedAheadSeconds } from "./mediaTimeline";

// How much of a playlist's end may turn out to hold no media. An empty segment
// further from the end is left to hls.js: finishing there would skip a real
// part of the title and mark it watched.
const MAX_TAIL_SECONDS = 60;

// Buffered ranges and segment times can differ by a frame.
const END_TOLERANCE_SECONDS = 0.1;

const hasPicture = ({ elementaryStreams: streams }: Fragment) =>
  Boolean(streams.video ?? streams.audiovideo);

// hls.js clears a segment's streams when its media leaves the buffer, and keeps
// its times.
const isLoaded = (frag: Fragment) => hasPicture(frag) || Boolean(frag.elementaryStreams.audio);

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
  video: Pick<HTMLVideoElement, "buffered" | "currentTime">,
  signalEnd: () => void,
) {
  let listedEnd: number | null = null;
  let shortened: LevelDetails | null = null;

  return {
    /**
     * Drops `frag`, which hls.js found empty and marked as a gap, and all after
     * it from the playlist. hls.js then loads the segment before it if it has
     * to, and ends the stream itself once that one is buffered.
     */
    segmentEmpty(frag: Fragment | undefined): void {
      if (!frag?.gap || frag.type !== "main") return;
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
    },

    /**
     * Signals the end when the last segment was buffered before it was known to
     * be the last, which hls.js does not look at again. Call it after every
     * buffered segment, since a seek back can reopen the stream, and as the
     * playhead moves, since it may have to pass a hole first.
     */
    check(): void {
      if (!shortened || hls.bufferedToEnd) return;
      const { fragments } = shortened;
      const last = fragments.at(-1);
      if (!last || !isLoaded(last)) return;
      const position = video.currentTime;
      const ahead = fragments.filter((frag) => frag.end > position);
      if (!ahead.every(isLoaded)) return;
      // Sound can run past the picture, in the same segment or, after a seek
      // there, in segments of its own. `buffered` holds only what both cover.
      const picture = ahead.filter(hasPicture).at(-1);
      const pictureEnd = picture?.minEndPTS ?? picture?.endPTS ?? position;
      const bufferedTo = position + bufferedAheadSeconds(video.buffered, position);
      if (bufferedTo >= pictureEnd - END_TOLERANCE_SECONDS) signalEnd();
    },
  };
}
