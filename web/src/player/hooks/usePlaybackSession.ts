import { diskBufferLimitBytes } from "../diskBuffer/settings";
import type { BufferingMode, BufferingReplan } from "../buffering-quality";
import { useCallback, useEffect, useMemo, useRef, useState, type RefObject } from "react";
import { usePlayerConfig } from "../context/PlayerConfigContext";
import type { PlayerConfig } from "../context/PlayerConfigContext";
import { startPlaybackV2 } from "../start-v2";
import { keepsOriginalStream } from "../utils/planTransport";
import { audioPickIndexOn, type AudioPick } from "../utils/audioChoicePersistence";
import { settleTrackPreferenceWrites } from "../utils/trackPreferenceWrites";
import {
  currentConnectionSource,
  matchesConnectionSource,
  notePlaybackRecovery,
  playbackStartEnded,
  type ConnectionSource,
  type PlaybackNetworkTier,
} from "../bandwidth-probe";
import { hasSequencedProgress, stopSequencedSession } from "../session-mutations";
import {
  connectionLostError,
  describePlanTerminal,
  describePlaybackTransportError,
} from "../playback-errors";
import {
  isTransientPlayerRequestError,
  playbackSessionEndReason,
  PlayerFetchError,
  type PlaybackSessionEndReason,
} from "../player-fetch";
import { useCodecDetection } from "./useCodecDetection";
import { useBrowserEngineCapabilities } from "./useBrowserEngine";
import type { EngineCapabilities } from "../engine/capabilities";
import type { NativeOriginalSupport } from "../engine/routing";
import { playsMP4DefaultAudioTrack } from "../utils/browser";
import {
  buildClientCapabilitiesV3,
  buildClientPlaybackContextV3,
  detectBandwidthEstimateKbpsV3,
  mayChangeSDRPlan,
} from "../client-context-v3";
import { buildRouteEventV3, type RouteEventInput } from "../route-events-v3";
import { reportSessionRouteEventV2 } from "../route-events-v2";
import { replanV2 } from "../lifecycle-v2";
import { takePlaybackIntent } from "../first-frame";
import { buildPlayerStreamUrl } from "../stream-url";
import { resolvePendingSeekTime } from "../utils/pendingSeek";
import { t } from "@/i18n";
import { randomUUID } from "@/lib/uuid";
import {
  FEATURE_OUTPUT_CHANGE_V3,
  MAX_ATTEMPT_COUNT_V3,
  MAX_ATTEMPTED_PLAN_KEYS_V3,
  normalizeQualityPreferenceV3,
  type DecisionResponseV3,
  type FailureV3,
  type PlanV3,
  type RouteEventNameV3,
  type SubtitleInventoryItemV3,
} from "../protocol-v3";
import {
  buildReplanRequestV3,
  buildStartRequestV3,
  routeEventPlanIdentityV3,
  VIDEO_CLIENT_FEATURES_V3,
  type ReplanOptions,
} from "../playback-session-wire-v3";
import type {
  PlayerFileVersion,
  PlayerPlaybackVariant,
  PlayerSubtitleInfo,
  ResumeHints,
} from "../types";

interface PlaybackSessionState {
  /**
   * The server's plan, verbatim. It is the single source of truth for the
   * stream URL, the timeline, the selected tracks, the subtitle inventory and
   * the quality menu — the client derives none of those itself any more.
   */
  plan: PlanV3 | null;
  /**
   * Bumped every time a new plan is adopted. Consumers key stream-reload
   * effects on it rather than on object identity.
   */
  planRevision: number;
  /** Bumped when a network-tier quality_change replan is adopted. */
  networkTierRevision: number;
  streamUrl: string | null;
  sessionId: string | null;
  playbackAttemptId: string | null;
  mediaFileId: number | null;
  initialPosition: number;
  audioTrackIndex: number;
  durationSeconds: number | null;
  subtitleUrls: PlayerSubtitleInfo[];
  qualityPreference: string;
  shouldAutoPlay: boolean;
  loading: boolean;
  replacing: boolean;
  replanning: boolean;
  errorTitle: string | null;
  errorReason?: string | null;
  /**
   * Whether the failure in `error` may pass by itself: the server could not be
   * reached or failed, or it said the refusal is worth repeating.
   */
  errorTransient?: boolean;
  /** How long the server asked to wait before the failed start is tried again. */
  errorRetryAfterSeconds?: number;
  error: string | null;
  initialSubtitleErrorTitle: string | null;
  initialSubtitleError: string | null;
  /**
   * Whether a stream that already played is connected to the server.
   * `reconnecting` while the player retries after a mid-stream drop, `lost`
   * once it gave up; `connectionError` then says why.
   */
  connectionStatus: PlaybackConnectionStatus;
  connectionErrorTitle: string | null;
  connectionError: string | null;
  /** Why the server ended the session, while `connectionStatus` is `ended`. */
  connectionEndReason?: PlaybackSessionEndReason | null;
}

/**
 * `ended` means the server ended the session for good (an administrator
 * stopped it, or it stayed paused too long); the player exits rather than
 * reconnecting.
 */
export type PlaybackConnectionStatus = "connected" | "reconnecting" | "lost" | "ended";

// Mid-stream reconnect backoff: 1s, 2s, 4s, 8s, then every 15s, for about two
// and a quarter minutes in total before the player gives up and asks the
// viewer. A cycle that starts within RECONNECT_STABLE_MS of the previous one
// recovering continues that cycle's budget, so a server that answers the API
// but drops every stream cannot keep the player retrying forever.
export const RECONNECT_BASE_DELAY_MS = 1_000;
export const RECONNECT_MAX_DELAY_MS = 15_000;
export const RECONNECT_MAX_ATTEMPTS = 12;
const RECONNECT_STABLE_MS = 30_000;

// A reconnect reopens a progressive remux on the keyframe FFmpeg's input seek
// lands on, which with a long GOP is often the one it played from before, and
// the remux writes the same bytes for the same origin. A reopened remux that
// drops again within RECONNECT_STABLE_MS, less than this far past where it
// dropped before, is failing at a fixed point in those bytes: the player
// recovers from a failed route instead of reconnecting.
const PROGRESSIVE_REPEAT_DROP_SECONDS = 1;
export const FAILURE_PROGRESSIVE_DROP_REPEATED = "progressive_drop_repeated";
const PROGRESSIVE_DROP_REPEATED_FAILURE: FailureV3 = {
  classification: FAILURE_PROGRESSIVE_DROP_REPEATED,
  message: "The progressive remux dropped again at the same point after it was reopened",
};

/** Delay before reconnect attempt `attempt` (0-based). */
export function reconnectDelayMs(attempt: number): number {
  return Math.min(RECONNECT_MAX_DELAY_MS, RECONNECT_BASE_DELAY_MS * 2 ** Math.max(0, attempt));
}

/**
 * Stops the player's session as it leaves. sendBeacon doesn't support DELETE,
 * so the stop uses fetch keepalive to outlive a closing page. An unloading
 * page sends it at once rather than after any progress still in flight.
 *
 * A player that unmounts while the page stays tells its host once the stop
 * settles: the page it returned to read its watch state while the stop was
 * still on its way.
 */
function stopOnPageExit(config: PlayerConfig, sessionId: string | null, unloading = false) {
  if (!sessionId) return;
  void stopSequencedSession(config, sessionId, true, unloading)
    .catch(() => {
      // Best effort: the session expires server-side.
    })
    .then(() => {
      if (!unloading) config.onSessionStopped?.();
    });
}

/**
 * Whether a failed reconnect request is worth repeating later: the server was
 * unreachable or overloaded, or it asked for a retry. Anything else is its
 * considered answer.
 *
 * `installation_changed` differs by step. A replan always carries the old
 * session's installation, so repeating it cannot succeed; it falls through to
 * a fresh start instead. A refused start has already dropped the cached
 * capabilities, so the next start reads the new installation and can succeed.
 */
function isRetryableReconnectError(error: unknown, step: "replan" | "start"): boolean {
  if (isTransientPlayerRequestError(error)) return true;
  return (
    error instanceof PlayerFetchError &&
    (error.status === 408 ||
      error.status === 429 ||
      error.code === "replan_in_progress" ||
      (step === "start" && error.code === "installation_changed"))
  );
}

/**
 * The tracks a reconnect's fresh start asks for: the ones the lost plan was
 * playing. A burned-in subtitle is flagged so a refusal falls back to playing
 * without it, as the initial start does for bitmap tracks.
 */
function reconnectTrackSelection(plan: PlanV3): {
  audioIndex?: number;
  subtitleIndex?: number;
  subtitleBurnIn: boolean;
} {
  const subtitleIndex = plan.selected_tracks.subtitle?.index;
  const subtitleBurnIn =
    subtitleIndex !== undefined &&
    (plan.subtitle.mode === "burn_in" ||
      plan.subtitle.inventory.some(
        (item) => item.combined_index === subtitleIndex && item.delivery === "burn_in_only",
      ));
  return { audioIndex: plan.selected_tracks.audio?.index, subtitleIndex, subtitleBurnIn };
}

type LoadSessionOutcome =
  | { kind: "adopted" }
  | { kind: "refused"; failure: PlaybackSessionErrorState }
  | { kind: "failed"; error: unknown }
  | { kind: "superseded" };

interface PlaybackSessionErrorState {
  title: string;
  message: string;
}

export interface UsePlaybackSessionResult extends PlaybackSessionState {
  /**
   * The browser decode engine's capabilities, when browser decoding is on and
   * this browser can run it. The player routes `original_http` plans with it.
   */
  browserEngine: EngineCapabilities | null;
  /** What the media element itself plays from an untouched original. */
  nativeOriginalSupport: NativeOriginalSupport;
  /** The quality in use was picked in the player, so the saved bitrate cap does not apply. */
  savedCapIgnored: boolean;
  /** Starts a fresh session against another file (edition/version switch). */
  /**
   * Switches to another version of the title. `onAdopt` gets the adopted
   * plan's revision before the new plan renders, or no revision when the
   * switch does not adopt one.
   */
  switchVersion: (
    fileId: number,
    currentPosition: number,
    onAdopt?: (planRevision?: number) => void,
  ) => void;
  /**
   * Whether the file playing is one the viewer chose, before Play or with
   * `switchVersion`. The next part of a multi-part file keeps the choice.
   */
  versionPinned: () => boolean;
  /** `track_change` replan selecting another audio track by combined index. */
  switchAudioTrack: (index: number, currentPosition: number) => void;
  /**
   * `track_change` replan selecting (or clearing) the server-side subtitle
   * track. Only needed for tracks the server has to render — burn-in and
   * conversion. Sidecar tracks are fetched from the plan's inventory and drawn
   * by the client without involving the server. `storedSubtitleId` names the
   * stored subtitle picked, when the caller knows it, so a queued pick keeps
   * to it if a deletion moves the ordinals before it goes out.
   */
  changeSubtitleTrack: (
    combinedIndex: number | null,
    currentPosition: number,
    storedSubtitleId?: number,
  ) => void;
  /** `quality_change` replan for a label taken from `plan.available_qualities`. */
  changeQuality: (
    label: string,
    currentPosition: number,
    buffering?: BufferingReplan,
    /**
     * Gets the adopted plan's revision before the session's state names that
     * plan, or no revision when the replan is refused; `sent` is false when it
     * was refused before it was sent.
     */
    onAdopt?: (planRevision?: number, sent?: boolean) => void,
    /** A lower rung the player offered: it keeps the session's bitrate cap. */
    offered?: boolean,
  ) => void;
  /**
   * The step-down estimate of the latest Auto lowering, or undefined. The
   * session's own later Auto replans repeat it without a source, so the plan
   * stays lowered; a new start drops it.
   */
  setKeptEstimate: (kbps: number | undefined) => void;
  /** `failure_recovery` replan after the client could not play the plan. */
  recoverFromFailure: (failure: FailureV3, currentPosition: number) => void;
  /**
   * A stream that already played lost its connection to the server. Retries
   * with backoff until the server answers, then resumes at `positionSeconds`,
   * playing again only when `resume` is set. With `lostSessionId`, only while
   * that is still the current session and no start or replan is in flight:
   * a late answer about a session already being replaced changes nothing.
   * Returns whether it took the loss on.
   */
  recoverConnection: (positionSeconds: number, resume: boolean, lostSessionId?: string) => boolean;
  /** Starts a fresh reconnect cycle after the previous one gave up. */
  retryConnection: () => void;
  /**
   * `failure_recovery` replan for a plan the *server* invalidated over the
   * realtime `plan_invalidated` command. Resolves to whether a replacement plan
   * is now playing; the caller reports that back as the command's result.
   */
  invalidatePlan: (planId: string, reason: string, currentPosition: number) => Promise<boolean>;
  /**
   * `seek_reanchor` replan when the target lies outside the seekable window.
   * Resolves with whether a plan at the new position was adopted.
   */
  reanchorSeek: (positionSeconds: number) => Promise<boolean>;
  /**
   * The player moved to `positionSeconds` inside the stream it has, without a
   * replan. A quality, track or output change queued behind the replan in
   * flight then resumes there. Returns true when the session owns the
   * fallback if that change fails before the seek lands.
   */
  reportSeek: (positionSeconds: number) => boolean;
  /** Re-reads the subtitle inventory by replanning with the selection unchanged. */
  refreshSubtitles: (currentPosition: number) => void;
  /** Folds a realtime-delivered inventory entry in without a server round trip. */
  applySubtitleTrack: (track: SubtitleInventoryItemV3) => void;
  /** Keeps transport state current for output-capability replans. */
  updatePlaybackState: (positionSeconds: number, playing: boolean) => void;
  /** Returns the position when a frame confirms a seek or playback progress. */
  reportFramePosition: (
    positionSeconds: number,
    canAdvance: boolean,
    retainedSeek?: number,
  ) => number | undefined;
  /**
   * Called when a transport shows its first frame. Reports `first_frame` once
   * per playback attempt, with `first_frame_ms` measured from the viewer's
   * request when one timed it; later transports of the attempt are ignored.
   */
  reportFirstFrame: () => void;
  /**
   * The player sets it to a function that sends the playing plan's
   * `plan_summary` at once. Every start calls it first, so the summary that
   * may lift a learned limit reaches the server before the start.
   */
  planSummaryFlushRef: RefObject<(() => void) | undefined>;
  /** Reports a playback route event as a diagnostic. Never affects playback. */
  reportEvent: (
    event: RouteEventNameV3,
    extra?: {
      failureClassification?: string;
      fallbackReason?: string;
      /** For `plan_summary`: the adoption it summarizes. */
      adoptionId?: string;
      diagnostics?: Record<string, string | number | boolean | undefined | null>;
      /** The page is closing; the request must outlive it. */
      keepalive?: boolean;
    },
  ) => void;
}

function subtitleSourceOf(source: string): PlayerSubtitleInfo["source"] {
  switch (source) {
    case "external":
    case "embedded":
    case "downloaded":
      return source;
    default:
      return undefined;
  }
}

/**
 * Whether an announced track can join `inventory` at the ordinal the server
 * gave it: it either takes the next free ordinal or re-announces the stored
 * subtitle already at that ordinal. Ordinals are dense, so anything else
 * means the inventory no longer matches the server's.
 */
function canFoldAnnouncedSubtitleTrack(
  inventory: readonly SubtitleInventoryItemV3[],
  track: SubtitleInventoryItemV3,
): boolean {
  const current = inventory.find((item) => item.combined_index === track.combined_index);
  if (!current) return track.combined_index === inventory.length;
  return (
    track.stored_subtitle_id !== undefined &&
    current.stored_subtitle_id === track.stored_subtitle_id
  );
}

