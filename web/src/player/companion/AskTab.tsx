import { useRef, useState, type FormEvent, type ReactNode } from "react";
import { ArrowUp, Play, RotateCcw } from "lucide-react";

import { V2ProblemError, V2TransportError } from "@/api/v2/request";
import { codeNumber, useT } from "@/i18n";

import { PlaybackPositionError } from "../hooks/useWatchProgress";
import { formatTime } from "../utils/formatTime";
import { linePlayStart } from "./linePlayStart";
import { Notice } from "./Notice";
import { ScrollFade } from "./ScrollFade";
import {
  QUESTION_MAX,
  REPLAY_LEAD_SECONDS,
  type AskResponse,
  type AskSession,
  type AskSource,
} from "./useAsk";

/** What the Ask tab needs from the player. */
export interface CompanionAskState {
  /** True for a movie: it has no earlier episodes. */
  movie: boolean;
  /** True while the file playing is a later part of a film split across files: parts come before it. */
  laterPart: boolean;
  /** The playhead now, in seconds from the start of the video. */
  currentTime: number;
  session: AskSession;
  /** Plays a line of an earlier episode or part; null where such a line is text only. */
  playEarlier: ((source: AskSource, askedAt: number) => void) | null;
}

interface AskTabProps extends CompanionAskState {
  /** The file playing. */
  fileId: number;
  /** False for a Watch Party guest, who cannot seek: its lines are text only. */
  canReplay: boolean;
}

/**
 * "Ask": a question about the story so far, and an answer that rests on subtitle lines before the
 * moment it was asked about. The line beside Send says what is sent, and to where, before anything
 * is. The answer, the question and every line render as text, never as markup.
 */
