/**
 * What the live session controller (`liveSession.ts`) works with: its
 * states, its refusals, what it needs from outside, and its waits and limits.
 */
import { StaleApiRequestContextError } from "@/api/client";
import { V2ProblemError } from "@/api/v2/request";
import type {
  LiveStalls,
  TVLiveEndReason,
  TVLiveSession,
  TVLiveSessionStart,
} from "@/api/v2/tvLive";

import type { LiveCapabilities } from "./liveHevc";

/** Which limit left no stream free, or none that may convert this channel's. */
export type LiveStreamLimit =
  | "source"
  | "server"
  | "account"
  | "no_live_streams"
  | "conversion_off"
  | "conversion_limit"
  | "conversion_too_slow"
  | "unknown";
const LIMITS: ReadonlySet<string> = new Set<LiveStreamLimit>([
  "source",
  "server",
  "account",
  "no_live_streams",
  "conversion_off",
  "conversion_limit",
  "conversion_too_slow",
]);

/** Why a channel did not start. */
export type LiveRefusal = LiveRefusalKind & {
  /** The viewer may try again, though the reason alone would not say so. */
  again?: true;
};
type LiveRefusalKind =
  /** No stream is free. A retry helps only after someone stops watching. */
  | { kind: "stream_limit"; limit: LiveStreamLimit }
  /** The channel's stream is of a kind the server cannot play. Never retried. */
  | { kind: "unsupported" }
  /**
   * The server may not connect to the channel's source. Final until an
   * administrator changes the source: never retried.
   */
  | { kind: "source_refused" }
  /** The server's playback policy denies the viewer this start. The next try is the viewer's. */
  | { kind: "denied" }
  /** Not a channel the profile may watch now. */
  | { kind: "not_found" }
  /** An administrator stopped the stream while it started. The next try is the viewer's. */
  | { kind: "stopped" }
  /**
   * The channel's source sends a short clip in a loop instead of the channel,
   * as a provider does for an account that has expired or is at its connection
   * limit. The channel rests a while: the next try is the viewer's.
   */
  | { kind: "repeating_clip" }
  /** Live channels are off, or not part of this server. */
  | { kind: "disabled" }
  /**
   * The source could not be reached, or the channel did not start in time.
   * Tried again at `retryAtMs`; without it the page has stopped trying and
   * the next try is the viewer's.
   */
  | { kind: "unavailable"; retryAtMs?: number }
  /** The server itself cannot be reached. The session may still be alive; the next try is the viewer's. */
  | { kind: "unreachable" }
  /** Anything else. */
  | { kind: "error" };

export type LiveState =
  | { status: "idle" }
  | {
      status: "starting";
      channelId: string;
      /** When this start began, for an honest "starting" display. */
      sinceMs: number;
    }
  | {
      status: "playing";
      channelId: string;
      session: TVLiveSession;
      /** Changes when the player must load the master address again. */
      loadKey: string;
      /**
       * The viewer had paused, and there is nothing left to play on from: the
       * session ended, or its player failed. The picture stays as it is,
       * and Play is the viewer's own try (`retry`).
       */
      resting?: true;
    }
  | {
      /**
       * The player could not go on, and the session is being read before
       * anything is loaded again; or a start got no answer, and is asked again.
       */
      status: "recovering";
      channelId: string;
    }
  | {
      status: "ended";
      channelId: string;
      reason: TVLiveEndReason;
    }
  | {
      status: "refused";
      channelId: string;
      refusal: LiveRefusal;
      /** The channel that was playing, when this was a refused change: the viewer goes back to it. */
      backTo?: string;
    };

