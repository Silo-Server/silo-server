/**
 * What a live channel's player does when it runs out of video.
 *
 * A browser goes on with the first bit that arrives. After a single hiccup that
 * is right. On a channel that is sent unevenly it is soon used up, and the
 * picture stops again and again. So the second time it stops within a few
 * minutes, the picture is held still until a few seconds are loaded, and plays
 * that much further behind live from then on.
 *
 * It is not a pause: the element keeps playing at speed 0, so nothing that
 * follows a pause of the viewer's own is set off.
 */
import type { LiveStalls } from "@/api/v2/tvLive";

/** Loaded ahead when a held picture goes on. */
export const REFILL_SECONDS = 5;
/** Held no longer than this. Longer, and people leave; and the player has to be free to mend what stopped it. */
export const REFILL_LIMIT_MS = 5_000;
/** A picture that stopped this recently is held when it stops again. */
const AGAIN_WITHIN_MS = 5 * 60_000;
/** With no rewind the channel holds its newest 24 seconds: past this, a hold would drop the picture out of them. */
const NO_REWIND_FURTHEST_SECONDS = 14;
/** A picture that stops for less than this has not stalled to anyone's eye. */
const STALL_COUNTS_MS = 250;

/** A piece of a stall to count: how much longer the picture stood still, and whether it is a new one. */
export interface Stalled {
  ms: number;
  isNew: boolean;
}

export const NO_STALLS: LiveStalls = { count: 0, ms: 0 };

/** A session's stalls in all, with one more piece: at most what the server takes, or it would refuse the heartbeat. */
export function withStall({ count, ms }: LiveStalls = NO_STALLS, piece: Stalled): LiveStalls {
  return {
    count: Math.min(count + (piece.isNew ? 1 : 0), 100_000),
    ms: Math.min(ms + piece.ms, 86_400_000),
  };
}

export class LiveRefill {
  private sinceMs: number | null = null;
  private toldMs = 0;
  /** When the last stall began that was long enough to count. */
  private lastMs: number | null = null;
  private holding = false;

  /** The picture ran out of video. `behindEnd` is how far it is from the playlist's end. */
  stopped(nowMs: number, windowSeconds: number, behindEnd: number) {
    if (this.sinceMs !== null) return;
    this.sinceMs = nowMs;
    this.toldMs = 0;
    const isAgain = this.lastMs !== null && nowMs - this.lastMs <= AGAIN_WITHIN_MS;
    this.holding = isAgain && (windowSeconds > 0 || behindEnd <= NO_REWIND_FURTHEST_SECONDS);
  }

  /**
   * Whether the picture is to stand still although some of it may have arrived.
   * `isPastHole` says that there is video, but not from where the picture is: it
   * would never be reached at speed 0.
   */
  holds(nowMs: number, loadedAhead: number, isPastHole = false): boolean {
    if (this.sinceMs === null || !this.holding) return false;
    if (isPastHole || loadedAhead >= REFILL_SECONDS || nowMs - this.sinceMs >= REFILL_LIMIT_MS)
      this.holding = false;
    return this.holding;
  }

  /** What the picture has stood still since this was last asked. A stall is counted while it lasts: the viewer may leave during it. */
  stalled(nowMs: number): Stalled | null {
    if (this.sinceMs === null) return null;
    const stood = Math.round(nowMs - this.sinceMs);
    if (stood < STALL_COUNTS_MS || stood === this.toldMs) return null;
    const piece = { ms: stood - this.toldMs, isNew: this.toldMs === 0 };
    this.toldMs = stood;
    this.lastMs = this.sinceMs;
    return piece;
  }

  /** The picture moves again, or the viewer did something else. */
  ended() {
    this.sinceMs = null;
    this.holding = false;
  }

  get active(): boolean {
    return this.sinceMs !== null;
  }
}
