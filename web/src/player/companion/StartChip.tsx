import { useCallback, type ReactNode } from "react";
import { MessageSquareText } from "lucide-react";

import { codeNumber, useT } from "@/i18n";

import { recapSpan } from "./recapSpan";
import { useRecapStart } from "./useRecapStart";
import { useWatchCompanionRead } from "./useWatchCompanion";

/** The chip shows only while the playhead is in the first three minutes of the video. */
const CHIP_WINDOW_SECONDS = 180;

interface StartChipProps {
  /** The movie or episode playing. */
  contentId: string;
  /** The file playing. */
  fileId: number;
  /** The playback attempt the viewer is playing in. */
  attemptId: string | null | undefined;
  /** Whether the server has accepted the first report of play for this attempt. */
  playStarted: boolean;
  /** The playhead, in seconds from the start of the video. */
  currentTime: number;
  /** True while something else holds the viewer's attention: the panel, a skip pill, an editor or the corner player. */
  covered: boolean;
  /** Opens the panel on "Previously on"; `lastSeason` is true when the chip named last season. */
  onOpen: (target: "previously" | "last_season") => void;
  /** Runs when the server accepted a recap request and the read was read again. */
  onAccepted: (key: string, acceptedAt: number) => void;
  /** Runs when the server refused a recap request, with its `recapStartKey`. */
  onRefused: (key: string) => void;
  /** The player's record of requests sent (`useRequestRecord`). */
  claim: (request: string) => boolean;
}

/**
 * The start chip: "Previously on" at the top of the picture during the first
 * three minutes, once a recap is ready. It also asks the server for this
 * episode's recaps, after the first accepted report of play: the request is
 * the chip's job because the chip is the only thing that needs the recap
 * before the viewer opens the panel.
 *
 * The chip is unmounted while it is hidden, not faded: a hidden chip would
 * keep keyboard focus and a screen reader's place.
 */
export function StartChip({
  contentId,
  fileId,
  attemptId,
  playStarted,
  currentTime,
  covered,
  onOpen,
  onAccepted,
  onRefused,
  claim,
}: StartChipProps) {
  const t = useT();
  const read = useWatchCompanionRead({ contentId, fileId, openLastSeason: false });
  const { refetch } = read;
  const onAnswered = useCallback(() => refetch(), [refetch]);
  useRecapStart({
    contentId,
    fileId,
    attemptId,
    playStarted,
    read: read.data,
    onAnswered,
    onAccepted,
    onRefused,
    claim,
  });

  const data = read.data;
  if (!data) return null;
  if (!playStarted) return null;
  if (covered) return null;
  if (data.chip_hidden) return null;
  if (currentTime >= CHIP_WINDOW_SECONDS) return null;

  const sub = (chunks: ReactNode[]) => <span className="hud-item-secondary">{chunks}</span>;
  let target: "previously" | "last_season";
  let full: ReactNode;
  let compact: ReactNode;
  let aria: string;
  if (data.previously.state === "ready") {
    target = "previously";
    const span = recapSpan(data.previously.bullets);
    if (!span) {
      const plain = t("web.player.companion.tabs.previously");
      full = plain;
      compact = plain;
      aria = plain;
    } else if (span.first === span.last) {
      const values = {
        season: codeNumber(span.season),
        episode: codeNumber(span.first),
        sub,
      };
      full = t("web.player.companion.startChip.previouslyEpisode", values);
      compact = t("web.player.companion.startChip.previouslyEpisodeCompact", values);
      aria = t("web.player.companion.startChip.previouslyEpisodeAria", {
        season: span.season,
        episode: span.first,
      });
    } else {
      const values = {
        season: codeNumber(span.season),
        first: codeNumber(span.first),
        last: codeNumber(span.last),
        sub,
      };
      full = t("web.player.companion.startChip.previouslyRange", values);
      compact = t("web.player.companion.startChip.previouslyRangeCompact", values);
      aria = t("web.player.companion.startChip.previouslyRangeAria", {
        season: span.season,
        first: span.first,
        last: span.last,
      });
    }
  } else if (data.last_season.state === "ready") {
    target = "last_season";
    const season = data.last_season.range?.season;
    if (season === undefined) {
      const plain = t("web.player.companion.lastSeason.title");
      full = plain;
      compact = plain;
      aria = plain;
    } else {
      const label = t("web.player.companion.lastSeasonRecap", { season });
      full = label;
      compact = label;
      aria = t("web.player.companion.startChip.lastSeasonAria", { season });
    }
  } else {
    return null;
  }

  return (
    <button
      type="button"
      className="hud-glass-btn hud-glass-btn--text hud-companion-pill absolute start-4 top-16 z-20 sm:start-8 sm:top-20"
      aria-label={aria}
      onClick={() => onOpen(target)}
    >
      <MessageSquareText aria-hidden="true" />
      <span className="sm:hidden">{compact}</span>
      <span className="hidden sm:inline">{full}</span>
    </button>
  );
}