export interface LiveSessionDeps {
  start(channelId: string, body: TVLiveSessionStart, signal?: AbortSignal): Promise<TVLiveSession>;
  /** Reads a session. While it is starting, the answer may take as long as `waitSeconds`. */
  read(sessionId: string, waitSeconds?: number, signal?: AbortSignal): Promise<TVLiveSession>;
  /** The server answers a read of a starting session once there is something to tell. */
  holdsReads?(): boolean;
  heartbeat(
    sessionId: string,
    paused: boolean,
    stalls: LiveStalls,
    signal?: AbortSignal,
  ): Promise<TVLiveSession>;
  stop(sessionId: string, options: { keepalive: boolean }): Promise<void>;
  /** The installation playback is checked against. */
  installationId(): Promise<string>;
  /** A new unguessable id. */
  newId(): string;
  now(): number;
  /** A number from 0 to 1, to spread retries; `Math.random` when absent. */
  random?(): number;
  /** The tab is hidden: retries hold still, unless the viewer was watching or listening. */
  hidden?(): boolean;
  /** The browser is offline: nothing can be asked, a heartbeat included. */
  offline?(): boolean;
  /** The viewer's longest wanted rewind, in seconds; undefined asks for the server's. */
  maxTimeshiftSeconds?: number;
  /** What the player says it takes when it starts a channel; H.264 alone when absent. */
  capabilities?(channelId: string): Promise<LiveCapabilities>;
  /** The channel's HEVC gave no picture here: `capabilities` leaves it out for this channel from now on. */
  onHevcFailed?(channelId: string): void;
  /**
   * What follows a start that was refused: the same refusal, another, or
   * `"other"` to ask at once for what `capabilities` says now. `hevc` tells
   * whether the start took HEVC.
   */
  afterRefusal?(channelId: string, refusal: LiveRefusal, hevc: boolean): LiveRefusal | "other";
  /** A channel answered that its stream cannot be played. */
  onUnsupported?(channelId: string): void;
  /** An administrator changed the lineup under the session. */
  onLineupChanged?(): void;
}

/** How often a starting session is read, by a server that answers at once. */
export const START_POLL_MS = 1_000;
/** How long a server that holds a read of a starting session is asked to. */
export const START_WAIT_SECONDS = 10;
/** A read that was to be held and came back sooner than this was not held. */
export const HELD_READ_MS = 500;
/** A channel may take this long to become ready before the start is given up. */
export const START_GIVE_UP_MS = 45_000;
/**
 * How long a start may take to answer. The server gives a channel 30 s to
 * start, so an answer later than a little over that is not coming.
 */
export const START_DEADLINE_MS = 35_000;
/** How long the repeat of a start that did not answer may take: it only asks what the first one made. */
export const REPEAT_DEADLINE_MS = 10_000;
/** How long a heartbeat may take to answer; one that takes longer is given up, and the next is sent in its turn. */
export const HEARTBEAT_DEADLINE_MS = 10_000;
/** Waits before a start is tried again after the source could not be reached. */
const UNAVAILABLE_RETRY_MS = [5_000, 15_000, 30_000, 60_000];
/** After this long of a channel not starting, or not coming back, the page stops trying by itself. */
export const UNAVAILABLE_GIVE_UP_MS = 10 * 60_000;
/** Waits before the server is asked again after it did not answer, or the player could not go on. */
const RECONNECT_MS = [1_000, 2_000, 4_000, 8_000, 15_000];
/** Channels picked closer together than this settle on the last one before it is started. */
export const QUICK_PICK_MS = 300;
/** While retries hold still, this often they look whether they may go on. */
export const SUSPENDED_CHECK_MS = 2_000;
/** The session of a channel the viewer left is given up after this long with no word of where they are. */
export const LEFT_BEHIND_MS = 3 * 60_000;
/**
 * How long after the viewer's own change of channel an earlier start of
 * theirs can still arrive at the server and end the session they went on to.
 */
export const OVERTAKEN_MS = 10_000;
/** A session the server ended is started again by itself at most this often in a row. */
export const MAX_RESTARTS = 3;
/** After this long with a picture, earlier failures stop counting. */
export const SETTLED_MS = 60_000;

export const RESTARTS: ReadonlySet<TVLiveEndReason> = new Set([
  "expired",
  "ingest_ended",
  "upstream_lost",
  "server_stopping",
]);

/** The wait an answer asked for, whatever kind of error carried it. */
export const retryAfterSeconds = (error: unknown) => {
  const seconds = (error as { retryAfterSeconds?: unknown } | null)?.retryAfterSeconds;
  return typeof seconds === "number" && seconds > 0 ? seconds : 0;
};

