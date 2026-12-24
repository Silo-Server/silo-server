import type { ReactNode } from "react";
import { ChevronRight, MessageSquareText, X } from "lucide-react";

import { useMediaQuery } from "@/hooks/useMediaQuery";
import { codeNumber, useT } from "@/i18n";

import { formatTime } from "../utils/formatTime";
import type { CompanionTab } from "./CompanionPanel";
import { recapSpan } from "./recapSpan";
import type { SoFar } from "./useSoFar";
import { useJustSaid, type JustSaidRead } from "./useWatchCompanion";

/** Where the panel is a side drawer (player-hud.css): the card would cover the transport and seek bar. */
const SHORT_LANDSCAPE = "(orientation: landscape) and (max-height: 32rem)";

interface PauseCardProps {
  /** What "Just said" reads: the lines before the paused point. */
  justSaid: JustSaidRead;
  /** "So far" for the paused point; it holds nothing when the server writes no recaps, and the card then holds "Just said" alone. */
  soFar: SoFar;
  /** Opens the panel on a tab; `lastSeason` is true when the row named last season. */
  onOpen: (tab: CompanionTab, lastSeason: boolean) => void;
  onClose: () => void;
}

interface Row {
  id: string;
  tab: CompanionTab;
  lastSeason?: boolean;
  title: ReactNode;
  /** The row's preview line; absent while the row waits for text. */
  preview: string | null;
}

/**
 * "Catch me up": the card that appears after a sustained pause. It is a
 * launcher: each row says what the tab holds and opens the panel on it. A row
 * with nothing to show is left out, and the card with it when no row is left.
 * Every preview comes from the AI provider or the subtitles, and renders as
 * text, never as markup. On a short landscape screen one "Catch me up"
 * button stands in for the card, in the start chip's place and style, and
 * opens the panel where the card's first row would.
 */
export function PauseCard({ justSaid, soFar, onOpen, onClose }: PauseCardProps) {
  const t = useT();
  const lines = useJustSaid(justSaid).data;
  const compact = useMediaQuery(SHORT_LANDSCAPE);
  const sub = (chunks: ReactNode[]) => <span className="hud-item-secondary">{chunks}</span>;
  const rows: Row[] = [];

  const read = soFar.read;
  const section = read?.so_far;
  const events = section?.events ?? [];
  if (events.length > 0) {
    rows.push({
      id: "soFar",
      tab: "soFar",
      title: t("web.player.companion.pauseCard.soFarUpTo", {
        time: formatTime(section?.up_to_seconds ?? soFar.point ?? 0),
        sub,
      }),
      preview: events[events.length - 1]!.text,
    });
  } else if (soFar.writing) {
    rows.push({
      id: "soFar",
      tab: "soFar",
      title: t("web.player.companion.pauseCard.soFarWriting", { sub }),
      preview: null,
    });
  }

  if (read?.previously.state === "ready") {
    const span = recapSpan(read.previously.bullets);
    let title: ReactNode = t("web.player.companion.tabs.previously");
    if (span) {
      title =
        span.first === span.last
          ? t("web.player.companion.pauseCard.previouslyEpisode", {
              episode: codeNumber(span.first),
              sub,
            })
          : t("web.player.companion.pauseCard.previouslyRange", {
              first: codeNumber(span.first),
              last: codeNumber(span.last),
              sub,
            });
    }
    rows.push({
      id: "previously",
      tab: "previously",
      title,
      preview: read.previously.bullets?.[0]?.text ?? null,
    });
  } else if (read?.last_season.state === "ready" && read.last_season.range) {
    // The closed group's text is never shown unasked: its row says only how much it holds.
    const { season, first_episode, last_episode } = read.last_season.range;
    rows.push({
      id: "lastSeason",
      tab: "previously",
      lastSeason: true,
      title: t("web.player.companion.lastSeasonRecap", { season }),
      preview: t("web.player.companion.pauseCard.lastSeasonMeta", {
        count: last_episode - first_episode + 1,
      }),
    });
  }

  if (lines?.state === "ready" && lines.lines.length > 0) {
    rows.push({
      id: "justSaid",
      tab: "justSaid",
      title: t("web.player.companion.pauseCard.justSaidCount", {
        count: lines.lines.length,
        sub,
      }),
      preview: lines.lines[lines.lines.length - 1]!.text,
    });
  }

  const [first] = rows;
  if (!first) return null;

  if (compact) {
    return (
      <button
        type="button"
        className="hud-glass-btn hud-glass-btn--text hud-companion-pill absolute start-4 top-16 z-20 sm:start-8 sm:top-20"
        onClick={() => onOpen(first.tab, first.lastSeason === true)}
      >
        <MessageSquareText aria-hidden="true" />
        {t("web.player.companion.pauseCard.title")}
      </button>
    );
  }

  return (
    <section
      aria-label={t("web.player.companion.pauseCard.title")}
      className="hud-panel absolute start-4 top-16 z-20 w-[min(21.25rem,calc(100%-2rem))] sm:start-8 sm:top-20"
    >
      <div className="hud-panel-header">
        <h2 className="text-[0.8125rem] text-[var(--hud-ash)]">
          {t("web.player.companion.pauseCard.title")}
        </h2>
        <button
          type="button"
          className="hud-icon-btn -me-2"
          aria-label={t("web.ui.close")}
          onClick={onClose}
        >
          <X />
        </button>
      </div>
      {rows.map((row) => (
        <button
          key={row.id}
          type="button"
          className="hud-item"
          aria-busy={row.preview === null}
          onClick={() => onOpen(row.tab, row.lastSeason === true)}
        >
          <span className="flex min-w-0 flex-1 flex-col gap-0.5">
            <span className="font-semibold">{row.title}</span>
            {row.preview === null ? (
              <span
                aria-hidden="true"
                className="h-2.5 w-44 max-w-full animate-pulse rounded-full bg-white/15 motion-reduce:animate-none"
              />
            ) : (
              <span dir="auto" className="hud-item-secondary bidi-text truncate">
                {row.preview}
              </span>
            )}
          </span>
          <ChevronRight
            aria-hidden="true"
            className="hud-item-secondary size-4 shrink-0 rtl:rotate-180"
          />
        </button>
      ))}
    </section>
  );
}
