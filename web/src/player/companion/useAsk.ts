// The one question the viewer has asked, and its answer. Both live in this hook's state and
// nowhere else: no Web Storage, URL, history entry or query cache ever holds them.
import { useCallback, useEffect, useState } from "react";

import { v2, type V2Result } from "@/api/v2/request";
import { useAccessChanges } from "@/lib/accessChanges";

import { PlaybackPositionError, type AcceptedProgressReport } from "../hooks/useWatchProgress";

export type AskResponse = V2Result<"POST /api/v2/watch/{id}/companion/ask">;
export type AskSource = AskResponse["sources"][number];

/** A replay of a source starts this long before its line. */
export const REPLAY_LEAD_SECONDS = 2;
/**
 * The player shows a seek's target until the video is within this of it, so the playhead may move
 * back this far by itself.
 */
const SETTLE_SECONDS = 1;
/**
 * Ask's replay has arrived once the playhead is within this of its target. The video runs ahead of
 * the playhead on screen by less than this, too, unless a seek back has not landed.
 */
const SEEK_SECONDS = 2;
/**
 * While the server reads the file's subtitles the question is sent again, at most this often: about
 * two minutes, as subtitles stored as pictures can take more than one.
 */
const MAX_POLLS = 40;
/**
 * No poll is sent once the playhead is this far past the asked moment: the server takes a moment
 * no more than 30 s behind its last report.
 */
const POLL_LAPSE_SECONDS = 20;
/** The question's length in code points, spaces at both ends aside. */
const QUESTION_MIN = 3;
export const QUESTION_MAX = 300;

export interface AskExchange {
  /** Aborts the question's requests, and tells this question from a later one. */
  controller: AbortController;
  question: string;
  /**
   * The moment asked about: the playhead at Send, then the position of the accepted report, never a
   * later second than the playhead showed.
   */
  at: number;
  phase: "sending" | "preparing" | "stopped" | "answered" | "failed";
  polls: number;
  /**
   * The poll that is out, if any. Its reply may be the paid answer, so it is read even when it is
   * the last: `final` once no other may follow it.
   */
  poll: "out" | "final" | null;
  retrySeconds: number;
  response: AskResponse | null;
  error: unknown;
  /**
   * The furthest the playhead has been, up to `at`, so small moves back add up. Ask's replay starts
   * it again from where it lands.
   */
  seen: number;
  /** The source being replayed: its number, and where Ask's seek is headed until it arrives. */
  replay: { n: number; to: number | null } | null;
  /** The last seek of the player's that the question has been checked against. */
  seek: PlayerSeek | null;
}

/** A seek the player started, and where it is headed. Each seek is a new object. */
export interface PlayerSeek {
  to: number;
  /** True when the companion made it, to replay a line or an event it shows. */
  replay?: boolean;
}

interface AskState {
  key: string;
  /** The access changes seen when the question was last kept. */
  access: number;
  draft: string;
  exchange: AskExchange | null;
}

/**
 * What the playhead, the player's seeks and the tab make of a question: a seek that lands before the
 * asked moment, other than Ask's own, or a move back there, forgets it, and a `preparing` one stops
 * polling. Returns the same object when nothing changes.
 */
