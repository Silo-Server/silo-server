/**
 * The engine's playback clock. With audio, the clock is the audio itself:
 * the worklet reports which media time it rendered at which context time, and
 * the clock reads that mapping at the context time reaching the speakers now.
 * Without audio it runs from performance.now().
 */

export interface AudioAnchor {
  contextTime: number;
  mediaTime: number;
  advancing: boolean;
  /** The rate audio played at from this anchor on; the clock's own rate when absent. */
  rate?: number;
}

/**
 * Context seconds of anchors kept, more than any output device's latency.
 */
const ANCHOR_HISTORY_SECONDS = 1;

export class EngineClock {
  /** Null while running from wall time: no audio, or audio that has ended. */
  private audible: (() => number) | null;
  /**
   * Recent anchors, newest last. The audio reaching the speakers was rendered
   * a while ago, possibly at a rate since changed or before a stop, so the
   * clock reads from the newest anchor at or before the audible context time.
   */
  private history: AudioAnchor[] = [];
  /**
   * Set while the newest anchor is a stop: its media time, and the audible
   * context time and `performance.now()` when it arrived.
   */
  private stopped: { mediaTime: number; audible: number; at: number } | null = null;
  private lastReading = 0;
  private wallBase = 0;
  private wallStartedAt: number | null = null;
  private rate = 1;

  constructor(
    private readonly audioSource: (() => number) | null,
    private origin: number,
  ) {
    this.audible = audioSource;
    this.lastReading = origin;
    this.wallBase = origin;
  }

  /** Restarts the clock at a new position (a seek), paused. */
  reset(position: number): void {
    this.audible = this.audioSource;
    this.origin = position;
    this.history = [];
    this.stopped = null;
    this.lastReading = position;
    this.wallBase = position;
    this.wallStartedAt = null;
  }

  setRate(rate: number): void {
    if (this.wallStartedAt !== null) {
      this.wallBase = this.now();
      this.wallStartedAt = performance.now();
    }
    this.rate = rate;
  }

  onAnchor(anchor: AudioAnchor): void {
    if (!this.audible) return;
    // Nothing past a stop has been rendered, so a reading beyond it came from a
    // page too busy to hear of the stop in time.
    if (!anchor.advancing) this.lastReading = Math.min(this.lastReading, anchor.mediaTime);
    this.stopped = anchor.advancing
      ? null
      : {
          mediaTime: anchor.mediaTime,
          audible: this.audibleTime(this.audible),
          at: performance.now(),
        };
    this.history.push(anchor);
    // Keep the newest anchor at or before the oldest time still worth reading.
    const oldest = anchor.contextTime - ANCHOR_HISTORY_SECONDS;
    let drop = 0;
    while (drop + 1 < this.history.length && this.history[drop + 1]!.contextTime <= oldest) drop++;
    if (drop > 0) this.history.splice(0, drop);
  }

  /**
   * Continues from wall time once the audio has played out, so video that
   * runs past the end of the audio keeps time and still stops on pause.
   */
  detachAudio(running: boolean): void {
    if (!this.audible) return;
    this.wallBase = this.now();
    this.audible = null;
    this.wallStartedAt = running ? performance.now() : null;
  }

  /** Wall-clock mode only: runs or holds the clock. */
  setRunning(running: boolean): void {
    if (this.audible) return;
    if (running && this.wallStartedAt === null) {
      this.wallStartedAt = performance.now();
    } else if (!running && this.wallStartedAt !== null) {
      this.wallBase = this.now();
      this.wallStartedAt = null;
    }
  }

  now(): number {
    if (!this.audible) {
      if (this.wallStartedAt === null) return this.wallBase;
      return this.wallBase + ((performance.now() - this.wallStartedAt) / 1000) * this.rate;
    }
    if (this.history.length === 0) return this.origin;
    const audible = this.audibleTime(this.audible);
    const index = this.anchorAt(audible);
    const base = this.history[index]!;
    let reading = base.mediaTime;
    if (base.advancing) {
      reading += (audible - base.contextTime) * (base.rate ?? this.rate);
      // Chunk timestamps can be a little off the samples before them, so the
      // audio may stop short of where the anchor before it points.
      const next = this.history[index + 1];
      if (next && !next.advancing) reading = Math.min(reading, next.mediaTime);
    }
    // Anchors arrive every few milliseconds with independent jitter, and a new
    // output device can move the audible time back; never let the picture step
    // backwards.
    this.lastReading = Math.max(this.lastReading, reading);
    return this.lastReading;
  }

  /** Whether the audible moment falls in a stop, so the clock stands still. */
  get held(): boolean {
    if (!this.audible || this.history.length === 0) return false;
    return !this.history[this.anchorAt(this.audibleTime(this.audible))]!.advancing;
  }

  /** The newest anchor at or before `audible`, or the oldest one kept. */
  private anchorAt(audible: number): number {
    let index = this.history.length - 1;
    while (index > 0 && this.history[index]!.contextTime > audible) index--;
    return index;
  }

  /**
   * After a stop, wall time also carries the audible time forward: a context
   * suspended meanwhile no longer advances, and the clock must still reach
   * the stop.
   */
  private audibleTime(source: () => number): number {
    const audible = source();
    if (!this.stopped) return audible;
    const elapsed = (performance.now() - this.stopped.at) / 1000;
    return Math.max(audible, this.stopped.audible + elapsed);
  }
}
