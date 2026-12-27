/**
 * One player's live channel session, from the press on a channel to the stop.
 *
 * A live channel plays through a session the server makes: the player starts
 * one, waits until it is ready, plays the address it is given, says it is
 * still watching, and stops it when it leaves. This class is that life, with
 * no drawing and no player in it, so it can be tested by itself.
 *
 * The rules it keeps:
 *
 * - Every start the viewer makes has a new attempt id. The same id is sent
 *   again only to repeat a start that got no answer, for ten minutes, further
 *   apart each time. After any refusal the next start has a new id.
 * - The address is handed out only once the session is ready.
 * - Going to another live channel is a start that names the session with the
 *   picture, the one it replaces, so a source with one stream can change
 *   channel. That session is kept alive until the new one is ready. When the
 *   change is refused instead, also after it was answered `starting`, the
 *   state names the channel to go back to: its session goes on if it is still
 *   there, and is started again if the server had to end it for the change.
 * - A pick never waits for the one before. A start the viewer moved on from
 *   is let go: the next start goes out at once, and by the same player id the
 *   server gives the unfinished one up and frees its stream. What it made is
 *   stopped when it answers, or once the next start has. Picks in quick
 *   succession settle on the last one before anything is started. So every
 *   start ends adopted, replaced or stopped, and none is left holding a
 *   stream nobody watches.
 * - An answer counts only for the start or the session it was asked of. The
 *   server cannot tell in which order two starts were picked, so one let go
 *   may still end the session the viewer went on to: that channel is started
 *   again, not shown as over.
 * - Nothing is asked in a loop. Every retry waits longer than the one before,
 *   with some spread so that many tabs do not ask together, waits as long as
 *   the server says, stops after a bound, and holds still while the browser
 *   is offline. When it stops, the page says so and the viewer can try by hand.
 * - Heartbeats follow the state of the page. With a picture, or while one is
 *   being brought back, the session is kept alive. While the browser is
 *   offline none is sent. Once the page has given up ("the server cannot be
 *   reached"), the session is stopped and its heartbeat with it, so its
 *   stream is free.
 * - Sound from a hidden tab, and a picture in the small window over another,
 *   is watching: it is brought back like any other. A hidden tab where
 *   nothing was running holds still until it is looked at.
 * - A paused picture whose session ends, for whatever reason, or whose player
 *   fails, rests as it is until the viewer presses Play.
 * - A session the server ended is read for its reason. Some reasons start a
 *   new session by themselves, some end the watching, and each has its text.
 */
import type { TVLiveEndReason, TVLiveSession } from "@/api/v2/tvLive";

import { NO_STALLS, type Stalled, withStall } from "./liveRefill";
import {
  type Flight,
  HEARTBEAT_DEADLINE_MS,
  type Held,
  LEFT_BEHIND_MS,
  type LiveRefusal,
  type LiveSessionDeps,
  type LiveState,
  MAX_RESTARTS,
  NO_TIMERS,
  OVERTAKEN_MS,
  QUICK_PICK_MS,
  REPEAT_DEADLINE_MS,
  RESTARTS,
  START_DEADLINE_MS,
  START_GIVE_UP_MS,
  HELD_READ_MS,
  START_POLL_MS,
  START_WAIT_SECONDS,
  SUSPENDED_CHECK_MS,
  type Timer,
  UNAVAILABLE_GIVE_UP_MS,
  isHevc,
  isProblem,
  isUnanswered,
  newFlight,
  newHeld,
  notStarting,
  reconnectWaitMs,
  refusalOf,
  refusalOfSession,
  retryAfterSeconds,
  startBody,
  withDeadline,
} from "./liveSessionRules";

export type { LiveRefusal, LiveSessionDeps, LiveState } from "./liveSessionRules";

