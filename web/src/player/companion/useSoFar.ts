import { useCallback, useEffect, useRef, useState } from "react";

import { POINT_STEP_SECONDS, SO_FAR_FLOOR_SECONDS } from "./usePausePoint";
import { useTranslationStart } from "./useTranslationStart";
import {
  requestRecap,
  useWatchCompanionRead,
  writerLost,
  type CompanionRead,
} from "./useWatchCompanion";

interface SoFarOptions {
  /** The movie or episode playing; the read waits for it. */
  contentId: string | undefined;
  /** The file playing. */
  fileId: number | null | undefined;
  /** The playback attempt the viewer is playing in. */
  attemptId: string | null | undefined;
  /** The paused point, in whole seconds from the start of the video; null before the first sustained pause. */
  point: number | null;
  /** False when the server writes no recaps (no text provider, or a granted app). */
  recaps: boolean;
}

/** Where "So far" stands for the last point the viewer paused at. */
export interface SoFar {
  /** The point, in whole seconds, or null before the first sustained pause. */
  point: number | null;
  /** True when the point is far enough in for a recap to exist. */
  usable: boolean;
  /** What the read answers for the point: the section, and the Previously on and Last season beside it. */
  read: CompanionRead | undefined;
  /** True while the read for the point has no answer yet. */
  loading: boolean;
  /** True when the read failed. */
  failed: boolean;
  /** True while the server is, or is about to be, writing the point's events, whether or not an earlier point's events stand in. */
  writing: boolean;
  /** True when the point's events will not be written: the server refused, or their writer is gone. */
  refused: boolean;
}

/**
 * "So far" for the point the viewer paused at. It reads what the server holds
 * for that point, the nearest stored earlier point standing in at once, and,
 * when the point itself is not stored or being written, asks for it: once per
 * attempt, file and point, after the pause's own progress report was accepted
 * (that is what gives the point). A refusal is final and is not asked again,
 * and neither is a recap whose writer is lost (`writerLost`). A recap that
 * moves to another language, because the server could not read the subtitles
 * it meant to use, is a new one and is asked for in its turn.
 * Once the point's events are ready in another language than the interface's,
 * it asks again, once, to have them translated.
 */
export function useSoFar({ contentId, fileId, attemptId, point, recaps }: SoFarOptions): SoFar {
  const usable = point !== null && point >= SO_FAR_FLOOR_SECONDS;
  const read = useWatchCompanionRead({
    contentId: contentId ?? "",
    fileId: fileId ?? 0,
    openLastSeason: false,
    at: point ?? undefined,
    enabled: recaps && usable && contentId !== undefined && fileId != null,
    // A viewer can come back to a point: its cached answer may be from before its recap was asked for.
    revalidate: true,
  });
  const { refetch } = read;
  // Without recaps the read is off, but the cache may still hold this point's answer from before the
  // library went off: nothing is drawn from it and nothing is asked for it.
  const data = recaps ? read.data : undefined;

  // Points are asked for by 30-second step: one request per attempt, file and step, and a
  // refusal answers every pause in its step.
  const step =
    attemptId && fileId != null && point !== null
      ? `${attemptId}:${fileId}:${point - (point % POINT_STEP_SECONDS)}`
      : null;
  // The step the player is at now: an answer for an earlier step belongs to that pause, and
  // starts nothing for this one. Two pauses in one step share its request, so its answer is for
  // both, and the read of the later pause is the one to make again.
  const stepRef = useRef(step);
  useEffect(() => {
    stepRef.current = step;
  }, [step]);
  const asked = useRef(new Set<string>());
  const [refusedSteps, setRefusedSteps] = useState<ReadonlySet<string>>(new Set());
  const [acceptedSteps, setAcceptedSteps] = useState<ReadonlyMap<string, number>>(new Map());

  // What is asked for, refused and accepted is the step's recap in one language.
  const wanted = step === null ? null : `${step}:${data?.so_far?.language ?? ""}`;

  useEffect(() => {
    if (point === null || !attemptId || !data || contentId === undefined || fileId == null) return;
    if (data.so_far?.state !== "not_started") return;
    if (wanted === null || asked.current.has(wanted)) return;
    asked.current.add(wanted);
    void requestRecap({ contentId, fileId, attemptId, kind: "so_far", atSeconds: point }).then(
      async () => {
        const acceptedAt = Date.now();
        if (stepRef.current === step) await refetch();
        setAcceptedSteps((current) => new Map(current).set(wanted, acceptedAt));
      },
      () => setRefusedSteps((current) => new Set(current).add(wanted)),
    );
  }, [attemptId, contentId, data, fileId, point, refetch, step, wanted]);

  const translate = useCallback(
    () =>
      attemptId && contentId !== undefined && fileId != null && point !== null
        ? requestRecap({ contentId, fileId, attemptId, kind: "so_far", atSeconds: point })
        : Promise.resolve(),
    [attemptId, contentId, fileId, point],
  );
  const translationAnswered = useCallback(() => {
    if (stepRef.current === step) void refetch();
  }, [refetch, step]);
  useTranslationStart({
    section: data?.so_far,
    key: usable ? step : null,
    send: translate,
    onAnswered: translationAnswered,
  });

  const state = data?.so_far?.state;
  const refused =
    state === "not_started" &&
    wanted !== null &&
    (refusedSteps.has(wanted) ||
      writerLost(data?.so_far, read.dataUpdatedAt, acceptedSteps.get(wanted)));
  return {
    point,
    usable,
    read: data,
    loading: recaps && usable && !data && !read.isError,
    failed: recaps && read.isError && !data,
    writing: state === "preparing" || (state === "not_started" && step !== null && !refused),
    refused,
  };
}
