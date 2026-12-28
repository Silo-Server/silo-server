import type {
  RequestMediaResult,
  RequestMediaSeason,
  RequestMediaType,
  RequestSearchMediaType,
  RequestUserState,
} from "@/api/types";
import { numberText, t } from "@/i18n";
import { joinList } from "@/lib/appLocale";

export function formatMediaType(mediaType: RequestMediaType): string {
  return mediaType === "series" ? t("web.requests.toAdd.series") : t("web.requests.toAdd.movie");
}

export function formatRequestDisplayState(state: RequestUserState): string {
  switch (state) {
    case "pending":
      return t("web.requests.status.pending");
    case "approved":
      return t("web.requests.status.approved");
    case "processing":
      return t("web.requests.status.processing");
    case "partially_available":
      return t("web.requests.status.partiallyAvailable");
    case "available":
      return t("web.requests.status.available");
    case "declined":
      return t("web.requests.status.declined");
    case "cancelled":
      return t("web.requests.status.cancelled");
    case "failed":
      return t("web.requests.status.failed");
  }
}

/**
 * The detail page of a TMDB title. It serves titles outside the library; one
 * the viewer can open in the library redirects to its item page.
 */
export function requestDetailHref(mediaType: RequestMediaType, tmdbID: number): string {
  return `/title/${mediaType}/${tmdbID}`;
}

/** The media type a title URL names, or undefined for any other segment. */
export function parseRequestMediaType(value: string | undefined): RequestMediaType | undefined {
  return value === "movie" || value === "series" ? value : undefined;
}

/**
 * The app's search page, scoped to what can be requested: movies and series,
 * or just one of them. Its "Request to add" section lists the TMDB matches.
 */
export function requestSearchHref(query: string, mediaType?: string | null): string {
  const params = new URLSearchParams({
    source: "query",
    q: query.trim(),
    type: parseRequestMediaType(mediaType ?? undefined) ?? "video",
  });
  return `/catalog?${params.toString()}`;
}

/**
 * The TMDB search type for a catalog search scope, or null when the scope
 * holds nothing TMDB can supply (audiobooks, ebooks, manga).
 */
export function requestSearchTypeForScope(
  scope: string | undefined,
): RequestSearchMediaType | null {
  switch (scope) {
    case undefined:
    case "video":
      return "all";
    case "movie":
      return "movie";
    case "series":
    case "episode":
      return "series";
    default:
      return null;
  }
}

/** TMDB serves at most 500 pages of any list, whatever total it reports. */
export const TMDB_MAX_PAGE = 500;

/** The number of pages a TMDB list can actually be read to. */
export function tmdbPageCount(totalPages: number | undefined): number {
  return Math.min(Math.max(totalPages ?? 0, 0), TMDB_MAX_PAGE);
}

/** TMDB's page size, the placeholder count before any page has loaded. */
const TMDB_PAGE_SIZE = 20;

/**
 * How many placeholder cards stand in for the page being loaded: as many as
 * the last page held, so the grid barely moves when the titles arrive.
 */
export function pendingPageSize(
  pages: readonly { results: RequestMediaResult[] }[] | undefined,
): number {
  return pages?.at(-1)?.results.length || TMDB_PAGE_SIZE;
}

/**
 * The titles of a list read page by page, in order. A TMDB list can shift
 * between page reads (popularity changes), so a title already shown on an
 * earlier page is dropped.
 */
export function flattenResultPages(
  pages: readonly { results: RequestMediaResult[] }[] | undefined,
): RequestMediaResult[] {
  const seen = new Set<string>();
  const out: RequestMediaResult[] = [];
  for (const page of pages ?? []) {
    for (const item of page.results) {
      const key = `${item.media_type}-${item.tmdb_id}`;
      if (seen.has(key)) continue;
      seen.add(key);
      out.push(item);
    }
  }
  return out;
}

/** The page listing every title of a Discover row, such as Trending Movies. */
export function requestDiscoverSectionHref(sectionKey: string): string {
  return `/requests/discover/${encodeURIComponent(sectionKey)}`;
}

/** Request suggestions the ⌘K dialog lists below the library results. */
export const REQUEST_DIALOG_SUGGESTION_LIMIT = 4;

/** Search results worth suggesting as requests: titles not already in the library. */
export function requestSuggestions(
  results: RequestMediaResult[] | undefined,
  limit: number,
): RequestMediaResult[] {
  return (results ?? []).filter((item) => item.availability !== "available").slice(0, limit);
}

export function formatRequestReason(reason?: string): string {
  switch (reason) {
    case "already_requested":
      return t("web.requests.status.reason.alreadyRequested");
    case "already_available":
      return t("web.requests.status.reason.alreadyAvailable");
    case "requests_disabled":
      return t("web.requests.status.reason.requestsDisabled");
    case "blocked":
      return t("web.requests.status.reason.blocked");
    case "quota_exceeded":
      return t("web.requests.status.reason.quotaExceeded");
    default:
      return t("web.requests.status.reason.unavailable");
  }
}

/** Names requested seasons compactly: "Season 2", "Seasons 1–3, 5". */
export function formatSeasonList(seasons: number[]): string {
  const sorted = [...new Set(seasons)].sort((a, b) => a - b);
  const runs: string[] = [];
  for (let i = 0; i < sorted.length; ) {
    let j = i;
    while (j + 1 < sorted.length && sorted[j + 1] === sorted[j]! + 1) j++;
    runs.push(
      j > i ? `${numberText(sorted[i]!)}–${numberText(sorted[j]!)}` : numberText(sorted[i]!),
    );
    i = j + 1;
  }
  return t("web.requests.status.seasonList", { count: sorted.length, list: joinList(runs) });
}

/**
 * A season has started airing, by TMDB's dates, compared with today's UTC
 * date as the server compares them.
 */
export function seasonHasAired(season: RequestMediaSeason, now = new Date()): boolean {
  return (
    season.episode_count > 0 &&
    Boolean(season.air_date) &&
    season.air_date! <= now.toISOString().slice(0, 10)
  );
}

/** "2022 · 9 episodes", or "Not announced" before TMDB dates or fills the season. */
export function formatRequestSeasonMeta(season: RequestMediaSeason): string {
  const parts: string[] = [];
  if (season.air_date) parts.push(numberText(season.air_date.slice(0, 4)));
  if (season.episode_count > 0) {
    parts.push(
      t("web.requests.status.seasonEpisodes", {
        count: season.episode_count,
        count_text: season.episode_count,
      }),
    );
  }
  return parts.join(" · ") || t("web.requests.seasons.notAnnounced");
}

export function tmdbImageURL(path?: string, size = "w342"): string | null {
  if (!path) return null;
  return `https://image.tmdb.org/t/p/${size}${path}`;
}
