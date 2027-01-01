import type { TVProgram, TVTune } from "@/api/v2/tv";
import { isPersonalChannelId } from "./guide";

/** A tune that answered `on_air`, with the fields that answer always carries. */
export interface OnAirTune {
  fileId: number;
  /** The catalog item the file belongs to; absent from a server that does not name it. */
  mediaItemId?: string;
  startPositionSeconds: number;
  slotEndAtMs: number;
  program: TVProgram;
  lineupRevision: string;
  /** This device's clock when the answer arrived. */
  receivedAtMs: number;
  /** Server time minus this device's clock at that moment. */
  clockOffsetMs: number;
}

export type TunerState =
  | { status: "tuning"; channelId: string }
  | {
      status: "on_air";
      channelId: string;
      tune: OnAirTune;
      /**
       * Names one play of one program. It changes exactly when the player must
       * start a new play, and the player hands it back with `programEnded`.
       */
      playKey: string;
    }
  | {
      status: "unavailable";
      channelId: string;
      /** `between`: the file ended before its slot did. */
      reason: NonNullable<TVTune["reason"]> | "between";
      retryAtMs: number;
    }
  | {
      /**
       * A live channel: it plays through a live session, not a file. The
       * tuner only says what is on air; the session is the player's.
       */
      status: "live";
      channelId: string;
      /** The program on air, when the guide has one the profile may see. */
      program?: TVProgram;
    }
  | { status: "not_found"; channelId: string }
  | { status: "error"; channelId: string; error: unknown; retryAtMs: number };

export interface ChannelTunerDeps {
  tune: (channelId: string, signal: AbortSignal) => Promise<TVTune>;
  onState: (state: TunerState) => void;
  /** True for the answer that means "this channel is not in the profile's lineup". */
  isNotFound: (error: unknown) => boolean;
  /**
   * A tune failed for another reason. Also called while a program still plays,
   * when no state changes: "TV channels are off" has to be heard there too.
   */
  onTuneFailed?: (error: unknown) => void;
  now?: () => number;
  setTimer?: (run: () => void, delayMs: number) => unknown;
  clearTimer?: (timer: unknown) => void;
}

// The tune after a slot ends waits this long past the boundary, so the
// server's clock has crossed it too.
const SLOT_END_SLACK_MS = 400;
// A tune that still names a slot this device thinks is over (the clocks
// disagree by more than the slack) is asked again no sooner than this.
const MIN_RETUNE_MS = 1_000;
// A live channel with no program on air, or a long one, is asked again this often.
const LIVE_REASK_MS = 5 * 60_000;
const ERROR_RETRY_MS = [2_000, 5_000, 15_000, 30_000, 60_000];
// A due time is checked against the wall clock at least this often. A timer
// does not count the time a device sleeps, and a hidden tab's timers run late.
const TIMER_TICK_MS = 30_000;
// Schedule events that arrive within this long are answered by one tune.
const EVENT_SETTLE_MS = 1_500;
// A file that ends this close to the end of its slot is the ordinary case of
// a slot as long as its file, or of a version up to 5 seconds shorter: the
// picture holds its last frame until the next program, instead of a "nothing
// playing" card for a moment.
const BETWEEN_GRACE_MS = 5_000 + SLOT_END_SLACK_MS;

/** Seconds into the file where the channel is at `nowMs` on this device's clock. */
export function livePositionSeconds(tune: OnAirTune, nowMs: number): number {
  return tune.startPositionSeconds + Math.max(0, nowMs - tune.receivedAtMs) / 1000;
}

function onAirFrom(answer: TVTune, receivedAtMs: number): OnAirTune | null {
  if (answer.status !== "on_air" || !answer.file_id || !answer.program || !answer.slot_end_at)
    return null;
  const fileId = Number(answer.file_id);
  if (!Number.isSafeInteger(fileId) || fileId <= 0) return null;
  return {
    fileId,
    ...(answer.media_item_id ? { mediaItemId: answer.media_item_id } : {}),
    startPositionSeconds: answer.start_position_seconds ?? 0,
    slotEndAtMs: Date.parse(answer.slot_end_at),
    program: answer.program,
    lineupRevision: answer.lineup_revision,
    receivedAtMs,
    clockOffsetMs: Date.parse(answer.server_time) - receivedAtMs,
  };
}

/** The play the tuner last handed to the player. */
interface Broadcast {
  programId: string;
  fileId: number;
  playKey: string;
  /** The player reached the end of this play's file. */
  ended: boolean;
}

/**
 * Keeps one channel tuned. It holds no player and no React state.
 *
 * One program follows another through one path. The end of a slot and the end
 * of a file both lead to the same tune, asked once: at most one tune is in
 * flight, an answer is applied only by the channel it was asked for, and a
 * file's end counts only for the play it came from (`playKey`). So a late
 * `ended` from the program before, or a late answer for the channel before,
 * changes nothing.
 *
 * - The slot ends: tune. A new program gets a new `playKey`.
 * - The file ends before its slot: nothing plays (`between`) until the slot
 *   ends, then the same tune.
 * - The schedule may have changed, the tab came back, the network came back:
 *   tune again. An answer that names the program already playing keeps its
 *   `playKey`, so the player and the viewer's position are left alone.
 */