function follow(
  exchange: AskExchange,
  currentTime: number,
  shown: boolean,
  seek: PlayerSeek | null,
): AskExchange | null {
  const { at, replay } = exchange;
  const sought = seek !== exchange.seek;
  // The player's own word for a seek counts whatever its size. Ask's Replay is the one headed where
  // Ask is replaying to.
  if (sought && seek && seek.to < at && seek.to !== replay?.to) return null;
  // A move back below the asked moment also shows in the playhead when it never passes through the
  // player, and a small one may be the video settling. A move forward keeps the question: an
  // automatic intro or recap skip makes one, and it is nobody's seek. Past the asked moment only a
  // return below it matters, so nothing changes while it plays on.
  const shownAt = Math.min(currentTime, at);
  const furthest = Math.min(exchange.seen, at);
  const to = replay?.to ?? null;
  const arrived = to !== null && Math.abs(currentTime - to) <= SEEK_SECONDS;
  if (currentTime < at && !arrived && furthest - shownAt > SETTLE_SECONDS) return null;

  const seen = arrived ? shownAt : Math.max(furthest, shownAt);
  let next = seen === exchange.seen ? exchange : { ...exchange, seen };
  if (sought) next = { ...next, seek };
  if (replay && currentTime >= at) next = { ...next, replay: null };
  else if (replay && arrived) next = { ...next, replay: { ...replay, to: null } };
  if (
    next.phase === "preparing" &&
    next.poll !== "final" &&
    (!shown || next.polls >= MAX_POLLS || currentTime > next.at + POLL_LAPSE_SECONDS)
  ) {
    next = next.poll === "out" ? { ...next, poll: "final" } : { ...next, phase: "stopped" };
  }
  return next;
}

export interface UseAskOptions {
  /** The profile asking. */
  profileId: string;
  /** The playback attempt the viewer is playing in. */
  attemptId: string | null | undefined;
  /** The movie or episode playing, and the file. */
  contentId: string | undefined;
  fileId: number | null | undefined;
  /** The playhead, in seconds from the start of the video. */
  currentTime: number;
  /** True while the Ask tab is on screen: polls stop when it is not. */
  shown: boolean;
  /** The last seek the player started, Ask's own included. */
  seek: PlayerSeek | null;
  /** Reports the playhead now, and resolves once the server has accepted it. */
  reportCurrentProgress: () => Promise<AcceptedProgressReport>;
  /** Seeks the player to a position in the file, in seconds. False when the player refused. */
  onSeek: (seconds: number, line?: number) => unknown;
}

export type AskSession = ReturnType<typeof useAsk>;

/**
 * One question at a time. Send reports the playhead first and asks about the position the server
 * accepted, so the asked moment never runs ahead of what the server holds, nor past the playhead the
 * viewer was shown. The answer stays through Ask's own replays; a seek to before that moment, a
 * change to the account's access, or another profile, attempt or file, forgets it and aborts
 * what is in flight.
 */
