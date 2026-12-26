import { useEffect, useMemo, useRef, useState, useCallback, type RefObject } from "react";
import { toast } from "sonner";
import { captureProfileRequestContextAs } from "@/api/client";
import { t, useAppLanguage } from "@/i18n";
import { useReportMediaProgress } from "@/hooks/queries/progress";
import {
  CHAPTER_SLEEP_LEAD_SECONDS,
  buildPlayerChapters,
  chapterSleepEnd,
  nextChapterStart,
  prevChapterStart,
} from "@/lib/audiobooks/chapters";
import type { AudiobookFile } from "@/lib/audiobooks/types";
import { getPersistedVolume, persistVolume } from "@/player/components/VolumeControl";
import {
  buildClientCapabilitiesV3,
  buildClientPlaybackContextV3,
  detectBandwidthEstimateKbpsV3,
} from "@/player/client-context-v3";
import { mediaElementReleased } from "@/player/bandwidth-probe";
import { usePlayerConfig } from "@/player/context/PlayerConfigContext";
import { replanV2 } from "@/player/lifecycle-v2";
import { sendSessionProgress, stopSequencedSession } from "@/player/session-mutations";
import { startPlaybackV2 } from "@/player/start-v2";
import { randomUUID } from "@/lib/uuid";
import { describePlanTerminal } from "@/player/playback-errors";
import {
  MAX_ATTEMPT_COUNT_V3,
  MAX_ATTEMPTED_PLAN_KEYS_V3,
  QUALITY_ORIGINAL_V3,
  type DecisionResponseV3,
  type FailureV3,
  type PlanV3,
} from "@/player/protocol-v3";
import type { PlaybackRealtimeCommandEnvelope } from "@/player/realtime-protocol";
import { reportSessionRouteEventV2 } from "@/player/route-events-v2";
import { buildRouteEventV3 } from "@/player/route-events-v3";
import { buildPlayerStreamUrl } from "@/player/stream-url";
import type { PlayerChapter } from "@/player/types";
import { useCodecDetection } from "@/player/hooks/useCodecDetection";
import { usePlaybackRealtime } from "@/player/hooks/usePlaybackRealtime";
import { buildReplanRequestV3, buildStartRequestV3 } from "@/player/playback-session-wire-v3";
import type { SleepSetting } from "@/player/components/SleepTimerMenu";
import { smartRewindSeconds } from "./smartRewind";
import { clampAudiobookRate, getBookRate, setBookRate } from "./useAudiobookPrefs";

const REPORT_INTERVAL_MS = 10_000;

export interface UseAudiobookPlaybackOptions {
  contentId: string;
  files: AudiobookFile[];
  initialPositionSeconds: number;
  autoPlay?: boolean;
  smartRewindEnabled?: boolean;
  onStopRequested?: () => void;
}

export interface AudiobookPlayback {
  audioRef: RefObject<HTMLAudioElement | null>;
  streamUrl: string;
  hasFile: boolean;
  playing: boolean;
  currentTime: number;
  duration: number;
  buffered: TimeRanges | null;
  rate: number;
  chapters: PlayerChapter[];
  currentChapter: PlayerChapter | null;
  /** Seconds until the current chapter ends at the current speed; 0 without one. */
  chapterTimeLeft: number;
  volume: number;
  muted: boolean;
  togglePlay: () => void;
  seekTo: (seconds: number) => void;
  skip: (delta: number) => void;
  setRate: (r: number) => void;
  setVolume: (volume: number) => void;
  setMuted: (muted: boolean) => void;
  nextChapter: () => void;
  prevChapter: () => void;
  sleep: {
    setting: SleepSetting;
    remainingMs: number | null;
    /** Whether a chapter ends at or after the playhead, for the timer to pause at. */
    endOfChapterAvailable: boolean;
  };
  setSleep: (next: SleepSetting) => void;
}

interface AudiobookSessionState {
  sessionId: string | null;
  streamUrl: string;
}

interface AudiobookPart {
  file: AudiobookFile;
  start: number;
  end: number;
}

function safeNumber(value: number): number {
  return Number.isFinite(value) && value >= 0 ? value : 0;
}

function audiobookAbsoluteTime(
  partStartSeconds: number,
  timelineOffsetSeconds: number,
  playerSeconds: number,
): number {
  const timelineOffset = Number.isFinite(timelineOffsetSeconds) ? timelineOffsetSeconds : 0;
  return Math.max(0, safeNumber(partStartSeconds) + timelineOffset + safeNumber(playerSeconds));
}

function buildParts(files: AudiobookFile[]): AudiobookPart[] {
  const parts: AudiobookPart[] = [];
  let offset = 0;
  for (const file of files) {
    const duration = safeNumber(file.duration_seconds ?? 0);
    parts.push({ file, start: offset, end: offset + duration });
    offset += duration;
  }
  return parts;
}

function totalDuration(parts: AudiobookPart[]): number {
  return parts.reduce((max, part) => Math.max(max, part.end), 0);
}

function clampedBookTime(seconds: number, duration: number): number {
  const value = safeNumber(seconds);
  if (duration <= 0) {
    return value;
  }
  return Math.max(0, Math.min(value, Math.max(0, duration - 1)));
}

function findPartIndex(parts: AudiobookPart[], seconds: number): number {
  if (parts.length === 0) {
    return -1;
  }
  const time = safeNumber(seconds);
  const index = parts.findIndex(
    (part) => time >= part.start && time < Math.max(part.end, part.start + 1),
  );
  if (index >= 0) {
    return index;
  }
  return time >= parts[parts.length - 1]!.end ? parts.length - 1 : 0;
}

