import { RotateCcw } from "lucide-react";

import { useT } from "@/i18n";

import { formatTime } from "../utils/formatTime";
import { getLanguageName } from "../utils/languageNames";
import { Notice } from "./Notice";
import { ScrollFade } from "./ScrollFade";
import { useJustSaid, type JustSaidRead } from "./useWatchCompanion";

/** A replay starts this long before the line, so its first words are heard whole. */
const REPLAY_LEAD_SECONDS = 1;

interface JustSaidTabProps {
  read: JustSaidRead;
  /** A Watch Party guest cannot seek: the lines are text only. */
  canReplay: boolean;
  /** Seeks the player to a position in the file, in seconds. */
  onReplay: (seconds: number) => void;
}

/** The last lines said before the playhead the panel opened at. No AI provider is involved. */
export function JustSaidTab({ read, canReplay, onReplay }: JustSaidTabProps) {
  const t = useT();
  const query = useJustSaid(read);
  const answer = query.data;
  const time = formatTime(read.at);
  const scope =
    answer?.fallback && answer.language
      ? t("web.player.companion.justSaid.scopeFallback", {
          time,
          language: getLanguageName(answer.language),
        })
      : t("web.player.companion.justSaid.scope", { time });

  let body: React.ReactNode;
  if (query.isError || answer?.state === "failed") {
    body = <Notice>{t("web.player.companion.justSaid.failed")}</Notice>;
  } else if (!answer || answer.state === "preparing") {
    body = <Notice busy>{t("web.player.companion.justSaid.preparing")}</Notice>;
  } else if (answer.state === "no_subtitles") {
    body = <Notice>{t("web.player.companion.justSaid.noSubtitles")}</Notice>;
  } else if (answer.lines.length === 0) {
    body = <Notice>{t("web.player.companion.justSaid.empty")}</Notice>;
  } else {
    body = (
      <ul className="flex flex-col">
        {answer.lines.map((line) => {
          // The line is subtitle text: it renders as text, never as markup.
          const text = (
            <span dir="auto" className="bidi-text min-w-0 flex-1 whitespace-pre-line">
              {line.text}
            </span>
          );
          const when = (
            <span className="hud-item-secondary shrink-0 tabular-nums">
              {formatTime(line.start_seconds)}
            </span>
          );
          return (
            <li key={`${line.start_seconds}:${line.text}`}>
              {canReplay ? (
                <button
                  type="button"
                  className="hud-item"
                  aria-label={t("web.player.companion.justSaid.replayAria", {
                    time: formatTime(line.start_seconds),
                    line: line.text,
                  })}
                  onClick={() => onReplay(Math.max(0, line.start_seconds - REPLAY_LEAD_SECONDS))}
                >
                  {text}
                  {when}
                  <RotateCcw aria-hidden="true" className="hud-item-secondary size-4 shrink-0" />
                </button>
              ) : (
                <div className="hud-item cursor-default hover:bg-transparent">
                  {text}
                  {when}
                </div>
              )}
            </li>
          );
        })}
      </ul>
    );
  }

  return (
    <>
      <p className="hud-item-secondary px-4 pb-2">{scope}</p>
      <ScrollFade className="min-h-0 flex-1">{body}</ScrollFade>
      {/* The note is about the lines: none without them. */}
      {answer?.lines.length ? (
        <p className="hud-item-secondary border-t border-white/10 px-4 pt-2 pb-1">
          {canReplay
            ? t("web.player.companion.justSaid.hint")
            : t("web.player.companion.justSaid.guestNote")}
        </p>
      ) : null}
    </>
  );
}