export class LiveSessionController {
  private state: LiveState = { status: "idle" };
  private readonly listeners = new Set<(state: LiveState) => void>();
  /**
   * The session with the picture, or that had it last: the channel a refused
   * change goes back to, also when the server has ended the session for it.
   */
  private held: Held | null = null;
  /** The session of the channel the viewer is on that is not ready yet, on top of `held`. */
  private opening: Held | null = null;
  /** The session of a channel the viewer has moved on from before it was ready, until the next start has answered. */
  private unfinishedId: string | undefined;
  /** The start on its way, for the channel the viewer is on. */
  private flight: Flight | null = null;
  /** The viewer left with a stop that may outlive the page: so may the stop of a start that answers late. */
  private leftKeepalive = false;
  /** The channel the viewer is on; null after `leave`. */
  private target: string | null = null;
  /** Bumped by every change of target, so a poll or a retry of an earlier one is dropped. */
  private generation = 0;
  /** When the viewer last picked a channel: picks close together settle on the last. */
  private pickedAtMs = -Infinity;
  private paused = false;
  /** Sound or picture has been running here, and the viewer has not paused it since. */
  private running = false;
  private readonly timers: Record<Timer, ReturnType<typeof setTimeout> | null> = { ...NO_TIMERS };
  /** What a retry that is waiting will do, to do it sooner when the network is back. */
  private readonly waiting = new Map<Timer, { run: () => void; notBeforeMs: number }>();
  private unavailableFailures = 0;
  private unavailableSinceMs: number | null = null;
  private restarts = 0;
  private playerFailures = 0;
  private playerFailingSinceMs: number | null = null;
  private loads = 0;
  /** One per player, kept for the player's life: a session is replaced only by its own player. */
  private readonly playerInstanceId: string;

  constructor(private readonly deps: LiveSessionDeps) {
    this.playerInstanceId = deps.newId();
  }

  getState = () => this.state;

  subscribe = (listener: (state: LiveState) => void) => {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  };

  /** The viewer is on this live channel: go on with the session held for it, or start one. */
  watch(channelId: string) {
    // Back on a channel that says what it is: nothing is waiting to be given up.
    this.clear("away");
    if (this.target === channelId && this.state.status !== "idle") return;
    this.leftKeepalive = false;
    const now = this.deps.now();
    // Close on the heels of a pick that has not been answered: more may follow.
    const quick =
      (this.flight !== null || this.opening !== null || this.timers.settle !== null) &&
      now - this.pickedAtMs < QUICK_PICK_MS;
    this.pickedAtMs = now;
    this.letGo();
    this.retarget(channelId);
    if (this.resume(channelId)) return;
    // The server ends an unfinished start itself when this player's next one
    // arrives. It is stopped only after that, so the next waits for nothing.
    this.unfinishedId = this.opening?.session.id ?? this.unfinishedId;
    this.drop(this.opening);
    this.opening = null;
    if (!quick) return this.begin(channelId);
    this.set({ status: "starting", channelId, sinceMs: now });
    this.timers.settle = setTimeout(() => {
      this.timers.settle = null;
      this.begin(channelId);
    }, QUICK_PICK_MS);
  }

  /**
   * The page is on `channelId`, which has not said yet whether it is a live
   * channel (its tune is on its way, or keeps failing). The session of the
   * channel the viewer left has no picture meanwhile. It is kept for the
   * switch that may follow, but not for good: after a few minutes it is stopped.
   */
  unsettled(channelId: string) {
    if (this.target === channelId) {
      // Back on the channel that is playing, whose own re-check is pending.
      this.clear("away");
      return;
    }
    if (this.target === null) return;
    // Nothing to keep: a channel that was refused is not tried again behind the viewer's back.
    if (this.kept || this.opening || this.flight) this.leaveLater();
    else this.leave();
  }

  /** Leaves unless a channel is watched again first: a session nobody comes back to is not kept for good. */
  private leaveLater() {
    this.timers.away ??= setTimeout(() => {
      this.timers.away = null;
      this.leave();
    }, LEFT_BEHIND_MS);
  }

