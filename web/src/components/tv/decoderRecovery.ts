import type HlsType from "hls.js";

/**
 * How near a damaged segment the picture is when it stops for it: the decoder
 * works ahead, so mostly a little before.
 */
const NEAR_SECONDS = 1;
/** How far into a segment the picture goes on, to be past its very first picture. */
const INTO_SEGMENT_SECONDS = 0.1;
/** The decoder is set up anew this often, and then the session is asked. */
const TRIES_IN_SPAN = 5;
/**
 * For the picture of HEVC only once: the next stop within the span is taken
 * for a decoder that can't play it. Two damaged segments in a row are one
 * place, since a loss can reach over the end of a segment.
 */
const HEVC_TRIES_IN_SPAN = 1;
/** A viewer who goes back into a damaged place stops there each time, and that says nothing new. */
const RETURNS_IN_SPAN = 20;
const TRY_SPAN_MS = 60_000;

/** What went wrong: the picture, or only the sound. */
export type Failed = "picture" | "sound";

/** A damaged place in the stream: a segment, or two in a row. */
interface Place {
  failed: Failed;
  /** The first moment at which a stop is put down to it. */
  from: number;
  /** Where the segment after it begins. */
  until: number;
}

/**
 * Brings the picture back after the browser's decoder stopped at a damaged
 * place, as Chrome's does for good where a source dropped for less than a
 * second. The decoder is set up anew and the picture goes on from where it
 * was; when it stops at the same place again, from the segment after it.
 * HEVC has one try, so it goes past the place at once.
 *
 * A viewer at live can be so close to the end that there is no segment after
 * the damaged one yet. The last picture then stays until the playlist lists
 * one (`listed`).
 *
 * Setting the decoder up anew leaves the video element paused and at 0. That
 * is never the viewer's doing: `goOn` plays on, unless they had paused.
 */
export function decoderRecovery(
  video: HTMLVideoElement,
  hls: Pick<
    HlsType,
    "recoverMediaError" | "startLoad" | "pauseBuffering" | "startPosition" | "latestLevelDetails"
  >,
  goOn: () => void,
  isHevc: () => boolean,
) {
  let tries: { when: number; failed: Failed; isReturn: boolean }[] = [];
  let places: Place[] = [];
  /** The place to go past, once there is a segment after it. */
  let waiting: { place: Place; at: number; isReset: boolean } | null = null;

  const setUp = (at: number, isReset: boolean, past: boolean) => {
    if (!isReset) hls.recoverMediaError();
    // Set while the element holds nothing, this is where it starts. Before
    // the first frame there is no place yet, and the playlist gives it.
    if (at > 0) video.currentTime = at;
    // Loaded from there as well: hls.js would begin with the damaged segment.
    if (at > 0 && past) hls.startLoad(at);
    goOn();
  };
  /** A decoder begins at the start of a segment, so anywhere in the damaged one would stop it again. */
  const goPast = (place: Place, at: number, isReset: boolean) => {
    // Segments shift a little against each other as they are read.
    const next = hls.latestLevelDetails?.fragments.find(({ start }) => start > place.until - 0.5);
    waiting = next ? null : { place, at, isReset };
    if (next) setUp(next.start + INTO_SEGMENT_SECONDS, isReset, true);
    // Only the playlist is read on: what is loaded now would go to a decoder that is gone.
    else hls.pauseBuffering();
  };

  return {
    /**
     * False once this was tried too often in a short time. `isReset` says that
     * hls.js has set the decoder up anew by itself.
     */
    recover(failed: Failed = "picture", isReset = false): boolean {
      if (waiting) {
        // Still the same stop, noticed by hls.js too.
        waiting.isReset ||= isReset;
        hls.pauseBuffering();
        return true;
      }
      const when = performance.now();
      tries = tries.filter((earlier) => when - earlier.when < TRY_SPAN_MS);
      const alike = tries.filter((earlier) => earlier.failed === failed);
      const once = failed === "picture" && isHevc();
      // After a reset by hls.js the element is at 0, and hls.js has the place:
      // 0 as well on a channel that has only just begun, or -1 with no playlist yet.
      const at = video.currentTime || hls.startPosition;
      const known = places.find(
        (place) => place.failed === failed && at >= place.from && at <= place.until + NEAR_SECONDS,
      );
      const isReturn = known !== undefined && at < known.until;
      if (once) {
        // Stopped again right where it went on: the next segment is damaged
        // too. With no error there is only no picture, wherever it goes on.
        const isNextToo = known !== undefined && Boolean(isReset || video.error);
        const news = alike.filter((earlier) => !earlier.isReturn).length;
        const tooOften = isReturn
          ? alike.length >= RETURNS_IN_SPAN
          : news >= HEVC_TRIES_IN_SPAN + (isNextToo ? 1 : 0);
        if (tooOften) return false;
      } else if (alike.length >= TRIES_IN_SPAN) return false;
      tries.push({ when, failed, isReturn });

      const damaged = hls.latestLevelDetails?.fragments
        .filter(({ start }) => start <= at + NEAR_SECONDS)
        .at(-1);
      const from = Math.min(at, damaged?.start ?? at) - NEAR_SECONDS;
      const until = damaged?.end ?? at + NEAR_SECONDS;
      const place = known ?? { failed, from, until };
      if (!known && at >= 0) places.push(place);
      if (!isReturn) place.until = until;
      if (at >= 0 && (once || known)) goPast(place, at, isReset);
      else setUp(at, isReset, false);
      return true;
    },
    /** The stream is loaded anew, with a decoder of its own and other times: there is nothing to go past. */
    reloaded() {
      waiting = null;
      places = [];
    },
    /** Whether the next segment is waited for. */
    waits: () => waiting !== null,
    /** The playlist was read again. */
    listed() {
      if (!waiting) return;
      const { place, at, isReset } = waiting;
      // The viewer went elsewhere meanwhile.
      if (Math.abs(video.currentTime - at) > NEAR_SECONDS && video.currentTime > 0) {
        waiting = null;
        setUp(video.currentTime, isReset, true);
      } else goPast(place, at, isReset);
    },
  };
}
