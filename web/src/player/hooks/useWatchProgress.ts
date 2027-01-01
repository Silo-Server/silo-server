import { useCallback, useEffect, useRef } from "react";
import { usePlayerConfig } from "../context/PlayerConfigContext";
import {
  sendSessionProgress,
  observeSessionProgress,
  captureSessionProgress,
} from "../session-mutations";
import {
  isPlaybackSessionNotFound,
  playbackSessionEndReason,
  type PlaybackSessionEndReason,
} from "../player-fetch";
import { toMediaTime } from "../utils/mediaTimeline";

/** A progress report the server accepted. */
export interface AcceptedProgressReport {
  sessionId: string;
  /** The position the report carried, in seconds on the original media timeline. */
  position: number;
  /** Whether the report said the video was paused. */
  isPaused: boolean;
  /**
   * The pause the report belongs to: the pauses of this player are numbered from 1
   * as they begin, before the report of the pause is sent. 0 for a report of play.
   */
  pauseId: number;
}

/**
 * The video has no position that stands for what the viewer sees: it has none yet, or it has not
 * caught up with the playhead on screen.
 */
export class PlaybackPositionError extends Error {}

/**
 * Reports watch progress to the server every 10 seconds, and at once when
 * the video pauses or resumes, so the server's paused timeout never judges a
 * resume it has not heard of yet.
 * Reads currentTime and paused state from the video element.
 * An optional streamOriginRef maps player-local time back onto the original
 * media timeline for restarted HLS sessions.
 *
 * On cleanup (player unmount), sends one final progress report with
 * keepalive so the backend records the last known position even when
 * the user seeks and closes quickly.
 *
 * `onSessionEnded` runs, with the reason, when a report learns the server
 * ended the session for good: an administrator stopped it while the player
 * was unreachable, or it stayed paused too long.
 *
 * `onSessionLost` runs, with the session's id, when a periodic or pause report
 * learns the server no longer has the session (404 `not_found`, for example
 * after it expired while the player could not reach the server). The player
 * starts a new session at the same position instead of reporting into one
 * that is gone.
 *
 * `onReportAccepted` runs, with the report's session, position, pause state
 * and pause number, once the server has accepted a report: never while the
 * report is still in flight, and not for a report the server refused.
 *
 * `onPauseBegan` runs, with the pause's number, when the video pauses: before
 * the pause's own report is sent, so a pause is numbered before any report can
 * carry its number, however late the server accepts it.
 *
 * Returns `flushProgress`, which a leave calls: it reports the position as
 * paused and, once accepted, replaces the cleanup report. It also returns
 * `reportCurrentProgress`, which reports at once with the video's own pause
 * state, leaves the cleanup report alone, and resolves with that report once
 * the server has accepted it. It rejects when the server refuses the report,
 * and with a `PlaybackPositionError` when there is nothing to report: no
 * session, or a video without metadata.
 */