  /** Tries the channel again after a refusal or an end: the viewer's own try. */
  retry() {
    if (this.target === null || this.flight) return;
    const channelId = this.target;
    const resting = this.state.status === "playing" && this.state.resting;
    this.paused = false;
    this.retarget(channelId);
    if (this.held?.channelId === channelId) this.held.suspect = true;
    // The session may still be alive: it is read, not replaced. Not from a
    // paused picture: Play is at live, in a new one, however that one ended.
    if (resting || !this.resume(channelId)) this.begin(channelId);
  }

  /** The viewer left live channels: the session is stopped. */
  leave(options: { keepalive?: boolean } = {}) {
    this.target = null;
    // Kept across a second leave (the page's own cleanup after it was hidden):
    // only the next watch takes it back.
    this.leftKeepalive ||= options.keepalive ?? false;
    this.generation += 1;
    this.clear("retry", "poll", "recover", "away", "settle");
    // A start still on its way is not waited for: the player is free for the
    // next channel at once, and what that start makes is stopped as it answers.
    this.letGo();
    for (const mine of [this.opening, this.held]) {
      this.drop(mine);
      if (mine && mine.session.state !== "ended")
        this.stop(mine.session.id, options.keepalive ?? false);
    }
    this.opening = null;
    this.held = null;
    // Left before the next start answered: nothing else will end it.
    this.stopUnfinished();
    this.set({ status: "idle" });
  }

  /** Whether the viewer has the picture paused, for the next heartbeat. */
  setPaused(paused: boolean) {
    this.paused = paused;
    if (paused) this.running = false;
  }

  /** The picture stood still this much longer, waiting for more. `stalls` has it in all, for the session on screen. */
  stalled(piece: Stalled) {
    if (this.held) this.held.stalls = withStall(this.held.stalls, piece);
  }
  stalls = () => this.held?.stalls ?? NO_STALLS;

  /** The player has sound or a picture, now or again. */
  playbackRunning() {
    this.running = true;
  }

  /** Reset only after sustained media progress on the current load. */
  playbackSettled(loadKey: string) {
    if (this.state.status !== "playing" || this.state.loadKey !== loadKey) return;
    this.restarts = 0;
    this.playerFailures = 0;
    this.playerFailingSinceMs = null;
  }

  /** The network is back: a retry that waits goes out now, unless the server asked for the wait, and waits begin small again. */
  networkBack() {
    this.playerFailures = 0;
    if (this.flight) this.flight.lost = 0;
    for (const [name, { run, notBeforeMs }] of [...this.waiting]) {
      if (this.deps.now() < notBeforeMs) continue;
      this.clear(name);
      run();
    }
  }

  /** The server said a session of this profile ended (the events socket). */
  sessionEnded(sessionId: string, reason: string) {
    // One that never became ready says more than its reason: it is read.
    if (this.opening?.session.id === sessionId) this.readAgain(this.opening);
    else if (this.held?.session.id === sessionId) this.ended(this.held, reason as TVLiveEndReason);
  }

  /**
   * The player met an error it cannot play through. Nothing is loaded again
   * at once: after a wait the session is read. It may have ended, with a
   * reason to show; or it lives (its stream was set up anew, or the fault was
   * in passing) and the same address is loaded in a new player. Each failure
   * in a row waits longer, up to a bound, and after ten minutes of them the
   * page says the server cannot be reached and leaves the next try to the viewer.
   *
   * `"picture"` says that this browser could not show it. Of the source's own
   * HEVC it is not asked for again: the channel starts anew as H.264.
   */
  playerFailed(why?: "picture") {
    const held = this.held;
    if (!held || this.target !== held.channelId) return;
    if (this.state.status !== "playing") return;
    if (why === "picture" && isHevc(held.session)) {
      this.deps.onHevcFailed?.(held.channelId);
      // Nothing to go back to when H.264 is refused: it would fail again.
      this.drop(held);
      this.held = null;
      this.unfinishedId = held.session.id;
      if (!this.paused) return this.begin(held.channelId);
    }
    held.suspect = true;
    if (this.paused) return this.set({ ...this.state, resting: true });
    this.set({ status: "recovering", channelId: held.channelId });
    this.failedOnce(held);
  }

