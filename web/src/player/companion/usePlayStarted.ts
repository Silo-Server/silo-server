import { useCallback, useState } from "react";

import type { AcceptedProgressReport } from "../hooks/useWatchProgress";

/** The newest report the server accepted that said the video was paused. */
export interface PauseReceipt {
  /** The pause the report belongs to, as the player numbered it when the pause began. */
  pauseId: number;
  /** Where the video paused, in seconds on the original media timeline. */
  position: number;
}

interface LastReport extends PauseReceipt {
  sessionId: string;
  isPaused: boolean;
}

/**
 * What the server has accepted of the progress reports of the session playing
 * now. Wire the returned callbacks to `useWatchProgress`.
 *
 * `playStarted` is true once a report that says the video is playing was
 * accepted. A recap request waits for it: until then the server has no sample
 * for the playback attempt and refuses a request that names it. A report of a
 * pause does not count, and neither does a report of an earlier session.
 *
 * `pauseId` is the number of the pause the player began last, 0 before the
 * first. The player numbers a pause when it begins, before the pause's own
 * report is sent, so the number is known while the report is still in flight.
 *
 * `pauseReceipt` is the last accepted report when it said the video was
 * paused, and null once a report of play follows it. It carries its pause's
 * number: a request for "So far" waits for the receipt of its own pause,
 * because the server takes a point only near the last accepted sample and a
 * late receipt of an earlier pause is not that pause's.
 */
export function usePlayStarted(sessionId: string): {
  playStarted: boolean;
  pauseId: number;
  pauseReceipt: PauseReceipt | null;
  onReportAccepted: (report: AcceptedProgressReport) => void;
  onPauseBegan: (pauseId: number) => void;
} {
  const [startedSession, setStartedSession] = useState<string | null>(null);
  const [last, setLast] = useState<LastReport | null>(null);
  const [pauseId, setPauseId] = useState(0);
  const onReportAccepted = useCallback((report: AcceptedProgressReport) => {
    if (!report.isPaused) setStartedSession(report.sessionId);
    setLast({
      sessionId: report.sessionId,
      isPaused: report.isPaused,
      position: report.position,
      pauseId: report.pauseId,
    });
  }, []);
  const pauseReceipt =
    last && last.isPaused && last.sessionId === sessionId
      ? { pauseId: last.pauseId, position: last.position }
      : null;
  return {
    playStarted: startedSession === sessionId,
    pauseId,
    pauseReceipt,
    onReportAccepted,
    onPauseBegan: setPauseId,
  };
}