/** What a request answers, unless that takes longer than `ms`: then it is given up. */
export function withDeadline<T>(ms: number, request: (signal: AbortSignal) => Promise<T>) {
  const controller = new AbortController();
  return new Promise<T>((resolve, reject) => {
    const timer = setTimeout(() => {
      controller.abort();
      reject(new Error("The request did not answer."));
    }, ms);
    request(controller.signal)
      .then(resolve, reject)
      .finally(() => clearTimeout(timer));
  });
}

const rung = (ladder: number[], failures: number) => ladder[Math.min(failures, ladder.length - 1)]!;

/** How long to wait before the server is asked again, after `failures` in a row before this one. */
export const reconnectWaitMs = (
  failures: number,
  retryAfterSeconds: number,
  random = Math.random(),
) => Math.max(rung(RECONNECT_MS, failures) * (0.75 + random * 0.5), retryAfterSeconds * 1000);

export const isProblem = (error: unknown, type?: string): error is V2ProblemError =>
  error instanceof V2ProblemError && (type === undefined || error.problemType === type);

/**
 * Whether a request came to nothing on its way: no connection, a lost or cut
 * answer, a gateway with no server behind it. It may work a little later.
 * What a server or a proxy turned away stays turned away.
 */
export function isUnanswered(error: unknown) {
  if (isProblem(error) || error instanceof StaleApiRequestContextError) return false;
  const status = (error as { status?: unknown } | null)?.status;
  if (typeof status !== "number") return true;
  return status < 400 || status >= 500 || status === 408 || status === 429;
}

/** Why the server refused a start: a problem it answered, or the same said later of a session. */
interface Refused {
  type: string;
  code?: string;
  retryAfterSeconds?: number;
}

function refusalFrom(
  { type, code, retryAfterSeconds = 0 }: Refused,
  now: number,
  failures: number,
): LiveRefusal {
  switch (type) {
    case "tv_stream_limit_reached":
      return {
        kind: "stream_limit",
        limit: code && LIMITS.has(code) ? (code as LiveStreamLimit) : "unknown",
      };
    case "tv_unsupported_source":
      return { kind: "unsupported" };
    case "tv_source_refused":
      return { kind: "source_refused" };
    case "permission_denied":
      return { kind: "denied" };
    case "tv_stream_stopped":
      return { kind: "stopped" };
    case "not_found":
      return { kind: "not_found" };
    case "capability_disabled":
    case "capability_unsupported":
      return { kind: "disabled" };
    case "dependency_unavailable": {
      if (code === "repeating_clip") return { kind: "repeating_clip" };
      const wait = Math.max(rung(UNAVAILABLE_RETRY_MS, failures), retryAfterSeconds * 1000);
      return { kind: "unavailable", retryAtMs: now + wait };
    }
    default:
      return { kind: "error" };
  }
}

/** The refusal for a channel that did not become ready in time, tried again further apart each time. */
export const notStarting = (now: number, failures: number) =>
  refusalFrom({ type: "dependency_unavailable" }, now, failures);

/** Why a start was refused, from the problem it was answered with. */
export function refusalOf(error: unknown, now: number, failures: number): LiveRefusal {
  if (!isProblem(error)) return { kind: "error" };
  return refusalFrom(
    {
      type: error.problemType,
      code: error.problem.errors?.[0]?.code,
      retryAfterSeconds: retryAfterSeconds(error),
    },
    now,
    failures,
  );
}

/** What the end of a session that never became ready is, for a server that gives only the reason. */
const REFUSED_BY_REASON: Partial<Record<TVLiveEndReason, Refused>> = {
  unsupported_source: { type: "tv_unsupported_source" },
  repeating_clip: { type: "dependency_unavailable", code: "repeating_clip" },
  stopped_by_admin: { type: "tv_stream_stopped" },
  outranked: { type: "tv_stream_limit_reached", code: "source" },
  upstream_lost: { type: "dependency_unavailable" },
  ingest_ended: { type: "dependency_unavailable" },
  server_stopping: { type: "dependency_unavailable" },
  expired: { type: "dependency_unavailable" },
  access_changed: { type: "not_found" },
};