  /** The held session, unless the server has ended it: then it is only remembered. */
  private get kept() {
    return this.held?.session.state === "ended" ? null : this.held;
  }

  // --- the channel on screen ---------------------------------------------------

  private retarget(channelId: string) {
    this.target = channelId;
    this.generation += 1;
    this.clear("retry", "poll", "recover", "settle");
    this.unavailableFailures = 0;
    this.unavailableSinceMs = null;
    this.restarts = 0;
    this.playerFailures = 0;
    this.playerFailingSinceMs = null;
  }

  /** Goes on with the session held for the channel; false when there is none to go on with. */
  private resume(channelId: string): boolean {
    const held = this.held;
    if (held?.channelId !== channelId || held.session.state === "ended" || held.promised)
      return false;
    // The channel the viewer turned back from would replace it once ready.
    this.unfinishedId = this.opening?.session.id ?? this.unfinishedId;
    if (this.unfinishedId) {
      this.drop(this.opening);
      this.opening = null;
      this.stopUnfinished();
      held.suspect = true;
    }
    if (held.suspect) {
      this.set({ status: "recovering", channelId });
      this.recoverAfter(0, held);
    } else this.follow(held);
    return true;
  }

  /** The viewer moved on from the start on its way: nothing waits for it, and nothing is asked again. */
  private letGo() {
    const flight = this.flight;
    if (!flight) return;
    this.settle(flight);
    if (flight.requests > 0 && this.held) this.held.promised = true;
  }

  // --- starting ---------------------------------------------------------------

  private begin(channelId: string) {
    if (this.flight) return;
    if (this.state.status !== "starting" || this.state.channelId !== channelId)
      this.set({ status: "starting", channelId, sinceMs: this.deps.now() });
    // The server finds an unfinished one by itself; named only when there is no other.
    this.flight = newFlight(this.deps, channelId, this.kept?.session.id ?? this.unfinishedId);
    this.send(this.flight);
  }

  /**
   * One request of a start, with a deadline: a request that never answers
   * must not hold the player for good. One the viewer moved on from is left
   * to answer, so that what it made can be stopped.
   */
  private send(flight: Flight) {
    const controller = new AbortController();
    let waiting = true;
    const timer = setTimeout(
      () => {
        waiting = false;
        controller.abort();
        this.unanswered(flight);
      },
      flight.requests === 0 ? START_DEADLINE_MS : REPEAT_DEADLINE_MS,
    );
    Promise.all([flight.capabilities, this.deps.installationId()])
      .then(([capabilities, id]) => {
        // Let go before anything was sent: nothing is sent.
        if (!waiting || flight.over) return null;
        flight.requests += 1;
        flight.hevc = Boolean(capabilities.video_codecs);
        const body = startBody(flight, capabilities, id, this.playerInstanceId);
        return this.deps.start(flight.channelId, body, controller.signal);
      })
      .then(
        // Also one that comes after its deadline: every request of a start gets the same session.
        (session) => session && this.answered(flight, session),
        (error: unknown) => waiting && this.failed(flight, error),
      )
      .finally(() => clearTimeout(timer));
  }

  /** The start is over: nothing of it is asked again, and a later answer belongs to nobody. */
  private settle(flight: Flight) {
    flight.over = true;
    this.flight = null;
    this.clear("retry");
  }

