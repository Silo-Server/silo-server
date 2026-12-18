import type {
  BrowseItem,
  CustomOverlayCardEntry,
  EpisodeListItem,
  OverlaySummary,
  SectionItem,
} from "@/api/types";
import type { WatchlistTitle } from "@/api/v2/watchlistTitles";
import type { WatchlistTitleStatus } from "@/lib/watchlistTitles";
import type { OverlayData } from "./types";

// BrowseItem and SectionItem share the fields the overlay system consumes;
// the structural type below is the intersection actually used. The shared
// extractor centralizes the mapping so adding a new overlay-relevant field
// only touches one place.
interface OverlaySourceItem {
  type?: string;
  overlay_summary?: OverlaySummary | null;
  custom_overlays?: CustomOverlayCardEntry[];
  rating_imdb?: number | null;
  rating_tmdb?: number | null;
  rating_rt_critic?: number | null;
  rating_rt_audience?: number | null;
  content_rating?: string;
  advisory_age?: number | null;
  year?: number | null;
  runtime?: number;
  release_date?: string | null;
  original_language?: string;
  genres?: string[];
  studios?: string[];
  networks?: string[];
  show_status?: string;
  availability?: { have: number; total: number } | null;
}

function firstNonEmpty(values: string[] | undefined): string | undefined {
  if (!values) return undefined;
  for (const v of values) {
    const trimmed = v?.trim();
    if (trimmed) return trimmed;
  }
  return undefined;
}

function extract(item: OverlaySourceItem): OverlayData {
  const summary = item.overlay_summary ?? undefined;
  return {
    resolution: summary?.resolution,
    hdr: summary?.hdr,
    audio: summary?.audio,
    audio_channels: summary?.audio_channels,
    video_codec: summary?.video_codec,
    container: summary?.container,
    aspect_ratio: summary?.aspect_ratio,
    release_type: summary?.release_type,
    edition: summary?.edition,
    multi_audio: summary?.multi_audio,
    multi_sub: summary?.multi_sub,
    rating_imdb: item.rating_imdb,
    rating_tmdb: item.rating_tmdb,
    rating_rt_critic: item.rating_rt_critic,
    rating_rt_audience: item.rating_rt_audience,
    content_rating: item.content_rating || undefined,
    advisory_age: item.advisory_age ?? null,
    year: item.year || null,
    runtime: item.runtime ?? null,
    release_date: item.release_date || undefined,
    media_type: item.type || undefined,
    original_language: item.original_language,
    genre: firstNonEmpty(item.genres),
    studio: firstNonEmpty(item.studios),
    network: firstNonEmpty(item.networks),
    show_status: item.show_status || undefined,
    availability_have: item.availability?.have ?? null,
    availability_total: item.availability?.total ?? null,
    custom_overlays: item.custom_overlays,
    // imdb_top_250 / rt_certified_fresh are not yet on either API shape —
    // they stay null until backend data sources land.
    imdb_top_250: null,
    rt_certified_fresh: null,
  };
}

export function overlayDataFromBrowseItem(item: BrowseItem): OverlayData {
  return extract(item);
}

export function overlayDataFromSectionItem(item: SectionItem): OverlayData {
  return extract(item);
}

export function overlayDataFromEpisodeListItem(item: EpisodeListItem): OverlayData {
  return extract(item);
}

export function overlayDataFromSeason(season: {
  availability?: { have: number; total: number } | null;
}): OverlayData {
  return {
    availability_have: season.availability?.have ?? null,
    availability_total: season.availability?.total ?? null,
  };
}

/**
 * A watchlist title the library doesn't have. TMDB supplies the rating, age
 * rating and year; file-based badges (resolution, HDR, audio) have no value
 * and don't render. The request_status badge takes the status the card
 * derived (watchlistTitleStatus), which keeps the request labels out of the
 * overlay library.
 */
export function overlayDataFromWatchlistTitle(
  title: Pick<WatchlistTitle, "vote_average" | "content_rating" | "year">,
  status: Pick<WatchlistTitleStatus, "badge" | "badgeIcon" | "attention" | "downloadPercent">,
): OverlayData {
  return {
    rating_tmdb: title.vote_average ?? null,
    content_rating: title.content_rating || undefined,
    year: title.year || null,
    request_status: status.badge,
    request_status_icon: status.badgeIcon,
    request_status_attention: status.attention,
    request_download_percent: status.downloadPercent ?? null,
  };
}
