import { useCallback, useEffect, useRef, useState } from "react";
import { isNotFoundProblem } from "@/api/v2/request";
import { tuneTVChannel } from "@/api/v2/tv";
import {
  onTVScheduleMayHaveChanged,
  useNoteLineupRevision,
  useTVTuneOutcome,
} from "@/hooks/queries/tv";
import { noteServerClockOffset } from "@/lib/tv/serverClock";
import { ChannelTuner, type TunerState } from "@/lib/tv/channelTuner";

// The wall clock is read this often. A gap much longer than the interval
// while the tab was visible means the device slept: a hidden tab's timers run
// late too, but its return is the `visibilitychange` below.
const WAKE_CHECK_MS = 10_000;
const WAKE_GAP_MS = 60_000;

/**
 * Keeps `channelId` tuned for as long as the component is mounted, and checks
 * the channel again when it may have moved on unseen: the tab is visible
 * again, the device woke, the network came back, or a `tv` event said the
 * schedule may have changed.
 *
 * A check is only a tune. While it names the program already playing, the
 * player is left alone, so a viewer who paused keeps their place across a
 * hidden tab and across sleep; only a program that has ended is replaced.
 */
export function useChannelTuner(channelId: string | undefined): {
  state: TunerState | null;
  /** The player reached the end of the file of the play named `playKey`. */
  programEnded: (playKey: string) => void;
  /** The play the tuner named cannot start: ask what the channel shows now. */
  recheck: () => void;
} {
  const [state, setState] = useState<TunerState | null>(null);
  const tunerRef = useRef<ChannelTuner | null>(null);
  const lineupRevision = useNoteLineupRevision();
  const { channelGone, tuneFailed } = useTVTuneOutcome();

  useEffect(() => {
    if (!channelId) return;
    // Taken as each tune starts: its answer's revision is judged by it.
    let ticket = lineupRevision.ticket();
    const tuner = new ChannelTuner({
      tune: (...args: Parameters<typeof tuneTVChannel>) => {
        ticket = lineupRevision.ticket();
        return tuneTVChannel(...args);
      },
      onState: (next) => {
        if (next.status === "on_air") {
          noteServerClockOffset(next.tune.clockOffsetMs);
          lineupRevision.note(next.tune.lineupRevision, ticket);
        }
        // "Not found" is also "refresh the lineup": the lists on screen may
        // still offer the channel that went.
        if (next.status === "not_found") channelGone();
        setState(next);
      },
      isNotFound: isNotFoundProblem,
      onTuneFailed: tuneFailed,
    });
    tunerRef.current = tuner;
    tuner.start(channelId);

    const verify = () => tuner.verify();
    const onVisible = () => {
      if (document.visibilityState === "visible") verify();
    };
    let lastSeenMs = Date.now();
    const wakeCheck = setInterval(() => {
      const now = Date.now();
      const gap = now - lastSeenMs;
      lastSeenMs = now;
      if (gap > WAKE_GAP_MS && document.visibilityState === "visible") verify();
    }, WAKE_CHECK_MS);
    const offSchedule = onTVScheduleMayHaveChanged((change) =>
      tuner.scheduleMayHaveChanged(change),
    );
    document.addEventListener("visibilitychange", onVisible);
    window.addEventListener("online", verify);
    return () => {
      offSchedule();
      clearInterval(wakeCheck);
      document.removeEventListener("visibilitychange", onVisible);
      window.removeEventListener("online", verify);
      tuner.stop();
      if (tunerRef.current === tuner) tunerRef.current = null;
    };
  }, [channelGone, channelId, lineupRevision, tuneFailed]);

  const programEnded = useCallback(
    (playKey: string) => tunerRef.current?.programEnded(playKey),
    [],
  );
  const recheck = useCallback(() => tunerRef.current?.recheck(), []);

  return {
    // A state left from the channel before is not this channel's.
    state: state && state.channelId === channelId ? state : null,
    programEnded,
    recheck,
  };
}