export function AskTab({
  movie,
  laterPart,
  currentTime,
  session,
  playEarlier,
  fileId,
  canReplay,
}: AskTabProps) {
  const t = useT();
  const { exchange } = session;
  const time = formatTime(currentTime);
  const skipped = movie ? null : <p>{t("web.player.companion.ask.skippedEpisodes")}</p>;
  // The source Ask is replaying, while the playhead is still before the asked moment.
  const replayed = exchange?.response?.sources.find((source) => source.n === exchange?.replay?.n);

  let body: ReactNode;
  if (!exchange) {
    let scope: string;
    if (!movie) scope = t("web.player.companion.ask.emptyEpisode", { time });
    else if (laterPart) scope = t("web.player.companion.ask.emptyPart", { time });
    else scope = t("web.player.companion.ask.emptyMovie", { time });
    body = (
      <div className="hud-item-secondary flex flex-col gap-2 px-4 pb-3">
        <p>{scope}</p>
        {skipped}
      </div>
    );
  } else {
    let state: ReactNode;
    if (exchange.phase === "sending") {
      state = <Notice busy>{t("web.player.companion.ask.answering")}</Notice>;
    } else if (exchange.phase === "preparing") {
      state = (
        <Notice busy>
          <span className="block">{t("web.player.companion.justSaid.preparing")}</span>
          <span className="hud-item-secondary block">
            {t("web.player.companion.ask.preparingNote")}
          </span>
        </Notice>
      );
    } else if (exchange.phase === "stopped") {
      state = (
        <Notice>
          <span className="block">{t("web.player.companion.ask.pollStoppedTitle")}</span>
          <span className="hud-item-secondary block">
            {t("web.player.companion.ask.pollStoppedBody")}
          </span>
        </Notice>
      );
    } else if (exchange.response) {
      state = (
        <Answer
          response={exchange.response}
          at={exchange.at}
          movie={movie}
          laterPart={laterPart}
          skipped={skipped}
          fileId={fileId}
          canReplay={canReplay}
          replaying={replayed?.n ?? null}
          onReplay={session.replay}
          playEarlier={playEarlier}
        />
      );
    } else {
      state = <Failure error={exchange.error} />;
    }
    body = (
      <div className="flex flex-col gap-2 pb-3">
        <p
          dir="auto"
          className="bidi-text px-4 text-[0.9375rem] leading-[1.3] font-semibold [overflow-wrap:anywhere]"
        >
          {exchange.question}
        </p>
        {state}
      </div>
    );
  }

  const submit = (event: FormEvent) => {
    event.preventDefault();
    void session.send();
  };

  return (
    <>
      {exchange && replayed ? (
        <div role="status" className="flex shrink-0 items-center justify-between gap-3 px-4 pb-2">
          <span className="hud-item-secondary">
            {t("web.player.companion.ask.replayingBanner", {
              time: formatTime(exchange.at),
              line_time: formatTime(replayed.start_seconds),
            })}
          </span>
          <button type="button" className="hud-mini-btn shrink-0" onClick={session.backToAsked}>
            {t("web.player.companion.ask.backToTime", { time: formatTime(exchange.at) })}
          </button>
        </div>
      ) : null}
      <ScrollFade className="min-h-0 flex-1">{body}</ScrollFade>
      <div className="shrink-0 border-t border-white/10 px-4 pt-2 pb-1">
        <p className="hud-item-secondary [overflow-wrap:anywhere]">
          {t("web.player.companion.ask.disclosure", { time })}
        </p>
        <form
          onSubmit={submit}
          className="mt-2 flex items-center rounded-full bg-white/10 ps-4 focus-within:outline-2 focus-within:outline-offset-2 focus-within:outline-[var(--hud-lamp)]"
        >
          {/* No browser autofill: it would keep the question after the player forgets it. */}
          <input
            type="text"
            // Empty, the field follows the page, so a translated placeholder sits at its start.
            dir={session.draft ? "auto" : undefined}
            autoComplete="off"
            enterKeyHint="send"
            className="h-11 min-w-0 flex-1 bg-transparent text-base placeholder:text-[var(--hud-ash)] focus-visible:shadow-none focus-visible:outline-none"
            aria-label={t("web.player.companion.ask.placeholder")}
            placeholder={t("web.player.companion.ask.placeholder")}
            value={session.draft}
            onChange={(event) => session.setDraft(withinLimit(event.target.value))}
          />
          <button
            type="submit"
            className="hud-icon-btn"
            aria-label={t("web.player.companion.ask.send")}
            aria-disabled={!session.canSend}
          >
            <ArrowUp />
          </button>
        </form>
      </div>
    </>
  );
}

/** The text, cut where it passes the longest question the server takes, which counts code points. */
function withinLimit(text: string): string {
  const points = Array.from(text);
  return points.length > QUESTION_MAX ? points.slice(0, QUESTION_MAX).join("") : text;
}

/** Why there is no answer. The typed question stays in the field, to send again. */
function Failure({ error }: { error: unknown }) {
  const t = useT();
  const answered = error instanceof V2ProblemError || error instanceof V2TransportError;
  if (answered && error.status === 429 && error.retryAfterSeconds !== null) {
    return (
      <Notice>
        <span className="block">{t("web.player.companion.ask.rateLimitedTitle")}</span>
        <span className="hud-item-secondary block">
          {t("web.player.companion.ask.rateLimitedBody", { seconds: error.retryAfterSeconds })}
        </span>
      </Notice>
    );
  }
  let message = t("web.player.companion.ask.failed");
  if (error instanceof PlaybackPositionError || (answered && error.status === 422)) {
    message = t("web.player.companion.ask.positionMismatch");
  } else if (answered && error.status === 409) message = t("web.player.companion.ask.off");
  return <Notice>{message}</Notice>;
}

/** A run of pins with the punctuation that closes their sentence, as the server writes them. */
const CITATION = /((?:\[\d+\])+\p{P}*)/u;

interface AnswerProps {
  response: AskResponse;
  at: number;
  movie: boolean;
  laterPart: boolean;
  /** The skipped-episode line, or null for a movie. */
  skipped: ReactNode;
  fileId: number;
  canReplay: boolean;
  /** The number of the source being replayed. */
  replaying: number | null;
  onReplay: (source: AskSource) => void;
  playEarlier: CompanionAskState["playEarlier"];
}

