/**
 * Where a live channel's picture is, and what the timeline under it shows.
 *
 * A playlist tells its end in steps: it grows by a segment each time it is
 * loaded, while the picture and the channel itself move on every instant.
 * Anything measured against the playlist's end as last read therefore saws
 * by a segment's length. `LiveEdge` reads the end as it is now, so "how far
 * behind live" is one steady number.
 */

/**
 * How a viewer is kept at live, for a playlist whose segments are up to
 * `target` seconds long (its target duration). A playlist's end moves a
 * whole segment at a time, so every distance here grows with the segment:
 * numbers that suit 2-second segments leave a player of 6-second ones with
 * nothing loaded ahead, and running slow most of the time.
 *
 * At a target of 2 these are the numbers the player had as constants.
 */
export interface LiveFollow {
  /**
   * "Live" is this far before the playlist's end, as hls.js joins it: the
   * playlist's own hold-back, or three target durations.
   */
  delay: number;
  /** Closer to the end than this, the picture is slowed a little, until it is `slowUntil` from it. */
  slowBelow: number;
  slowUntil: number;
  /**
   * With this much loaded ahead of the picture, it is not slowed however
   * close to the end it is: being close only matters when little is loaded.
   * A first viewer joins a channel two segments from its end, closer than
   * the delay, and would otherwise run slow for most of their first minute.
   */
  slowFloor: number;
  /** Further from the end than this, it is sped up a little, until it is `fastUntil` from it. */
  fastAbove: number;
  fastUntil: number;
  /** Further than this, it is moved to live, unless it can catch up (`isLost`). */
  lost: number;
  /**
   * A viewer following live is left alone while this close to the live
   * point (the player speeds up only past it), so a viewer who resumes this
   * close is at live too.
   */
  tolerance: number;
  /** With no rewind, a pause that left the picture further behind live than this says that it picks up at live. */
  tooFar: number;
}

const SLOW_FLOOR = (t: number) => Math.max(1.5, t / 2);

/** The longest segment the rules are scaled for. */
const MAX_TARGET_SECONDS = 60;

/** `holdBack` is the distance from its end the playlist itself asks for, which stands over the usual one. */
export function liveFollow(target: number, holdBack?: number): LiveFollow {
  // A playlist that claims segments of an hour is not taken at its word.
  const t = Number.isFinite(target) && target > 0 ? Math.min(target, MAX_TARGET_SECONDS) : 2;
  const usual = 3 * t;
  const delay = holdBack ? Math.max(t + 1, holdBack) : usual;
  // A source that sends in bursts moves the playlist's end by a whole burst
  // at a time. How much further back its playlist asks to play is how far that
  // is, and a picture that much further from the end is where it should be.
  const burst = Math.max(0, delay - usual);
  // Between loads a follower is from `delay - t` to `delay` from the end as
  // last read: half a second closer than that is too close.
  const slowBelow = delay - t - 0.5;
  const fastAbove = Math.max(12, delay + t + 2 + burst);
  const tolerance = fastAbove - delay;
  return {
    delay,
    slowBelow,
    // Each nudge ends further from where it began than the segment the
    // distance saws by, or it would end and begin again with every segment.
    slowUntil: slowBelow + Math.max(3, t + 1),
    slowFloor: SLOW_FLOOR(t),
    fastAbove,
    fastUntil: fastAbove - Math.max(3.5, t + 1.5),
    lost: Math.max(20, delay + 2 * t + 4 + burst),
    tolerance,
    tooFar: tolerance + 4,
  };
}

/** Further behind than this, a picture would take too long to catch up. */
const CATCH_UP_SECONDS = 90;

/**
 * Whether a picture this far from the playlist's end is to be moved to live. A source can
 * send a minute at once when it is opened, and the playlist's end is then far off though
 * the picture never stopped: one with enough loaded plays a little faster instead, and
 * skips nothing.
 */
export const isLost = ({ lost, slowFloor }: LiveFollow, behindEnd: number, loadedAhead: number) =>
  behindEnd > lost && (loadedAhead < slowFloor || behindEnd > CATCH_UP_SECONDS);

/** The live delay before any playlist is in: that of 2-second segments. */
export const LIVE_DELAY_SECONDS = liveFollow(2).delay;
/** A move that ends this close to live goes to live. */
export const SNAP_TO_LIVE_SECONDS = 2;
/** A window shorter than this is no timeline worth dragging: the bar is shown full and fixed. */
export const MIN_WINDOW_SECONDS = 30;
/** While the picture plays, the distance behind live is steady; a reading this far off is a real change. */
const STEADY_SECONDS = 1.5;
/** How long a reading of the playlist's end counts toward where the end is now. */
const EDGE_MEMORY_MS = 90_000;

/** The playlist as last read: its first second, its end, a segment's length. */
export interface LivePlaylist {
  start: number;
  end: number;
  segment: number;
  /** How far before its end the playlist itself says to play, when it does. */
  holdBack?: number;
}

/** How a viewer is kept at live on this playlist; before any is in, as on 2-second segments. */
export const followOf = (list: LivePlaylist | null) =>
  liveFollow(list?.segment ?? 2, list?.holdBack);

/** The playlist's end as it stands now, between one load of the playlist and the next. */
export class LiveEdge {
  // What each load said the end was, less the clock's reading then.
  private offsets: { seconds: number; atMs: number }[] = [];
  private last: LivePlaylist | null = null;

