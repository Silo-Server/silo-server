import { useEffect, useState } from "react";

import { followPlayhead, playheadAt, type Playhead } from "./followPlayhead";
import type { PlayerSeek } from "./useAsk";
import type { PauseReceipt } from "./usePlayStarted";

/** A pause counts as a sustained pause after this long. */
export const PAUSE_HOLD_MS = 2_000;

/** "So far" is for a point at least this far in, in seconds. */
export const SO_FAR_FLOOR_SECONDS = 120;

/** The server stores "So far" at multiples of this many seconds. */
export const POINT_STEP_SECONDS = 30;

interface Pause {
  /** Tells this pause from the last one, for the hold timer. */
  id: number;
  /** The number the player gave the pause when it began; null until the player says. */
  owner: number | null;
  /** Where the playhead was when the pause began, until its report says where the video paused. */
  from: number;
  /** Where the pause's own report said the video paused; the first such report, never a later one. */
  anchor: number | null;
  /** The pause has lasted long enough. */
  held: boolean;
  /** The viewer closed the pause card. */
  dismissed: boolean;
}

/** A pause that has just started. */
const began = (id: number, from: number): Pause => ({
  id,
  from,
  owner: null,
  anchor: null,
  held: false,
  dismissed: false,
});

interface Tracker {
  key: string;
  wasPaused: boolean;
  nextId: number;
  /** The newest pause number a pause here took, so a number is never taken twice. */
  lastOwner: number;
  pause: Pause | null;
  point: number | null;
  playhead: Playhead;
}

interface PausePointOptions {
  /** Changes with the file playing: another file is another timeline. */
  resetKey: string;
  /** Whether the video is paused now. */
  paused: boolean;
  /** The number of the pause the player began last: the player numbers a pause before it sends the pause's report. */
  pauseId: number;
  /** Whether playback stands at the end of the media. */
  ended: boolean;
  /** The last report the server accepted, when it said the video was paused. */
  receipt: PauseReceipt | null;
  /** The last seek the player started. */
  seek: PlayerSeek | null;
  /** The playhead, in seconds from the start of the video. */
  currentTime: number;
  inRoom: boolean;
  /**
   * False while the player is minimized, where nothing is shown for a pause, and while a Watch Party
   * waits for everyone, which pauses the video by itself.
   */
  enabled: boolean;
}

/**
 * The point a viewer paused at, for the pause card and "So far".
 *
 * A pause starts when the video goes from playing to paused, and takes the
 * number the player gave it. Its point is the position of its own progress
 * report (the receipt with its number), once the server has accepted that
 * report and the pause has lasted two seconds. A receipt of another pause,
 * which can arrive late, and the reports that follow in the same pause (a
 * seek while paused, the periodic report) never move it. The point outlives
 * the pause, so what the viewer was shown stays until they pause somewhere
 * else.
 *
 * Reaching the end of the media is not a pause, though the video pauses itself
 * there just before it ends. The end drops that pause and its number, so a seek
 * back that leaves the video paused does not bring it back.
 *
 * Going back before the point drops the point and the pause in the same way (see
 * `followPlayhead`): what was shown for it tells of things after the new playhead.
 * So does minimizing the player, or a wait of the Watch Party, before the pause has a point.
 */
export function usePausePoint({
  resetKey,
  paused,
  pauseId,
  ended,
  receipt,
  seek,
  currentTime,
  inRoom,
  enabled,
}: PausePointOptions): {
  /** Whole seconds from the start of the video; null before the first sustained pause. */
  point: number | null;
  /** True while the pause that set the point goes on. */
  holding: boolean;
  /** True once the viewer closed the card of this pause. */
  dismissed: boolean;
  dismiss: () => void;
} {
  const [state, setState] = useState<Tracker>({
    key: resetKey,
    wasPaused: paused,
    nextId: 1,
    lastOwner: pauseId,
    pause: null,
    point: null,
    playhead: playheadAt(currentTime, seek),
  });

  // Derived during render, so no frame shows a point one step behind the pause.
  let next = state;
  if (next.key !== resetKey) {
    next = {
      key: resetKey,
      wasPaused: paused,
      nextId: next.nextId,
      lastOwner: pauseId,
      pause: null,
      point: null,
      playhead: playheadAt(currentTime, seek),
    };
  }
  if (next.wasPaused !== paused) {
    next = {
      ...next,
      wasPaused: paused,
      nextId: paused ? next.nextId + 1 : next.nextId,
      pause: paused ? began(next.nextId, currentTime) : null,
    };
  }
  if (ended && (next.pause || pauseId > next.lastOwner)) {
    next = { ...next, lastOwner: pauseId, pause: null };
  }
  // The place of what is shown, or about to be: the pause's own report may still be out.
  const pausedAt = next.pause ? (next.pause.anchor ?? next.pause.from) : 0;
  const upTo = Math.max(next.point ?? 0, pausedAt);
  const { playhead, behind } = followPlayhead(next.playhead, upTo, currentTime, seek, inRoom);
  if (playhead !== next.playhead) next = { ...next, playhead };
  if (behind) {
    // The last point can still be behind the playhead when a later pause is not.
    if (pausedAt > playhead.seen) next = { ...next, pause: null };
    if (next.point !== null && next.point > playhead.seen) next = { ...next, point: null };
  }
  if (!enabled && next.pause && !(next.pause.held && next.pause.anchor !== null)) {
    next = { ...next, pause: null };
  }
  // The number of a pause that was dropped is spent, even when the player gives it only now.
  if (next.pause === null && (paused || !enabled) && pauseId > next.lastOwner) {
    next = { ...next, lastOwner: pauseId };
  }
  if (next.pause && next.pause.owner === null && pauseId > next.lastOwner) {
    next = { ...next, lastOwner: pauseId, pause: { ...next.pause, owner: pauseId } };
  }
  if (next.pause && next.pause.anchor === null && receipt?.pauseId === next.pause.owner) {
    next = { ...next, pause: { ...next.pause, anchor: receipt.position } };
  }
  const own = next.pause?.held && next.pause.anchor !== null ? Math.floor(next.pause.anchor) : null;
  if (own !== null && own !== next.point) next = { ...next, point: own };
  if (next !== state) setState(next);

  const timerId = next.pause?.id;
  useEffect(() => {
    if (timerId === undefined) return;
    const timer = setTimeout(() => {
      setState((current) =>
        current.pause?.id === timerId
          ? { ...current, pause: { ...current.pause, held: true } }
          : current,
      );
    }, PAUSE_HOLD_MS);
    return () => clearTimeout(timer);
  }, [timerId]);

  return {
    point: next.point,
    holding: own !== null,
    dismissed: next.pause?.dismissed === true,
    dismiss: () =>
      setState((current) =>
        current.pause ? { ...current, pause: { ...current.pause, dismissed: true } } : current,
      ),
  };
}