export function useAsk({
  profileId,
  attemptId,
  contentId,
  fileId,
  currentTime,
  shown,
  seek,
  reportCurrentProgress,
  onSeek,
}: UseAskOptions) {
  const key = `${profileId}:${attemptId ?? ""}:${fileId ?? ""}`;
  const access = useAccessChanges();
  const [state, setState] = useState<AskState>({ key, access, draft: "", exchange: null });
  const kept = state.key === key;
  // The answer may quote an episode the viewer may no longer open. The box loses the question
  // asked; anything else typed there stays.
  const withdrawn = state.access !== access;
  const clearBox = withdrawn && state.draft.trim() === state.exchange?.question;
  const draft = kept && !clearBox ? state.draft : "";
  const exchange =
    kept && !withdrawn && state.exchange ? follow(state.exchange, currentTime, shown, seek) : null;
  // Adjusted while rendering, so no frame shows an answer the viewer has moved away from.
  if (!kept) setState({ key, access, draft: "", exchange: null });
  else if (withdrawn || exchange !== state.exchange)
    setState({ ...state, access, draft, exchange });

  // A question that is forgotten or replaced, and an unmounting player, end its requests.
  const controller = exchange?.controller;
  useEffect(() => () => controller?.abort(), [controller]);

  const settle = useCallback(
    (from: AbortController, change: (exchange: AskExchange) => AskExchange) => {
      setState((current) => {
        const asked = current.exchange;
        // A question that was forgotten or replaced takes no late reply.
        if (asked?.controller !== from) return current;
        const next = change(asked);
        const answered = next.phase === "answered" && current.draft.trim() === next.question;
        return { ...current, draft: answered ? "" : current.draft, exchange: next };
      });
    },
    [],
  );

  const fail = useCallback(
    (from: AbortController, error: unknown) =>
      settle(from, (asked) => ({ ...asked, phase: "failed", error })),
    [settle],
  );

  const request = useCallback(
    async ({ controller, question, at }: Pick<AskExchange, "controller" | "question" | "at">) => {
      try {
        const response = await v2("POST /api/v2/watch/{id}/companion/ask", {
          path: { id: contentId! },
          body: {
            file_id: String(fileId),
            playback_attempt_id: attemptId!,
            at_seconds: at,
            question,
          },
          signal: controller.signal,
        });
        settle(controller, (asked) =>
          response.state === "preparing"
            ? {
                ...asked,
                phase: asked.poll === "final" ? "stopped" : "preparing",
                poll: null,
                retrySeconds: response.retry_after_seconds ?? 3,
                polls: asked.phase === "preparing" ? asked.polls + 1 : 0,
              }
            : { ...asked, phase: "answered", poll: null, response },
        );
      } catch (error) {
        fail(controller, error);
      }
    },
    [attemptId, contentId, fail, fileId, settle],
  );

  // A poll keeps the asked moment: the disclosure line named it. The timer hangs on the poll's own
  // values, so playback moving on does not restart it.
  const waiting = exchange?.phase === "preparing" ? exchange : null;
  const polling = waiting?.controller;
  const polls = waiting?.polls;
  const retrySeconds = waiting?.retrySeconds ?? 0;
  const asking = waiting?.question ?? "";
  const askedAt = waiting?.at ?? 0;
  useEffect(() => {
    if (!polling) return;
    const timer = setTimeout(() => {
      settle(polling, (asked) => ({ ...asked, poll: "out" }));
      void request({ controller: polling, question: asking, at: askedAt });
    }, retrySeconds * 1000);
    return () => clearTimeout(timer);
  }, [polling, polls, retrySeconds, asking, askedAt, request, settle]);

  const question = draft.trim();
  const length = [...question].length;
  const canSend =
    length >= QUESTION_MIN &&
    length <= QUESTION_MAX &&
    exchange?.phase !== "sending" &&
    exchange?.phase !== "preparing" &&
    Boolean(attemptId) &&
    contentId !== undefined &&
    fileId != null;

  const send = async () => {
    if (!canSend) return;
    const asked = new AbortController();
    setState((current) => ({
      ...current,
      exchange: {
        controller: asked,
        question,
        at: currentTime,
        phase: "sending",
        polls: 0,
        poll: null,
        retrySeconds: 0,
        response: null,
        error: null,
        seen: currentTime,
        replay: null,
        seek,
      },
    }));
    try {
      const report = await reportCurrentProgress();
      // A seek, or another profile, attempt or file, ended the question while the report was out.
      if (asked.signal.aborted) return;
      // The report reads the video, which keeps the old stream while a seek is pending. After a seek
      // back its position is later than anything the viewer has been shown, and after a seek ahead
      // it is at the scene the viewer left.
      if (Math.abs(report.position - currentTime) > SEEK_SECONDS) {
        throw new PlaybackPositionError("The video has not caught up with the playhead.");
      }
      // The video runs a little ahead of the playhead on screen. The moment sent never names a
      // later second than the line beside Send did.
      const at =
        Math.floor(report.position) > Math.floor(currentTime) ? currentTime : report.position;
      settle(asked, (current) => ({ ...current, at }));
      await request({ controller: asked, question, at });
    } catch (error) {
      fail(asked, error);
    }
  };

  return {
    draft,
    setDraft: (next: string) => setState((current) => ({ ...current, draft: next })),
    canSend,
    send,
    exchange,
    /** Replays a line of the file playing. The answer knows this seek is its own. */
    replay: (source: AskSource) => {
      const target = Math.max(0, source.start_seconds - REPLAY_LEAD_SECONDS);
      if (onSeek(target, source.start_seconds) === false) return;
      // Marked in the same event as the seek, so the playhead's move is never read alone.
      setState((current) =>
        current.exchange
          ? {
              ...current,
              exchange: { ...current.exchange, replay: { n: source.n, to: target } },
            }
          : current,
      );
    },
    backToAsked: () => {
      if (exchange) onSeek(exchange.at);
    },
  };
}
