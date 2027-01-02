import { leafUserData, type ItemDetail, type WatchDetail } from "@/api/types";
import type { WatchRouteRequest } from "@/pages/watchRouteHelpers";
import { mayPlayAPart } from "@/player/utils/multipartTimeline";
import { subtitleNeedsBurnIn } from "@/player/utils/subtitleCodecs";

/**
 * Builds a provisional WatchDetail so foreground playback can mount WatchPage
 * and fire POST /api/v2/playback/start in parallel with GET /api/v2/watch/{id}
 * whenever enough identity is already known (a request fileId, or cached
 * single-part ItemDetail versions). Returns null when fileId must be resolved
 * from watch/{id}.
 */
export function buildProvisionalWatchDetail(
  request: WatchRouteRequest,
  cachedDetail: ItemDetail | undefined,
): { detail: WatchDetail; fromCachedDetail: boolean } | null {
  if (
    cachedDetail &&
    cachedDetail.content_id === request.contentId &&
    (cachedDetail.type === "movie" || cachedDetail.type === "episode") &&
    cachedDetail.versions.length > 0
  ) {
    const cachedUserData = leafUserData(cachedDetail.user_data);
    const multipart = mayPlayAPart(
      cachedDetail.playback_variants,
      request.fileId ?? cachedUserData?.last_file_id,
    );
    // Without an explicit fileId on a multipart title, watch/{id} decides
    // whether saved progress resumes a later part or starts part 1.
    if (request.fileId != null || !multipart) {
      return {
        fromCachedDetail: true,
        detail: {
          content_id: cachedDetail.content_id,
          episode_labels: cachedDetail.episode_labels,
          air_date: cachedDetail.air_date,
          type: cachedDetail.type,
          title: cachedDetail.title,
          year: cachedDetail.year,
          overview: cachedDetail.overview,
          versions: cachedDetail.versions,
          playback_variants: cachedDetail.playback_variants,
          subtitles: cachedDetail.subtitles,
          intro: cachedDetail.intro,
          credits: cachedDetail.credits,
          recap: cachedDetail.recap,
          preview: cachedDetail.preview,
          user_data: cachedUserData,
          series_id: cachedDetail.series_id,
          series_title: cachedDetail.series_title,
          season_number: cachedDetail.season_number ?? undefined,
          episode_number: cachedDetail.episode_number ?? undefined,
          effective_subtitle_language: cachedDetail.effective_subtitle_language,
          effective_subtitle_fallback_language: cachedDetail.effective_subtitle_fallback_language,
          effective_subtitle_mode: cachedDetail.effective_subtitle_mode,
          effective_show_forced_subtitles: cachedDetail.effective_show_forced_subtitles,
          effective_subtitle_track_signature: cachedDetail.effective_subtitle_track_signature,
          effective_version_resolution: cachedDetail.effective_version_resolution,
          effective_version_hdr: cachedDetail.effective_version_hdr,
          effective_version_codec_video: cachedDetail.effective_version_codec_video,
          effective_version_edition_key: cachedDetail.effective_version_edition_key,
          backdrop_url: cachedDetail.backdrop_url,
          backdrop_thumbhash: cachedDetail.backdrop_thumbhash,
        },
      };
    }
  }

  if (request.fileId == null) {
    return null;
  }

  // When the viewer explicitly chose a burn-in subtitle without cached
  // versions, wait for watch/{id} to map its combined ordinal so the first
  // playback start carries subtitle_track_index directly.
  if (
    request.prePlaySubtitleMode === "explicit" &&
    request.prePlaySubtitleSelection &&
    subtitleNeedsBurnIn(request.prePlaySubtitleSelection)
  ) {
    return null;
  }

  return {
    fromCachedDetail: false,
    detail: {
      content_id: request.contentId,
      type: "",
      title: "",
      overview: "",
      versions: [],
      subtitles: [],
      intro: null,
      credits: null,
    },
  };
}
