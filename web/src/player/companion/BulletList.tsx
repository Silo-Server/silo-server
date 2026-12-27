import { useId, useState } from "react";
import { ChevronDown } from "lucide-react";

import { codeNumber, type Translate, useT } from "@/i18n";

import { formatTime } from "../utils/formatTime";

type BulletEpisode = { id: string; season: number; number: number };

/** What a recap bullet and an earlier episode's event share: the text, its episode and the line it rests on. */
export interface BulletRow {
  text: string;
  episode?: BulletEpisode;
  line?: { text: string; start_seconds: number };
}

/** How a row names its episode and time, and the line it opens to. The player's own wording by default. */
export interface BulletWording {
  /** The row's label: its episode, with the time of its line when it rests on one (null when it does not). */
  label: (episode: BulletEpisode, time: string | null) => string;
  /** The caption under an opened line. */
  cited: (episode: BulletEpisode | undefined, time: string) => string;
}

/** The player's wording: "E3 · 5:30", and "S1 · E3 · 5:30" on Last season. */
function playerWording(t: Translate, showSeason: boolean): BulletWording {
  return {
    label: (episode, time) => {
      const season = codeNumber(episode.season);
      const number = codeNumber(episode.number);
      if (time !== null) {
        return showSeason
          ? t("web.player.companion.bullet.seasonEpisodeTime", { season, episode: number, time })
          : t("web.player.companion.bullet.episodeTime", { episode: number, time });
      }
      return showSeason
        ? t("web.player.hud.episode", { season, episode: number })
        : t("web.detail.episodes.partCode", { episode: number });
    },
    cited: (episode, time) => {
      const season = episode ? codeNumber(episode.season) : "";
      const number = episode ? codeNumber(episode.number) : "";
      return episode && showSeason
        ? t("web.player.companion.bullet.citedLineSeason", { season, episode: number, time })
        : t("web.player.companion.bullet.citedLine", { episode: number, time });
    },
  };
}

interface BulletListProps {
  bullets: readonly BulletRow[];
  /** True for Last season, whose rows name their season as well as their episode. */
  showSeason: boolean;
  /** Another wording than the player's, for a surface that names episodes its own way. */
  wording?: BulletWording;
}

/**
 * The rows of a recap. A row that rests on a subtitle line opens in place to
 * show that line, so the viewer can check it; one that rests on an episode's
 * description cannot be opened and says so. Every text here comes from the AI
 * provider or from the subtitles, and renders as text, never as markup.
 */
export function BulletList({ bullets, showSeason, wording }: BulletListProps) {
  const t = useT();
  const idBase = useId();
  const words = wording ?? playerWording(t, showSeason);
  const [opened, setOpened] = useState<ReadonlySet<number>>(new Set());

  const toggle = (index: number) =>
    setOpened((current) => {
      const next = new Set(current);
      if (!next.delete(index)) next.add(index);
      return next;
    });

  return (
    <ul className="flex flex-col">
      {bullets.map((bullet, index) => {
        const { episode, line } = bullet;
        const label = episode
          ? words.label(episode, line ? formatTime(line.start_seconds) : null)
          : "";
        const text = (
          <span dir="auto" className="bidi-text min-w-0 flex-1 whitespace-pre-line">
            {bullet.text}
          </span>
        );
        const when = <span className="hud-item-secondary shrink-0 tabular-nums">{label}</span>;
        const key = `${episode?.id ?? ""}:${line?.start_seconds ?? ""}:${index}`;

        if (!line) {
          return (
            <li key={key}>
              <div className="hud-item cursor-default hover:bg-transparent">
                {text}
                <span className="hud-chip">
                  {t("web.player.companion.bullet.episodeDescription")}
                </span>
                {when}
              </div>
            </li>
          );
        }
        const open = opened.has(index);
        const citedId = `${idBase}-${index}`;
        const time = formatTime(line.start_seconds);
        return (
          <li key={key}>
            <button
              type="button"
              className="hud-item"
              aria-expanded={open}
              aria-controls={citedId}
              onClick={() => toggle(index)}
            >
              {text}
              {when}
              <ChevronDown
                aria-hidden="true"
                className={`hud-item-secondary size-4 shrink-0 ${open ? "rotate-180" : ""}`}
              />
            </button>
            {open ? (
              <div
                id={citedId}
                className="mx-3 mb-2 rounded-e-lg border-s-2 border-[color:var(--companion-edge,rgb(255_255_255/0.35))] bg-[color:var(--companion-wash,rgb(255_255_255/0.05))] px-2.5 py-2 text-[0.8125rem]"
              >
                <span dir="auto" className="bidi-text block whitespace-pre-line">
                  {line.text}
                </span>
                <span className="hud-item-secondary mt-1 block">{words.cited(episode, time)}</span>
              </div>
            ) : null}
          </li>
        );
      })}
    </ul>
  );
}