  private answered(flight: Flight, session: TVLiveSession) {
    // The viewer moved on, or left, while it started: nobody watches what it made.
    if (flight.over) return this.stopUnheld(session.id);
    this.settle(flight);
    const { state, end_reason: reason, refusal } = session;
    const ranOut = state === "ended" && !refusal && reason && RESTARTS.has(reason);
    if (flight.requests > 1 && ranOut && this.restarts < MAX_RESTARTS) {
      // Its answers were lost until then. Nobody refused the channel.
      this.restarts += 1;
      return this.begin(flight.channelId);
    }
    this.opening = newHeld(flight, session, this.deps.now());
    this.stopUnfinished();
    this.keepAlive(this.opening);
    this.follow(this.opening);
  }

  private failed(flight: Flight, error: unknown) {
    if (flight.over) return;
    if (isUnanswered(error)) return this.unanswered(flight, retryAfterSeconds(error));
    this.settle(flight);
    // The server may have refused it before it gave the unfinished one up.
    this.stopUnfinished();
    const refusal = refusalOf(error, this.deps.now(), this.unavailableFailures);
    this.refuse(flight.channelId, refusal, flight.hevc);
  }

  /** A request of the start got no answer: the same start is asked again after a wait, or given up. */
  private unanswered(flight: Flight, retryAfterSeconds = 0) {
    if (flight.over) return;
    const now = this.deps.now();
    flight.lostSinceMs ??= now;
    if (now - flight.lostSinceMs >= UNAVAILABLE_GIVE_UP_MS) {
      this.unreachable(flight.channelId);
      return;
    }
    this.set({ status: "recovering", channelId: flight.channelId });
    const wait = reconnectWaitMs(flight.lost, retryAfterSeconds, this.deps.random?.());
    flight.lost += 1;
    this.later("retry", wait, () => this.send(flight), retryAfterSeconds * 1000);
  }

  /**
   * The page has given up on the server. The sessions are stopped (as far as
   * a stop can get through) and no longer kept alive, so their streams are
   * free. The viewer's own try starts a new one.
   */
  private unreachable(channelId: string) {
    if (this.flight) this.settle(this.flight);
    const held = this.held;
    this.drop(held);
    this.held = null;
    if (held) this.stop(held.session.id, false);
    this.stopUnfinished();
    this.set({ status: "refused", channelId, refusal: { kind: "unreachable" } });
  }

  private stopUnfinished() {
    if (this.unfinishedId) this.stopUnheld(this.unfinishedId);
    this.unfinishedId = undefined;
  }

  /** Stops what a start made that nobody waits for; never a session in use (a repeat may have taken it). */
  private stopUnheld(sessionId: string) {
    if (this.held?.session.id !== sessionId && this.opening?.session.id !== sessionId)
      this.stop(sessionId, this.target === null && this.leftKeepalive);
  }

  /** Shows a session once it is ready; reads it again while it is not. */
  private follow(mine: Held) {
    const { channelId, session } = mine;
    if (session.state === "ended") {
      if (mine === this.opening) this.openingOver(session);
      else this.ended(mine, session.end_reason ?? "expired");
      return;
    }
    if (session.state !== "starting") {
      if (mine === this.opening) {
        // The change is made: the session it replaced is over on the server.
        this.drop(this.held);
        this.held = mine;
        this.opening = null;
      }
      this.showHeld();
      return;
    }
    if (this.state.status !== "starting" || this.state.channelId !== channelId)
      this.set({ status: "starting", channelId, sinceMs: this.deps.now() });
    // From its own start, not from when the viewer picked it.
    if (this.deps.now() - mine.sinceMs >= START_GIVE_UP_MS) {
      this.drop(mine);
      if (mine === this.opening) this.opening = null;
      else this.held = null;
      this.stop(session.id, false);
      this.refuse(channelId, notStarting(this.deps.now(), this.unavailableFailures), mine.hevc);
      return;
    }
    const wait = this.isHeld(mine) && !mine.notHeld ? 0 : START_POLL_MS;
    this.timers.poll = setTimeout(() => this.readAgain(mine), wait);
  }

  /** Whether the server is asked to answer the next read of it only once there is something to tell. */
  private isHeld(mine: Held) {
    const isAsked = !mine.refusesHeld && mine.session.state === "starting";
    return isAsked && (this.deps.holdsReads?.() ?? false);
  }