function localTimeForPart(part: AudiobookPart | undefined, absoluteSeconds: number): number {
  if (!part) {
    return 0;
  }
  const duration = safeNumber(part.file.duration_seconds ?? 0);
  const local = safeNumber(absoluteSeconds) - part.start;
  if (duration <= 0) {
    return Math.max(0, local);
  }
  return Math.max(0, Math.min(local, Math.max(0, duration - 1)));
}

function absoluteBufferedRanges(
  ranges: TimeRanges,
  part: AudiobookPart | undefined,
  bookDuration: number,
  timelineOffsetSeconds = 0,
): TimeRanges {
  if (!part) {
    return { length: 0, start: () => 0, end: () => 0 } as TimeRanges;
  }
  const timelineOffset = Number.isFinite(timelineOffsetSeconds) ? timelineOffsetSeconds : 0;
  const out: Array<{ start: number; end: number }> = [];
  for (let i = 0; i < ranges.length; i++) {
    const start = Math.max(
      0,
      Math.min(bookDuration, part.start + timelineOffset + safeNumber(ranges.start(i))),
    );
    const end = Math.max(
      0,
      Math.min(bookDuration, part.start + timelineOffset + safeNumber(ranges.end(i))),
    );
    if (end > start) {
      out.push({ start, end });
    }
  }
  return {
    length: out.length,
    start(index: number) {
      const range = out[index];
      if (!range) throw new Error("TimeRanges index out of bounds");
      return range.start;
    },
    end(index: number) {
      const range = out[index];
      if (!range) throw new Error("TimeRanges index out of bounds");
      return range.end;
    },
  } as TimeRanges;
}

function readNumericPayload(
  payload: Record<string, unknown> | undefined,
  ...keys: string[]
): number | null {
  if (!payload) {
    return null;
  }
  for (const key of keys) {
    const value = payload[key];
    if (typeof value === "number" && Number.isFinite(value)) {
      return value;
    }
  }
  return null;
}

function readStringPayload(
  payload: Record<string, unknown> | undefined,
  key: string,
): string | null {
  const value = payload?.[key];
  return typeof value === "string" && value.trim().length > 0 ? value.trim() : null;
}