export function useWatchProgress(
  sessionId: string | null,
  videoRef: React.RefObject<HTMLVideoElement | null>,
  streamOriginRef?: React.RefObject<number>,
  onSessionEnded?: (reason: PlaybackSessionEndReason) => void,
  onSessionLost?: (sessionId: string) => void,
  onReportAccepted?: (report: AcceptedProgressReport) => void,
  onPauseBegan?: (pauseId: number) => void,
) {
  const onReportAcceptedRef = useRef(onReportAccepted);
  useEffect(() => {
    onReportAcceptedRef.current = onReportAccepted;
  }, [onReportAccepted]);
  const onPauseBeganRef = useRef(onPauseBegan);
  useEffect(() => {
    onPauseBeganRef.current = onPauseBegan;
  }, [onPauseBegan]);
  const pauseCountRef = useRef(0);
  const onSessionEndedRef = useRef(onSessionEnded);
  useEffect(() => {
    onSessionEndedRef.current = onSessionEnded;
  }, [onSessionEnded]);
  const onSessionLostRef = useRef(onSessionLost);
  useEffect(() => {
    onSessionLostRef.current = onSessionLost;
  }, [onSessionLost]);
  const config = usePlayerConfig();
  const configRef = useRef(config);
  configRef.current = config;
  const intervalRef = useRef<ReturnType<typeof setInterval> | null>(null);
  // Tells the player when a refused report shows the server ended the session.
  const reportSessionEnd = useCallback((error: unknown) => {
    const reason = playbackSessionEndReason(error);
    if (reason) onSessionEndedRef.current?.(reason);
  }, []);
  const skipCleanupReportRef = useRef(false);

  const getProgressSnapshot = useCallback(() => {
    const video = videoRef.current;
    // Before metadata (startup, or a transport swap) currentTime is not a
    // position on this stream yet; reporting it would overwrite the resume point.
    if (!video || video.readyState === HTMLMediaElement.HAVE_NOTHING) return null;

    return {
      position: toMediaTime(video.currentTime ?? 0, streamOriginRef?.current ?? 0),
      isPaused: video.paused ?? true,
    };
  }, [streamOriginRef, videoRef]);

  useEffect(() => {
    if (!sessionId) return;
    const read = () => {
      const sample = getProgressSnapshot();
      return sample ? { position: sample.position, is_paused: sample.isPaused } : null;
    };
    const forget = observeSessionProgress(sessionId, read);
    const capture = () => captureSessionProgress(sessionId, read());
    const video = videoRef.current;
    const events = ["timeupdate", "pause", "seeked", "ended"];
    capture();
    events.forEach((event) => video?.addEventListener(event, capture));
    return () => {
      events.forEach((event) => video?.removeEventListener(event, capture));
      forget();
    };
  }, [getProgressSnapshot, sessionId, videoRef]);

  const reportProgress = useCallback(
    async (options?: { keepalive?: boolean; isPaused?: boolean }) => {
      if (!sessionId) return null;

      const snapshot = getProgressSnapshot();
      if (!snapshot) return null;

      const isPaused = options?.isPaused ?? snapshot.isPaused;
      // Read now, not after the server answers: a later pause must not lend its number to this report.
      const pauseId = isPaused ? pauseCountRef.current : 0;
      await sendSessionProgress(
        configRef.current,
        sessionId,
        { position: snapshot.position, is_paused: isPaused },
        options?.keepalive,
      );
      const report: AcceptedProgressReport = {
        sessionId,
        position: snapshot.position,
        isPaused,
        pauseId,
      };
      onReportAcceptedRef.current?.(report);
      return report;
    },
    [getProgressSnapshot, sessionId],
  );

  // The session whose reports are live; a flush still in flight when the
  // session changes must not end the replacement.
  const liveSessionRef = useRef<string | null>(null);

  const flushProgress = useCallback(async () => {
    if (!sessionId) return;

    try {
      await reportProgress({ isPaused: true });
    } catch (error) {
      // A leave flushes first. When the server already ended the session,
      // say so, as a periodic report would: a minimize then still leaves.
      if (liveSessionRef.current === sessionId) reportSessionEnd(error);
      throw error;
    }
    skipCleanupReportRef.current = true;
  }, [reportProgress, reportSessionEnd, sessionId]);

  const reportCurrentProgress = useCallback(async () => {
    const report = await reportProgress();
    if (!report) throw new PlaybackPositionError("There is no playback position to report.");
    return report;
  }, [reportProgress]);

  useEffect(() => {
    if (!sessionId) return;
    skipCleanupReportRef.current = false;
    liveSessionRef.current = sessionId;
    // A report still in flight when the session changes must not end the
    // replacement session.
    let active = true;

    const report = () => {
      reportProgress().catch((error: unknown) => {
        // Best effort — don't disrupt playback on progress report failure,
        // unless the server says the session is over or no longer has it.
        if (!active) return;
        if (isPlaybackSessionNotFound(error)) onSessionLostRef.current?.(sessionId);
        else reportSessionEnd(error);
      });
    };
    intervalRef.current = setInterval(report, 10_000);
    const video = videoRef.current;
    const onPause = () => {
      pauseCountRef.current += 1;
      onPauseBeganRef.current?.(pauseCountRef.current);
      report();
    };
    video?.addEventListener("play", report);
    video?.addEventListener("pause", onPause);

    return () => {
      active = false;
      liveSessionRef.current = null;
      video?.removeEventListener("play", report);
      video?.removeEventListener("pause", onPause);
      if (intervalRef.current) clearInterval(intervalRef.current);
      intervalRef.current = null;

      if (skipCleanupReportRef.current) return;

      // Send one final progress report so the backend has the latest
      // position before the session is deleted (e.g. after a seek).
      reportProgress({ keepalive: true, isPaused: true }).catch(() => {});
    };
  }, [reportProgress, reportSessionEnd, sessionId, videoRef]);

  return { flushProgress, reportCurrentProgress };
}
