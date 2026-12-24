import type { ReactNode } from "react";
import type { EpisodeListItem, ItemDetail, Season, SpannedEpisode } from "@/api/types";
import { episodeAirDateLabel } from "@/lib/episodeCardLabels";
import { episodeRangeEnd } from "@/lib/episodeRange";
import { codeNumber, t } from "@/i18n";

export const EPISODES_PER_PAGE = 50;

/** The carousel pages by visible cards. A folded run occupies one slot. */
export interface UnavailableEpisodeCard {
  key: string;
  episode: EpisodeListItem;
  last?: EpisodeListItem;
  node: ReactNode;
}

export type EpisodeSlide = EpisodeListItem | UnavailableEpisodeCard;

export function slideEpisode(slide: EpisodeSlide) {
  return "node" in slide ? slide.episode : slide;
}

export function slideKey(slide: EpisodeSlide) {
  return "node" in slide ? slide.key : slide.content_id;
}

/**
 * Listing order puts specials first. Selection only opens them on purpose. A
 * linked season the list leaves out, such as one whose every episode is above
 * the viewer's quality limit, opens the season the series would open on.
 */
export function selectSeason(
  seasons: Season[],
  series: Pick<ItemDetail, "play_season_number" | "play_content_id">,
  explicit: number | undefined,
): Season | undefined {
  return (
    seasons.find((s) => s.season_number === explicit) ??
    seasons.find((s) => s.season_number === series.play_season_number) ??
    seasons.find((s) => series.play_content_id && s.play_content_id === series.play_content_id) ??
    seasons.find((s) => s.user_data?.in_progress_count) ??
    seasons.find((s) => s.user_data?.watched_count && !s.user_data.played) ??
    seasons.find((s) => s.season_number > 0 && !s.is_specials) ??
    seasons[0]
  );
}

export function rowForEpisode(rows: EpisodeSlide[], id?: string) {
  return id
    ? rows.find(
        (row): row is EpisodeListItem =>
          !("node" in row) &&
          (row.content_id === id ||
            row.spanned_episodes?.some((part) => part.content_id === id) === true),
      )
    : undefined;
}

export function episodePage(rows: EpisodeSlide[], id?: string) {
  const row = rowForEpisode(rows, id);
  return row ? Math.floor(rows.indexOf(row) / EPISODES_PER_PAGE) : 0;
}

/** A page is a slice of visible rows, even when numbering has gaps or starts at 700. */
export function rangeLabel(rows: EpisodeSlide[], page: number, episodeLabels?: string) {
  const start = page * EPISODES_PER_PAGE;
  const first = slideEpisode(rows[start]!);
  const end = rows[Math.min(start + EPISODES_PER_PAGE, rows.length) - 1]!;
  const last = "node" in end ? (end.last ?? end.episode) : end;
  const from =
    episodeAirDateLabel(episodeLabels, first.air_date) ?? codeNumber(first.episode_number);
  const to =
    episodeAirDateLabel(episodeLabels, last.air_date) ??
    codeNumber(episodeRangeEnd(last) ?? last.episode_number);
  return from === to ? from : t("web.detail.episodes.numberRange", { start: from, end: to });
}

export function findEpisodes(rows: EpisodeListItem[], query: string, episodeLabels?: string) {
  const term = query.trim().toLowerCase();
  const code = /^(?:s(\d+)\s*)?(?:e(?:p(?:isode)?)?\.?|#)?\s*(\d+)$/i.exec(term);
  const searchText = !code || /^\d+$/.test(term);
  const matches: Array<
    Pick<SpannedEpisode, "content_id" | "title" | "episode_number"> & { row: EpisodeListItem }
  > = [];
  const exact: typeof matches = [];
  for (const row of rows) {
    if (code?.[1] && Number(code[1]) !== row.season_number) continue;
    const dateMatches =
      searchText &&
      (row.air_date?.includes(term) ||
        episodeAirDateLabel(episodeLabels, row.air_date)?.toLowerCase().includes(term));
    for (const part of [row, ...(row.spanned_episodes ?? [])]) {
      const byNumber = code && part.episode_number === Number(code[2]);
      if (byNumber || dateMatches || (searchText && part.title?.toLowerCase().includes(term))) {
        (byNumber ? exact : matches).push({
          row,
          content_id: part.content_id,
          episode_number: part.episode_number,
          title: part.title,
        });
      }
    }
  }
  // Enter opens the first match. Prefer episode 12 over a title or date containing 12.
  return exact.concat(matches);
}