  /** Reads a session that is not ready, now: a read that is waiting, or on its way, is not heard. */
  private readAgain(mine: Held) {
    this.clear("poll");
    const generation = this.generation;
    const read = (mine.reads += 1);
    const current = () =>
      generation === this.generation &&
      read === mine.reads &&
      (mine === this.opening || mine === this.held);
    const askedAtMs = this.deps.now();
    const isHeld = this.isHeld(mine);
    // The answer of the one before, when it still waits for one, is not heard any more.
    mine.reading?.abort();
    mine.reading = new AbortController();
    const wait = isHeld ? START_WAIT_SECONDS : undefined;
    this.deps.read(mine.session.id, wait, mine.reading.signal).then(
      (next) => {
        if (!current()) return;
        // Nothing is asked in a loop: one that answers at once is asked every second.
        mine.notHeld = this.deps.now() - askedAtMs < HELD_READ_MS;
        mine.session = next;
        this.follow(mine);
      },
      () => {
        // A read that failed in passing is made again; the give-up time still counts.
        if (!current()) return;
        // A server older than the one that said so refuses a read that is to be held: every one.
        if (isHeld) mine.refusesHeld = true;
        this.follow(mine);
      },
    );
  }

  /** A start that was answered, and then came to nothing: a refusal like any other. */
  private openingOver(session: TVLiveSession) {
    const opening = this.opening;
    if (!opening) return;
    this.drop(opening);
    this.opening = null;
    if (this.overtaken(session.end_reason) && this.restarts < MAX_RESTARTS) {
      this.restarts += 1;
      return this.begin(opening.channelId);
    }
    const refusal = refusalOfSession(session, this.deps.now(), this.unavailableFailures);
    this.refuse(opening.channelId, refusal, opening.hevc);
  }

  /**
   * Whether a session ended for a change of the viewer's own that came to
   * nothing, or that they had moved on from (its start can reach the server
   * after the next one's): that channel is started again, not shown as over.
   * A session replaced any other way stays ended.
   */
  private overtaken(reason?: TVLiveEndReason) {
    return reason === "replaced" && this.deps.now() - this.pickedAtMs < OVERTAKEN_MS;
  }

  private showHeld() {
    const held = this.held;
    if (!held) return;
    this.paused = false;
    this.loads += 1;
    this.set({
      status: "playing",
      channelId: held.channelId,
      session: held.session,
      loadKey: `${held.session.id}:${this.loads}`,
    });
  }

  /** `hevc`: the start that was refused said that the player takes HEVC. */
  private refuse(channelId: string, refused: LiveRefusal, hevc: boolean) {
    const refusal = this.deps.afterRefusal?.(channelId, refused, hevc) ?? refused;
    if (refusal === "other") return this.begin(channelId);
    if (refusal.kind === "unsupported") this.deps.onUnsupported?.(channelId);
    const back = this.held;
    if (back && back.channelId !== channelId) {
      // The channel that was playing is gone back to. The server may have
      // ended its session to make room for this one: it is read first.
      back.suspect = true;
      this.leaveLater();
      this.set({ status: "refused", channelId, refusal, backTo: back.channelId });
      return;
    }
    if (back && back.session.state !== "ended") {
      // The viewer had turned back to this channel, and its new start came to
      // nothing: the session it had is gone on with if it is still there.
      back.promised = false;
      this.set({ status: "recovering", channelId });
      this.recoverAfter(0, back);
      return;
    }
    if (refusal.kind !== "unavailable" || refusal.retryAtMs === undefined) {
      this.set({ status: "refused", channelId, refusal });
      return;
    }
    const now = this.deps.now();
    this.unavailableSinceMs ??= now;
    if (now - this.unavailableSinceMs >= UNAVAILABLE_GIVE_UP_MS) {
      // A channel that has not started for this long is not asked all day.
      this.set({ status: "refused", channelId, refusal: { kind: "unavailable" } });
      return;
    }
    this.set({ status: "refused", channelId, refusal });
    this.unavailableFailures += 1;
    this.beginAfter(Math.max(0, refusal.retryAtMs - now), channelId);
  }

