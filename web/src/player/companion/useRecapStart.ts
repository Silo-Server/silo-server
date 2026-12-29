import { useCallback, useEffect } from "react";

import { useTranslationStart } from "./useTranslationStart";
import { requestRecap, type CompanionRead, type RecapKind } from "./useWatchCompanion";

/** The recaps asked for at the start of play. Last season only answers on a season's first episode. */
const START_KINDS: readonly RecapKind[] = ["previously", "last_season"];

interface RecapStartOptions {
  /** The movie or episode playing. */
  contentId: string;
  /** The file playing. */
  fileId: number;
  /** The playback attempt the viewer is playing in. */
  attemptId: string | null | undefined;
  /** Whether the server has accepted the first report of play for this attempt. */
  playStarted: boolean;
  /** Where the recaps stand; absent until the first read answers. */
  read: CompanionRead | undefined;
  /** Reads again after a request is answered, so the read can show the new state. */
  onAnswered: () => Promise<unknown>;
  /** Runs with the request's `recapStartKey` when it was accepted at `acceptedAt` and read again. */
  onAccepted: (key: string, acceptedAt: number) => void;
  /** Runs with the request's `recapStartKey` when the server refused it. */
  onRefused: (key: string) => void;
  /** The player's record of requests sent (`useRequestRecord`). */
  claim: (request: string) => boolean;
}

/**
 * Names one recap asked for: once per playback attempt, file, kind and language. The language of a
 * recap not written yet changes when the server cannot read the subtitles it meant to use and turns
 * to another language, which is a recap nobody has asked for.
 */
export function recapStartKey(
  attemptId: string | null | undefined,
  fileId: number | null | undefined,
  kind: RecapKind,
  language: string | undefined,
): string {
  return `${attemptId ?? ""}:${fileId ?? ""}:${kind}:${language ?? ""}`;
}

/**
 * Asks the server for the recaps of the file playing, once per playback
 * attempt, kind and language, after the first accepted report of play. A recap the
 * server already holds, is writing or has refused is not asked for again.
 * A refusal is final: the player never sends a request twice for one
 * attempt, and the recap shows as failed, as one does whose writer is lost
 * after the server accepted it (`writerLost`). Once "Previously on" is ready
 * in another language than the interface's, it asks again, once, to have it
 * translated. Last season is translated when the viewer opens its group.
 */
export function useRecapStart({
  contentId,
  fileId,
  attemptId,
  playStarted,
  read,
  onAnswered,
  onAccepted,
  onRefused,
  claim,
}: RecapStartOptions) {
  useEffect(() => {
    if (!playStarted || !attemptId || !read) return;
    for (const kind of START_KINDS) {
      if (read[kind].state !== "not_started") continue;
      const key = recapStartKey(attemptId, fileId, kind, read[kind].language);
      if (!claim(key)) continue;
      void requestRecap({ contentId, fileId, attemptId, kind }).then(
        async () => {
          const acceptedAt = Date.now();
          await onAnswered();
          onAccepted(key, acceptedAt);
        },
        () => onRefused(key),
      );
    }
  }, [attemptId, claim, contentId, fileId, onAccepted, onAnswered, onRefused, playStarted, read]);

  const translate = useCallback(
    () =>
      attemptId
        ? requestRecap({ contentId, fileId, attemptId, kind: "previously" })
        : Promise.resolve(),
    [attemptId, contentId, fileId],
  );
  useTranslationStart({
    section: read?.previously,
    // Not the key of a recap: one may have been asked for in the interface's language too.
    key: playStarted && attemptId ? `${attemptId}:${fileId}:previously:translation` : null,
    send: translate,
    onAnswered,
    claim,
  });
}
