import { useEffect, useRef } from "react";
import {
  SubtitleNudgeButton,
  SubtitlePlaceReset,
} from "@/components/settings/SubtitlePositionControls";
import { REMOTE_BACK_KEYS } from "@/hooks/useRemoteBackKey";
import { useT } from "@/i18n";
import {
  subtitleHeight,
  subtitlePlaceText,
  type DrawnSubtitle,
  type SubtitleMoveDirection,
  type SubtitlePlace,
  type SubtitlePreset,
} from "@/lib/subtitlePosition";

const DIRECTIONS = ["left", "down", "up", "right"] as const;

const ARROW_KEYS: Partial<Record<string, SubtitleMoveDirection>> = {
  ArrowUp: "up",
  ArrowDown: "down",
  ArrowLeft: "left",
  ArrowRight: "right",
};

/** A held arrow steps at most about 15 times a second, however fast it repeats. */
const REPEAT_MS = 65;

interface SubtitleMoveBarProps {
  place: SubtitlePlace;
  position: SubtitlePreset;
  /** Where the text is drawn now. */
  drawn: DrawnSubtitle;
  onMove: (place: SubtitlePlace) => void;
  onNudge: (direction: SubtitleMoveDirection) => void;
  onReset: () => void;
  onDone: () => void;
}

/**
 * The controls shown while subtitles are being moved, in the half of the
 * picture without the text. While they are up every key belongs to them, so
 * nothing seeks, changes the volume or leaves the player.
 */
export function SubtitleMoveBar(props: SubtitleMoveBarProps) {
  const { position, place, drawn, onMove, onReset, onDone } = props;
  const t = useT();
  const barRef = useRef<HTMLDivElement>(null);
  const latest = useRef(props);
  useEffect(() => {
    latest.current = props;
  });

  useEffect(() => {
    const bar = barRef.current;
    if (!bar) return;
    bar.focus({ preventScroll: true });
    let lastStepAt = 0;

    const onKeyDown = (event: KeyboardEvent) => {
      // Browser and system shortcuts still work.
      if (event.altKey || event.ctrlKey || event.metaKey) return;
      // A remote's or keyboard's own play and pause keys keep working.
      if (event.key.startsWith("Media")) return;
      event.stopImmediatePropagation();
      const onButton = event.target instanceof HTMLButtonElement && bar.contains(event.target);
      const arrow = ARROW_KEYS[event.key];
      if (arrow) {
        event.preventDefault();
        if (event.repeat && event.timeStamp - lastStepAt < REPEAT_MS) return;
        lastStepAt = event.timeStamp;
        latest.current.onNudge(arrow);
      } else if (REMOTE_BACK_KEYS.has(event.key) || (event.key === "Enter" && !onButton)) {
        event.preventDefault();
        latest.current.onDone();
      } else if (event.key === " " && !onButton) {
        event.preventDefault();
      } else if (event.key === "Tab") {
        // Everything behind the bar is hidden, so Tab stays among its buttons.
        const buttons = [...bar.querySelectorAll<HTMLButtonElement>("button")];
        const at = buttons.findIndex((button) => button === document.activeElement);
        const step = event.shiftKey ? -1 : 1;
        const next = at < 0 ? (event.shiftKey ? -1 : 0) : at + step;
        event.preventDefault();
        buttons.at(next % buttons.length)?.focus();
      }
    };
    // On the window while capturing: ahead of every handler of the player.
    window.addEventListener("keydown", onKeyDown, true);
    return () => window.removeEventListener("keydown", onKeyDown, true);
  }, []);

  const textIsHigh = subtitleHeight(place, drawn) >= 50;
  return (
    <div
      className={`pointer-events-none absolute inset-x-0 z-[56] flex justify-center px-4 ${
        textIsHigh
          ? "bottom-[max(1.5rem,env(safe-area-inset-bottom))]"
          : "top-[max(1.5rem,env(safe-area-inset-top))]"
      }`}
    >
      <div
        ref={barRef}
        role="dialog"
        aria-label={t("web.subtitles.move.title")}
        aria-describedby="subtitle-move-hint"
        tabIndex={-1}
        className="hud-card pointer-events-auto flex max-w-full cursor-default flex-col items-center gap-2 px-4 py-3 outline-none"
      >
        <p id="subtitle-move-hint" className="text-center text-xs text-[var(--hud-ash)]">
          {t("web.subtitles.move.hint")}
        </p>
        <div className="flex flex-wrap items-center justify-center gap-2">
          {/* The directions are physical, so they keep their order in every language. */}
          <div dir="ltr" className="flex gap-1.5">
            {DIRECTIONS.map((direction) => (
              <SubtitleNudgeButton
                key={direction}
                direction={direction}
                place={place}
                drawn={drawn}
                onChange={onMove}
                className="hud-mini-btn size-11!"
              />
            ))}
          </div>
          <output
            aria-live="polite"
            className="min-w-[9.5rem] text-center text-sm font-semibold tabular-nums"
          >
            {subtitlePlaceText(t, place, position)}
          </output>
          <div className="flex gap-1.5">
            <SubtitlePlaceReset
              place={place}
              onChange={onReset}
              className="hud-mini-btn h-11! px-4!"
            />
            <button
              type="button"
              className="hud-mini-btn h-11! bg-white! px-4! text-black!"
              onClick={onDone}
            >
              {t("common.done")}
            </button>
          </div>
        </div>
      </div>
    </div>
  );
}