  /** Starts the channel again, if the viewer is still on it then. The network coming back makes no difference to the wait. */
  private beginAfter(waitMs: number, channelId: string) {
    const generation = this.generation;
    const run = () => {
      if (generation === this.generation && this.target === channelId) this.begin(channelId);
    };
    this.later("retry", waitMs, run, waitMs);
  }

  // --- a running session -------------------------------------------------------

  private keepAlive(mine: Held) {
    mine.heartbeat = setTimeout(
      () => void this.beat(mine),
      Math.max(1, mine.session.heartbeat_interval_seconds) * 1000,
    );
  }

  /** No longer this player's to keep alive. */
  private drop(mine: Held | null) {
    if (mine?.heartbeat) clearTimeout(mine.heartbeat);
    if (mine) mine.heartbeat = null;
    mine?.reading?.abort();
  }

  private async beat(mine: Held) {
    const current = () =>
      (this.held === mine || this.opening === mine) && mine.session.state !== "ended";
    if (!current()) return;
    const known = mine.session;
    if (this.deps.offline?.()) {
      // Nothing can be asked. If the session runs out meanwhile, the next
      // heartbeat that gets through says so.
      this.keepAlive(mine);
      return;
    }
    try {
      // One that never answers must not be the last: with none, the session
      // runs out on the server while the page still shows it.
      const session = await withDeadline(HEARTBEAT_DEADLINE_MS, (signal) =>
        this.deps.heartbeat(mine.session.id, this.paused, mine.stalls ?? NO_STALLS, signal),
      );
      if (!current()) return;
      // One that is not ready yet is followed by its reads.
      if (mine === this.held && session.state === "ended") {
        this.ended(mine, session.end_reason ?? "expired");
        return;
      }
      // Older than what a read has said meanwhile: nothing to learn from it.
      if (mine === this.held && mine.session === known) {
        // The stream is being set up anew under the session: its time to
        // become ready counts from now.
        if (session.state === "starting" && known.state !== "starting")
          mine.sinceMs = this.deps.now();
        mine.session = session;
        // The state, the window and the program on air may have moved.
        if (this.state.status === "playing" && this.state.channelId === mine.channelId)
          this.set({ ...this.state, session });
      }
    } catch (error) {
      if (!current()) return;
      if (isProblem(error, "tv_session_ended") || isProblem(error, "not_found")) {
        if (mine === this.opening) return this.readAgain(mine);
        let reason: TVLiveEndReason = "expired";
        try {
          reason = (await this.deps.read(mine.session.id)).end_reason ?? "expired";
        } catch {
          // The record is gone too: it ended and nobody can say why.
        }
        if (mine === this.held && current()) this.ended(mine, reason);
        return;
      }
      // A heartbeat that failed in passing: the next one, an interval on, says more.
    }
    if (current()) this.keepAlive(mine);
  }

  /** One more failure of the player or of the read after it: wait longer, or stop asking. */
  private failedOnce(held: Held, retryAfterSeconds = 0) {
    const now = this.deps.now();
    this.playerFailingSinceMs ??= now;
    if (now - this.playerFailingSinceMs >= UNAVAILABLE_GIVE_UP_MS) {
      this.unreachable(held.channelId);
      return;
    }
    const wait = reconnectWaitMs(this.playerFailures, retryAfterSeconds, this.deps.random?.());
    this.playerFailures += 1;
    this.recoverAfter(wait, held, retryAfterSeconds * 1000);
  }