/**
 * The stored subtitle a replan's subtitle pick names: the one its caller
 * named, else the one at its ordinal in `inventory`, the inventory it was
 * picked from.
 */
function pickedStoredSubtitleId(
  options: ReplanOptions,
  inventory: readonly SubtitleInventoryItemV3[],
): number | undefined {
  const index = options.subtitle?.index;
  if (index === undefined) return undefined;
  return (
    options.storedSubtitleId ??
    inventory.find((item) => item.combined_index === index)?.stored_subtitle_id
  );
}

/**
 * `options` with its subtitle pick at the ordinal its stored subtitle holds in
 * `to`, or turned off when that stored subtitle is gone. `from` is the
 * inventory the pick was made from.
 */
function withSubtitleOrdinalIn(
  options: ReplanOptions,
  from: readonly SubtitleInventoryItemV3[],
  to: readonly SubtitleInventoryItemV3[],
): ReplanOptions {
  const storedId = pickedStoredSubtitleId(options, from);
  if (storedId === undefined) return options;
  const moved = to.find((item) => item.stored_subtitle_id === storedId)?.combined_index ?? null;
  if (moved === options.subtitle?.index) return options;
  return { ...options, subtitle: moved === null ? null : { id: "", index: moved } };
}

/**
 * Maps the plan's subtitle inventory onto the player's track shape.
 *
 * `index` is the server's combined ordinal, copied verbatim: it is the identity
 * the client echoes back on a track change, and the key every subtitle consumer
 * in the player looks tracks up by. Entries the server publishes as
 * `burn_in_only` have no URL and are kept anyway — they are selectable, and
 * selecting one is what asks the server to burn them in.
 */
function mapSubtitleInventory(
  inventory: SubtitleInventoryItemV3[],
  mediaFileId: number,
  config: PlayerConfig,
): PlayerSubtitleInfo[] {
  const token = config.getAccessToken();
  return inventory.map((item) => ({
    index: item.combined_index,
    media_file_id: mediaFileId,
    track_id: item.track_id,
    burn_in_only: item.delivery === "burn_in_only",
    language: item.language ?? "",
    codec: item.codec,
    label: item.label ?? item.language ?? `Track ${item.combined_index + 1}`,
    source: subtitleSourceOf(item.source),
    forced: item.forced,
    hearing_impaired: item.hearing_impaired,
    sync_key: item.sync_key,
    stored_subtitle_id: item.stored_subtitle_id,
    url: item.url ? buildPlayerStreamUrl(config.apiBaseUrl, item.url, token) : "",
    font_bundle_url: item.font_bundle_url
      ? buildPlayerStreamUrl(config.apiBaseUrl, item.font_bundle_url, token)
      : undefined,
  }));
}

/**
 * Projects a plan onto the session state consumers render from.
 *
 * `durationSeconds` comes from `plan.source.duration_seconds` and nowhere else:
 * the spec forbids substituting the playback engine's reported duration, which
 * on an HLS copy remux is only the length produced so far.
 */
function planToSessionState(
  plan: PlanV3,
  sessionId: string | null,
  playbackAttemptId: string,
  planRevision: number,
  qualityPreference: string,
  shouldAutoPlay: boolean,
  config: PlayerConfig,
): PlaybackSessionState {
  return {
    plan,
    planRevision,
    networkTierRevision: 0,
    streamUrl: buildPlayerStreamUrl(config.apiBaseUrl, plan.stream.url, config.getAccessToken()),
    sessionId,
    playbackAttemptId,
    mediaFileId: plan.effective_media_file_id,
    initialPosition: plan.timeline.player_start_seconds,
    audioTrackIndex: plan.selected_tracks.audio?.index ?? 0,
    durationSeconds: plan.source.duration_seconds ?? null,
    subtitleUrls: mapSubtitleInventory(
      plan.subtitle.inventory,
      plan.effective_media_file_id,
      config,
    ),
    qualityPreference,
    shouldAutoPlay,
    loading: false,
    replacing: false,
    replanning: false,
    errorTitle: null,
    errorReason: null,
    error: null,
    initialSubtitleErrorTitle: null,
    initialSubtitleError: null,
    // A plan was just handed out, so the server is reachable.
    connectionStatus: "connected",
    connectionErrorTitle: null,
    connectionError: null,
  };
}

/**
 * Turns a v3 decision into an error state.
 *
 * A conforming decision has exactly two shapes: a plan or a terminal. The
 * fallback below is defensive handling for a malformed or future response; it
 * is not a third protocol outcome.
 */
function describeDecisionWithoutPlan(decision: DecisionResponseV3): PlaybackSessionErrorState {
  if (decision.terminal) {
    return describePlanTerminal(decision.terminal);
  }
  return {
    title: t("web.player.watch.playbackUnavailable"),
    message: t("web.player.error.notAcceptingRequests"),
  };
}

function describePlaybackSessionError(
  error: unknown,
  fallbackMessage: string,
  phase: "start" | "update" = "start",
): PlaybackSessionErrorState {
  const transportError = describePlaybackTransportError(error, phase);
  if (transportError) {
    return transportError;
  }

  // A request that timed out or could not connect: the browser's own wording
  // ("signal timed out", "Failed to fetch") means nothing to the viewer.
  if (isTransientPlayerRequestError(error)) {
    return {
      title: t("web.player.watch.playbackUnavailable"),
      message: t("web.player.error.serverUnreachable"),
    };
  }

  if (error instanceof Error && error.message.trim().length > 0) {
    return {
      title: t("web.player.watch.playbackUnavailable"),
      message: error.message,
    };
  }

  return {
    title: t("web.player.watch.playbackUnavailable"),
    message: fallbackMessage,
  };
}

/**
 * Owns the v3 playback session: the start decision, the plan it produced, and
 * every replan that supersedes it.
 *
 * 1. On mount: probe the browser → POST `/playback/start` with a v3 request →
 *    adopt the returned plan.
 * 2. Quality, track and recovery changes go to `/playback/{id}/replan`; each
 *    answers with a whole new plan, never a patch.
 * 3. On unmount: DELETE `/playback/{session_id}` with a keepalive fallback.
 */
interface ReplanFailurePolicy {
  /** Retire the active session on a server refusal (e.g. output_change). */
  retireOnRefusal?: boolean;
  /**
   * Predicate for a cap-tightening replan: while true on a refusal or request
   * failure, retire the over-cap session; when false, ignore the stale
   * tightening failure unless `retireOnRefusal` independently applies.
   */
  retireWhileTightened?: () => boolean;
  /**
   * The recovery replaces a stream whose connection dropped, so the server or
   * node that held the session may be gone with it: a failed request (a 404
   * after a restart, `installation_changed`, an unreachable server) goes back
   * to the reconnect, which starts a new session for any answer that is not a
   * plan, instead of showing an error. The stream showed a frame, so this
   * holds even when it never played.
   */
  reconnectOnRequestFailure?: boolean;
}

const NO_RETIRE_POLICY: ReplanFailurePolicy = {};

function carriesQueuedSeek(operation: ReplanOptions["operation"]): boolean {
  return (
    operation === "quality_change" || operation === "track_change" || operation === "output_change"
  );
}

/** A quality and whether the saved bitrate cap goes with it on every start and replan. */
interface QualitySelection {
  quality: string;
  /**
   * Set for an entry picked in the Quality menu, which plays as it does for a
   * viewer with no saved cap: the server holds a rung to its listed rate and
   * to the administrator's limit either way. Sending the listed rate as the
   * cap instead would cost picture under that limit, which then takes audio
   * and container out of it, and would transcode a version its row plays
   * unchanged, because the row lists the video track's rate alone.
   */
  uncapped?: boolean;
}

/** Who asked for a quality change, and which selection it is about. */
interface QualityIntent {
  selection: QualitySelection;
  manual: boolean;
  seq: number;
}

function selectionCapKbps(
  selection: QualitySelection,
  savedCapKbps: number | null | undefined,
): number | null {
  return selection.uncapped ? null : (savedCapKbps ?? null);
}

function mergeReplanFailurePolicy(
  existing: ReplanFailurePolicy,
  incoming: ReplanFailurePolicy,
): ReplanFailurePolicy {
  const retireOnRefusal = existing.retireOnRefusal || incoming.retireOnRefusal || undefined;
  const retireWhileTightened =
    existing.retireWhileTightened && incoming.retireWhileTightened
      ? () => existing.retireWhileTightened!() || incoming.retireWhileTightened!()
      : (existing.retireWhileTightened ?? incoming.retireWhileTightened);
  return retireOnRefusal || retireWhileTightened
    ? { retireOnRefusal, retireWhileTightened }
    : NO_RETIRE_POLICY;
}

/**
 * A play started from a TV channel. Every start of it is sent with
 * `origin: "tv"` and client-owned progress, so it writes no resume point and
 * no history. The server may play another version in place of the one asked for,
 * as for a library play, and prefers one that is as long.
 */
export interface LivePlaybackSource {
  /** Seconds into the file where the channel is at the moment of the call. */
  livePosition: () => number;
}

