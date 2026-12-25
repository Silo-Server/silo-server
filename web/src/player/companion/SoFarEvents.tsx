import { Play } from "lucide-react";

import { useT } from "@/i18n";

import { formatTime } from "../utils/formatTime";
import type { RecapSection } from "./useWatchCompanion";

/** One thing that happened, as the "So far" section lists it. */
type SoFarEvent = NonNullable<RecapSection["events"]>[number];

interface SoFarEventsProps {
  events: readonly SoFarEvent[];
  /**
   * Seeks to a line's start, in seconds. An event that rests on a line is a
   * button then; without it the list is text only, as for a Watch Party guest.
   */
  onSeek?: (seconds: number) => void;
}

/**
 * The events of "So far". Every text here comes from the AI provider, and
 * renders as text, never as markup.
 */
export function SoFarEvents({ events, onSeek }: SoFarEventsProps) {
  const t = useT();
  return (
    <ul className="flex flex-col">
      {events.map((event, index) => {
        const text = (
          <span dir="auto" className="bidi-text min-w-0 flex-1 whitespace-pre-line">
            {event.text}
          </span>
        );
        const line = event.line;
        if (!line) {
          return (
            <li key={index}>
              <div className="hud-item cursor-default hover:bg-transparent">{text}</div>
            </li>
          );
        }
        const when = (
          <span className="hud-item-secondary shrink-0 tabular-nums">
            {formatTime(line.start_seconds)}
          </span>
        );
        return (
          <li key={`${line.start_seconds}:${index}`}>
            {onSeek ? (
              <button
                type="button"
                className="hud-item"
                aria-label={t("web.player.companion.soFar.seekAria", {
                  time: formatTime(line.start_seconds),
                  text: event.text,
                })}
                onClick={() => onSeek(line.start_seconds)}
              >
                {text}
                {when}
                <Play aria-hidden="true" className="hud-item-secondary size-4 shrink-0" />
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
