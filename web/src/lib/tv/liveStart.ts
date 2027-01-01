/**
 * The first seconds of a channel that a player begins on with next to nothing
 * in hand.
 *
 * A server that gives a channel in parts has a picture for the viewer as soon as
 * the source does, and a third of a second of it. Played at once, it would run
 * dry with the first part that comes a little late. So the first frame is shown
 * right away and stands for a moment, half a second at most, while more is
 * loaded. After that the picture stays close to the channel's end: it is given
 * in parts until enough is in hand to go by whole segments, as any other.
 */

/** With this much loaded the picture has nothing to wait for. */
export const START_SECONDS = 2;
/** The first frame stands no longer than this. */
export const START_HOLD_MS = 500;
/** Whole segments do once this much more than the longest of them is loaded: each is there only when it is over. */
const SPARE_SECONDS = 2;
/** And no sooner than with this much, for a segment longer than any before, which the player learns of late. */
const WHOLE_SEGMENTS_AT_SECONDS = 5;
/** With less than this, parts are needed again. */
const PARTS_BELOW_SECONDS = 1.5;
/**
 * With this much more in the playlist than is loaded, parts are given up unless this much
 * is made up for within this time.
 */
const BEHIND_SECONDS = 1;
const BEHIND_MS = 3_000;
/** Nor are parts for a connection that never gets further ahead: nothing that was played is dropped meanwhile. */
const PARTS_LIMIT_MS = 5 * 60_000;

/** Parts are loaded one after the other, and each lasts a quarter of a second. */
const NEAR_MS = 100;

/**
 * Whether the server answers fast enough for parts, by the quickest of the last
 * answers from its API: the page itself may come from nearer by. Over a longer way
 * each part comes too late for the next.
 */
export function isServerNear(): boolean {
  note(answers?.takeRecords() ?? []);
  return !waits.length || Math.min(...waits) <= NEAR_MS;
}

/** How long the last answers took. */
let waits: number[] = [];

function note(entries: PerformanceEntryList) {
  waits = [
    ...waits,
    ...(entries as PerformanceResourceTiming[])
      // One from the cache says nothing, nor does one whose times are withheld.
      .filter(
        ({ name, transferSize, requestStart }) =>
          name.includes("/api/v2/") && transferSize > 0 && requestStart > 0,
      )
      .map((entry) => entry.responseStart - entry.requestStart),
  ].slice(-30);
}

// The browser's own list of them stops at 250, soon after the page was opened.
const answers =
  typeof PerformanceObserver === "undefined"
    ? undefined
    : new PerformanceObserver((list) => note(list.getEntries()));
answers?.observe({ type: "resource", buffered: true });

export class LiveStart {
  private sinceMs: number | null = null;
  private over = false;

  /** The first frame is on screen. */
  shown(nowMs: number) {
    if (!this.over) this.sinceMs ??= nowMs;
  }

  /** Whether that frame is still to stand. Once let go, it stays so. */
  holds(nowMs: number, loadedAhead: number): boolean {
    if (this.sinceMs === null || this.over) return false;
    this.over = loadedAhead >= START_SECONDS || nowMs - this.sinceMs >= START_HOLD_MS;
    return !this.over;
  }

  /** The channel was set up anew under the player, and begins again. */
  again() {
    this.sinceMs = null;
    this.over = false;
  }
}

/** What a playlist says of its segments, as hls.js reads it. */
export interface Listed {
  targetduration: number;
  /** Set for a playlist with parts. */
  partTarget?: number;
  /** Set for a playlist that is held until there is more, which one for a quick start is. */
  canBlockReload?: boolean;
  fragments: { duration: number; relurl?: string }[];
  /** The segment that is still written, with the parts it has. */
  fragmentHint?: { duration: number };
}

/**
 * The longest segment a player has to reckon with. A playlist with parts has to
 * name one before anybody knows, and names the longest there could be. What it
 * lists says more: the segment that is still written is at least as long as it is
 * by now, and so is the first, which is listed in pieces (`part_000001_00.ts`). A name
 * without the second number is a whole one. One without parts that is held says it so too.
 */
export function longestSegment({
  targetduration,
  partTarget,
  canBlockReload,
  fragments,
  fragmentHint,
}: Listed) {
  if (!partTarget && !canBlockReload) return targetduration;
  let longest = Math.max(2, fragmentHint?.duration ?? 0);
  let first = 0;
  for (const { duration, relurl } of fragments) {
    if (relurl && /^part_\d+_/.test(relurl)) first += duration;
    else longest = Math.max(longest, duration);
  }
  return Math.ceil(Math.max(longest, first) - 0.1);
}

/** What a player has of a channel, in seconds of the picture's own time. */
export interface Loaded {
  /** Where the picture is. */
  at: number;
  /** How much is loaded from there on. */
  ahead: number;
  /** The playlist's end, and the length of its longest segment. */
  end: number;
  segment: number;
}

/**
 * Whether a player goes by parts: while it has little in hand, and as long as it
 * keeps up with them. Each is a request of its own. Over a connection that takes a
 * fifth of a second to answer, or on a slow device, whole segments come sooner.
 */
export class LiveParts {
  /** Where what is loaded and the playlist ended when it was behind, and when: null while it is not. */
  private behind: { loaded: number; end: number; atMs: number } | null = null;
  private sinceMs: number | null = null;
  private over = false;

  /** Whether it does from now on, that did or did not until now. */
  needed(goesByParts: boolean, nowMs: number, { at, ahead, end, segment }: Loaded): boolean {
    if (!goesByParts) {
      this.sinceMs = null;
      this.behind = null;
      return !this.over && ahead < PARTS_BELOW_SECONDS;
    }
    this.sinceMs ??= nowMs;
    if (nowMs - this.sinceMs >= PARTS_LIMIT_MS || !this.keepsUp(nowMs, at + ahead, end)) {
      this.over = true;
      return false;
    }
    return ahead < Math.max(segment + SPARE_SECONDS, WHOLE_SEGMENTS_AT_SECONDS);
  }

  /** The channel was set up anew under the player, and begins again. */
  again() {
    this.behind = null;
    this.sinceMs = null;
    this.over = false;
  }

  private keepsUp(atMs: number, loaded: number, end: number): boolean {
    const now = { loaded, end, atMs };
    if (end - loaded < BEHIND_SECONDS) this.behind = null;
    else if (!this.behind) this.behind = now;
    else if (atMs - this.behind.atMs >= BEHIND_MS) {
      // A channel can also send at once what it has, faster than any player loads it.
      // Loading faster than the picture plays is enough then.
      const added = Math.min(end - this.behind.end, (atMs - this.behind.atMs) / 1_000);
      if (loaded - this.behind.loaded < added + BEHIND_SECONDS) return false;
      this.behind = now;
    }
    return true;
  }
}