export function usePlaybackSession(
  requestKey: string,
  versions: PlayerFileVersion[],
  playbackVariants: PlayerPlaybackVariant[] = [],
  fileId?: number,
  initialPosition = 0,
  forceInitialPosition = false,
  qualityPreference?: string | null,
  maxBitrateKbps?: number | null,
  resumeHints?: ResumeHints,
  explicitAudioTrackIndex?: number | null,
  initialSubtitleTrackIndexByFileId?: Record<number, number>,
  initialBitmapSubtitleTrackIndexByFileId?: Record<number, number>,
  allowAlternateVersions = true,
  /** Effective profile mode, seeded by the host without waiting for settings. */
  bufferingMode: BufferingMode = "always",
  /** The viewer chose `fileId`; see `versionPinnedRef`. */
  versionPicked = false,
  /** Current network tier (`unmetered`, `metered`, `low_data`) for mid-session cap replans. */
  networkTier?: PlaybackNetworkTier,
  /** Set for a tuned TV channel; see {@link LivePlaybackSource}. */
  live?: LivePlaybackSource,
  partyPreparation?: { room_id: string; transition_id: string },
): UsePlaybackSessionResult {
  const config = usePlayerConfig();
  const probe = useCodecDetection();
  const browserEngine = useBrowserEngineCapabilities(probe.graphicsHDR);
  const capabilitiesSettled = probe.settled && browserEngine.settled;
  const clientCapabilities = useMemo(
    () => buildClientCapabilitiesV3(probe, browserEngine.capabilities),
    [probe, browserEngine.capabilities],
  );
  const isLiveChannel = live !== undefined;
  // Read again for each title, since the player can stay mounted between two,
  // and never within one: a changed context asks for a new plan.
  const [diskBuffer, setDiskBuffer] = useState({ requestKey, on: diskBufferLimitBytes() > 0 });
  if (diskBuffer.requestKey !== requestKey) {
    setDiskBuffer({ requestKey, on: diskBufferLimitBytes() > 0 });
  }
  const clientPlaybackContext = useMemo(
    () =>
      buildClientPlaybackContextV3(probe, browserEngine.capabilities, {
        reopensProgressiveAtPosition: true,
        // A TV channel is never buffered on disk.
        buffersOnDisk: !isLiveChannel && diskBuffer.on,
      }),
    [probe, browserEngine.capabilities, isLiveChannel, diskBuffer.on],
  );
  const nativeOriginalSupport = useMemo<NativeOriginalSupport>(
    () => ({
      containers: probe.containers,
      videoCodecs: probe.codecsVideo,
      audioCodecs: probe.codecsAudio,
      h264High10: probe.h264High10,
      mp4DefaultAudio: playsMP4DefaultAudioTrack(navigator.userAgent),
    }),
    [probe.codecsAudio, probe.codecsVideo, probe.containers, probe.h264High10],
  );
  const capabilityRequestKey = useMemo(
    () => JSON.stringify([clientCapabilities, clientPlaybackContext]),
    [clientCapabilities, clientPlaybackContext],
  );

  const [state, setState] = useState<PlaybackSessionState>({
    plan: null,
    planRevision: 0,
    networkTierRevision: 0,
    streamUrl: null,
    sessionId: null,
    playbackAttemptId: null,
    mediaFileId: null,
    initialPosition: 0,
    audioTrackIndex: 0,
    durationSeconds: null,
    subtitleUrls: [],
    qualityPreference: normalizeQualityPreferenceV3(qualityPreference),
    shouldAutoPlay: true,
    loading: true,
    replacing: false,
    replanning: false,
    errorTitle: null,
    errorReason: null,
    error: null,
    initialSubtitleErrorTitle: null,
    initialSubtitleError: null,
    connectionStatus: "connected",
    connectionErrorTitle: null,
    connectionError: null,
  });

  const sessionIdRef = useRef<string | null>(null);
  // Stops still in flight for sessions this player has already let go of.
  const pendingStopsRef = useRef(new Set<Promise<void>>());
  const planRef = useRef<PlanV3 | null>(null);
  // What a `plan_summary` reports against, by adoption: the plan may have been
  // replaced, and its session ended, by the time the summary is sent.
  const summaryIdentitiesRef = useRef(
    new Map<
      string,
      {
        route: Pick<
          RouteEventInput,
          "playbackAttemptId" | "sessionId" | "planId" | "planAttemptId" | "planAttemptKey"
        >;
        /** The estimate the plan was requested with. */
        bandwidthEstimateKbps: number | null | undefined;
        /** Connection and network active when this stream opened. */
        connectionSource: ConnectionSource;
      }
    >(),
  );
  // The adoptions already summarized, so a second report of one is dropped.
  const summarizedAdoptionsRef = useRef(new Set<string>());
  const planSummaryFlushRef = useRef<(() => void) | undefined>(undefined);
  // The estimate, bandwidth cap, and network tier on the start or replan in
  // flight; requests are serialized, so the next adoption answers them. Only
  // start and quality_change replans apply quality policy (including version
  // reselection); frozen seeks and track changes keep the prior adopted cap
  // and tier so a waiting tier transition still issues its quality_change.
  const requestedEstimateRef = useRef<number | null | undefined>(undefined);
  const requestedCapRef = useRef<number | null>(maxBitrateKbps ?? null);
  const requestedTierRef = useRef<PlaybackNetworkTier | undefined>(networkTier);
  const requestedQualityRef = useRef<QualitySelection>({
    quality: normalizeQualityPreferenceV3(qualityPreference),
  });
  // The capability report the adopted plan was requested with. A request sent
  // while a new display is still being probed carries a report that never
  // settles as such.
  const planCapabilitiesRef = useRef("");
  const requestedAppliesCapRef = useRef(true);
  const requestedAppliesQualityPolicyRef = useRef(true);
  const activeBandwidthCapRef = useRef<number | null>(maxBitrateKbps ?? null);
  const activeQualityCapRef = useRef<number | null>(maxBitrateKbps ?? null);
  const activePlanTierRef = useRef<PlaybackNetworkTier | undefined>(networkTier);
  const activeNetworkTierRef = useRef<PlaybackNetworkTier | undefined>(networkTier);
  const latestNetworkTierRef = useRef<PlaybackNetworkTier | undefined>(networkTier);
  latestNetworkTierRef.current = networkTier;
  const tierChangeSeqRef = useRef(0);
  const qualitySelectionSeqRef = useRef(0);
  const activeQualityOwnerSeqRef = useRef(0);
  const userPickedQualityRef = useRef(false);
  const pendingManualQualityRef = useRef(false);
  const inFlightQualityRef = useRef<QualityIntent | null>(null);
  const startingRef = useRef<{
    previousSessionId: string | null;
    qualitySeq: number;
    pendingQuality?: {
      send: () => void;
      onFailure: () => void;
    };
  } | null>(null);
  const latestQualitySettingsRef = useRef({
    qualityPreference: normalizeQualityPreferenceV3(qualityPreference),
    maxBitrateKbps: maxBitrateKbps ?? null,
  });
  latestQualitySettingsRef.current = {
    qualityPreference: normalizeQualityPreferenceV3(qualityPreference),
    maxBitrateKbps: maxBitrateKbps ?? null,
  };
  const keptEstimateRef = useRef<number | undefined>(undefined);
  const setKeptEstimate = useCallback((kbps: number | undefined) => {
    keptEstimateRef.current = kbps;
  }, []);
  const planRevisionRef = useRef(0);
  // The revision whose transport failed or lost the server. A plan answered
  // for it brings a new stream, never one taken on the dead transport.
  const failedTransportRevisionRef = useRef<number | null>(null);
  const networkTierRevisionRef = useRef(0);
  const serverFeaturesRef = useRef<string[]>([]);
  const stateRef = useRef(state);
  // Set as soon as the server says an administrator ended the session, before
  // the state carrying it renders, so a caller acting on an older render
  // cannot start a reconnect against it.
  const sessionEndedRef = useRef(false);
  const activeRequestKeyRef = useRef<string | null>(null);
  const activeCapabilityRequestKeyRef = useRef<string | null>(null);
  const playbackPositionRef = useRef(initialPosition);
  const startIntentRef = useRef({
    position: initialPosition,
    forceStartPosition: forceInitialPosition,
    // When the viewer asked for this request, for its first_frame_ms.
    intentAt: null as number | null,
  });
  const hasAdoptedPlanRef = useRef(false);
  const awaitingInitialPlayerPositionRef = useRef(false);
  // A seek or playback progress can supersede a queued request's position.
  // Keep that position across queue replacements and transport startup.
  const replanPositionRef = useRef<
    | { source: "playback" }
    | { source: "seek"; revision: number; reanchor: boolean; retryRevision?: number }
    | null
  >(null);
  const lastFramePositionRef = useRef<number | null>(null);
  const playbackPlayingRef = useRef(true);
  const playbackStartedRef = useRef(false);
  // Whether the viewer means playback to run, as of the current plan. Until
  // that plan's transport shows a frame, the reported transport state is the
  // teardown of the old one or a startup that never got going, so the intent
  // is the one the plan was adopted with.
  const planAutoPlayRef = useRef(true);
  const planTransportShownRef = useRef(false);
  const switchingRef = useRef(false);
  // Whether the file playing is one the viewer chose, before Play or with a
  // version switch. Its starts send `allow_alternate_versions: false`, so Auto
  // under a budget cannot swap in a lower-bitrate sibling.
  const versionPinnedRef = useRef(false);
  // The viewer's latest audio pick, before Play or in the player. Null on Auto.
  const audioPickRef = useRef<AudioPick | null>(null);
  const loadSequenceRef = useRef(0);

  // v3 identity. `playback_attempt_id` spans one whole attempt chain (a start
  // and every replan that follows it); `plan_attempt_id` identifies the single
  // plan currently on screen. Both are minted by the client — the server mints
  // `plan_id` and `plan_attempt_key`, which the client only ever echoes.
  const playbackAttemptIdRef = useRef<string | null>(null);
  const planAttemptIdRef = useRef<string>(randomUUID());
  const attemptedPlanKeysRef = useRef<string[]>([]);
  const attemptCountRef = useRef(1);
  const replanInFlightRef = useRef<{
    options: ReplanOptions;
    loadSequence: number;
    sessionId: string;
  } | null>(null);
  // The attempt whose first frame is still to be reported. `intentAt` is the
  // `performance.now()` of the viewer's request that started it, or null when
  // nothing timed it; the event is still sent, just without a duration.
  const firstFrameRef = useRef<{
    attemptId: string;
    intentAt: number | null;
    reported: boolean;
  } | null>(null);
  // Adoptions in flight, counted per load sequence: a start or a replan whose
  // decision has not been applied yet. The server commits a replacement plan —
  // and starts the copy-safety scan behind it — before the client can read the
  // response, so a `plan_invalidated` command can name a plan this client is
  // still adopting. Waiters registered here are woken once their own sequence
  // has nothing in flight, which lets an invalidation decide against the plan
  // that actually won.
  //
  // The key is what makes the wait bounded. A superseded request — a version
  // switch abandoned mid-flight, a start whose `fetch` never settles — is not a
  // candidate to own the session any more, so waiting for it decides nothing
  // and is worse than not waiting: the server's invalidation deadline is 8s,
  // and a session that misses it is stopped outright. Only the sequence that
  // currently owns the session can still change what the invalidation should
  // decide against, so only it is waited on.
  const adoptionsInFlightRef = useRef(new Map<number, number>());
  const adoptionWaitersRef = useRef<Array<{ loadSequence: number; resolve: () => void }>>([]);
  /** A Restore's `learned_limit: "clear"` that has not gone out yet. */
  const clearOwedRef = useRef(false);
  /**
   * A subtitle announcement arrived while a replan was queued, so the plan in
   * flight may predate the inventory change it announced.
   */
  const subtitleRefreshOwedRef = useRef(false);
  const pendingReplanRef = useRef<{
    options: ReplanOptions;
    loadSequence: number;
    failurePolicy: ReplanFailurePolicy;
    resolve: (adopted: boolean) => void;
    planId: string;
    /** The file the queued request's track ordinals index into. */
    mediaFileId: number;
    /** The subtitle inventory the queued request's subtitle ordinal indexes. */
    subtitleInventory: readonly SubtitleInventoryItemV3[];
    onAdopt?: (planRevision: number) => void;
    onFailure?: () => void;
    qualityIntent?: QualityIntent;
  } | null>(null);
  const issueReplanRef = useRef<
    (
      options: ReplanOptions,
      failurePolicy?: ReplanFailurePolicy,
      reconnect?: boolean,
      onAdopt?: (planRevision: number) => void,
      onFailure?: () => void,
      qualityIntent?: QualityIntent,
    ) => Promise<boolean>
  >(async () => false);
  const qualityRef = useRef<QualitySelection>({
    quality: normalizeQualityPreferenceV3(qualityPreference),
  });
  const adoptedQualityRef = useRef(qualityRef.current);
  // The running mid-stream reconnect, if any. `generation` invalidates the
  // timer and any request of a cycle that has ended, so nothing it started can
  // act after the viewer left, a new start took over, or a plan was adopted.
  const reconnectRef = useRef({
    active: false,
    generation: 0,
    attempts: 0,
    positionSeconds: 0,
    resume: true,
    timer: null as ReturnType<typeof setTimeout> | null,
    recoveredAt: Number.NEGATIVE_INFINITY,
    // The progressive remux a reconnect reopened (its plan revision) and the
    // position it dropped at before, until the viewer seeks.
    reopened: null as { planRevision: number; positionSeconds: number } | null,
  });
  const runReconnectAttemptRef = useRef<(generation: number) => Promise<void>>(async () => {});
  const beginReconnectRef = useRef<
    (positionSeconds: number, resume: boolean, freshBudget: boolean) => void
  >(() => {});

  useEffect(() => {
    stateRef.current = state;
  }, [state]);

  /**
   * Ends the running reconnect cycle, if any. `recovered` records when a cycle
   * got a plan back, so a stream that drops again right away continues that
   * cycle's backoff and budget rather than starting over.
   */
  const endReconnect = useCallback((recovered: boolean) => {
    const reconnect = reconnectRef.current;
    if (!reconnect.active) return;
    reconnect.active = false;
    reconnect.generation += 1;
    if (reconnect.timer !== null) {
      clearTimeout(reconnect.timer);
      reconnect.timer = null;
    }
    if (recovered) reconnect.recoveredAt = Date.now();
  }, []);

  const discardQueuedReplan = useCallback(() => {
    const displaced = pendingReplanRef.current;
    pendingReplanRef.current = null;
    displaced?.onFailure?.();
    displaced?.resolve(false);
  }, []);

  const beginAdoption = useCallback((loadSequence: number) => {
    const inFlight = adoptionsInFlightRef.current;
    inFlight.set(loadSequence, (inFlight.get(loadSequence) ?? 0) + 1);
  }, []);

  /**
   * Counts one in-flight adoption out of its load sequence.
   *
   * A sequence's waiters are woken only when nothing is left in flight for it:
   * a queued replan is dispatched from its predecessor's `finally` before the
   * predecessor is counted out, so the count tracks the whole chain rather than
   * one request.
   */
  const endAdoption = useCallback((loadSequence: number) => {
    const inFlight = adoptionsInFlightRef.current;
    const remaining = (inFlight.get(loadSequence) ?? 0) - 1;
    if (remaining > 0) {
      inFlight.set(loadSequence, remaining);
      return;
    }
    inFlight.delete(loadSequence);
    // A refused seek or retry leaves the same transport running. Let its
    // clock take over once no queued request still needs the target.
    const owner = replanPositionRef.current;
    if (
      loadSequence === loadSequenceRef.current &&
      owner?.source === "seek" &&
      ((owner.reanchor && owner.revision === planRevisionRef.current) ||
        owner.retryRevision === planRevisionRef.current)
    ) {
      replanPositionRef.current = null;
    }
    const waiters = adoptionWaitersRef.current;
    if (waiters.length === 0) return;
    const settled = waiters.filter((waiter) => !inFlight.has(waiter.loadSequence));
    if (settled.length === 0) return;
    adoptionWaitersRef.current = waiters.filter((waiter) => inFlight.has(waiter.loadSequence));
    for (const waiter of settled) waiter.resolve();
  }, []);

  /**
   * Resolves once the sequence that currently owns the session has no start or
   * replan in flight, or null when it has none — callers act synchronously in
   * the common case rather than deferring a turn.
   *
   * A request from a superseded sequence is deliberately not waited for. It can
   * no longer install a plan (every path re-checks the sequence before adopting
   * one), so it has nothing left to say about what an invalidation should
   * decide against, and a hung one would otherwise hold the wait open past the
   * server's deadline and cost the live session its stream.
   */
  const awaitAdoptionSettled = useCallback((): Promise<void> | null => {
    const loadSequence = loadSequenceRef.current;
    if (!adoptionsInFlightRef.current.has(loadSequence)) return null;
    return new Promise<void>((resolve) => {
      adoptionWaitersRef.current.push({ loadSequence, resolve });
    });
  }, []);

  const reportEvent = useCallback(
    (
      event: RouteEventNameV3,
      extra?: {
        failureClassification?: string;
        fallbackReason?: string;
        /** For `plan_summary`: the adoption it summarizes. */
        adoptionId?: string;
        diagnostics?: Record<string, string | number | boolean | undefined | null>;
        /** The page is closing; the request must outlive it. */
        keepalive?: boolean;
      },
    ) => {
      const { keepalive, ...fields } = extra ?? {};
      const attemptId = playbackAttemptIdRef.current;
      if (!attemptId) return;
      let input: RouteEventInput;
      if (event === "plan_summary") {
        if (!serverFeaturesRef.current.includes("playback_plan_summary_v1")) return;
        // Each adoption is summarized once, against its own plan and session.
        // A plan the page adopted again after the back-forward cache
        // ("<revision>.<n>") is summarized against the plan it adopted again.
        const adoptionId = extra?.adoptionId;
        if (!adoptionId || summarizedAdoptionsRef.current.has(adoptionId)) return;
        const identity = summaryIdentitiesRef.current.get(adoptionId.split(".")[0]!);
        if (!identity) return;
        summarizedAdoptionsRef.current.add(adoptionId);
        if (summarizedAdoptionsRef.current.size > 100) {
          const oldest = summarizedAdoptionsRef.current.values().next().value;
          if (oldest) summarizedAdoptionsRef.current.delete(oldest);
        }
        const diagnostics: Record<string, string | number | boolean | undefined | null> = {
          ...extra.diagnostics,
          bandwidth_estimate_kbps: identity.bandwidthEstimateKbps,
        };
        if (
          !serverFeaturesRef.current.includes("connection_recovery_v1") ||
          !matchesConnectionSource(identity.connectionSource)
        ) {
          delete diagnostics.headroom_kbps;
          delete diagnostics.clean_played_ms;
        } else if (
          typeof diagnostics.headroom_kbps === "number" &&
          typeof diagnostics.clean_played_ms === "number"
        ) {
          notePlaybackRecovery(
            diagnostics.headroom_kbps,
            diagnostics.clean_played_ms,
            identity.connectionSource,
          );
        }
        input = {
          event,
          ...identity.route,
          diagnostics,
        };
      } else {
        input = {
          event,
          playbackAttemptId: attemptId,
          ...routeEventPlanIdentityV3(
            planRef.current,
            sessionIdRef.current,
            planAttemptIdRef.current,
          ),
          ...fields,
        };
      }
      const sessionId = input.sessionId;
      if (sessionId && hasSequencedProgress(sessionId)) {
        void reportSessionRouteEventV2(config, sessionId, buildRouteEventV3(input), { keepalive });
      }
      // A terminal start never produced a session; there is nothing to report it against.
    },
    [config],
  );

  /**
   * Adopts a decision as the live session, or surfaces its terminal.
   * Returns whether a plan was adopted.
   *
   * With `keepTransport`, a plan that streams what is already playing
   * (`keepsOriginalStream`) is taken on the playing transport: a subtitle the
   * player draws needs no new stream, and opening one stops the picture while
   * it loads. `planRevision` names the transport, so it stays, and the plan
   * keeps the stream and timeline the player opened.
   */
  const adoptDecision = useCallback(
    (
      decision: DecisionResponseV3,
      /** The report this plan was requested with, or null when a seek kept its recipe. */
      requestCapabilities: string | null,
      initialSubtitleFailure?: PlaybackSessionErrorState | null,
      onAdopt?: (planRevision: number) => void,
      keepTransport = false,
    ): boolean => {
      serverFeaturesRef.current = decision.server_features;
      const answered = decision.playback_plan;
      if (!answered) {
        const failure = describeDecisionWithoutPlan(decision);
        if (decision.terminal) {
          reportEvent("terminal", { failureClassification: decision.terminal.reason });
        }
        // The plan already on screen is left alone. A refused replan surfaces
        // its reason without taking away the stream that is still playing; a
        // refused start had no stream to take away in the first place.
        setState((current) => ({
          ...current,
          loading: false,
          replacing: false,
          replanning: false,
          errorTitle: failure.title,
          errorReason: decision.terminal?.reason ?? null,
          errorTransient: decision.terminal?.retryable ?? false,
          error: failure.message,
        }));
        return false;
      }

      const playing = planRef.current;
      const inPlace =
        keepTransport &&
        !reconnectRef.current.active &&
        failedTransportRevisionRef.current !== planRevisionRef.current &&
        playing !== null &&
        // The decode engine picks its HDR or SDR output when a stream opens.
        (playing.source.dynamic_range === "sdr" ||
          planCapabilitiesRef.current === requestCapabilities) &&
        keepsOriginalStream(playing, answered);
      const plan: PlanV3 =
        inPlace && playing
          ? { ...answered, stream: playing.stream, timeline: playing.timeline }
          : answered;
      if (!inPlace) {
        // A local seek can land and keep playing on the outgoing file while
        // the version starts. Keep that position until the new remux reaches
        // it, even if the viewer hasn't picked a quality yet.
        if (
          startingRef.current &&
          replanPositionRef.current?.source === "playback" &&
          !plan.timeline.can_seek_anywhere
        ) {
          replanPositionRef.current = {
            source: "seek",
            revision: planRevisionRef.current,
            reanchor: false,
          };
        }
        // Any other adopted plan proves the server is reachable and replaces
        // the transport, so it also ends a reconnect in progress. The new
        // transport plays only if the viewer was playing when the connection
        // dropped; the element has been paused since, so its reported state
        // says nothing.
        if (reconnectRef.current.active) playbackPlayingRef.current = reconnectRef.current.resume;
        planAutoPlayRef.current = playbackPlayingRef.current;
        planTransportShownRef.current = false;
        endReconnect(true);
      }
      const sessionId = plan.session_id ?? decision.session_id ?? sessionIdRef.current;
      planAttemptIdRef.current = randomUUID();
      planRef.current = plan;
      // A plan taken on the playing stream keeps the output that stream opened
      // with, so it does not count as planned for a newer report.
      if (!inPlace && requestCapabilities !== null) {
        planCapabilitiesRef.current = requestCapabilities;
      }
      sessionEndedRef.current = false;
      sessionIdRef.current = sessionId ?? null;
      if (!inPlace) planRevisionRef.current += 1;
      // Taken in place, the stream's summary, sent when it stops, names the
      // plan the server now holds for it rather than the one it opened with,
      // while preserving the connection identity from when the stream opened.
      const openedOn = inPlace
        ? summaryIdentitiesRef.current.get(String(planRevisionRef.current))?.connectionSource
        : undefined;
      summaryIdentitiesRef.current.set(String(planRevisionRef.current), {
        route: {
          playbackAttemptId: playbackAttemptIdRef.current ?? "",
          sessionId: sessionId ?? null,
          planId: plan.plan_id,
          planAttemptId: planAttemptIdRef.current,
          planAttemptKey: plan.plan_attempt_key,
        },
        bandwidthEstimateKbps: requestedEstimateRef.current,
        connectionSource: openedOn ?? currentConnectionSource(),
      });
      // An identity outlives its summary, since a plan adopted again after the
      // back-forward cache reports against it; only the newest are kept.
      if (summaryIdentitiesRef.current.size > 100) {
        const oldest = summaryIdentitiesRef.current.keys().next().value;
        if (oldest) summaryIdentitiesRef.current.delete(oldest);
      }
      hasAdoptedPlanRef.current = true;
      if (requestedAppliesCapRef.current) {
        activeBandwidthCapRef.current = requestedCapRef.current;
      }
      if (requestedAppliesQualityPolicyRef.current) {
        activeQualityCapRef.current = requestedCapRef.current;
        activePlanTierRef.current = requestedTierRef.current;
        adoptedQualityRef.current = requestedQualityRef.current;
        // The playing plan owns its cap, but a newer pick owns the menu
        // and the next request, even while a replacement start is adopting.
        if (
          (!startingRef.current ||
            startingRef.current.qualitySeq === activeQualityOwnerSeqRef.current) &&
          pendingReplanRef.current?.options.operation !== "quality_change"
        ) {
          qualityRef.current = requestedQualityRef.current;
        }
      }
      // Recovery may adopt another plan before the first frame. Its start
      // position must not replace a seek still owed to the viewer.
      const resumePosition = plan.timeline.source_start_seconds;
      if (!inPlace && Number.isFinite(resumePosition) && resumePosition >= 0) {
        lastFramePositionRef.current = null;
        if (!replanPositionRef.current) {
          playbackPositionRef.current = resumePosition;
          awaitingInitialPlayerPositionRef.current = resumePosition > 0;
        }
      }

      // Told before the state update, so the caller hears of the adoption
      // before anything can render the new plan.
      onAdopt?.(planRevisionRef.current);
      setState((current) => ({
        ...planToSessionState(
          plan,
          sessionId ?? null,
          playbackAttemptIdRef.current ?? "",
          planRevisionRef.current,
          qualityRef.current.quality,
          playbackPlayingRef.current,
          config,
        ),
        // The playing transport was opened with these; a newer access token
        // or the viewer's pause since must not rebuild it.
        ...(inPlace && { streamUrl: current.streamUrl, shouldAutoPlay: current.shouldAutoPlay }),
        networkTierRevision: networkTierRevisionRef.current,
        initialSubtitleErrorTitle:
          initialSubtitleFailure === undefined
            ? current.initialSubtitleErrorTitle
            : (initialSubtitleFailure?.title ?? null),
        initialSubtitleError:
          initialSubtitleFailure === undefined
            ? current.initialSubtitleError
            : (initialSubtitleFailure?.message ?? null),
      }));
      reportEvent("plan_selected");
      return true;
    },
    [config, endReconnect, reportEvent],
  );

  const liveRef = useRef(live);
  liveRef.current = live;

  const requestStart = useCallback(
    async (
      targetFileId: number,
      position: number,
      forceStartPosition: boolean,
      playbackAttemptId: string,
      subtitleTrackIndex: number | undefined,
      audioTrackIndex: number | null | undefined = explicitAudioTrackIndex,
      startQuality: QualitySelection = qualityRef.current,
    ): Promise<DecisionResponseV3> => {
      // The playing plan's summary goes first: the server applies its
      // recovery before it plans this start, and the kept readings take it
      // before the estimate below is read.
      planSummaryFlushRef.current?.();
      const bandwidthEstimateKbps = detectBandwidthEstimateKbpsV3();
      const bandwidthCapKbps = selectionCapKbps(startQuality, maxBitrateKbps);
      requestedEstimateRef.current = bandwidthEstimateKbps;
      requestedCapRef.current = bandwidthCapKbps;
      requestedTierRef.current = latestNetworkTierRef.current;
      requestedQualityRef.current = startQuality;
      requestedAppliesCapRef.current = true;
      requestedAppliesQualityPolicyRef.current = true;
      // An owed Restore's `clear` goes out once, on this start.
      const clearOwed = clearOwedRef.current;
      clearOwedRef.current = false;
      const body = buildStartRequestV3({
        extraClientFeatures: VIDEO_CLIENT_FEATURES_V3,
        fileId: targetFileId,
        profileId: config.getProfileId() ?? "",
        playbackAttemptId,
        qualityPreference: startQuality.quality,
        allowAlternateVersions: allowAlternateVersions && !versionPinnedRef.current,
        position,
        // A channel's position is never a resume point the server may replace.
        forceStartPosition: forceStartPosition || !!liveRef.current,
        ...(liveRef.current
          ? { origin: "tv" as const, progressPersistence: "client" as const }
          : {}),
        explicitAudioTrackIndex: audioTrackIndex,
        subtitleTrackIndex,
        bandwidthEstimateKbps,
        bandwidthEstimateSource: bandwidthEstimateKbps === undefined ? undefined : "probe",
        bandwidthCapKbps,
        learnedLimit: clearOwed ? "clear" : bufferingMode === "never" ? "ignore" : undefined,
        clientCapabilities,
        clientPlaybackContext,
      });

      if (partyPreparation) body.watch_party_preparation = partyPreparation;

      // The server resolves this start's tracks from the saved series
      // choices, so a pick or an Auto made just before Play has to land first.
      await settleTrackPreferenceWrites();
      return await startPlaybackV2(config, body);
    },
    [
      allowAlternateVersions,
      partyPreparation,
      clientCapabilities,
      clientPlaybackContext,
      config,
      explicitAudioTrackIndex,
      maxBitrateKbps,
      bufferingMode,
    ],
  );

  const stopSession = useCallback(
    (sessionId: string) => {
      const stop = stopSequencedSession(config, sessionId);
      const pendingStops = pendingStopsRef.current;
      pendingStops.add(stop);
      void stop
        .catch(() => {})
        .finally(() => {
          pendingStops.delete(stop);
        });
      return stop;
    },
    [config],
  );

  const retireActiveSession = useCallback(
    (expectedSessionId: string) => {
      if (sessionIdRef.current !== expectedSessionId) return;
      loadSequenceRef.current += 1;
      void stopSession(expectedSessionId).catch(() => {
        // Best effort — stale session will time out server-side.
      });
      planRef.current = null;
      sessionIdRef.current = null;
      planAttemptIdRef.current = randomUUID();
      setState((current) => {
        if (current.sessionId !== expectedSessionId) return current;
        return {
          ...current,
          plan: null,
          streamUrl: null,
          sessionId: null,
          mediaFileId: null,
          initialPosition: 0,
          audioTrackIndex: 0,
          durationSeconds: null,
          subtitleUrls: [],
          loading: false,
          replacing: false,
          replanning: false,
        };
      });
    },
    [stopSession],
  );

  /**
   * Picks which file to *request*. The server owns adaptation — this only
   * expresses which edition the viewer is resuming, which is knowledge the
   * server does not have.
   */
  const selectFileId = useCallback(
    (preferredFileId?: number) => {
      if (preferredFileId) return preferredFileId;
      if (resumeHints?.lastFileId) {
        const exact = versions.find((v) => v.file_id === resumeHints.lastFileId);
        if (exact) return exact.file_id;
      }
      const variantFileId = selectDefaultVariantFile(playbackVariants, versions, resumeHints);
      if (variantFileId) return variantFileId;
      return versions[0]?.file_id ?? null;
    },
    [playbackVariants, resumeHints, versions],
  );

  const loadSession = useCallback(
    async ({
      preferredFileId,
      audioTrackIndex,
      position,
      forceStartPosition,
      allowPreserveExistingSessionOnError,
      replacementErrorMessage,
      initialErrorMessage,
      intentAt,
      reconnect = false,
      tracks,
      onAdopt,
    }: {
      preferredFileId?: number;
      audioTrackIndex?: number | null;
      position: number;
      forceStartPosition: boolean;
      allowPreserveExistingSessionOnError: boolean;
      replacementErrorMessage: string;
      initialErrorMessage: string;
      /** When the viewer asked for this start, for its first_frame_ms. */
      intentAt: number | null;
      /** The start is a reconnect attempt, which must not cancel itself. */
      reconnect?: boolean;
      /** Told the adopted plan's revision before the new plan renders. */
      onAdopt?: (planRevision: number) => void;
      /**
       * Track selection to start with instead of the initial request's, so a
       * restarted session keeps what the viewer picked during playback. An
       * absent `subtitleIndex` is an explicit "subtitles off": a start that
       * names no subtitle track plays without one. `subtitleBurnIn` marks a
       * track the server has to burn in, which gets the same retry without
       * subtitles as a bitmap track at the initial start when it is refused.
       */
      tracks?: { audioIndex?: number; subtitleIndex?: number; subtitleBurnIn?: boolean };
    }): Promise<LoadSessionOutcome> => {
      // Any other start supersedes a running reconnect: it owns the session now.
      if (!reconnect) endReconnect(false);
      const previousState = stateRef.current;
      const previousSessionId = sessionIdRef.current;
      const hasExistingSession = !!previousState.sessionId && !!previousState.streamUrl;
      const loadSequence = ++loadSequenceRef.current;
      replanPositionRef.current = null;
      // A start takes ownership of the quality it sends and supersedes any
      // in-flight quality replan from the previous session so its refusal
      // cannot roll back the replacement session's displayed preference.
      // Keep `pendingManualQualityRef` intact until this start adopts or rolls
      // back, so a second superseding start still sees the pending manual pick.
      const qualitySelectionSeq = ++qualitySelectionSeqRef.current;
      activeQualityOwnerSeqRef.current = qualitySelectionSeq;
      const startQuality = qualityRef.current;
      const adoptedManualPick = pendingManualQualityRef.current;
      // The old request can still hold the replan queue, but its quality
      // can no longer be restored if a pick on the new session is displaced.
      inFlightQualityRef.current = null;
      // A superseding start already includes the latest selection.
      startingRef.current?.pendingQuality?.onFailure();
      startingRef.current = { previousSessionId, qualitySeq: qualitySelectionSeq };
      // The old queue can no longer dispatch on this load. In particular,
      // its recovery must not outrank a pick for the replacement session.
      discardQueuedReplan();
      subtitleRefreshOwedRef.current = false;
      const previousAttempt = {
        playbackAttemptId: playbackAttemptIdRef.current,
        planAttemptId: planAttemptIdRef.current,
        attemptedPlanKeys: [...attemptedPlanKeysRef.current],
        attemptCount: attemptCountRef.current,
      };
      const restorePreviousAttempt = () => {
        playbackAttemptIdRef.current = previousAttempt.playbackAttemptId;
        planAttemptIdRef.current = previousAttempt.planAttemptId;
        attemptedPlanKeysRef.current = previousAttempt.attemptedPlanKeys;
        attemptCountRef.current = previousAttempt.attemptCount;
      };

      setState((current) => ({
        ...current,
        loading: !hasExistingSession,
        replacing: hasExistingSession,
        errorTitle: hasExistingSession ? current.errorTitle : null,
        errorReason: null,
        errorTransient: false,
        errorRetryAfterSeconds: undefined,
        error: hasExistingSession ? current.error : null,
        initialSubtitleErrorTitle: hasExistingSession ? current.initialSubtitleErrorTitle : null,
        initialSubtitleError: hasExistingSession ? current.initialSubtitleError : null,
        ...(reconnect
          ? {}
          : {
              connectionStatus: "connected" as const,
              connectionErrorTitle: null,
              connectionError: null,
            }),
      }));

      // A start begins a new attempt chain: fresh attempt id, empty loop guard.
      let playbackAttemptId = randomUUID();
      playbackAttemptIdRef.current = playbackAttemptId;
      attemptedPlanKeysRef.current = [];
      attemptCountRef.current = 1;

      const retirePreviousSession = (
        nextError?: { title: string; message: string },
        transient?: boolean,
        retryAfterSeconds?: number,
      ) => {
        if (previousSessionId) {
          void stopSession(previousSessionId).catch(() => {
            // Best effort — stale session will time out server-side.
          });
        }
        planRef.current = null;
        sessionIdRef.current = null;
        planAttemptIdRef.current = randomUUID();
        setState((current) => ({
          ...current,
          plan: null,
          streamUrl: null,
          sessionId: null,
          playbackAttemptId,
          mediaFileId: null,
          initialPosition: 0,
          audioTrackIndex: 0,
          durationSeconds: null,
          subtitleUrls: [],
          loading: false,
          replacing: false,
          replanning: false,
          errorTitle: nextError?.title ?? current.errorTitle,
          error: nextError?.message ?? current.error,
          ...(transient === undefined ? {} : { errorTransient: transient }),
          ...(retryAfterSeconds === undefined ? {} : { errorRetryAfterSeconds: retryAfterSeconds }),
        }));
      };

      beginAdoption(loadSequence);
      try {
        const selectedFileId = selectFileId(preferredFileId);
        if (!selectedFileId) {
          throw new Error(t("web.player.error.noPlayableVersion.title"));
        }

        const startAudioTrackIndex = tracks ? tracks.audioIndex : audioTrackIndex;
        const decision = await requestStart(
          selectedFileId,
          position,
          forceStartPosition,
          playbackAttemptId,
          tracks ? tracks.subtitleIndex : initialSubtitleTrackIndexByFileId?.[selectedFileId],
          startAudioTrackIndex,
          startQuality,
        );

        if (loadSequence !== loadSequenceRef.current) {
          const staleSessionId = decision.playback_plan?.session_id ?? decision.session_id;
          if (staleSessionId) {
            await stopSession(staleSessionId).catch(() => {
              // Best effort cleanup for stale session starts.
            });
          }
          return { kind: "superseded" };
        }

        let decisionToAdopt = decision;
        let initialSubtitleFailure: PlaybackSessionErrorState | null = null;
        const bitmapSubtitleTrackIndex = tracks
          ? tracks.subtitleBurnIn
            ? tracks.subtitleIndex
            : undefined
          : initialBitmapSubtitleTrackIndexByFileId?.[selectedFileId];
        if (!decision.playback_plan && bitmapSubtitleTrackIndex !== undefined) {
          initialSubtitleFailure = describeDecisionWithoutPlan(decision);
          if (decision.session_id) {
            void stopSession(decision.session_id).catch(() => {
              // Best effort cleanup for the refused subtitle-bearing start.
            });
          }

          // A fresh attempt id avoids colliding with start idempotency: the
          // retry intentionally changes the request by dropping the bitmap
          // subtitle that made the first plan impossible.
          const fallbackPlaybackAttemptId = randomUUID();
          playbackAttemptId = fallbackPlaybackAttemptId;
          playbackAttemptIdRef.current = fallbackPlaybackAttemptId;
          decisionToAdopt = await requestStart(
            selectedFileId,
            position,
            forceStartPosition,
            fallbackPlaybackAttemptId,
            undefined,
            startAudioTrackIndex,
            startQuality,
          );
          if (!decisionToAdopt.playback_plan) {
            initialSubtitleFailure = null;
          }
        }

        if (loadSequence !== loadSequenceRef.current) {
          const staleSessionId =
            decisionToAdopt.playback_plan?.session_id ??
            decisionToAdopt.session_id ??
            decision.playback_plan?.session_id ??
            decision.session_id;
          if (staleSessionId) {
            await stopSession(staleSessionId).catch(() => {
              // Best effort cleanup for a superseded start/replan chain.
            });
          }
          return { kind: "superseded" };
        }

        // A replan of the previous session can have run while this start waited.
        requestedQualityRef.current = startQuality;
        requestedCapRef.current = selectionCapKbps(startQuality, maxBitrateKbps);
        requestedAppliesCapRef.current = true;
        requestedAppliesQualityPolicyRef.current = true;
        const adopted = adoptDecision(
          decisionToAdopt,
          capabilityRequestKey,
          initialSubtitleFailure,
          onAdopt,
        );
        if (adopted) {
          if (adoptedManualPick) {
            userPickedQualityRef.current = true;
          }
          if (qualitySelectionSeq === activeQualityOwnerSeqRef.current) {
            pendingManualQualityRef.current = false;
          }
          // The kept estimate belonged to the attempt this start replaced.
          keptEstimateRef.current = undefined;
          // A start opens a new attempt. Its first frame is still to come:
          // whatever the player shows until the new transport loads belongs to
          // the attempt it replaced.
          firstFrameRef.current = { attemptId: playbackAttemptId, intentAt, reported: false };
        }
        if (!adopted && hasExistingSession && allowPreserveExistingSessionOnError) {
          restorePreviousAttempt();
          const rollbackQuality =
            qualitySelectionSeq === activeQualityOwnerSeqRef.current
              ? adoptedQualityRef.current
              : undefined;
          if (rollbackQuality !== undefined) {
            qualityRef.current = rollbackQuality;
            pendingManualQualityRef.current = false;
          }
          setState((current) => ({
            ...current,
            loading: false,
            replacing: false,
            ...(rollbackQuality !== undefined
              ? { qualityPreference: rollbackQuality.quality }
              : {}),
            errorTitle: previousState.errorTitle,
            errorReason: previousState.errorReason,
            error: previousState.error,
          }));
          return { kind: "refused", failure: describeDecisionWithoutPlan(decisionToAdopt) };
        }
        if (!adopted) {
          if (qualitySelectionSeq === activeQualityOwnerSeqRef.current) {
            pendingManualQualityRef.current = false;
          }
          retirePreviousSession();
          return { kind: "refused", failure: describeDecisionWithoutPlan(decisionToAdopt) };
        }
        if (adopted && previousSessionId && previousSessionId !== sessionIdRef.current) {
          void stopSession(previousSessionId).catch(() => {
            // Best effort — stale session will time out server-side.
          });
        }
        return { kind: "adopted" };
      } catch (err) {
        if (loadSequence !== loadSequenceRef.current) {
          return { kind: "superseded" };
        }

        if (hasExistingSession && allowPreserveExistingSessionOnError) {
          console.error(replacementErrorMessage, err);
          restorePreviousAttempt();
          const rollbackQuality =
            qualitySelectionSeq === activeQualityOwnerSeqRef.current
              ? adoptedQualityRef.current
              : undefined;
          if (rollbackQuality !== undefined) {
            qualityRef.current = rollbackQuality;
            pendingManualQualityRef.current = false;
          }
          setState((current) => ({
            ...current,
            loading: false,
            replacing: false,
            ...(rollbackQuality !== undefined
              ? { qualityPreference: rollbackQuality.quality }
              : {}),
          }));
          return { kind: "failed", error: err };
        }

        if (qualitySelectionSeq === activeQualityOwnerSeqRef.current) {
          pendingManualQualityRef.current = false;
        }
        const nextError = describePlaybackSessionError(err, initialErrorMessage);
        retirePreviousSession(
          nextError,
          isRetryableReconnectError(err, "start"),
          err instanceof PlayerFetchError ? err.retryAfterSeconds : undefined,
        );
        return { kind: "failed", error: err };
      } finally {
        if (startingRef.current?.qualitySeq === qualitySelectionSeq) {
          const { pendingQuality } = startingRef.current;
          startingRef.current = null;
          // Dispatch before waking tier changes so they see the whole chain.
          if (loadSequence === loadSequenceRef.current) pendingQuality?.send();
          else pendingQuality?.onFailure();
        }
        endAdoption(loadSequence);
      }
    },
    [
      adoptDecision,
      beginAdoption,
      capabilityRequestKey,
      discardQueuedReplan,
      endAdoption,
      endReconnect,
      initialBitmapSubtitleTrackIndexByFileId,
      initialSubtitleTrackIndexByFileId,
      maxBitrateKbps,
      requestStart,
      selectFileId,
      stopSession,
    ],
  );
  const loadSessionRef = useRef(loadSession);
  loadSessionRef.current = loadSession;

  useEffect(() => {
    if (!capabilitiesSettled) return;
    if (activeRequestKeyRef.current === requestKey) {
      return;
    }
    activeRequestKeyRef.current = requestKey;
    activeCapabilityRequestKeyRef.current = capabilityRequestKey;
    activeNetworkTierRef.current = networkTier;
    activePlanTierRef.current = networkTier;
    activeBandwidthCapRef.current = maxBitrateKbps ?? null;
    activeQualityCapRef.current = maxBitrateKbps ?? null;
    tierChangeSeqRef.current += 1;
    const resetQualitySeq = ++qualitySelectionSeqRef.current;
    activeQualityOwnerSeqRef.current = resetQualitySeq;
    userPickedQualityRef.current = false;
    pendingManualQualityRef.current = false;
    inFlightQualityRef.current = null;
    versionPinnedRef.current = versionPicked;
    audioPickRef.current =
      fileId !== undefined && explicitAudioTrackIndex != null
        ? { fileId, index: explicitAudioTrackIndex }
        : null;
    const initialQuality = { quality: normalizeQualityPreferenceV3(qualityPreference) };
    qualityRef.current = initialQuality;
    adoptedQualityRef.current = initialQuality;
    // A channel starts where it is now, not where it was when the page rendered.
    const startPosition = liveRef.current ? liveRef.current.livePosition() : initialPosition;
    const forceStart = forceInitialPosition || !!liveRef.current;
    playbackPositionRef.current = startPosition;
    const intentAt = takePlaybackIntent(requestKey);
    startIntentRef.current = {
      position: startPosition,
      forceStartPosition: forceStart,
      intentAt,
    };
    hasAdoptedPlanRef.current = false;
    awaitingInitialPlayerPositionRef.current = false;
    playbackPlayingRef.current = true;
    playbackStartedRef.current = false;

    void loadSession({
      preferredFileId: fileId,
      position: startPosition,
      forceStartPosition: forceStart,
      allowPreserveExistingSessionOnError: false,
      replacementErrorMessage: "Failed to replace playback request",
      initialErrorMessage: t("web.player.error.fallback.start"),
      intentAt,
    });
  }, [
    capabilityRequestKey,
    capabilitiesSettled,
    explicitAudioTrackIndex,
    fileId,
    forceInitialPosition,
    initialPosition,
    loadSession,
    maxBitrateKbps,
    networkTier,
    qualityPreference,
    requestKey,
    versionPicked,
  ]);

  // A closed tab, a reload or a navigation away never unmounts the player, so
  // the stop goes out from pagehide. A page kept in the back-forward cache can
  // come back playing, so its session stays; the server stops counting it
  // toward the stream limit once its progress reports stop.
  useEffect(() => {
    const onPageHide = (event: PageTransitionEvent) => {
      if (!event.persisted) stopOnPageExit(config, sessionIdRef.current, true);
    };
    window.addEventListener("pagehide", onPageHide);
    return () => window.removeEventListener("pagehide", onPageHide);
  }, [config]);

  // Clean up session on unmount.
  useEffect(() => {
    const pendingStops = pendingStopsRef.current;
    return () => {
      // A start can finish after unmount, before it has published a session ID.
      // Let that reply take the stale-start path and stop its own session
      // instead of adopting it into an abandoned player.
      loadSequenceRef.current += 1;
      // A viewer who leaves while the player reconnects stops the retries.
      endReconnect(false);
      // A start this player left still loading no longer holds off speed tests.
      playbackStartEnded();
      stopOnPageExit(config, sessionIdRef.current);
      // Stops already sent for sessions this player retired, such as one whose
      // new output was refused, can still be on their way too. Each tells the
      // host as it settles, so a slow one cannot hold up the others.
      for (const stop of pendingStops) {
        void stop.catch(() => {}).then(() => config.onSessionStopped?.());
      }
    };
  }, [config, endReconnect]);

  /**
   * Issues one replan and adopts whatever plan comes back.
   *
   * Replans are serialized server-side behind a lease, so a second concurrent
   * request would earn a `409 replan_in_progress`; the in-flight guard here
   * means the client never asks for one.
   *
   * A `reconnect` replan is a reconnect attempt: a refusal is not adopted (the
   * caller falls back to a fresh start) and a failed request is rethrown for
   * the caller to classify instead of being surfaced as an error.
   */
  const replan = useCallback(
    async function issueReplan(
      options: ReplanOptions,
      failurePolicy: ReplanFailurePolicy = NO_RETIRE_POLICY,
      reconnect = false,
      onAdopt?: (planRevision: number) => void,
      onFailure?: () => void,
      qualityIntent?: QualityIntent,
    ): Promise<boolean> {
      const plan = planRef.current;
      const sessionId = sessionIdRef.current;
      const playbackAttemptId = playbackAttemptIdRef.current;
      const isFailureRecovery =
        options.operation === "failure_recovery" || options.operation === "seek_failure_recovery";
      if (isFailureRecovery) {
        // A late failure from the outgoing transport cannot be recovered
        // with the replacement's attempt id, even if the old audio finishes first.
        if (startingRef.current?.previousSessionId === sessionId) {
          onFailure?.();
          return false;
        }
        failedTransportRevisionRef.current = planRevisionRef.current;
      }
      if (!plan || !sessionId || !playbackAttemptId) {
        // A Restore with no plan to replan, as after a start that adopted
        // none, owes its `clear` to the next start.
        if (options.learnedLimit === "clear") clearOwedRef.current = true;
        onFailure?.();
        return false;
      }
      if (replanInFlightRef.current) {
        // Whatever happens to a Restore here, its `clear` is owed to the next
        // request that goes out.
        if (options.learnedLimit === "clear") clearOwedRef.current = true;
        const isPendingOutputChange = options.operation === "output_change";
        const queuedOperation = pendingReplanRef.current?.options.operation;
        const hasQueuedFailureRecovery =
          queuedOperation === "failure_recovery" || queuedOperation === "seek_failure_recovery";
        const hasQueuedOutputChange = queuedOperation === "output_change";
        const isPendingUserIntent =
          options.operation === "track_change" || options.operation === "quality_change";
        const hasQueuedUserIntent =
          queuedOperation === "track_change" || queuedOperation === "quality_change";
        if (
          options.operation === "seek_reanchor" &&
          (hasQueuedOutputChange || hasQueuedUserIntent) &&
          pendingReplanRef.current
        ) {
          // The queued change will open a fresh route at its position anyway;
          // fold a later seek into that queued intent rather than silently
          // dropping the viewer's newest target.
          pendingReplanRef.current = {
            ...pendingReplanRef.current,
            options: {
              ...pendingReplanRef.current.options,
              positionSeconds: options.positionSeconds,
            },
          };
          onFailure?.();
          return false;
        }
        const shouldQueue =
          isFailureRecovery ||
          (isPendingUserIntent && !hasQueuedFailureRecovery) ||
          (isPendingOutputChange && !hasQueuedFailureRecovery && !hasQueuedUserIntent) ||
          (options.operation === "seek_reanchor" && !hasQueuedFailureRecovery);
        if (shouldQueue) {
          // The in-flight replan can belong to the previous session. Count
          // this request on its own load sequence while it waits, so a tier
          // change cannot displace a pick when the replacement start lands.
          const loadSequence = loadSequenceRef.current;
          beginAdoption(loadSequence);
          discardQueuedReplan();
          return new Promise<boolean>((resolve) => {
            pendingReplanRef.current = {
              options,
              loadSequence,
              failurePolicy,
              resolve,
              planId: plan.plan_id,
              mediaFileId: plan.effective_media_file_id,
              subtitleInventory: plan.subtitle.inventory,
              onAdopt,
              onFailure,
              qualityIntent,
            };
          }).finally(() => endAdoption(loadSequence));
        }
        onFailure?.();
        return false;
      }

      if (isFailureRecovery && attemptCountRef.current > MAX_ATTEMPT_COUNT_V3) {
        setState((current) => ({
          ...current,
          replanning: false,
          errorTitle: t("web.player.error.recoveryExhausted.title"),
          error: t("web.player.error.recoveryExhausted.message"),
        }));
        return false;
      }

      // On an intent change nothing failed, so the previous route stays
      // eligible: the loop guard and the recovery counter reset. Only a
      // recovery accumulates them.
      const attemptedPlanKeys = isFailureRecovery
        ? [...attemptedPlanKeysRef.current, plan.plan_attempt_key].slice(
            -MAX_ATTEMPTED_PLAN_KEYS_V3,
          )
        : [];
      const attemptCount = isFailureRecovery ? attemptCountRef.current : 1;

      // Leaving a metered link invalidates any step-down estimate recorded on
      // the previous network; clear it before building the first non-seek
      // unmetered replan (including a queued track_change) so Wi-Fi does not
      // stay pinned to a cellular estimate. Frozen seeks keep the prior recipe,
      // so the follow-up tier-change quality_change clears it instead.
      const isFrozenSeek =
        options.operation === "seek_reanchor" || options.operation === "seek_failure_recovery";
      if (
        !isFrozenSeek &&
        activePlanTierRef.current !== undefined &&
        activePlanTierRef.current !== "unmetered" &&
        latestNetworkTierRef.current === "unmetered"
      ) {
        keptEstimateRef.current = undefined;
      }

      // A lowering or Restore names its own estimate. The client's other Auto
      // replans repeat the kept step-down estimate, without a source because
      // it is not a new observation. The speed-test reading is for starts
      // only: a replan never sends it, so it cannot raise or hold quality
      // mid-title.
      const kept =
        options.bandwidthEstimateKbps === undefined && qualityRef.current.quality === "auto"
          ? keptEstimateRef.current
          : undefined;
      const bandwidthEstimateKbps =
        options.bandwidthEstimateKbps !== undefined ? options.bandwidthEstimateKbps : kept;
      const bandwidthEstimateSource =
        options.bandwidthEstimateKbps !== undefined ? options.bandwidthEstimateSource : undefined;
      const bandwidthCapKbps = selectionCapKbps(qualityRef.current, maxBitrateKbps);
      requestedEstimateRef.current = bandwidthEstimateKbps;
      requestedCapRef.current = bandwidthCapKbps;
      requestedTierRef.current = latestNetworkTierRef.current;
      requestedQualityRef.current = qualityRef.current;
      // Non-seek replans enforce bandwidthCapKbps server-side even though only
      // start and quality_change reselect alternate versions or adopt a tier.
      requestedAppliesCapRef.current =
        options.operation !== "seek_reanchor" && options.operation !== "seek_failure_recovery";
      requestedAppliesQualityPolicyRef.current = options.operation === "quality_change";
      // A Restore that could not go at once rides its `clear` on the request
      // that replaced it.
      const learnedLimit =
        options.learnedLimit ??
        (clearOwedRef.current ? "clear" : bufferingMode === "never" ? "ignore" : undefined);
      clearOwedRef.current = false;
      // Resolve this at dispatch: a failure or a newer choice can displace
      // the request that originally carried the seek.
      const revisionAtDispatch = planRevisionRef.current;
      const positionOwner = replanPositionRef.current;
      const positionSeconds = positionOwner ? playbackPositionRef.current : options.positionSeconds;
      const body = buildReplanRequestV3({
        ...options,
        positionSeconds,
        extraClientFeatures: VIDEO_CLIENT_FEATURES_V3,
        plan,
        playbackAttemptId,
        replanRequestId: randomUUID(),
        planAttemptId: planAttemptIdRef.current,
        qualityPreference: qualityRef.current.quality,
        attemptedPlanKeys,
        attemptCount,
        bandwidthEstimateKbps,
        bandwidthEstimateSource,
        bandwidthCapKbps,
        learnedLimit,
        clientCapabilities,
        clientPlaybackContext,
      });

      const loadSequence = loadSequenceRef.current;
      // A replan issued while a version starts shares its load sequence
      // but still addresses the outgoing session until the start lands.
      const stillCurrent = () =>
        loadSequence === loadSequenceRef.current && sessionId === sessionIdRef.current;
      // Sampled now, not when the request fails: a transport that failed is
      // torn down, and the pause that forces is not the viewer's.
      const playIntent = planTransportShownRef.current
        ? playbackPlayingRef.current
        : planAutoPlayRef.current;
      replanInFlightRef.current = { options, loadSequence, sessionId };
      inFlightQualityRef.current = qualityIntent ?? null;
      beginAdoption(loadSequence);
      setState((current) => ({
        ...current,
        replanning: true,
        errorTitle: null,
        errorReason: null,
        error: null,
      }));

      let adoptedPlan = false;
      try {
        const decision = await replanV2(config, sessionId, body, serverFeaturesRef.current);

        if (!stillCurrent()) return false;

        if (isFailureRecovery) {
          attemptedPlanKeysRef.current = attemptedPlanKeys;
          attemptCountRef.current = Math.min(attemptCount + 1, MAX_ATTEMPT_COUNT_V3 + 1);
        } else if (!reconnect) {
          // A reconnect changes nothing the viewer asked for, so the routes
          // that already failed in this attempt stay excluded.
          attemptedPlanKeysRef.current = [];
          attemptCountRef.current = 1;
        }

        if (reconnect && !decision.playback_plan) return false;
        const tightenedStillActive = failurePolicy.retireWhileTightened?.() ?? false;
        if (
          !decision.playback_plan &&
          !failurePolicy.retireOnRefusal &&
          failurePolicy.retireWhileTightened &&
          !tightenedStillActive
        ) {
          // A tightening replan was refused after the viewer already relaxed
          // the cap back to a value the active stream satisfies; ignore the
          // stale refusal rather than retiring or surfacing an error.
          return false;
        }

        // Keep a refused-start subtitle pinned off across unrelated replans.
        // A successful explicit subtitle choice is the one action that clears
        // the marker and lets the new server-selected track take ownership.
        // A subtitle pick, or a refresh of the subtitle list, answered with
        // the stream already playing changes nothing the transport carries,
        // unless that stream has failed (see failedTransportRevisionRef).
        const adopted = adoptDecision(
          decision,
          isFrozenSeek ? null : capabilityRequestKey,
          options.operation === "track_change" && options.subtitle !== undefined ? null : undefined,
          onAdopt,
          options.operation === "track_change" && options.audio === undefined && !reconnect,
        );
        adoptedPlan = adopted;
        if (!adopted && (failurePolicy.retireOnRefusal || tightenedStillActive)) {
          const pending = pendingReplanRef.current;
          const pendingCanValidateOutput =
            pending?.loadSequence === loadSequence &&
            pending.options.operation !== "seek_reanchor" &&
            pending.options.operation !== "seek_failure_recovery";
          if (pending && pendingCanValidateOutput) {
            // The output or cap refusal proves the predecessor route is
            // incompatible. Let a queued planner-backed intent try the latest
            // evidence, preserving both refusal and tightening policies. Frozen
            // seek replans cannot validate new evidence, so they must not
            // postpone retirement.
            pendingReplanRef.current = {
              ...pending,
              failurePolicy: mergeReplanFailurePolicy(pending.failurePolicy, failurePolicy),
            };
          } else {
            retireActiveSession(sessionId);
          }
        }
        return adopted;
      } catch (err) {
        if (!stillCurrent()) return false;
        if (reconnect) throw err;
        const endReason = playbackSessionEndReason(err);
        if (endReason) {
          // The server ended the session for good: leave rather than show an
          // error or recover into a fresh session.
          sessionEndedRef.current = true;
          setState((current) => ({
            ...current,
            replanning: false,
            connectionStatus: "ended",
            connectionErrorTitle: null,
            connectionError: null,
            connectionEndReason: endReason,
          }));
          return false;
        }
        const tightenedStillActive = failurePolicy.retireWhileTightened?.() ?? false;
        if (failurePolicy.retireOnRefusal && !tightenedStillActive) {
          console.error("Failed to refresh playback output", err);
          return false;
        }
        if (failurePolicy.retireWhileTightened && !tightenedStillActive) {
          // A tightening request failed after the viewer already relaxed the
          // cap; leave the permitted stream running without surfacing a stale
          // error.
          return false;
        }
        if (
          isFailureRecovery &&
          (failurePolicy.reconnectOnRequestFailure ||
            (playbackStartedRef.current && isRetryableReconnectError(err, "replan")))
        ) {
          // The stream broke and the server could not be reached to replace
          // it, or no longer has its session: the connection failed, not
          // necessarily the route. Reconnect rather than strand the viewer on
          // an error.
          beginReconnectRef.current(positionSeconds, playIntent, false);
          return false;
        }
        const nextError = describePlaybackSessionError(
          err,
          t("web.player.error.fallback.update"),
          "update",
        );
        setState((current) => ({
          ...current,
          replanning: false,
          errorTitle: nextError.title,
          errorReason: null,
          errorTransient: isRetryableReconnectError(err, "replan"),
          error: nextError.message,
        }));
        if (tightenedStillActive) {
          retireActiveSession(sessionId);
        }
        return false;
      } finally {
        replanInFlightRef.current = null;
        inFlightQualityRef.current = null;
        if (!adoptedPlan) {
          onFailure?.();
        }
        setState((current) => (current.replanning ? { ...current, replanning: false } : current));

        const pendingReplan = pendingReplanRef.current;
        pendingReplanRef.current = null;
        if (pendingReplan?.loadSequence === loadSequenceRef.current) {
          const recoveryAppliesToCurrentPlan =
            pendingReplan.options.operation !== "failure_recovery" &&
            pendingReplan.options.operation !== "seek_failure_recovery"
              ? true
              : pendingReplan.planId === planRef.current?.plan_id;
          // An audio or subtitle pick names its track by its index in the file
          // it was made on. Once a replan has moved to another file (a quality
          // change to another version), that index means some other track
          // there, so the pick is dropped rather than replayed; the saved
          // series choice still applies from the next start. Subtitles off
          // (null) names no track and still applies.
          const namesTrack =
            pendingReplan.options.audio !== undefined ||
            (pendingReplan.options.subtitle !== undefined &&
              pendingReplan.options.subtitle !== null);
          const trackPickAppliesToCurrentFile =
            !namesTrack || pendingReplan.mediaFileId === planRef.current?.effective_media_file_id;
          const refreshOwed = subtitleRefreshOwedRef.current;
          subtitleRefreshOwedRef.current = false;
          if (!recoveryAppliesToCurrentPlan || !trackPickAppliesToCurrentFile) {
            pendingReplan.onFailure?.();
            pendingReplan.resolve(false);
          } else if (
            refreshOwed &&
            pickedStoredSubtitleId(pendingReplan.options, pendingReplan.subtitleInventory) !==
              undefined
          ) {
            // The plan just adopted may predate the announced change, and a
            // pick by ordinal needs the server's current inventory: the plan
            // is refetched first, and the pick waits behind it.
            void issueReplanRef.current({
              operation: "track_change",
              positionSeconds: pendingReplan.options.positionSeconds,
            });
            if (replanInFlightRef.current) pendingReplanRef.current = pendingReplan;
            else {
              pendingReplan.onFailure?.();
              pendingReplan.resolve(false);
            }
          } else {
            // The menu the pick was made from may predate a deletion that
            // moved its stored subtitle to another ordinal.
            const options = withSubtitleOrdinalIn(
              pendingReplan.options,
              pendingReplan.subtitleInventory,
              planRef.current?.subtitle.inventory ?? pendingReplan.subtitleInventory,
            );
            // A capability change can queue behind a replan created by an older
            // render. Dispatch through the latest callback so its request carries
            // the current output evidence rather than the closed-over snapshot.
            void issueReplanRef
              .current(
                options,
                pendingReplan.failurePolicy,
                false,
                pendingReplan.onAdopt,
                pendingReplan.onFailure,
                pendingReplan.qualityIntent,
              )
              .then(pendingReplan.resolve);
          }
        } else {
          pendingReplan?.onFailure?.();
          pendingReplan?.resolve(false);
        }
        // A refusal and an in-place subtitle change both leave the same
        // transport running. Only settle the last request's own seek.
        if (
          planRevisionRef.current === revisionAtDispatch &&
          !pendingReplan &&
          carriesQueuedSeek(options.operation) &&
          positionOwner?.source === "seek" &&
          (positionOwner.reanchor ||
            (positionOwner.revision !== revisionAtDispatch && !plan.timeline.can_seek_anywhere)) &&
          positionOwner === replanPositionRef.current &&
          stillCurrent() &&
          !sessionEndedRef.current
        ) {
          if (plan.timeline.can_seek_anywhere) {
            // Return control to the element. An immediate tier change
            // still needs the seek if no direct frame has arrived.
            replanPositionRef.current = null;
            playbackPositionRef.current = lastFramePositionRef.current ?? positionSeconds;
          } else if (
            positionOwner.retryRevision === undefined &&
            (positionOwner.revision === planRevisionRef.current ||
              resolvePendingSeekTime(plan.timeline.source_start_seconds, positionSeconds)
                .pendingSeekTime !== null)
          ) {
            // Consume the retry without excluding this replacement's frames.
            // Playback can reach the target while the retry is in flight.
            positionOwner.retryRevision = planRevisionRef.current;
            void issueReplanRef.current({ operation: "seek_reanchor", positionSeconds });
          }
        }
        // Last: a queued replan dispatched just above has already counted
        // itself in, so waiters are not woken between the two links of a chain.
        endAdoption(loadSequence);
      }
    },
    [
      adoptDecision,
      beginAdoption,
      capabilityRequestKey,
      clientCapabilities,
      clientPlaybackContext,
      config,
      discardQueuedReplan,
      endAdoption,
      maxBitrateKbps,
      bufferingMode,
      retireActiveSession,
    ],
  );
  issueReplanRef.current = replan;

  useEffect(() => {
    if (!capabilitiesSettled) return;
    if (
      activeRequestKeyRef.current !== requestKey ||
      activeCapabilityRequestKeyRef.current === capabilityRequestKey
    ) {
      return;
    }
    activeCapabilityRequestKeyRef.current = capabilityRequestKey;

    const plan = planRef.current;
    const sessionId = sessionIdRef.current;
    if (!plan || !sessionId) {
      const startIntent = startIntentRef.current;
      const resumeFromAdoptedPlan = hasAdoptedPlanRef.current;
      void loadSession({
        preferredFileId: fileId,
        position: resumeFromAdoptedPlan ? playbackPositionRef.current : startIntent.position,
        forceStartPosition: resumeFromAdoptedPlan ? true : startIntent.forceStartPosition,
        allowPreserveExistingSessionOnError: false,
        replacementErrorMessage: "Failed to refresh playback output",
        initialErrorMessage: t("web.player.error.fallback.refresh"),
        // Before any plan was adopted, the viewer is still waiting on the
        // Play they pressed, so the replacement start keeps its clock. After
        // one, video has been shown and nobody pressed Play for this start.
        intentAt: resumeFromAdoptedPlan ? null : startIntent.intentAt,
      });
      return;
    }

    if (!serverFeaturesRef.current.includes(FEATURE_OUTPUT_CHANGE_V3)) {
      return;
    }

    // An SDR file plays the same on every display, and a replan would reopen
    // its stream. A replan in flight may bring another file, a
    // fallback version may give way to the requested one, and a failed stream
    // needs replacing, so those still ask.
    if (
      plan.source.dynamic_range === "sdr" &&
      plan.effective_media_file_id === plan.requested_media_file_id &&
      !replanInFlightRef.current &&
      failedTransportRevisionRef.current !== planRevisionRef.current &&
      !mayChangeSDRPlan(planCapabilitiesRef.current, capabilityRequestKey)
    ) {
      return;
    }

    void replan(
      {
        operation: "output_change",
        positionSeconds: playbackPositionRef.current,
      },
      { retireOnRefusal: true },
    );
  }, [
    capabilityRequestKey,
    capabilitiesSettled,
    fileId,
    loadSession,
    replan,
    requestKey,
    retireActiveSession,
  ]);

  useEffect(() => {
    if (!capabilitiesSettled || activeRequestKeyRef.current !== requestKey) return;
    if (networkTier === undefined) {
      activeNetworkTierRef.current = undefined;
      return;
    }
    const previousTier = activeNetworkTierRef.current;
    if (previousTier === undefined) {
      activeNetworkTierRef.current = networkTier;
      return;
    }
    if (previousTier === networkTier) return;
    activeNetworkTierRef.current = networkTier;
    if (sessionEndedRef.current) return;

    const loadSequence = loadSequenceRef.current;
    const tierChangeSeq = ++tierChangeSeqRef.current;
    const applyTierChange = () => {
      if (
        loadSequence !== loadSequenceRef.current ||
        tierChangeSeq !== tierChangeSeqRef.current ||
        sessionEndedRef.current
      ) {
        return;
      }
      // Wait for any in-flight start, replan, or queued replan chain to settle
      // before comparing against the adopted cap or issuing a quality_change,
      // so rapid toggles reconcile against the adopted cap and queued track
      // picks are never discarded.
      const settling = awaitAdoptionSettled();
      if (settling) {
        void settling.then(applyTierChange);
        return;
      }
      if (!planRef.current || !sessionIdRef.current) return;

      // An entry picked in the menu ignores the saved cap on every network.
      // Auto and the saved quality take the cap of the network they are on.
      const nextSelection: QualitySelection = userPickedQualityRef.current
        ? adoptedQualityRef.current
        : { quality: latestQualitySettingsRef.current.qualityPreference };
      const nextQuality = nextSelection.quality;
      const nextCap = () =>
        selectionCapKbps(nextSelection, latestQualitySettingsRef.current.maxBitrateKbps);
      const tierCap = nextCap();
      const qualityChanged = nextQuality !== adoptedQualityRef.current.quality;
      const capChanged =
        tierCap !== activeBandwidthCapRef.current || tierCap !== activeQualityCapRef.current;
      const leavingMetered =
        activePlanTierRef.current !== undefined &&
        activePlanTierRef.current !== "unmetered" &&
        activeNetworkTierRef.current === "unmetered";
      const tierRelaxed =
        leavingMetered ||
        (activePlanTierRef.current === "low_data" && activeNetworkTierRef.current === "metered");
      const reselectSiblingOnRelaxedTier =
        tierRelaxed &&
        !nextSelection.uncapped &&
        planRef.current.effective_media_file_id !== planRef.current.requested_media_file_id;
      const clearMeteredEstimate = leavingMetered && keptEstimateRef.current !== undefined;
      if (
        !qualityChanged &&
        !capChanged &&
        !clearMeteredEstimate &&
        !reselectSiblingOnRelaxedTier
      ) {
        activePlanTierRef.current = activeNetworkTierRef.current;
        return;
      }

      const stillTightened = () => {
        const currentCap = nextCap();
        return (
          currentCap !== null &&
          (activeBandwidthCapRef.current === null || currentCap < activeBandwidthCapRef.current)
        );
      };
      const capTightened = stillTightened();
      const ownsQuality = qualityChanged || qualityRef.current.quality !== nextQuality;
      const qualitySelectionSeq = ownsQuality
        ? ++qualitySelectionSeqRef.current
        : activeQualityOwnerSeqRef.current;
      if (ownsQuality) {
        activeQualityOwnerSeqRef.current = qualitySelectionSeq;
      }
      if (qualityRef.current.quality !== nextQuality) {
        setState((current) => ({ ...current, qualityPreference: nextQuality }));
      }
      qualityRef.current = nextSelection;
      void issueReplanRef.current(
        {
          operation: "quality_change",
          positionSeconds: playbackPositionRef.current,
        },
        capTightened ? { retireWhileTightened: stillTightened } : NO_RETIRE_POLICY,
        false,
        () => {
          adoptedQualityRef.current = nextSelection;
          networkTierRevisionRef.current += 1;
        },
        () => {
          if (
            !qualityChanged ||
            tierChangeSeq !== tierChangeSeqRef.current ||
            qualitySelectionSeq !== activeQualityOwnerSeqRef.current
          ) {
            return;
          }
          const rollbackPreference = adoptedQualityRef.current;
          qualityRef.current = rollbackPreference;
          setState((current) =>
            current.qualityPreference === nextQuality
              ? { ...current, qualityPreference: rollbackPreference.quality }
              : current,
          );
        },
        { selection: nextSelection, manual: false, seq: qualitySelectionSeq },
      );
    };
    applyTierChange();
  }, [
    awaitAdoptionSettled,
    capabilitiesSettled,
    maxBitrateKbps,
    networkTier,
    qualityPreference,
    requestKey,
  ]);

  const switchAudioTrack = useCallback(
    (index: number, currentPosition: number) => {
      const { mediaFileId } = stateRef.current;
      if (mediaFileId !== null) audioPickRef.current = { fileId: mediaFileId, index };

      const plan = planRef.current;
      if (!plan) return;
      // The plan can still show the old track, so compare with the latest pick
      // that can still apply here. A version switch leaves requests behind that
      // cannot: one in flight belongs to its session, and a queued one is only
      // sent if the file is still the one it was picked on.
      const loadSequence = loadSequenceRef.current;
      const queued = pendingReplanRef.current;
      const inFlight = replanInFlightRef.current;
      const queuedAudio =
        queued?.loadSequence === loadSequence && queued.mediaFileId === plan.effective_media_file_id
          ? queued.options.audio
          : undefined;
      const inFlightAudio =
        inFlight?.loadSequence === loadSequence && inFlight.sessionId === sessionIdRef.current
          ? inFlight.options.audio
          : undefined;
      if ((queuedAudio ?? inFlightAudio ?? plan.selected_tracks.audio)?.index === index) return;
      void replan({
        operation: "track_change",
        positionSeconds: currentPosition,
        // Sending the index alone lets the server resolve the identity against
        // the effective file; sending a mismatched pair would be rejected.
        audio: { id: "", index },
      });
    },
    [replan],
  );

  const changeSubtitleTrack = useCallback(
    (combinedIndex: number | null, currentPosition: number, storedSubtitleId?: number) => {
      const plan = planRef.current;
      if (!plan) return;
      void replan({
        operation: "track_change",
        positionSeconds: currentPosition,
        subtitle: combinedIndex == null ? null : { id: "", index: combinedIndex },
        ...(combinedIndex != null && storedSubtitleId !== undefined && { storedSubtitleId }),
      });
    },
    [replan],
  );

  const changeQuality = useCallback(
    (
      label: string,
      currentPosition: number,
      buffering?: BufferingReplan,
      onAdopt?: (planRevision?: number, sent?: boolean) => void,
      offered = false,
    ) => {
      // A lowering waits for nothing: refused while another replan is in
      // flight, it is not sent, and the controller rearms. A Restore waits
      // behind it instead (see `replan`), or behind a start in flight.
      if (
        buffering &&
        buffering.learned_limit !== "clear" &&
        (startingRef.current ||
          replanInFlightRef.current ||
          !planRef.current ||
          !sessionIdRef.current)
      ) {
        onAdopt?.(undefined, false);
        return;
      }
      const normalized = normalizeQualityPreferenceV3(label);
      // Auto always goes back to the saved cap, and an entry picked from the
      // plan's menu drops it. A step-down for buffering, or one the player
      // offered, keeps the cap of what is playing.
      const picked =
        !buffering &&
        !offered &&
        planRef.current?.available_qualities.some((entry) => entry.label === normalized);
      const selection: QualitySelection = {
        quality: normalized,
        uncapped: normalized !== "auto" && (picked || adoptedQualityRef.current.uncapped),
      };
      const qualitySelectionSeq = ++qualitySelectionSeqRef.current;
      activeQualityOwnerSeqRef.current = qualitySelectionSeq;
      if (!buffering) {
        pendingManualQualityRef.current = true;
      }
      qualityRef.current = selection;
      setState((current) => ({ ...current, qualityPreference: normalized }));
      let settled = false;
      const handleFailure = () => {
        if (settled) return;
        settled = true;
        onAdopt?.(undefined);
        if (qualitySelectionSeq !== activeQualityOwnerSeqRef.current) return;
        const surviving = inFlightQualityRef.current;
        if (surviving) {
          activeQualityOwnerSeqRef.current = surviving.seq;
          pendingManualQualityRef.current = surviving.manual;
          qualityRef.current = surviving.selection;
          setState((current) =>
            current.qualityPreference === normalized
              ? { ...current, qualityPreference: surviving.selection.quality }
              : current,
          );
          return;
        }
        if (!buffering) {
          pendingManualQualityRef.current = false;
        }
        const rollbackPreference = adoptedQualityRef.current;
        qualityRef.current = rollbackPreference;
        setState((current) =>
          current.qualityPreference === normalized
            ? { ...current, qualityPreference: rollbackPreference.quality }
            : current,
        );
      };
      // The replan tells onAdopt as it adopts, before the new plan renders; a
      // refusal or displacement runs handleFailure synchronously before any
      // queued replan reads qualityRef.
      const send = () =>
        void issueReplanRef.current(
          {
            operation: "quality_change",
            positionSeconds: currentPosition,
            ...(buffering
              ? {
                  bandwidthEstimateKbps: buffering.bandwidth_estimate_kbps ?? null,
                  bandwidthEstimateSource: buffering.bandwidth_estimate_source,
                  observedThroughputKbps: buffering.observed_throughput_kbps,
                  learnedLimit: buffering.learned_limit,
                }
              : {}),
          },
          NO_RETIRE_POLICY,
          false,
          (planRevision) => {
            settled = true;
            adoptedQualityRef.current = selection;
            if (!buffering) {
              userPickedQualityRef.current = true;
              if (qualitySelectionSeq === activeQualityOwnerSeqRef.current) {
                pendingManualQualityRef.current = false;
              }
            }
            onAdopt?.(planRevision);
          },
          handleFailure,
          { selection, manual: !buffering, seq: qualitySelectionSeq },
        );
      // Replanning the outgoing session would lose the pick when the start
      // lands. Keep only the latest pick and apply it to the replacement.
      const starting = startingRef.current;
      if (starting) {
        starting.pendingQuality?.onFailure();
        starting.pendingQuality = {
          send,
          onFailure: () => {
            if (buffering?.learned_limit === "clear") clearOwedRef.current = true;
            handleFailure();
          },
        };
      } else {
        send();
      }
    },
    [],
  );

  const recoverFromFailure = useCallback(
    (
      failure: FailureV3,
      currentPosition: number,
      failurePolicy: ReplanFailurePolicy = NO_RETIRE_POLICY,
    ) => {
      // While the server is unreachable a transport failure says nothing about
      // the route; the reconnect replaces the transport anyway.
      if (reconnectRef.current.active) return;
      reportEvent("plan_failed", {
        failureClassification: failure.classification,
        ...(failure.message ? { diagnostics: { message: failure.message } } : {}),
      });
      // Through the ref: the player reopens its stream when this callback
      // changes, and `replan` changes with every capability report.
      void issueReplanRef.current(
        { operation: "failure_recovery", positionSeconds: currentPosition, failure },
        failurePolicy,
      );
    },
    [reportEvent],
  );

  // -- Mid-stream reconnect --
  //
  // A stream that already played and then lost the server has not failed its
  // route, so this deliberately avoids `failure_recovery`, which would exclude
  // the route and could push a direct-play viewer onto a transcode. Each
  // attempt first asks for the current route again with a `track_change` that
  // changes nothing (the server keeps the route eligible and answers with a
  // fresh plan at the saved position). A progressive remux reanchors instead:
  // the no-op track_change replans from the top and can hand back a route that
  // already failed in this attempt, while a reanchor reopens the remux at the
  // saved position, as the remux range refusal promises. A reopened remux that
  // drops again at the same point did fail its route, so recoverConnection
  // recovers from that failure instead of starting a cycle. If the session did not
  // survive — a server restart answers 404 — it starts a new session at the
  // same position with the same tracks. Unreachable or overloaded answers back
  // off; any adopted plan ends the cycle; the viewer leaving or another start
  // cancels it.

  const scheduleReconnectAttempt = useCallback((delayMs: number) => {
    const reconnect = reconnectRef.current;
    if (reconnect.timer !== null) clearTimeout(reconnect.timer);
    const generation = reconnect.generation;
    reconnect.timer = setTimeout(() => {
      reconnect.timer = null;
      void runReconnectAttemptRef.current(generation);
    }, delayMs);
  }, []);

  const giveUpReconnect = useCallback(
    (failure: PlaybackSessionErrorState) => {
      endReconnect(false);
      setState((current) => ({
        ...current,
        replacing: false,
        replanning: false,
        connectionStatus: "lost",
        connectionErrorTitle: failure.title,
        connectionError: failure.message,
      }));
    },
    [endReconnect],
  );

  const beginReconnect = useCallback(
    (positionSeconds: number, resume: boolean, freshBudget: boolean) => {
      const reconnect = reconnectRef.current;
      if (reconnect.active) return;
      reconnect.active = true;
      reconnect.generation += 1;
      failedTransportRevisionRef.current = planRevisionRef.current;
      if (freshBudget || Date.now() - reconnect.recoveredAt >= RECONNECT_STABLE_MS) {
        reconnect.attempts = 0;
      }
      reconnect.positionSeconds = Math.max(0, positionSeconds);
      reconnect.resume = resume;
      if (reconnect.attempts >= RECONNECT_MAX_ATTEMPTS) {
        // The stream keeps dropping right after every recovery.
        giveUpReconnect(connectionLostError());
        return;
      }
      setState((current) => ({
        ...current,
        connectionStatus: "reconnecting",
        connectionErrorTitle: null,
        connectionError: null,
      }));
      scheduleReconnectAttempt(freshBudget ? 0 : reconnectDelayMs(reconnect.attempts));
    },
    [giveUpReconnect, scheduleReconnectAttempt],
  );
  beginReconnectRef.current = beginReconnect;

  runReconnectAttemptRef.current = async (generation: number) => {
    const reconnect = reconnectRef.current;
    const isCurrent = () => reconnect.active && reconnect.generation === generation;
    if (!isCurrent()) return;
    // One request at a time: a start or replan already talking to the server
    // for this session decides first; check again once it has settled.
    if (replanInFlightRef.current || adoptionsInFlightRef.current.has(loadSequenceRef.current)) {
      scheduleReconnectAttempt(RECONNECT_BASE_DELAY_MS);
      return;
    }
    reconnect.attempts += 1;
    const retryLater = () => {
      if (reconnect.attempts >= RECONNECT_MAX_ATTEMPTS) {
        giveUpReconnect(connectionLostError());
        return;
      }
      scheduleReconnectAttempt(reconnectDelayMs(reconnect.attempts));
    };
    const positionSeconds = reconnect.positionSeconds;

    if (planRef.current && sessionIdRef.current) {
      try {
        const reopen = planRef.current.delivery === "server_remux_progressive";
        const adopted = await issueReplanRef.current(
          { operation: reopen ? "seek_reanchor" : "track_change", positionSeconds },
          NO_RETIRE_POLICY,
          true,
          reopen
            ? (planRevision) => {
                reconnect.reopened = { planRevision, positionSeconds };
              }
            : undefined,
        );
        // An adopted plan has already ended the cycle.
        if (adopted || !isCurrent()) return;
      } catch (error) {
        if (!isCurrent()) return;
        const endReason = playbackSessionEndReason(error);
        if (endReason) {
          sessionEndedRef.current = true;
          endReconnect(false);
          setState((current) => ({
            ...current,
            replacing: false,
            replanning: false,
            connectionStatus: "ended",
            connectionErrorTitle: null,
            connectionError: null,
            connectionEndReason: endReason,
          }));
          return;
        }
        if (isRetryableReconnectError(error, "replan")) {
          retryLater();
          return;
        }
        // Any other answer means the session is gone (a restart, an expiry);
        // a fresh start at the same position is the authoritative check.
      }
    }

    const plan = planRef.current;
    const outcome = await loadSessionRef.current({
      preferredFileId: plan?.effective_media_file_id ?? stateRef.current.mediaFileId ?? undefined,
      position: positionSeconds,
      forceStartPosition: true,
      allowPreserveExistingSessionOnError: true,
      replacementErrorMessage: "Failed to restart playback after the connection was lost",
      initialErrorMessage: t("web.player.error.fallback.restart"),
      intentAt: null,
      reconnect: true,
      // The plan's selection is the viewer's: the player replans every
      // subtitle pick, sidecar or burned in, so the server's copy stays in
      // step with what is on screen. No subtitle there means subtitles off.
      tracks: plan ? reconnectTrackSelection(plan) : undefined,
    });
    if (!isCurrent()) return;
    if (outcome.kind === "failed") {
      if (isRetryableReconnectError(outcome.error, "start")) {
        retryLater();
        return;
      }
      giveUpReconnect(describePlaybackSessionError(outcome.error, connectionLostError().message));
      return;
    }
    if (outcome.kind === "refused") {
      giveUpReconnect(outcome.failure);
    }
  };

  const recoverConnection = useCallback(
    (positionSeconds: number, resume: boolean, lostSessionId?: string): boolean => {
      // Only a stream that exists can lose its connection, and a session an
      // administrator ended stays ended.
      if (!planRef.current || !sessionIdRef.current || sessionEndedRef.current) return false;
      if (lostSessionId !== undefined) {
        // A request found the session gone. It changes nothing once another
        // session replaced it, or while a start or replan already in flight
        // decides: a version switch, for one, retires the old session first.
        // The next report asks again if the session is still gone.
        if (lostSessionId !== sessionIdRef.current) return false;
        if (
          replanInFlightRef.current ||
          adoptionsInFlightRef.current.has(loadSequenceRef.current)
        ) {
          return false;
        }
      }
      const reconnect = reconnectRef.current;
      const reopened = reconnect.reopened;
      // A session the server no longer has says nothing about the route, even
      // right after a reopened remux: it reconnects, which starts a new one.
      if (
        lostSessionId === undefined &&
        !reconnect.active &&
        reopened !== null &&
        reopened.planRevision === planRevisionRef.current &&
        positionSeconds < reopened.positionSeconds + PROGRESSIVE_REPEAT_DROP_SECONDS &&
        Date.now() - reconnect.recoveredAt < RECONNECT_STABLE_MS
      ) {
        // The pause the failed transport forces is not the viewer's. Until the
        // replacement shows a frame, the player keeps the intent at the drop,
        // also for the reconnect a failed recovery request starts.
        playbackPlayingRef.current = resume;
        planAutoPlayRef.current = resume;
        planTransportShownRef.current = false;
        // A server restart or a dead node can also drop the stream there.
        recoverFromFailure(PROGRESSIVE_DROP_REPEATED_FAILURE, positionSeconds, {
          reconnectOnRequestFailure: true,
        });
        return true;
      }
      beginReconnect(positionSeconds, resume, false);
      return true;
    },
    [beginReconnect, recoverFromFailure],
  );

  const retryConnection = useCallback(() => {
    const reconnect = reconnectRef.current;
    beginReconnect(reconnect.positionSeconds, reconnect.resume, true);
  }, [beginReconnect]);

  // Coming back online is the best moment to try again.
  const reconnecting = state.connectionStatus === "reconnecting";
  useEffect(() => {
    if (!reconnecting) return;
    const onOnline = () => {
      const reconnect = reconnectRef.current;
      if (reconnect.active && reconnect.timer !== null) scheduleReconnectAttempt(0);
    };
    window.addEventListener("online", onOnline);
    return () => window.removeEventListener("online", onOnline);
  }, [reconnecting, scheduleReconnectAttempt]);

  /**
   * Replans off a plan the server invalidated mid-playback.
   *
   * This is an ordinary `failure_recovery`, deliberately: that operation is
   * what folds the current plan's attempt key into `attempted_plan_keys`, so
   * the route the server just disqualified is excluded from the replacement
   * plan without the client reasoning about deliveries at all. The plan
   * revision the adopted plan bumps rebuilds the transport and restores the
   * position, exactly as it does after a client-detected failure.
   *
   * A start or replan already in flight is waited out first. The server commits
   * a replacement plan and starts the copy-safety scan behind it *before* the
   * response reaches the client, so an invalidation can name a plan this client
   * has not adopted yet. Deciding against the plan currently on screen would
   * complete the command as a no-op and then let the pending response install
   * the very route the server just withdrew.
   */
  const invalidatePlan = useCallback(
    async (planId: string, reason: string, currentPosition: number): Promise<boolean> => {
      const settling = awaitAdoptionSettled();
      if (settling) await settling;
      const plan = planRef.current;
      if (!plan) return false;
      // The command names the plan the server invalidated. Once the client has
      // moved past it there is nothing to recover from, and replanning anyway
      // would evict a route the server never complained about. That stays true
      // for a plan id this client has never seen: it is a verdict for a route
      // that has already been replaced, not a reason to tear the session down.
      if (plan.plan_id !== planId) return true;
      const classification = reason.trim().slice(0, 64) || "plan_invalidated";
      reportEvent("plan_invalidated", { fallbackReason: classification });
      return replan({
        operation: "failure_recovery",
        positionSeconds: currentPosition,
        failure: { classification, message: "The server invalidated this plan." },
      });
    },
    [awaitAdoptionSettled, replan, reportEvent],
  );

  const recordSeek = useCallback((positionSeconds: number, reanchor: boolean) => {
    playbackPositionRef.current = positionSeconds;
    awaitingInitialPlayerPositionRef.current = false;
    const deferred = !!startingRef.current?.pendingQuality;
    // A seek outside this stream's window needs another transport, even
    // when this stream has yet to show its first frame.
    if (
      reanchor ||
      startingRef.current ||
      pendingReplanRef.current ||
      (!planTransportShownRef.current && playbackStartedRef.current)
    ) {
      replanPositionRef.current = { source: "seek", revision: planRevisionRef.current, reanchor };
    } else {
      replanPositionRef.current = null;
    }
    return deferred;
  }, []);

  const reanchorSeek = useCallback(
    (positionSeconds: number): Promise<boolean> => {
      if (!Number.isFinite(positionSeconds) || positionSeconds < 0) return Promise.resolve(false);
      reconnectRef.current.reopened = null;
      const deferred = recordSeek(positionSeconds, true);
      reportEvent("seek_reanchor_requested");
      // Like a seek folded into a queued replan, this opens no separate route.
      if (deferred) return Promise.resolve(false);
      return replan({ operation: "seek_reanchor", positionSeconds });
    },
    [recordSeek, replan, reportEvent],
  );

  const reportSeek = useCallback(
    (positionSeconds: number) => {
      // A drop after a seek inside the buffer is not at the point the reopened
      // remux could not read past, even at an earlier position.
      reconnectRef.current.reopened = null;
      if (!Number.isFinite(positionSeconds) || positionSeconds < 0) return false;
      if (recordSeek(positionSeconds, false)) return true;
      const pending = pendingReplanRef.current;
      if (!pending) return false;
      // A recovery or reanchor names a position of its own; the other queued
      // operations only carry where the viewer was when they were asked for.
      if (!carriesQueuedSeek(pending.options.operation)) return false;
      pendingReplanRef.current = { ...pending, options: { ...pending.options, positionSeconds } };
      return true;
    },
    [recordSeek],
  );

  /**
   * Re-reads the subtitle inventory.
   *
   * There is no "refresh" operation in v3, and there does not need to be: a
   * `track_change` that changes nothing returns a fresh plan — inventory
   * included — without excluding the route already playing.
   *
   * A track, quality or output change queued behind the replan in flight
   * returns a fresh plan too, so the refresh leaves it queued rather than
   * replacing the viewer's choice with an echo of the current tracks. A queued
   * pick of a stored subtitle names its ordinal in a menu the change may have
   * moved, so the plan is refetched before it goes out (see the queue's
   * dispatch in `replan`).
   */
  const refreshSubtitles = useCallback(
    (currentPosition: number) => {
      if (!planRef.current) return;
      const queued = pendingReplanRef.current?.options.operation;
      if (queued === "track_change" || queued === "quality_change" || queued === "output_change") {
        subtitleRefreshOwedRef.current = true;
        return;
      }
      void replan({ operation: "track_change", positionSeconds: currentPosition });
    },
    [replan],
  );

  /**
   * Folds a track the server pushed over the realtime socket into the plan's
   * inventory at the ordinal the server assigned it. The ordinal is never
   * derived client-side, which is why the payload carries the whole entry.
   *
   * The ordinal is only meaningful against the server's current inventory.
   * Deleting a stored subtitle shifts the later ones down without telling
   * this player, so the announced ordinal can name a different track in this
   * plan. The track is folded in only when it extends the inventory or
   * re-announces the stored subtitle already there; otherwise the plan is
   * refetched, and the server keeps the viewer's subtitle by its identity.
   */
  const applySubtitleTrack = useCallback(
    (track: SubtitleInventoryItemV3) => {
      const plan = planRef.current;
      if (!plan) return;
      if (!canFoldAnnouncedSubtitleTrack(plan.subtitle.inventory, track)) {
        refreshSubtitles(playbackPositionRef.current);
        return;
      }
      const inventory = [
        ...plan.subtitle.inventory.filter((item) => item.combined_index !== track.combined_index),
        track,
      ].sort((a, b) => a.combined_index - b.combined_index);
      const nextPlan: PlanV3 = { ...plan, subtitle: { ...plan.subtitle, inventory } };
      planRef.current = nextPlan;
      setState((current) => ({
        ...current,
        plan: nextPlan,
        subtitleUrls: mapSubtitleInventory(inventory, nextPlan.effective_media_file_id, config),
      }));
    },
    [config, refreshSubtitles],
  );

  const reportFramePosition = useCallback(
    (seconds: number, canAdvance: boolean, retainedSeek?: number) => {
      const owner = replanPositionRef.current;
      const starting = startingRef.current;
      if (
        (starting && !owner) ||
        state.planRevision !== planRevisionRef.current ||
        (owner?.source === "seek" && owner.reanchor && owner.revision === state.planRevision) ||
        !Number.isFinite(seconds) ||
        seconds < 0
      ) {
        return;
      }
      const timeline = planRef.current?.timeline;
      const start = timeline?.source_start_seconds ?? 0;
      if (owner?.source === "seek" && owner.revision !== state.planRevision) {
        const target = playbackPositionRef.current;
        if (!timeline?.can_seek_anywhere) {
          // A remux can play forward to a target. Starting beyond a backward
          // seek and moving farther away cannot confirm it.
          if (
            seconds < target ||
            (start > target && resolvePendingSeekTime(start, target).pendingSeekTime !== null)
          ) {
            return;
          }
        } else if (owner.reanchor && seconds < target) {
          // Keep the direct stream's actual clock in case the pick fails.
          lastFramePositionRef.current = seconds;
          return;
        }
      }
      // The first decoded frame may be slightly off the plan's anchor.
      // Use the player's seek tolerance until the clock has left startup.
      const last = lastFramePositionRef.current;
      const settling =
        last === null && resolvePendingSeekTime(seconds, start).pendingSeekTime === null;
      const advanced = canAdvance && !settling && seconds > (last ?? start);
      // A local seek can land before another pick queues, or on a new
      // transport while a second change is still in flight.
      const target = owner?.source === "seek" ? playbackPositionRef.current : retainedSeek;
      const reachedTarget =
        target !== undefined &&
        (owner?.source !== "playback" || last === null) &&
        resolvePendingSeekTime(seconds, target).pendingSeekTime === null;
      // During a version switch, only a local seek that actually landed
      // gives the outgoing file a clock the replacement should follow.
      if (starting && owner?.source === "seek" && !reachedTarget) return;
      const confirmed = advanced || reachedTarget;
      const retain = !!starting || !!pendingReplanRef.current || retainedSeek !== undefined;
      if (owner || retain) {
        if (!confirmed) return;
        playbackPositionRef.current = seconds;
        awaitingInitialPlayerPositionRef.current = false;
        replanPositionRef.current = retain ? { source: "playback" } : null;
      }
      lastFramePositionRef.current = seconds;
      return confirmed ? seconds : undefined;
    },
    [state.planRevision],
  );

  const updatePlaybackState = useCallback((positionSeconds: number, playing: boolean) => {
    if (Number.isFinite(positionSeconds) && positionSeconds >= 0) {
      const isUninitializedPlayerZero =
        awaitingInitialPlayerPositionRef.current &&
        !playing &&
        positionSeconds === 0 &&
        playbackPositionRef.current > 0;
      // A file change or seek preview can republish the previous clock.
      if (!replanPositionRef.current && !isUninitializedPlayerZero) {
        playbackPositionRef.current = positionSeconds;
        awaitingInitialPlayerPositionRef.current = false;
      }
    }
    // Until the current plan's transport shows a frame, a paused report is the
    // element between transports, not the viewer: the plan replacing one that
    // fails before its first frame plays if this one was going to.
    if (playing) {
      playbackStartedRef.current = true;
      playbackPlayingRef.current = true;
    } else if (playbackStartedRef.current && planTransportShownRef.current) {
      playbackPlayingRef.current = false;
    }
  }, []);

  const reportFirstFrame = useCallback(() => {
    // The current plan's transport is on screen: from here its reported state
    // is the viewer's intent.
    planTransportShownRef.current = true;
    const attempt = firstFrameRef.current;
    // Until a start's plan is adopted, the attempt id has already moved on and
    // the frame on screen belongs to the attempt being replaced.
    if (!attempt || attempt.reported || attempt.attemptId !== playbackAttemptIdRef.current) return;
    attempt.reported = true;
    reportEvent(
      "first_frame",
      attempt.intentAt === null
        ? undefined
        : { diagnostics: { first_frame_ms: Math.round(performance.now() - attempt.intentAt) } },
    );
  }, [reportEvent]);

  const switchVersion = useCallback(
    (newFileId: number, currentPosition: number, onAdopt?: (planRevision?: number) => void) => {
      if (
        !allowAlternateVersions ||
        switchingRef.current ||
        newFileId === stateRef.current.mediaFileId
      ) {
        onAdopt?.(undefined);
        return;
      }
      switchingRef.current = true;
      versionPinnedRef.current = true;
      let adopted = false;
      // The viewer picked the version in the player: the new attempt's first
      // frame is timed from here.
      const intentAt = performance.now();
      const audioTrackIndex = audioPickIndexOn(newFileId, audioPickRef.current, versions);

      (async () => {
        try {
          await loadSession({
            preferredFileId: newFileId,
            audioTrackIndex,
            position: currentPosition,
            forceStartPosition: true,
            // The server retires the old session before it attempts a
            // replacement start. A failed response therefore cannot leave the
            // old plan active on the client.
            allowPreserveExistingSessionOnError: false,
            replacementErrorMessage: "Failed to switch playback version",
            initialErrorMessage: t("web.player.error.fallback.switchVersion"),
            intentAt,
            onAdopt: (revision) => {
              adopted = true;
              onAdopt?.(revision);
            },
          });
        } finally {
          switchingRef.current = false;
          if (!adopted) onAdopt?.(undefined);
        }
      })();
    },
    [allowAlternateVersions, loadSession, versions],
  );
  const versionPinned = useCallback(() => versionPinnedRef.current, []);

  return {
    ...state,
    browserEngine: browserEngine.capabilities,
    nativeOriginalSupport,
    savedCapIgnored: adoptedQualityRef.current.uncapped === true,
    switchVersion,
    versionPinned,
    switchAudioTrack,
    changeSubtitleTrack,
    changeQuality,
    setKeptEstimate,
    recoverFromFailure,
    recoverConnection,
    retryConnection,
    invalidatePlan,
    reanchorSeek,
    reportSeek,
    refreshSubtitles,
    applySubtitleTrack,
    updatePlaybackState,
    reportFramePosition,
    reportFirstFrame,
    reportEvent,
    planSummaryFlushRef,
  };
}