/** Why a start was refused after it had been answered `starting`, from the session it made. */
export function refusalOfSession(
  session: TVLiveSession,
  now: number,
  failures: number,
): LiveRefusal {
  const { refusal, end_reason: reason } = session;
  return refusalFrom(
    refusal
      ? { type: refusal.type, code: refusal.code, retryAfterSeconds: refusal.retry_after_seconds }
      : ((reason && REFUSED_BY_REASON[reason]) ?? { type: "" }),
    now,
    failures,
  );
}

/** A session this player has on the server. */
export interface Held {
  channelId: string;
  session: TVLiveSession;
  /** Its start said that the player takes HEVC. */
  hevc: boolean;
  /** When its start answered: a channel's time to become ready counts from here. */
  sinceMs: number;
  heartbeat: ReturnType<typeof setTimeout> | null;
  /** What its picture stood still, waiting for more. */
  stalls?: LiveStalls;
  /** Its reads so far: only the answer of the last one is heard. */
  reads: number;
  /** Ends the last one, which can wait for its answer for seconds. */
  reading?: AbortController;
  /** The last read of it was to be held until there was something to tell, and was not. */
  notHeld?: boolean;
  /** One that was to be held failed: it is read as from any other server from then on. */
  refusesHeld?: boolean;
  /** It may have ended, or its player failed, since it was last read: read before it is loaded again. */
  suspect?: boolean;
  /**
   * A start the viewer moved on from, unanswered, named it as the one to
   * replace and may still end it: going back to its channel is a start.
   */
  promised?: boolean;
}

/**
 * One start. A request of it that got no answer may have landed all the same,
 * so it is sent again exactly as it was: the server answers the session the
 * first one made, and takes no second stream.
 */
export interface Flight {
  readonly channelId: string;
  readonly attemptId: string;
  readonly replaceSessionId: string | undefined;
  readonly maxTimeshiftSeconds: number | undefined;
  /** Asked once: a repeat has to say the same. */
  readonly capabilities: Promise<LiveCapabilities>;
  /** Whether they name HEVC, once a request went out. */
  hevc: boolean;
  /** How many requests went out: only one that did can have made a session. */
  requests: number;
  /** Requests in a row with no answer, for the wait before the next. */
  lost: number;
  /** When the first request with no answer was given up. */
  lostSinceMs: number | null;
  /** The start has been settled or let go; a later answer belongs to nobody. */
  over: boolean;
}

export const newFlight = (
  deps: LiveSessionDeps,
  channelId: string,
  replaceSessionId: string | undefined,
): Flight => ({
  channelId,
  attemptId: deps.newId(),
  replaceSessionId,
  maxTimeshiftSeconds: deps.maxTimeshiftSeconds,
  capabilities: deps.capabilities?.(channelId) ?? Promise.resolve({}),
  hevc: false,
  requests: 0,
  lost: 0,
  lostSinceMs: null,
  over: false,
});

/** The session a start was answered with, not ready yet as far as anyone knows. */
export const newHeld = (
  { channelId, hevc }: Flight,
  session: TVLiveSession,
  sinceMs: number,
): Held => ({ channelId, session, hevc, sinceMs, heartbeat: null, reads: 0 });

/** What each request of a start asks for: the same every time, or the server does not take it as a repeat. */
export const startBody = (
  flight: Flight,
  capabilities: LiveCapabilities,
  installationId: string,
  playerInstanceId: string,
): TVLiveSessionStart => ({
  installation_id: installationId,
  player_instance_id: playerInstanceId,
  attempt_id: flight.attemptId,
  client_capabilities: capabilities,
  ...(flight.replaceSessionId ? { replace_session_id: flight.replaceSessionId } : {}),
  ...(flight.maxTimeshiftSeconds !== undefined
    ? { max_timeshift_window_seconds: flight.maxTimeshiftSeconds }
    : {}),
});

/** Whether the session's player is given the source's own HEVC. */
export const isHevc = (session: TVLiveSession) => session.playback?.video.codec === "hevc";

export const NO_TIMERS = { retry: null, poll: null, recover: null, away: null, settle: null };
export type Timer = keyof typeof NO_TIMERS;
