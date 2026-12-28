import type { EpisodeListItem } from "@/api/types";
import {
  episodeAirDateLabel,
  episodeOwnTitle,
  formatEpisodeLabel,
  labelsEpisodesByAirDate,
} from "@/lib/episodeCardLabels";
import { formatDate } from "@/lib/datetime";
import { episodeRangeEnd, formatEpisodeRangeCode } from "@/lib/episodeRange";
import { formatRuntimeMinutes } from "@/lib/mediaFormat";
import { t } from "@/i18n";

type EpisodeIdentity = Pick<
  EpisodeListItem,
  "season_number" | "episode_number" | "title" | "air_date"
> &
  Partial<Pick<EpisodeListItem, "episode_number_end" | "spanned_episodes">>;

/**
 * First caption line, "S01E02 · Pilot", in two parts: the code with its
 * separator, and the title. The code alone when the episode has no title of
 * its own (none, or the server's "Episode N" default).
 */
export function episodeCardTitleParts(
  episode: EpisodeIdentity,
  episodeLabels?: string,
): {
  prefix: string;
  title?: string;
} {
  // A multi-episode row shows its first episode's title and its range code.
  const title = episodeOwnTitle(episode.episode_number, episode.title);
  if (labelsEpisodesByAirDate(episodeLabels)) {
    // The air date is on the line below, so the title leads on its own. An
    // untitled episode shows the date here instead (or its code when undated).
    return title
      ? { prefix: "", title }
      : { prefix: formatEpisodeLabel({ ...episode, episode_labels: episodeLabels }) };
  }
  const code = formatEpisodeRangeCode(episode.season_number, episode);
  return title ? { prefix: `${code} · `, title } : { prefix: code };
}

/**
 * What a screen reader says for the first line, as the Apple apps do:
 * "Season 1, Episode 2, Pilot" (or "Specials, Episode 2, …") rather than the
 * letters of "S01E02".
 */
export function episodeCardSpokenTitle(episode: EpisodeIdentity, episodeLabels?: string): string {
  const episodeNumber = episode.episode_number;
  const title = episodeOwnTitle(episode.episode_number, episode.title);
  if (labelsEpisodesByAirDate(episodeLabels)) {
    return title || formatEpisodeLabel({ ...episode, episode_labels: episodeLabels });
  }
  const end = episodeRangeEnd(episode);
  if (end != null) {
    const range = { season: episode.season_number, start: episodeNumber, end };
    return title
      ? t("web.detail.episodes.spokenRangeTitled", { ...range, title })
      : t("web.detail.episodes.spokenRange", range);
  }
  if (episode.season_number === 0) {
    return title
      ? t("web.detail.episodes.spokenSpecialTitled", { episode: episodeNumber, title })
      : t("web.detail.episodes.spokenSpecial", { episode: episodeNumber });
  }
  const season = episode.season_number;
  return title
    ? t("web.detail.episodes.spokenTitled", { season, episode: episodeNumber, title })
    : t("web.detail.episodes.spoken", { season, episode: episodeNumber });
}

/**
 * Second caption line: "Feb 18, 2026  ·  52m", or null when neither part is
 * known. Two spaces on each side of the dot, as on the Apple and Android cards;
 * they don't break, so the date and runtime stay on one line. Leaves the date
 * out when the first line already shows it in place of a title.
 */
export function episodeCardMetadata(
  episode: Pick<EpisodeListItem, "episode_number" | "title" | "air_date" | "runtime">,
  episodeLabels?: string,
): string | null {
  const dateIsTitle =
    !episodeOwnTitle(episode.episode_number, episode.title) &&
    episodeAirDateLabel(episodeLabels, episode.air_date) != null;
  const airDate =
    episode.air_date && !dateIsTitle
      ? formatDate(episode.air_date, "medium") || episode.air_date
      : "";
  const parts = [airDate, formatRuntimeMinutes(episode.runtime)].filter(Boolean);
  return parts.length > 0 ? parts.join("\u00a0\u00a0·\u00a0\u00a0") : null;
}
