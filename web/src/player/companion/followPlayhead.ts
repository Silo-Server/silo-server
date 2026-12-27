import type { PlayerSeek } from "./useAsk";

/** The video may settle this far from where a seek was headed, so a smaller move back is not one. */
const SETTLE_SECONDS = 2;

/** What a text shown for one place in the file knows of the playhead since. */
export interface Playhead {
  /** The last seek of the player's that was checked. */
  seek: PlayerSeek | null;
  /** The furthest the playhead has been, up to the text's place. A replay starts it again where it lands. */
  seen: number;
  /** Where the companion's own replay is headed, until it arrives. */
  replayTo: number | null;
}

/** The playhead of a text that is now shown for the place `at`. */
export const playheadAt = (at: number, seek: PlayerSeek | null): Playhead => ({
  seek,
  seen: at,
  replayTo: null,
});

/**
 * Whether the playhead went back before `upTo`, the place a text is shown for: the text would then
 * tell of things to come. The viewer's own seek there counts whatever its size. In a Watch Party a
 * move back that no seek of this player explains is someone else's; elsewhere it is a stream that
 * starts again, which shows its beginning for a moment. A replay the companion started keeps the
 * text. Returns the same playhead when nothing changes, as it does while the video plays on past
 * `upTo`.
 */
export function followPlayhead(
  last: Playhead,
  upTo: number,
  currentTime: number,
  seek: PlayerSeek | null,
  inRoom: boolean,
): { playhead: Playhead; behind: boolean } {
  let { replayTo } = last;
  if (seek !== last.seek && seek) {
    if (!seek.replay && seek.to < upTo) {
      return { playhead: playheadAt(seek.to, seek), behind: true };
    }
    replayTo = seek.replay ? seek.to : null;
  }
  if (!inRoom || !Number.isFinite(currentTime)) {
    return { playhead: seek === last.seek ? last : { ...last, seek, replayTo }, behind: false };
  }
  const at = Math.min(currentTime, upTo);
  const furthest = Math.min(last.seen, upTo);
  const arrived = replayTo !== null && Math.abs(currentTime - replayTo) <= SETTLE_SECONDS;
  if (!arrived && furthest - at > SETTLE_SECONDS) {
    return { playhead: playheadAt(at, seek), behind: true };
  }
  const seen = arrived ? at : Math.max(furthest, at);
  if (arrived) replayTo = null;
  const same = seek === last.seek && seen === last.seen && replayTo === last.replayTo;
  return { playhead: same ? last : { seek, seen, replayTo }, behind: false };
}