/**
 * Resolves the default file for the variant the viewer is resuming.
 *
 * This is edition/part selection, not adaptation: it answers "which cut of this
 * item" from client-held resume state. Which encode of that cut plays is the
 * server's decision.
 */
function selectDefaultVariantFile(
  playbackVariants: PlayerPlaybackVariant[],
  versions: PlayerFileVersion[],
  resumeHints?: ResumeHints,
): number | null {
  if (playbackVariants.length === 0) {
    return null;
  }

  let candidateVariants = playbackVariants;
  if (
    resumeHints?.lastEditionKey &&
    playbackVariants.some((variant) => variant.edition_key === resumeHints.lastEditionKey)
  ) {
    candidateVariants = playbackVariants.filter(
      (variant) => variant.edition_key === resumeHints.lastEditionKey,
    );
  } else if (playbackVariants.some((variant) => !variant.edition_key)) {
    candidateVariants = playbackVariants.filter((variant) => !variant.edition_key);
  }

  for (const variant of candidateVariants) {
    const firstPart = [...(variant.parts ?? [])].sort((a, b) => a.part_index - b.part_index)[0];
    if (!firstPart) {
      continue;
    }

    if (firstPart.default_file_id != null) {
      const known = versions.find((version) => version.file_id === firstPart.default_file_id);
      if (known) return known.file_id;
    }

    const firstVersion = (firstPart.versions ?? [])[0];
    if (firstVersion) return firstVersion.file_id;
  }

  return null;
}