  /**
   * The playlist was read. A reading with the same end as the last says
   * nothing new. `nowMs` is from a clock that only runs forward.
   */
  note(list: LivePlaylist, nowMs: number) {
    if (this.last && this.last.end === list.end) {
      this.last = list;
      return;
    }
    // A timeline that starts over (a stream set up anew) keeps nothing of the old one.
    if (this.last && list.end < this.last.end) this.offsets = [];
    this.last = list;
    this.offsets.push({ seconds: list.end - nowMs / 1000, atMs: nowMs });
    while (this.offsets.length > 1 && nowMs - this.offsets[0]!.atMs > EDGE_MEMORY_MS)
      this.offsets.shift();
  }

  reset() {
    this.offsets = [];
    this.last = null;
  }

  /**
   * The end now. The load that came soonest after its segment was published
   * is the best reading, so the largest of the last minute and a half is
   * kept: a player reads the playlist now sooner, now later after a segment,
   * and drifts between the two over many loads. It never
   * runs more than two segments (or a burst, where the source sends in
   * bursts) past what was last read: a channel whose source has stalled is
   * not growing.
   */
  end(nowMs: number): number | null {
    if (!this.last || this.offsets.length === 0) return null;
    const now = nowMs / 1000 + Math.max(...this.offsets.map((offset) => offset.seconds));
    const ahead = Math.max(2 * this.last.segment, this.last.holdBack ?? 0);
    return Math.min(Math.max(now, this.last.end), this.last.end + ahead);
  }
}

/** Where the stream can be played now, on the playlist's own timeline. */
export interface LivePosition {
  /** The earliest second the viewer may go back to: inside the playlist and inside the session's window. */
  earliest: number;
  /** Where "live" plays, as a place to seek to: a few seconds before the playlist's end as last read. */
  live: number;
  /** The live point now, which runs on between loads of the playlist. */
  liveNow: number;
  /** The playlist's end as last read. */
  end: number;
  at: number;
  /** How far before the playlist's end "live" is, for this playlist's segments. */
  delay: number;
}

export function livePosition(
  list: LivePlaylist,
  endNow: number | null,
  at: number,
  windowSeconds: number,
): LivePosition {
  const { delay } = followOf(list);
  const live = Math.max(list.start, list.end - delay);
  // One segment in from the playlist's start, which is the next to go.
  const earliest =
    windowSeconds > 0
      ? Math.min(live, Math.max(list.start + list.segment, list.end - windowSeconds))
      : live;
  const liveNow = Math.max(live, (endNow ?? list.end) - delay);
  return { earliest, live, liveNow, end: list.end, at, delay };
}

/**
 * Where a viewer who has gone back is, for a stream that takes over from
 * theirs. Kept as a time of day: each stream counts its own seconds.
 */
export class LeftPlace {
  private place: { channelId: string; atMs: number } | null = null;

  /** `behind` is how far behind live they are, in seconds; null while they follow live. */
  note(channelId: string, behind: number | null) {
    this.place = behind === null ? null : { channelId, atMs: Date.now() - behind * 1_000 };
  }

  /** How far behind live that place is by now. It is given once. */
  take(channelId: string): number | null {
    const { place } = this;
    this.place = null;
    return place?.channelId === channelId ? (Date.now() - place.atMs) / 1_000 : null;
  }
}

/** What the timeline shows, in seconds behind live. */
export interface LiveTimelineView {
  /** The viewer follows live: the thumb is at the end and stays there. */
  atLive: boolean;
  /** How far behind live the picture is; 0 at live. */
  behind: number;
  /** How far back the viewer can go now. */
  available: number;
  /** The whole bar: the session's window, which does not change as the playlist fills. */
  span: number;
  /** Whether the bar can be dragged at all. */
  seekable: boolean;
  canBack: boolean;
  canForward: boolean;
}

export const AT_LIVE: LiveTimelineView = {
  atLive: true,
  behind: 0,
  available: 0,
  span: 1,
  seekable: false,
  canBack: false,
  canForward: false,
};

export function liveTimelineView(
  now: LivePosition | null,
  following: boolean,
  windowSeconds: number,
): LiveTimelineView {
  const seekable = windowSeconds >= MIN_WINDOW_SECONDS;
  const span = Math.max(1, windowSeconds - (now?.delay ?? LIVE_DELAY_SECONDS));
  if (!now) return { ...AT_LIVE, atLive: following, span, seekable };
  const available = Math.min(span, Math.max(0, now.liveNow - now.earliest));
  const behind = following ? 0 : Math.min(span, Math.max(0, now.liveNow - now.at));
  // A viewer at live goes back from the live point, or from the picture when it trails that.
  const from = following ? Math.min(now.live, now.at) : now.at;
  return {
    atLive: following,
    behind,
    available,
    span,
    seekable,
    canBack: seekable && from - now.earliest >= 1,
    canForward: seekable && !following,
  };
}

/**
 * The distance behind live to show. While the picture plays it does not
 * change, so a reading under a second or so off the last one is the edge's
 * own unevenness and is not shown; a paused picture falls behind every second.
 */
export function steadyBehind(shown: number | null, next: number, playing: boolean): number {
  if (shown === null || !playing) return next;
  return Math.abs(next - shown) < STEADY_SECONDS ? shown : next;
}

/**
 * Whether two readings show the same. With the controls hidden, how much the
 * channel holds is not looked at: it grows every second while a playlist fills.
 */
export function sameLiveView(a: LiveTimelineView, b: LiveTimelineView, visible: boolean): boolean {
  return (
    a.atLive === b.atLive &&
    a.behind === b.behind &&
    a.span === b.span &&
    a.seekable === b.seekable &&
    a.canBack === b.canBack &&
    a.canForward === b.canForward &&
    (!visible || Math.round(a.available) === Math.round(b.available))
  );
}