function Answer({
  response,
  at,
  movie,
  laterPart,
  skipped,
  fileId,
  canReplay,
  replaying,
  onReplay,
  playEarlier,
}: AnswerProps) {
  const t = useT();
  const [lit, setLit] = useState<number | null>(null);
  const rows = useRef(new Map<number, HTMLElement>());
  const { answer, sources, coverage } = response;
  const subtitles = coverage.playing_subtitles;

  let unreadable: string | null = null;
  if (subtitles === "none") unreadable = t("web.player.companion.justSaid.noSubtitles");
  else if (subtitles === "failed") unreadable = t("web.player.companion.ask.subtitlesFailed");
  // With nothing earlier to read either, the file's own state is all there is to say.
  if (coverage.episodes_total === 0 && unreadable) return <Notice>{unreadable}</Notice>;

  let count: string | null = null;
  if (coverage.episodes_total > 0 && (coverage.partial || subtitles !== "ready")) {
    const values = {
      read: coverage.episodes_read,
      total: coverage.episodes_total,
      total_text: coverage.episodes_total,
    };
    count = movie
      ? t("web.player.companion.ask.coverageParts", values)
      : t("web.player.companion.ask.coverageEpisodes", values);
    if (unreadable) count = `${unreadable} ${count}`;
  }

  if (answer === null) {
    const time = formatTime(at);
    let none: string;
    if (!movie) none = t("web.player.companion.ask.noAnswerEpisode", { time });
    else if (laterPart) none = t("web.player.companion.ask.noAnswerPart", { time });
    else none = t("web.player.companion.ask.noAnswerMovie", { time });
    return (
      <>
        {count ? <p className="hud-item-secondary px-4">{count}</p> : null}
        <Notice>{none}</Notice>
      </>
    );
  }

  // Lights a mark's source, brings it into view clear of both fades and moves focus to it.
  const select = (n: number) => {
    setLit(n);
    const row = rows.current.get(n);
    row?.scrollIntoView?.({ block: "nearest" });
    row?.focus({ preventScroll: true });
  };

  return (
    <>
      <div className="hud-item-secondary px-4">
        <p>{t("web.player.companion.ask.answerLabel")}</p>
        {count ? <p>{count}</p> : null}
        {skipped}
      </div>
      <p dir="auto" className="bidi-text px-4 text-[0.9375rem] leading-7 [overflow-wrap:anywhere]">
        {answer.split(CITATION).map((piece, index) =>
          index % 2 === 0 ? (
            piece
          ) : (
            // A mark never wraps away from the punctuation after it.
            <span key={index} className="whitespace-nowrap">
              {piece.match(/\d+/g)!.map((pin) => (
                <button
                  key={pin}
                  type="button"
                  className="hud-mini-btn mx-px h-6 min-w-6 px-1 align-middle text-xs aria-pressed:bg-[var(--hud-paper)] aria-pressed:text-black"
                  aria-label={t("web.player.companion.ask.pinAria", { n: Number(pin) })}
                  aria-pressed={lit === Number(pin)}
                  onClick={() => select(Number(pin))}
                >
                  {pin}
                </button>
              ))}
              {piece.replace(/\[\d+\]/g, "")}
            </span>
          ),
        )}
      </p>
      {sources.length > 0 ? (
        <section aria-label={t("web.player.companion.ask.sourcesHeading")}>
          <h3 className="hud-item-secondary px-4 pt-1 pb-0.5 font-semibold">
            {t("web.player.companion.ask.sourcesHeading")}
          </h3>
          <ul className="flex flex-col">
            {sources.map((source) => (
              <li key={source.n}>
                <SourceRow
                  source={source}
                  movie={movie}
                  // Another file's line is text here: a replay would seek this file instead.
                  sameFile={source.file_id === String(fileId)}
                  canReplay={canReplay}
                  replaying={replaying === source.n}
                  current={replaying === source.n || lit === source.n}
                  onReplay={onReplay}
                  onPlayEarlier={playEarlier ? () => playEarlier(source, at) : null}
                  rowRef={(element) => {
                    if (element) rows.current.set(source.n, element);
                  }}
                />
              </li>
            ))}
          </ul>
        </section>
      ) : null}
    </>
  );
}