export function useAudiobookPlayback({
  contentId,
  files,
  initialPositionSeconds,
  autoPlay = true,
  smartRewindEnabled = true,
  onStopRequested,
}: UseAudiobookPlaybackOptions): AudiobookPlayback {
  const config = usePlayerConfig();
  const onStopRequestedRef = useRef(onStopRequested);
  useEffect(() => {
    onStopRequestedRef.current = onStopRequested;
  }, [onStopRequested]);
  // The same probe the video player uses: its audio codecs are already tested
  // against `audio/mp4` as well as `video/mp4`, so an audio-only source is
  // described honestly without a second detection path.
  const capabilityProbe = useCodecDetection();
  const capabilitiesSettled = capabilityProbe.settled;
  const clientCapabilities = useMemo(
    () => buildClientCapabilitiesV3(capabilityProbe),
    [capabilityProbe],
  );
  const clientPlaybackContext = useMemo(
    () => buildClientPlaybackContextV3(capabilityProbe),
    [capabilityProbe],
  );
  const audioRef = useRef<HTMLAudioElement>(null);
  const parts = useMemo(() => buildParts(files), [files]);
  const duration = useMemo(() => totalDuration(parts), [parts]);
  const language = useAppLanguage();
  const chapters = useMemo(
    () => buildPlayerChapters(files),
    // eslint-disable-next-line react-hooks/exhaustive-deps -- untitled chapters get a translated fallback title
    [files, language],
  );
  const [activeFileIndex, setActiveFileIndex] = useState(() => {
    return findPartIndex(parts, initialPositionSeconds);
  });
  const [playing, setPlaying] = useState(false);
  const [currentTime, setCurrentTime] = useState(() =>
    clampedBookTime(initialPositionSeconds, duration),
  );
  const [buffered, setBuffered] = useState<TimeRanges | null>(null);
  const [rate, setRateState] = useState(() => getBookRate(contentId) ?? 1);
  const [volume, setVolumeState] = useState(() => getPersistedVolume().volume);
  const [muted, setMutedState] = useState(() => getPersistedVolume().muted);
  const [sessionState, setSessionState] = useState<AudiobookSessionState>({
    sessionId: null,
    streamUrl: "",
  });
  const [sourceRevision, setSourceRevision] = useState(0);

  const reportProgress = useReportMediaProgress();
  const activePart = activeFileIndex >= 0 ? parts[activeFileIndex] : undefined;
  const fileId = activePart?.file.id;
  const currentTimeRef = useRef(currentTime);
  const activePartRef = useRef<AudiobookPart | undefined>(activePart);
  const activeFileIndexRef = useRef(activeFileIndex);
  const sessionIdRef = useRef<string | null>(null);
  const planRef = useRef<PlanV3 | null>(null);
  const playbackAttemptIdRef = useRef<string | null>(null);
  const planAttemptIdRef = useRef(randomUUID());
  const attemptedPlanKeysRef = useRef<string[]>([]);
  const attemptCountRef = useRef(1);
  const replanInFlightPlanKeyRef = useRef<string | null>(null);
  const failedPlanKeyRef = useRef<string | null>(null);
  const timelineOffsetSecondsRef = useRef(0);
  const canSeekAnywhereRef = useRef(true);
  const reportRef = useRef<(pos: number, final?: boolean) => void>(() => {});
  const reportSessionRef = useRef<(pos: number, isPaused: boolean, keepalive?: boolean) => void>(
    () => {},
  );
  const pendingLocalSeekRef = useRef<number | null>(
    localTimeForPart(activePart, clampedBookTime(initialPositionSeconds, duration)),
  );
  const playAfterSourceSwitchRef = useRef(false);
  const autoPlayPendingRef = useRef(autoPlay);
  const playingRef = useRef(false);
  // Set when the last part ended and its session was stopped. The element
  // keeps its (now revoked) source; the next Play or seek starts a new
  // attempt instead of touching it.
  const endedRef = useRef(false);
  // Wall-clock time playback last paused, for smart rewind on resume. Cleared
  // by explicit seeks so a hand-picked position is never second-guessed.
  const pausedAtRef = useRef<number | null>(null);

  const [sleepSetting, setSleepSetting] = useState<SleepSetting>({ kind: "off" });
  // Where the end-of-chapter timer pauses, in book seconds; null unless that
  // timer is set. The ref is for seeks and media events, which must see a new
  // target before the next render.
  const [sleepChapterEndSeconds, setSleepChapterEndSeconds] = useState<number | null>(null);
  const sleepChapterEndRef = useRef<number | null>(null);
  // Counts loaded sources. Replacing a playing source sends no pause event, so
  // `playing` doesn't change and can't tell the timer its clock is back.
  const [sourceLoads, setSourceLoads] = useState(0);
  const chaptersRef = useRef(chapters);
  useEffect(() => {
    chaptersRef.current = chapters;
  }, [chapters]);

  const setSleepAt = useCallback((next: SleepSetting, positionSeconds: number) => {
    const end =
      next.kind === "end-of-chapter" ? chapterSleepEnd(chaptersRef.current, positionSeconds) : null;
    sleepChapterEndRef.current = end;
    setSleepChapterEndSeconds(end);
    setSleepSetting(next.kind === "end-of-chapter" && end == null ? { kind: "off" } : next);
  }, []);

  // A position the listener picked moves the timer to the chapter they landed
  // in; without this, a seek past the old target would pause at once.
  const followSeekWithSleep = useCallback(
    (positionSeconds: number) => {
      if (sleepChapterEndRef.current == null) return;
      setSleepAt({ kind: "end-of-chapter" }, positionSeconds);
    },
    [setSleepAt],
  );

  // Where playback is, up to the very end. Only seeks stay a second short of it:
  // a chapter can end inside that second, and it has to read as over.
  const setAbsoluteTime = useCallback(
    (seconds: number) => {
      const position = safeNumber(seconds);
      const next = duration > 0 ? Math.min(position, duration) : position;
      currentTimeRef.current = next;
      setCurrentTime(next);
    },
    [duration],
  );

  useEffect(() => {
    activePartRef.current = activePart;
    activeFileIndexRef.current = activeFileIndex;
  }, [activeFileIndex, activePart]);

  // The stop of the previous part or source. The next start waits on it so
  // an account at its stream cap is not refused capacity the old session
  // still holds; the wait is bounded by the stop's own budget.
  const pendingStopRef = useRef<Promise<void> | null>(null);
  const stopSession = useCallback(
    (sessionId: string, keepalive = false) => {
      const stopping = stopSequencedSession(config, sessionId, keepalive).catch(() => {
        // Best effort: stale sessions are retired server-side.
      });
      pendingStopRef.current = stopping;
      void stopping.finally(() => {
        if (pendingStopRef.current === stopping) pendingStopRef.current = null;
      });
    },
    [config],
  );

  const adoptPlan = useCallback(
    (decision: DecisionResponseV3, playbackAttemptId: string): string | null => {
      const plan = decision.playback_plan;
      if (!plan) return null;

      const sessionId = plan.session_id ?? decision.session_id ?? sessionIdRef.current;
      const planAttemptId = randomUUID();
      endedRef.current = false;
      planRef.current = plan;
      playbackAttemptIdRef.current = playbackAttemptId;
      planAttemptIdRef.current = planAttemptId;
      sessionIdRef.current = sessionId ?? null;
      failedPlanKeyRef.current = null;
      timelineOffsetSecondsRef.current = plan.timeline.timeline_offset_seconds;
      canSeekAnywhereRef.current = plan.timeline.can_seek_anywhere;
      // The plan owns where the stream is anchored. On a converted part the
      // server anchors the stream at the seek position and restarts the player
      // clock at zero, so replaying the requested position would seek twice.
      pendingLocalSeekRef.current = plan.timeline.player_start_seconds;
      setSessionState({
        sessionId: sessionId ?? null,
        streamUrl: buildPlayerStreamUrl(
          config.apiBaseUrl,
          plan.stream.url,
          config.getAccessToken(),
        ),
      });
      if (sessionId) {
        void reportSessionRouteEventV2(
          config,
          sessionId,
          buildRouteEventV3({
            event: "plan_selected",
            playbackAttemptId,
            sessionId,
            planId: plan.plan_id,
            planAttemptId,
            planAttemptKey: plan.plan_attempt_key,
          }),
        );
      }
      return sessionId ?? null;
    },
    [config],
  );

  const recoverFromPlanFailure = useCallback(
    async (failure: FailureV3) => {
      const plan = planRef.current;
      const sessionId = sessionIdRef.current;
      const playbackAttemptId = playbackAttemptIdRef.current;
      if (!plan || !sessionId || !playbackAttemptId || replanInFlightPlanKeyRef.current) return;
      if (failedPlanKeyRef.current === plan.plan_attempt_key) return;
      if (attemptCountRef.current > MAX_ATTEMPT_COUNT_V3) {
        toast.error(t("web.audiobooks.player.playbackFailed"), {
          description: t("web.audiobooks.player.playbackFailedDetail"),
        });
        return;
      }

      const expectedPlanKey = plan.plan_attempt_key;
      const planAttemptId = planAttemptIdRef.current;
      const attemptedPlanKeys = [...attemptedPlanKeysRef.current, expectedPlanKey].slice(
        -MAX_ATTEMPTED_PLAN_KEYS_V3,
      );
      const attemptCount = attemptCountRef.current;
      const positionSeconds = localTimeForPart(activePartRef.current, currentTimeRef.current);
      failedPlanKeyRef.current = expectedPlanKey;
      replanInFlightPlanKeyRef.current = expectedPlanKey;

      void reportSessionRouteEventV2(
        config,
        sessionId,
        buildRouteEventV3({
          event: "plan_failed",
          playbackAttemptId,
          sessionId,
          planId: plan.plan_id,
          planAttemptId,
          planAttemptKey: expectedPlanKey,
          failureClassification: failure.classification,
          ...(failure.message ? { diagnostics: { message: failure.message } } : {}),
        }),
      );

      try {
        const decision = await replanV2(
          config,
          sessionId,
          buildReplanRequestV3({
            operation: "failure_recovery",
            positionSeconds,
            failure,
            plan,
            playbackAttemptId,
            replanRequestId: randomUUID(),
            planAttemptId,
            qualityPreference: QUALITY_ORIGINAL_V3,
            attemptedPlanKeys,
            attemptCount,
            // Replans never send the speed-test reading; only a start does.
            clientCapabilities,
            clientPlaybackContext,
          }),
        );

        if (
          planRef.current?.plan_attempt_key !== expectedPlanKey ||
          playbackAttemptIdRef.current !== playbackAttemptId
        ) {
          return;
        }
        attemptedPlanKeysRef.current = attemptedPlanKeys;
        attemptCountRef.current = Math.min(attemptCount + 1, MAX_ATTEMPT_COUNT_V3 + 1);

        if (!decision.playback_plan) {
          const terminal = decision.terminal
            ? describePlanTerminal(decision.terminal)
            : {
                title: t("web.audiobooks.player.playbackUnavailable"),
                message: t("web.audiobooks.player.recoveryUnavailable"),
              };
          void reportSessionRouteEventV2(
            config,
            sessionId,
            buildRouteEventV3({
              event: "terminal",
              playbackAttemptId,
              sessionId,
              planId: plan.plan_id,
              planAttemptId,
              planAttemptKey: expectedPlanKey,
              ...(decision.terminal ? { fallbackReason: decision.terminal.reason } : {}),
            }),
          );
          toast.error(terminal.title, { description: terminal.message });
          return;
        }

        playAfterSourceSwitchRef.current =
          playingRef.current || autoPlayPendingRef.current || !(audioRef.current?.paused ?? true);
        setBuffered(null);
        adoptPlan(decision, playbackAttemptId);
      } catch (err) {
        if (
          planRef.current?.plan_attempt_key === expectedPlanKey &&
          playbackAttemptIdRef.current === playbackAttemptId &&
          failedPlanKeyRef.current === expectedPlanKey
        ) {
          failedPlanKeyRef.current = null;
        }
        console.error("audiobook playback recovery failed", err);
        toast.error(err instanceof Error ? err.message : t("web.audiobooks.player.recoveryFailed"));
      } finally {
        if (replanInFlightPlanKeyRef.current === expectedPlanKey) {
          replanInFlightPlanKeyRef.current = null;
        }
      }
    },
    [adoptPlan, clientCapabilities, clientPlaybackContext, config],
  );

  useEffect(() => {
    reportRef.current = (posSeconds: number, final = false) => {
      // A loading or refused start has no playback to persist. UI seek/pause
      // events must not create a Continue Listening entry for it.
      if (!sessionIdRef.current || !planRef.current) return;
      // Unmounting for a profile switch reports after the next profile is
      // active, so name the profile the player belongs to.
      const profileId = config.getProfileId();
      reportProgress(
        {
          contentId,
          positionSeconds: Math.floor(safeNumber(posSeconds)),
          durationSeconds: Math.floor(safeNumber(duration)),
        },
        profileId
          ? captureProfileRequestContextAs(profileId, config.getProfileToken?.() ?? null)
          : null,
      );
      reportSessionRef.current(posSeconds, final || (audioRef.current?.paused ?? true), final);
    };
  }, [config, contentId, duration, reportProgress]);

  useEffect(() => {
    reportSessionRef.current = (posSeconds: number, isPaused: boolean, keepalive = false) => {
      const sessionId = sessionIdRef.current;
      const part = activePartRef.current;
      if (!sessionId || !part) {
        return;
      }
      sendSessionProgress(
        config,
        sessionId,
        { position: localTimeForPart(part, posSeconds), is_paused: isPaused },
        keepalive,
      ).catch(() => {
        // Progress is best effort and should not interrupt playback.
      });
    };
  }, [config]);

  const initialSeekAppliedRef = useRef(false);
  useEffect(() => {
    const target = clampedBookTime(initialPositionSeconds, duration);
    const index = findPartIndex(parts, target);
    const local = localTimeForPart(parts[index], target);
    const audio = audioRef.current;
    const samePart = initialSeekAppliedRef.current && index === activeFileIndexRef.current;
    initialSeekAppliedRef.current = true;
    currentTimeRef.current = target;
    setCurrentTime(target);
    followSeekWithSleep(target);
    if (
      samePart &&
      audio &&
      audio.readyState > 0 &&
      canSeekAnywhereRef.current &&
      !endedRef.current
    ) {
      // A new start position for the part already loaded (a chapter picked
      // on the book page while it plays): seek the element now. The source
      // effect does not re-run for an unchanged part, so nothing else would.
      pausedAtRef.current = null;
      audio.currentTime = Math.max(0, local - timelineOffsetSecondsRef.current);
      if (autoPlay && audio.paused) {
        audio.play().catch(() => {});
      }
      reportRef.current(target);
      return;
    }
    pendingLocalSeekRef.current = local;
    timelineOffsetSecondsRef.current = 0;
    canSeekAnywhereRef.current = true;
    autoPlayPendingRef.current = autoPlay;
    setBuffered(null);
    setActiveFileIndex(index);
  }, [autoPlay, contentId, duration, followSeekWithSleep, initialPositionSeconds, parts]);

  useEffect(() => {
    if (!fileId || !activePart) {
      setSessionState({ sessionId: null, streamUrl: "" });
      sessionIdRef.current = null;
      planRef.current = null;
      playbackAttemptIdRef.current = null;
      return;
    }
    if (!capabilitiesSettled) return;

    let canceled = false;
    let startedSessionId: string | null = null;
    // A start that never produced a session leaves nothing to stop; return
    // the UI to idle so the toast is the whole signal.
    const settleFailedStart = () => {
      autoPlayPendingRef.current = false;
      playingRef.current = false;
      setPlaying(false);
      onStopRequestedRef.current?.();
    };
    const localStart =
      pendingLocalSeekRef.current ?? localTimeForPart(activePart, currentTimeRef.current);

    setSessionState({ sessionId: null, streamUrl: "" });

    const playbackAttemptId = randomUUID();
    playbackAttemptIdRef.current = playbackAttemptId;
    planRef.current = null;
    attemptedPlanKeysRef.current = [];
    attemptCountRef.current = 1;
    replanInFlightPlanKeyRef.current = null;
    failedPlanKeyRef.current = null;

    (async () => {
      const profileId = config.getProfileId();
      if (!profileId) {
        throw new Error(t("web.audiobooks.player.noActiveProfile"));
      }
      const previousStop = pendingStopRef.current;
      if (previousStop) {
        await previousStop;
        if (canceled) return;
      }

      const estimate = detectBandwidthEstimateKbpsV3();
      const decision = await startPlaybackV2(
        config,
        buildStartRequestV3({
          fileId,
          profileId,
          playbackAttemptId,
          // An audiobook has one rung. Asking for anything else would only
          // invite the planner to consider a ladder that does not exist.
          qualityPreference: QUALITY_ORIGINAL_V3,
          position: localStart,
          // The book's absolute position is already resolved to this part's
          // local clock, so zero means "the start of this part" rather than
          // "resume wherever the server last saw us".
          forceStartPosition: true,
          progressPersistence: "client",
          // The speed-test reading, labelled as one, as a video start sends it.
          bandwidthEstimateKbps: estimate ?? null,
          bandwidthEstimateSource: estimate === undefined ? undefined : "probe",
          clientCapabilities,
          clientPlaybackContext,
        }),
      );

      const plan = decision.playback_plan;
      if (!plan) {
        if (!canceled) {
          const failure = decision.terminal
            ? describePlanTerminal(decision.terminal)
            : {
                title: t("web.audiobooks.player.playbackUnavailable"),
                message: t("web.audiobooks.player.startUnavailable"),
              };
          // No plan means no registered v2 session, so there is nothing to
          // report the terminal against; the toast is the whole signal.
          toast.error(failure.title, { description: failure.message });
          settleFailedStart();
        }
        return;
      }

      const sessionId = plan.session_id ?? decision.session_id ?? null;
      if (canceled) {
        if (sessionId) stopSession(sessionId, true);
        return;
      }

      startedSessionId = adoptPlan(decision, playbackAttemptId);
    })().catch((err) => {
      if (!canceled) {
        // The start never produced a session, so the failure has no v2 attempt
        // to hang a route event on.
        console.error("audiobook playback session failed", err);
        toast.error(err instanceof Error ? err.message : t("web.audiobooks.player.startFailed"));
        settleFailedStart();
      }
    });

    return () => {
      canceled = true;
      if (startedSessionId) {
        reportRef.current(currentTimeRef.current, true);
        stopSession(startedSessionId, true);
        if (sessionIdRef.current === startedSessionId) {
          sessionIdRef.current = null;
        }
      }
      if (playbackAttemptIdRef.current === playbackAttemptId) {
        playbackAttemptIdRef.current = null;
        planRef.current = null;
      }
    };
  }, [
    activePart,
    adoptPlan,
    clientCapabilities,
    clientPlaybackContext,
    capabilitiesSettled,
    config,
    fileId,
    sourceRevision,
    stopSession,
  ]);

  useEffect(() => {
    const audio = audioRef.current;
    if (!audio || !fileId || !activePart) return;

    const absoluteFromAudio = () =>
      audiobookAbsoluteTime(activePart.start, timelineOffsetSecondsRef.current, audio.currentTime);

    const onTimeUpdate = () => setAbsoluteTime(absoluteFromAudio());
    const onProgress = () =>
      setBuffered(
        absoluteBufferedRanges(
          audio.buffered,
          activePart,
          duration,
          timelineOffsetSecondsRef.current,
        ),
      );
    const onDurationChange = () =>
      setBuffered(
        absoluteBufferedRanges(
          audio.buffered,
          activePart,
          duration,
          timelineOffsetSecondsRef.current,
        ),
      );
    const onLoadedMetadata = () => {
      audio.playbackRate = rate;
      const pending = pendingLocalSeekRef.current;
      const local = pending ?? localTimeForPart(activePart, currentTimeRef.current);
      if (local > 0) {
        const max = Number.isFinite(audio.duration) ? Math.max(0, audio.duration - 1) : local;
        audio.currentTime = Math.min(local, max);
      }
      pendingLocalSeekRef.current = null;
      setSourceLoads((loads) => loads + 1);
      const shouldPlay = autoPlayPendingRef.current || playAfterSourceSwitchRef.current;
      autoPlayPendingRef.current = false;
      playAfterSourceSwitchRef.current = false;
      if (shouldPlay) {
        audio.play().catch((err) => {
          console.warn("audiobook autoplay blocked", err);
          // A remote resume across a part boundary was already reported as
          // completed; tell the server the player stayed paused.
          reportSessionRef.current(absoluteFromAudio(), true);
        });
      }
    };
    const onPlay = () => {
      playingRef.current = true;
      setPlaying(true);
      reportSessionRef.current(absoluteFromAudio(), false);
    };
    const onPause = () => {
      playingRef.current = false;
      pausedAtRef.current = performance.now();
      setPlaying(false);
      reportRef.current(absoluteFromAudio());
    };
    const onSeeked = () => {
      const absolute = absoluteFromAudio();
      setAbsoluteTime(absolute);
      reportRef.current(absolute);
    };
    const onEnded = () => {
      const nextIndex = activeFileIndex + 1;
      if (nextIndex < parts.length) {
        const nextPart = parts[nextIndex];
        if (nextPart) {
          // A chapter that ends with its file ends here: load the next file
          // paused, ready for Play.
          const sleepEnd = sleepChapterEndRef.current;
          const sleeping =
            sleepEnd != null && sleepEnd <= nextPart.start + CHAPTER_SLEEP_LEAD_SECONDS;
          if (sleeping) {
            setSleepAt({ kind: "off" }, nextPart.start);
            playingRef.current = false;
            setPlaying(false);
          }
          pendingLocalSeekRef.current = 0;
          playAfterSourceSwitchRef.current = !sleeping;
          setBuffered(null);
          setAbsoluteTime(nextPart.start);
          setActiveFileIndex(nextIndex);
          return;
        }
      }
      if (sleepChapterEndRef.current != null) setSleepAt({ kind: "off" }, duration);
      currentTimeRef.current = duration;
      setCurrentTime(duration);
      playingRef.current = false;
      setPlaying(false);
      reportRef.current(duration);
      // The book is over: end the session now rather than holding its slot
      // (and any transcode) until the paused-session reaper runs. Dropping the
      // session id also closes the control socket, which would otherwise keep
      // reconnecting to a stopped session.
      endedRef.current = true;
      const endedSessionId = sessionIdRef.current;
      if (endedSessionId) {
        stopSession(endedSessionId);
        sessionIdRef.current = null;
        setSessionState((current) => ({ ...current, sessionId: null }));
      }
    };
    const onError = () => {
      const err = audio.error;
      const message = err?.message || "The browser rejected the audiobook stream.";
      console.error("audiobook audio error", {
        code: err?.code,
        message: err?.message,
        networkState: audio.networkState,
        readyState: audio.readyState,
        src: audio.currentSrc,
      });
      void recoverFromPlanFailure({ classification: "decoder_error", message });
    };

    audio.addEventListener("timeupdate", onTimeUpdate);
    audio.addEventListener("progress", onProgress);
    audio.addEventListener("durationchange", onDurationChange);
    audio.addEventListener("loadedmetadata", onLoadedMetadata);
    audio.addEventListener("play", onPlay);
    audio.addEventListener("pause", onPause);
    audio.addEventListener("seeked", onSeeked);
    audio.addEventListener("ended", onEnded);
    audio.addEventListener("error", onError);

    return () => {
      audio.removeEventListener("timeupdate", onTimeUpdate);
      audio.removeEventListener("progress", onProgress);
      audio.removeEventListener("durationchange", onDurationChange);
      audio.removeEventListener("loadedmetadata", onLoadedMetadata);
      audio.removeEventListener("play", onPlay);
      audio.removeEventListener("pause", onPause);
      audio.removeEventListener("seeked", onSeeked);
      audio.removeEventListener("ended", onEnded);
      audio.removeEventListener("error", onError);
    };
  }, [
    activeFileIndex,
    activePart,
    duration,
    fileId,
    parts,
    rate,
    recoverFromPlanFailure,
    setAbsoluteTime,
    setSleepAt,
    stopSession,
  ]);

  useEffect(() => {
    if (!playing) return;
    const id = window.setInterval(() => {
      reportRef.current(currentTimeRef.current);
    }, REPORT_INTERVAL_MS);
    return () => window.clearInterval(id);
  }, [playing]);

  useEffect(() => {
    const audio = audioRef.current;
    if (!audio) return;
    audio.volume = volume;
    audio.muted = muted;
    // sessionState.streamUrl keeps this in the deps so a freshly mounted
    // element picks the persisted values up before playback starts.
  }, [muted, sessionState.streamUrl, volume]);

  useEffect(() => {
    const audio = audioRef.current;
    return () => {
      if (audio && !audio.paused) {
        audio.pause();
        reportRef.current(currentTimeRef.current);
      }
      // A removed element's media events never reach the document.
      if (audio) mediaElementReleased(audio);
    };
  }, []);

  const movePlayhead = useCallback(
    (seconds: number) => {
      pausedAtRef.current = null;
      const target = clampedBookTime(seconds, duration);
      const nextIndex = findPartIndex(parts, target);
      const nextPart = parts[nextIndex];
      const audio = audioRef.current;
      const shouldContinuePlaying = audio ? !audio.paused : playing;
      const local = localTimeForPart(nextPart, target);

      if (nextIndex !== activeFileIndex) {
        pendingLocalSeekRef.current = local;
        playAfterSourceSwitchRef.current = shouldContinuePlaying;
        setBuffered(null);
        setActiveFileIndex(nextIndex);
      } else if (audio && canSeekAnywhereRef.current && !endedRef.current) {
        audio.currentTime = Math.max(0, local - timelineOffsetSecondsRef.current);
      } else {
        pendingLocalSeekRef.current = local;
        playAfterSourceSwitchRef.current = shouldContinuePlaying;
        setBuffered(null);
        setSourceRevision((revision) => revision + 1);
      }

      currentTimeRef.current = target;
      setCurrentTime(target);
      reportRef.current(target);
    },
    [activeFileIndex, duration, parts, playing],
  );

  const seekTo = useCallback(
    (seconds: number) => {
      followSeekWithSleep(clampedBookTime(seconds, duration));
      movePlayhead(seconds);
    },
    [duration, followSeekWithSleep, movePlayhead],
  );

  // Resolves once the element plays, or once a source switch that will play
  // is queued; rejects when the element refuses to play, so a remote resume
  // is reported as rejected instead of completed. A queued switch does not
  // wait for its source to load, which can outlast the command deadline;
  // if that later play is refused, the player reports itself paused.
  const resumePlayback = useCallback((): Promise<void> => {
    const audio = audioRef.current;
    if (!audio) return Promise.resolve();
    if (endedRef.current) {
      // The finished book's session is stopped and its stream revoked. Play
      // starts a new attempt from the beginning, as the element itself would.
      seekTo(0);
      playAfterSourceSwitchRef.current = true;
      return Promise.resolve();
    }
    const pausedAtMs = pausedAtRef.current;
    pausedAtRef.current = null;
    if (smartRewindEnabled && pausedAtMs != null) {
      const rewind = smartRewindSeconds(performance.now() - pausedAtMs);
      if (rewind > 0) {
        const target = clampedBookTime(currentTimeRef.current - rewind, duration);
        const targetIndex = findPartIndex(parts, target);
        // Not the listener's seek: a sleep timer set for the next chapter
        // keeps it, even if the rewind lands in the one before.
        movePlayhead(target);
        if (targetIndex !== activeFileIndex) {
          // The rewind crossed a file boundary; playback resumes once the new
          // source is ready instead of racing the source switch.
          playAfterSourceSwitchRef.current = true;
          return Promise.resolve();
        }
      }
    }
    return audio.play();
  }, [activeFileIndex, duration, movePlayhead, parts, seekTo, smartRewindEnabled]);

  const togglePlay = useCallback(() => {
    const audio = audioRef.current;
    if (!audio) return;
    if (audio.paused) {
      resumePlayback().catch((err) => console.error("audiobook play failed", err));
    } else {
      audio.pause();
    }
  }, [resumePlayback]);

  const skip = useCallback(
    (delta: number) => {
      seekTo(currentTimeRef.current + delta);
    },
    [seekTo],
  );

  const setRate = useCallback(
    (nextRate: number) => {
      const clamped = clampAudiobookRate(nextRate);
      setRateState(clamped);
      setBookRate(contentId, clamped);
      if (audioRef.current) audioRef.current.playbackRate = clamped;
    },
    [contentId],
  );

  const setVolume = useCallback(
    (next: number) => {
      const clamped = Math.min(1, Math.max(0, Number.isFinite(next) ? next : 1));
      setVolumeState(clamped);
      persistVolume(clamped, muted);
    },
    [muted],
  );

  const setMuted = useCallback(
    (next: boolean) => {
      setMutedState(next);
      persistVolume(volume, next);
    },
    [volume],
  );

  const executeRealtimeCommand = useCallback(
    async (command: PlaybackRealtimeCommandEnvelope) => {
      const audio = audioRef.current;

      switch (command.name) {
        case "pause":
          audio?.pause();
          return;
        case "unpause":
          if (!audio) return;
          await resumePlayback();
          return;
        case "play_pause":
          if (!audio) return;
          if (audio.paused) {
            await resumePlayback();
          } else {
            audio.pause();
          }
          return;
        case "seek": {
          const position = readNumericPayload(
            command.payload,
            "position",
            "position_seconds",
            "seconds",
          );
          if (position === null) {
            throw new Error("missing_seek_position");
          }
          seekTo(position);
          return;
        }
        case "set_volume": {
          const nextVolume = readNumericPayload(command.payload, "volume", "level");
          if (nextVolume === null || !audio) {
            throw new Error("missing_volume");
          }
          setVolume(nextVolume);
          if (nextVolume > 0) {
            setMuted(false);
          }
          return;
        }
        case "display_message":
          toast.info(
            readStringPayload(command.payload, "message") ??
              t("web.audiobooks.player.serverMessage"),
          );
          return;
        case "server_restarting":
        case "server_shutting_down":
          toast.warning(
            readStringPayload(command.payload, "message") ??
              (command.name === "server_restarting"
                ? t("web.audiobooks.player.serverRestarting")
                : t("web.audiobooks.player.serverShuttingDown")),
          );
          return;
        case "stop":
        case "terminate":
          audio?.pause();
          if (audio) {
            audio.removeAttribute("src");
            audio.load();
          }
          window.setTimeout(() => onStopRequested?.(), 0);
          return;
        default:
          throw new Error("unsupported");
      }
    },
    [onStopRequested, resumePlayback, seekTo, setMuted, setVolume],
  );

  usePlaybackRealtime({
    sessionId: sessionState.sessionId,
    onCommand: executeRealtimeCommand,
  });

  const currentChapter = useMemo(() => {
    if (chapters.length === 0) return null;
    for (let i = chapters.length - 1; i >= 0; i--) {
      const chapter = chapters[i];
      if (chapter && currentTime >= chapter.start_seconds) {
        return chapter;
      }
    }
    return chapters[0] ?? null;
  }, [chapters, currentTime]);

  const nextChapter = useCallback(() => {
    const target = nextChapterStart(chapters, currentChapter);
    if (target != null) seekTo(target);
  }, [chapters, currentChapter, seekTo]);

  const prevChapter = useCallback(() => {
    const target = prevChapterStart(chapters, currentChapter, currentTimeRef.current);
    if (target != null) seekTo(target);
  }, [chapters, currentChapter, seekTo]);

  const [sleepTargetMs, setSleepTargetMs] = useState<number | null>(null);
  const [sleepNowMs, setSleepNowMs] = useState<number>(() => Date.now());

  useEffect(() => {
    if (sleepSetting.kind !== "duration") {
      setSleepTargetMs(null);
      return;
    }
    // Restart the clock with the target: the ticker only refreshes it a second later.
    const now = Date.now();
    setSleepNowMs(now);
    setSleepTargetMs(now + sleepSetting.seconds * 1000);
  }, [sleepSetting]);

  useEffect(() => {
    if (sleepTargetMs == null) return;
    const id = window.setInterval(() => setSleepNowMs(Date.now()), 1000);
    return () => window.clearInterval(id);
  }, [sleepTargetMs]);

  useEffect(() => {
    if (sleepTargetMs == null) return;
    if (sleepNowMs < sleepTargetMs) return;
    const audio = audioRef.current;
    if (audio && !audio.paused) audio.pause();
    setSleepSetting({ kind: "off" });
    setSleepTargetMs(null);
  }, [sleepNowMs, sleepTargetMs]);

  // Time updates come about four times a second, which at 3x is most of a
  // second of audio. A timer aimed at the boundary pauses on it instead; each
  // time update, seek, speed change and newly loaded source aims it again.
  useEffect(() => {
    if (sleepChapterEndSeconds == null || !playing) return;
    let timer: number | undefined;
    const check = () => {
      const audio = audioRef.current;
      const part = activePartRef.current;
      // While another source loads, the element's clock isn't the book's.
      if (!audio || !part || audio.paused || pendingLocalSeekRef.current != null) return;
      // A chapter that ends with its file plays out; `ended` stops it there.
      if (sleepChapterEndSeconds >= part.end - CHAPTER_SLEEP_LEAD_SECONDS) return;
      const position = audiobookAbsoluteTime(
        part.start,
        timelineOffsetSecondsRef.current,
        audio.currentTime,
      );
      const left = sleepChapterEndSeconds - CHAPTER_SLEEP_LEAD_SECONDS - position;
      if (left > 0) {
        timer = window.setTimeout(check, Math.max(20, (left / rate) * 1000));
        return;
      }
      setSleepAt({ kind: "off" }, position);
      // Setting the timer again from here has to see this chapter as over.
      setAbsoluteTime(position);
      audio.pause();
    };
    check();
    return () => window.clearTimeout(timer);
  }, [
    currentTime,
    playing,
    rate,
    setAbsoluteTime,
    setSleepAt,
    sleepChapterEndSeconds,
    sourceLoads,
  ]);

  const setSleep = useCallback(
    (next: SleepSetting) => setSleepAt(next, currentTimeRef.current),
    [setSleepAt],
  );
  let sleepRemainingMs: number | null = null;
  if (sleepChapterEndSeconds != null) {
    sleepRemainingMs = (Math.max(0, sleepChapterEndSeconds - currentTime) / rate) * 1000;
  } else if (sleepTargetMs != null) {
    sleepRemainingMs = Math.max(0, sleepTargetMs - sleepNowMs);
  }
  const endOfChapterAvailable = chapterSleepEnd(chapters, currentTime) != null;
  const chapterTimeLeft = currentChapter
    ? Math.max(0, currentChapter.end_seconds - currentTime) / rate
    : 0;

  return {
    audioRef,
    streamUrl: sessionState.streamUrl,
    hasFile: Boolean(activePart),
    playing,
    currentTime,
    duration,
    buffered,
    rate,
    chapters,
    currentChapter,
    chapterTimeLeft,
    volume,
    muted,
    togglePlay,
    seekTo,
    skip,
    setRate,
    setVolume,
    setMuted,
    nextChapter,
    prevChapter,
    sleep: { setting: sleepSetting, remainingMs: sleepRemainingMs, endOfChapterAvailable },
    setSleep,
  };
}