export class ChannelTuner {
  private readonly deps: Required<ChannelTunerDeps>;
  private state: TunerState | null = null;
  private broadcast: Broadcast | null = null;
  private abort: AbortController | null = null;
  /** A tune is in flight. */
  private asking = false;
  /** Ask once more when the tune in flight lands: something changed after it left. */
  private askAgain = false;
  private timer: unknown = null;
  private dueAtMs: number | null = null;
  private eventTimer: unknown = null;
  private errorCount = 0;
  private playCount = 0;
  /** Bumped by `start` and `stop`; an answer from before it is dropped. */
  private generation = 0;

  constructor(deps: ChannelTunerDeps) {
    this.deps = {
      now: Date.now,
      setTimer: (run, delayMs) => setTimeout(run, delayMs),
      clearTimer: (timer) => clearTimeout(timer as ReturnType<typeof setTimeout>),
      onTuneFailed: () => {},
      ...deps,
    };
  }

  /** Tunes `channelId`, dropping whatever was tuned before. */
  start(channelId: string) {
    this.reset();
    this.setState({ status: "tuning", channelId });
    this.ask();
  }

  stop() {
    this.reset();
    this.state = null;
  }

  /**
   * Checks the channel again: the tab is visible again, the network is back.
   * Also catches a slot that ended while timers were not running.
   */
  verify() {
    if (!this.state || this.state.status === "not_found") return;
    this.ask();
  }

  /**
   * Asks now, whatever is playing: the play the tuner named could not start
   * for good, so the schedule may no longer hold it.
   */
  recheck() {
    if (!this.state || this.state.status === "not_found") return;
    if (this.asking) this.askAgain = true;
    else this.ask();
  }

  /**
   * The schedule may have changed. Events that arrive close together are
   * answered by one tune, and none of them cuts a tune in flight short.
   *
   * A schedule rebuild keeps the slot on air of a server channel, so while a
   * program plays nothing is asked: the tune at the end of the slot finds what
   * follows. An administrator who replaces the program on air ends its plays,
   * which closes the player. A personal channel can replace a missing file
   * mid-slot, so it is rechecked even when the lineup stays the same. A lineup
   * change can take a channel away or bring one back, so it is always asked
   * about.
   */
  scheduleMayHaveChanged({ lineupChanged }: { lineupChanged: boolean }) {
    if (!this.state) return;
    if (this.state.status === "not_found" && !lineupChanged) return;
    const playing = this.state.status === "on_air" && this.broadcast?.ended === false;
    if (playing && !lineupChanged && !isPersonalChannelId(this.state.channelId)) return;
    if (this.eventTimer !== null) return;
    // The tune at the end of the slot is about to ask anyway.
    if (this.dueAtMs !== null && this.dueAtMs - this.deps.now() <= EVENT_SETTLE_MS) return;
    this.eventTimer = this.deps.setTimer(() => {
      this.eventTimer = null;
      if (this.asking) this.askAgain = true;
      else this.ask();
    }, EVENT_SETTLE_MS);
  }

  /** The player reached the end of the file of the play named `playKey`. */
  programEnded(playKey: string) {
    const state = this.state;
    const broadcast = this.broadcast;
    // An `ended` that outlived its program says nothing about this one.
    if (state?.status !== "on_air" || broadcast?.playKey !== playKey || broadcast.ended) return;
    broadcast.ended = true;
    // The tune in flight decides what follows.
    if (this.asking) return;
    const slotEndsAtMs = slotEndsAt(state.tune);
    const now = this.deps.now();
    if (now >= slotEndsAtMs) {
      this.ask();
      return;
    }
    // The tune already due at the end of the slot is moments away.
    if (slotEndsAtMs - now <= BETWEEN_GRACE_MS) return;
    // The file is shorter than its slot. The tune already due at the slot's
    // end brings the next program.
    this.setState({
      status: "unavailable",
      channelId: state.channelId,
      reason: "between",
      retryAtMs: slotEndsAtMs,
    });
    this.schedule(slotEndsAtMs);
  }

  private reset() {
    this.generation += 1;
    this.abort?.abort();
    this.abort = null;
    this.asking = false;
    this.askAgain = false;
    this.broadcast = null;
    this.errorCount = 0;
    this.clearTimer();
    if (this.eventTimer !== null) this.deps.clearTimer(this.eventTimer);
    this.eventTimer = null;
  }

  private setState(state: TunerState) {
    this.state = state;
    this.deps.onState(state);
  }

  private clearTimer() {
    if (this.timer !== null) this.deps.clearTimer(this.timer);
    this.timer = null;
    this.dueAtMs = null;
  }