  /** Reads the held session after a wait, and loads its address again when it lives. */
  private recoverAfter(delayMs: number, held: Held, askedMs = 0) {
    const generation = this.generation;
    this.later(
      "recover",
      delayMs,
      () => {
        if (this.held !== held || generation !== this.generation) return;
        this.deps.read(held.session.id).then(
          (session) => {
            if (this.held !== held || generation !== this.generation) return;
            held.session = session;
            held.suspect = false;
            // The server set the stream up anew under the session and says it
            // is starting: its time to become ready counts from now, not from
            // when the viewer first tuned in.
            if (session.state === "starting") held.sinceMs = this.deps.now();
            this.follow(held);
          },
          (error: unknown) => {
            if (this.held !== held || generation !== this.generation) return;
            // Gone without a trace: the session is over for a reason nobody can read.
            if (isProblem(error, "not_found") || isProblem(error, "tv_session_ended")) {
              this.ended(held, "expired");
              return;
            }
            this.failedOnce(held, retryAfterSeconds(error));
          },
        );
      },
      askedMs,
    );
  }

  /** The held session is over on the server. */
  private ended(held: Held, reason: TVLiveEndReason) {
    this.drop(held);
    if (reason === "source_changed") this.deps.onLineupChanged?.();
    const starting = this.flight || this.opening || this.timers.settle !== null;
    if (this.target !== held.channelId || starting) {
      // Not what is on screen: the viewer is changing channel, or has turned
      // back and this channel's own start is on its way. Nothing is shown as
      // over, and it stays the channel a refused change goes back to.
      held.session = { ...held.session, state: "ended", end_reason: reason };
      return;
    }
    this.held = null;
    this.generation += 1;
    this.clear("retry", "poll", "recover");
    if (this.timers.away !== null) {
      // The viewer is on another channel, waiting for it to say what it is:
      // the one they left is not started again behind their back.
      this.clear("away");
      this.target = null;
      this.set({ status: "idle" });
      return;
    }
    // However it ended: only the viewer's Play goes on from a paused picture.
    if (this.paused && this.state.status === "playing") {
      this.set({ ...this.state, resting: true });
      return;
    }
    if (reason === "unsupported_source") {
      this.refuse(held.channelId, { kind: "unsupported" }, held.hevc);
      return;
    }
    if ((RESTARTS.has(reason) || this.overtaken(reason)) && this.restarts < MAX_RESTARTS) {
      this.restarts += 1;
      this.beginAfter(0, held.channelId);
      return;
    }
    this.set({ status: "ended", channelId: held.channelId, reason });
  }

  private stop(sessionId: string, keepalive: boolean) {
    void this.deps.stop(sessionId, { keepalive }).catch(() => {});
  }

  /**
   * Runs a retry after a wait. While the browser is offline, or the tab hidden
   * with nothing running, it holds still and looks again. Such a tab gives a
   * start or a session up after ten minutes. The first `askedMs` are the
   * server's own wish: the network coming back does not cut them short.
   */
  private later(name: Timer, delayMs: number, run: () => void, askedMs = 0) {
    this.clear(name);
    const since = this.deps.now();
    const fire = () => {
      const offline = this.deps.offline?.();
      if (offline || (this.deps.hidden?.() && !this.running)) {
        const waits = this.flight ?? this.kept;
        if (!offline && waits && this.deps.now() - since >= UNAVAILABLE_GIVE_UP_MS)
          this.unreachable(waits.channelId);
        else this.timers[name] = setTimeout(fire, SUSPENDED_CHECK_MS);
        return;
      }
      this.timers[name] = null;
      this.waiting.delete(name);
      run();
    };
    this.waiting.set(name, { run: fire, notBeforeMs: this.deps.now() + askedMs });
    this.timers[name] = setTimeout(fire, delayMs);
  }

  private clear(...names: Timer[]) {
    for (const name of names) {
      const timer = this.timers[name];
      if (timer !== null) clearTimeout(timer);
      this.timers[name] = null;
      this.waiting.delete(name);
    }
  }

  private set(state: LiveState) {
    this.state = state;
    for (const listener of this.listeners) listener(state);
  }
}