interface SourceRowProps {
  source: AskSource;
  movie: boolean;
  /** True when the line is in the file playing. */
  sameFile: boolean;
  canReplay: boolean;
  replaying: boolean;
  /** True for the lit source and the replaying one. */
  current: boolean;
  onReplay: (source: AskSource) => void;
  /** Plays the line's own file, when it is not the one playing. */
  onPlayEarlier: (() => void) | null;
  rowRef: (element: HTMLElement | null) => void;
}

/** One cited line: its number, the whole quote, and where and when it is said. */
function SourceRow({
  source,
  movie,
  sameFile,
  canReplay,
  replaying,
  current,
  onReplay,
  onPlayEarlier,
  rowRef,
}: SourceRowProps) {
  const t = useT();
  const time = formatTime(source.start_seconds);
  const { part, season, episode } = source;

  let place: string;
  if (part !== undefined) {
    place = replaying
      ? t("web.player.companion.ask.sourcePartReplaying", { part, time })
      : t("web.player.companion.ask.sourcePart", { part, time });
  } else if (!sameFile) {
    place = t("web.player.companion.bullet.seasonEpisodeTime", {
      season: codeNumber(season!),
      episode: codeNumber(episode!),
      time,
    });
  } else if (movie) {
    place = replaying
      ? t("web.player.companion.ask.sourceMovieReplaying", { time })
      : t("web.player.companion.ask.sourceMovie", { time });
  } else {
    place = replaying
      ? t("web.player.companion.ask.sourceEpisodeReplaying", { time })
      : t("web.player.companion.ask.sourceEpisode", { time });
  }

  const content = (
    <>
      <span className="hud-item-secondary w-4 shrink-0 text-center font-semibold tabular-nums">
        {source.n}
      </span>
      <span className="block min-w-0 flex-1">
        <span dir="auto" className="bidi-text block [overflow-wrap:anywhere] whitespace-pre-line">
          {source.text}
        </span>
        <span className="hud-item-secondary mt-0.5 block tabular-nums">{place}</span>
      </span>
    </>
  );
  const row = "hud-item aria-[current=true]:bg-[var(--hud-hover)]";

  if (sameFile && canReplay) {
    return (
      <button
        ref={rowRef}
        type="button"
        className={row}
        aria-current={current || undefined}
        aria-label={t("web.player.companion.justSaid.replayAria", {
          time: formatTime(Math.max(0, source.start_seconds - REPLAY_LEAD_SECONDS)),
          line: source.text,
        })}
        onClick={() => onReplay(source)}
      >
        {content}
        <RotateCcw aria-hidden="true" className="hud-item-secondary size-4 shrink-0" />
      </button>
    );
  }
  if (!sameFile && onPlayEarlier) {
    const values = {
      time: formatTime(linePlayStart(source.file_id, source.start_seconds).startSeconds),
      line: source.text,
    };
    return (
      <button
        ref={rowRef}
        type="button"
        className={row}
        aria-current={current || undefined}
        aria-label={
          part !== undefined
            ? t("web.player.companion.ask.playPartAria", { part, ...values })
            : t("web.player.companion.ask.playEpisodeAria", {
                season: codeNumber(season!),
                episode: codeNumber(episode!),
                ...values,
              })
        }
        onClick={onPlayEarlier}
      >
        {content}
        <Play aria-hidden="true" className="hud-item-secondary size-4 shrink-0" />
      </button>
    );
  }
  return (
    <div
      ref={rowRef}
      // Focusable only so that its mark can move focus to it.
      tabIndex={-1}
      className={`${row} cursor-default [&:not([aria-current=true])]:hover:bg-transparent`}
      aria-current={current || undefined}
    >
      {content}
    </div>
  );
}