  /** Asks again at `atMs` on this device's clock, however long the device sleeps before then. */
  private schedule(atMs: number) {
    this.clearTimer();
    this.dueAtMs = atMs;
    this.armTimer();
  }

  private armTimer() {
    const dueAtMs = this.dueAtMs;
    if (dueAtMs === null) return;
    const delay = Math.min(TIMER_TICK_MS, Math.max(0, dueAtMs - this.deps.now()));
    this.timer = this.deps.setTimer(() => {
      this.timer = null;
      if (this.deps.now() < dueAtMs) this.armTimer();
      else this.ask();
    }, delay);
  }

  /** Sends one tune, unless one is already on its way. */
  private ask() {
    const state = this.state;
    if (!state || this.asking) return;
    this.asking = true;
    this.clearTimer();
    const { channelId } = state;
    const generation = this.generation;
    const abort = new AbortController();
    this.abort = abort;
    const settled = (apply: () => void) => {
      if (generation !== this.generation) return;
      this.asking = false;
      this.abort = null;
      apply();
      if (this.askAgain) {
        this.askAgain = false;
        this.ask();
      }
    };
    this.deps.tune(channelId, abort.signal).then(
      (answer) => settled(() => this.applyAnswer(channelId, answer)),
      (error: unknown) => settled(() => this.applyFailure(channelId, error)),
    );
  }

  private applyFailure(channelId: string, error: unknown) {
    if (this.deps.isNotFound(error)) {
      this.broadcast = null;
      this.setState({ status: "not_found", channelId });
      return;
    }
    this.deps.onTuneFailed(error);
    const delay = ERROR_RETRY_MS[Math.min(this.errorCount, ERROR_RETRY_MS.length - 1)]!;
    this.errorCount += 1;
    const retryAtMs = this.deps.now() + delay;
    // A failed re-tune leaves a program that is still playing alone: the
    // stream carries its own authorization and the next tune decides.
    // A live channel's picture is its session's, which goes on by itself.
    const playing =
      (this.state?.status === "on_air" && this.broadcast?.ended === false) ||
      this.state?.status === "live";
    if (!playing) this.setState({ status: "error", channelId, error, retryAtMs });
    this.schedule(retryAtMs);
  }

  private applyAnswer(channelId: string, answer: TVTune) {
    this.errorCount = 0;
    const now = this.deps.now();
    if (answer.status === "session_required") {
      // Asked again when the program on air ends, so the header follows the guide.
      // How long the program still runs, by the server's own clock: the
      // device's may be minutes off, and a program that looks over would be
      // asked about every second.
      const leftMs = answer.program
        ? Date.parse(answer.program.end_at) - Date.parse(answer.server_time)
        : NaN;
      const askAtMs = Number.isFinite(leftMs)
        ? now + Math.min(Math.max(leftMs, MIN_RETUNE_MS), LIVE_REASK_MS)
        : now + LIVE_REASK_MS;
      this.broadcast = null;
      this.setState({
        status: "live",
        channelId,
        ...(answer.program ? { program: answer.program } : {}),
      });
      this.schedule(askAtMs);
      return;
    }
    const tune = onAirFrom(answer, now);
    if (!tune) {
      const seconds = Math.min(300, Math.max(1, answer.retry_after_seconds ?? 300));
      const retryAtMs = now + seconds * 1000;
      this.broadcast = null;
      this.setState({
        status: "unavailable",
        channelId,
        reason: answer.reason ?? "no_program",
        retryAtMs,
      });
      this.schedule(retryAtMs);
      return;
    }

    const nextAskAtMs = Math.max(slotEndsAt(tune), now + MIN_RETUNE_MS);
    let broadcast = this.broadcast;
    const sameBroadcast =
      broadcast !== null &&
      broadcast.programId === tune.program.id &&
      broadcast.fileId === tune.fileId;
    if (broadcast && sameBroadcast && broadcast.ended) {
      // The file is over and the schedule still names it: nothing plays until
      // the slot ends.
      this.setState({
        status: "unavailable",
        channelId,
        reason: "between",
        retryAtMs: nextAskAtMs,
      });
      this.schedule(nextAskAtMs);
      return;
    }
    if (!broadcast || !sameBroadcast) {
      this.playCount += 1;
      broadcast = {
        programId: tune.program.id,
        fileId: tune.fileId,
        playKey: `tv:${channelId}:${tune.program.id}:${this.playCount}`,
        ended: false,
      };
      this.broadcast = broadcast;
    }
    this.setState({ status: "on_air", channelId, tune, playKey: broadcast.playKey });
    this.schedule(nextAskAtMs);
  }
}

/** When the tuned slot is over, on this device's clock, with the slack added. */
function slotEndsAt(tune: OnAirTune): number {
  return tune.slotEndAtMs - tune.clockOffsetMs + SLOT_END_SLACK_MS;
}
