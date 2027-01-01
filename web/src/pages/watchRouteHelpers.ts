import type { Profile, WatchDetail } from "@/api/types";
import type {
  EpisodeRef,
  IntroSkipMode,
  PrePlaySubtitleSelection,
  PlayerSubtitleInfo,
  PlayerReturnTarget,
  PlayerSubtitleTrackSignature,
  PlayerTimeRange,
  ResumeHints,
  SubtitleMode,
  WatchPageProps,
} from "@/player";
import { audioPickIndexOn, isAudioTrackEligible } from "@/player/utils/audioChoicePersistence";
import { resolveVersionAudioLanguage } from "@/player/utils/effectiveAudioLanguage";
import { mayPlayAPart } from "@/player/utils/multipartTimeline";
import { subtitleNeedsBurnIn } from "@/player/utils/subtitleCodecs";
import {
  resolveSubtitleAutoSelect,
  sameLanguageCode,
  UNTAGGED_SUBTITLE_LANGUAGE,
} from "@/player/utils/subtitleSort";
import { selectedStartVersion } from "./ItemDetail/components/versionRankingUtils";

export interface WatchRouteRequest {
  contentId: string;
  fileId?: number;
  libraryId?: number;
  roomId?: string;
  roomToken?: string;
  /** The shuffle this playback belongs to; the post-roll plays its next pick. */
  shuffleId?: string;
  restart: boolean;
  /** Applies only to this handoff. The URL and request key must survive reload. */
  startNextPart?: boolean;
  /**
   * Where playback starts, in seconds, whatever the saved resume point says
   * (a jump to a line). Absent: resume or start over as `restart` says.
   */
  startSeconds?: number;
  /**
   * The line a jump was started for, in seconds. The player leaves the recap
   * or intro that holds it unskipped, once, whatever the profile's auto-skip
   * says. Absent for every other start.
   */
  lineSeconds?: number;
  audioTrackIndex?: number;
  prePlaySubtitleMode?: "auto" | "off" | "explicit";
  prePlaySubtitleSelection?: PrePlaySubtitleSelection | null;
  /** The viewer chose fileId, so Auto must not swap in another version. */
  versionPicked?: boolean;
  returnHref?: string;
  /**
   * The way back from a cited line. It lives on the request in memory only: not in its key, the
   * URL or the history, so the route that rebuilds the request leaves the one that holds it.
   */
  returnTarget?: PlayerReturnTarget;
  requestKey: string;
}

export interface WatchPlaybackStartInput {
  contentId: string;
  fileId?: number;
  libraryId?: number;
  roomId?: string;
  roomToken?: string;
  shuffleId?: string;
  restart?: boolean;
  startNextPart?: boolean;
  startSeconds?: number;
  lineSeconds?: number;
  audioTrackIndex?: number;
  prePlaySubtitleMode?: "auto" | "off" | "explicit";
  prePlaySubtitleSelection?: PrePlaySubtitleSelection | null;
  versionPicked?: boolean;
  returnHref?: string;
  returnTarget?: PlayerReturnTarget;
}

function parseOptionalInt(value: string | null): number | undefined {
  if (!value) return undefined;

  const parsed = Number.parseInt(value, 10);
  return Number.isFinite(parsed) ? parsed : undefined;
}

/**
 * The start of a jump (`t`) or the line it was started for (`line`): seconds,
 * zero or more. Anything else names no time.
 */
export function parseStartSeconds(value: string | null): number | undefined {
  return value !== null && /^\d+(\.\d+)?$/.test(value) ? Number(value) : undefined;
}

function buildWatchRouteRequestKey(
  contentId: string,
  fileId: number | undefined,
  libraryId: number | undefined,
  roomId: string | undefined,
  roomToken: string | undefined,
  shuffleId: string | undefined,
  restart: boolean,
  startSeconds: number | undefined,
  lineSeconds: number | undefined,
  audioTrackIndex: number | undefined,
  prePlaySubtitleMode: "auto" | "off" | "explicit" | undefined,
  prePlaySubtitleSelection: PrePlaySubtitleSelection | null | undefined,
  versionPicked: boolean,
): string {
  return JSON.stringify([
    contentId,
    fileId ?? null,
    libraryId ?? null,
    roomId ?? null,
    roomToken ?? null,
    shuffleId ?? null,
    restart,
    startSeconds ?? null,
    lineSeconds ?? null,
    audioTrackIndex ?? null,
    prePlaySubtitleMode ?? null,
    prePlaySubtitleSelection ?? null,
    versionPicked,
  ]);
}

export function createWatchRouteRequest({
  contentId,
  fileId,
  libraryId,
  roomId,
  roomToken,
  shuffleId,
  restart = false,
  startNextPart,
  startSeconds,
  lineSeconds,
  audioTrackIndex,
  prePlaySubtitleMode,
  prePlaySubtitleSelection,
  versionPicked = false,
  returnHref,
  returnTarget,
}: WatchPlaybackStartInput): WatchRouteRequest {
  return {
    contentId,
    fileId,
    libraryId,
    roomId,
    roomToken,
    shuffleId,
    restart,
    startNextPart,
    startSeconds,
    lineSeconds,
    audioTrackIndex,
    prePlaySubtitleMode,
    prePlaySubtitleSelection,
    versionPicked,
    returnHref,
    returnTarget,
    requestKey: buildWatchRouteRequestKey(
      contentId,
      fileId,
      libraryId,
      roomId,
      roomToken,
      shuffleId,
      restart,
      startSeconds,
      lineSeconds,
      audioTrackIndex,
      prePlaySubtitleMode,
      prePlaySubtitleSelection,
      versionPicked,
    ),
  };
}

export function buildWatchRouteRequest(
  contentId: string,
  searchParams: URLSearchParams,
): WatchRouteRequest {
  return createWatchRouteRequest({
    contentId,
    fileId: parseOptionalInt(searchParams.get("fileId")),
    libraryId: parseOptionalInt(searchParams.get("libraryId")),
    roomId: searchParams.get("room_id") ?? undefined,
    roomToken: searchParams.get("room_token") ?? undefined,
    shuffleId: searchParams.get("shuffle") ?? undefined,
    restart: searchParams.get("restart") === "1",
    startSeconds: parseStartSeconds(searchParams.get("t")),
    lineSeconds: parseStartSeconds(searchParams.get("line")),
  });
}

export function buildWatchItemHref(request: WatchRouteRequest): string {
  return `/item/${request.contentId}${request.libraryId ? `?libraryId=${request.libraryId}` : ""}`;
}

export function buildWatchHref(request: WatchRouteRequest): string {
  const searchParams = new URLSearchParams();
  if (request.fileId != null) searchParams.set("fileId", String(request.fileId));
  if (request.libraryId != null) searchParams.set("libraryId", String(request.libraryId));
  if (request.roomId) searchParams.set("room_id", request.roomId);
  if (request.roomToken) searchParams.set("room_token", request.roomToken);
  if (request.shuffleId) searchParams.set("shuffle", request.shuffleId);
  if (request.restart) searchParams.set("restart", "1");
  if (request.startSeconds != null) searchParams.set("t", String(request.startSeconds));
  if (request.lineSeconds != null) searchParams.set("line", String(request.lineSeconds));
  const query = searchParams.toString();

  return `/watch/${request.contentId}${query ? `?${query}` : ""}`;
}

export function parseWatchHref(href: string): WatchRouteRequest | null {
  try {
    const url = new URL(href, "http://localhost");
    const match = url.pathname.match(/^\/watch\/([^/]+)$/);
    if (!match) {
      return null;
    }

    return buildWatchRouteRequest(decodeURIComponent(match[1] ?? ""), url.searchParams);
  } catch {
    return null;
  }
}

type DerivedWatchPageProps = Omit<
  WatchPageProps,
  | "playbackRequestKey"
  | "seekIntervals"
  | "onExit"
  | "onNavigateEpisode"
  | "displayMode"
  | "onPictureInPictureChange"
  | "autoEnterPictureInPicture"
  | "onPlaybackStateChange"
  | "onPlaybackTransportReady"
>;

/**
 * The pre-cutover cap, used when no canonical value was passed. The settings
 * screen no longer writes this column, so it only carries a choice made before
 * the contract landed.
 */
function currentProfileQualityFallback(profile?: Profile | null): string | null {
  return profile?.quality_preference || null;
}

function buildInitialSubtitleTrackIndexes({
  item,
  audioTrackIndex,
  audioFileId,
  subtitleMode,
  preferredSubtitleLanguage,
  fallbackSubtitleLanguage,
  preferredSubtitleTrackSignature,
  pickedSubtitleTrack,
  showForcedSubtitles,
}: {
  item: WatchDetail;
  audioTrackIndex?: number;
  /** The file `audioTrackIndex` was picked on. */
  audioFileId?: number;
  subtitleMode: SubtitleMode;
  preferredSubtitleLanguage: string | null;
  fallbackSubtitleLanguage: string | null;
  preferredSubtitleTrackSignature: PlayerSubtitleTrackSignature | null;
  /** The track picked on the item page: its file and catalog index. */
  pickedSubtitleTrack?: { fileId?: number; index?: number };
  showForcedSubtitles: boolean;
}): {
  start: Record<number, number>;
  bitmap: Record<number, number>;
} {
  const start: Record<number, number> = {};
  const bitmap: Record<number, number> = {};
  // Downloaded tracks are session inventory, not part of watch detail, so the
  // client cannot know their combined ordinal before the server creates one.
  if (preferredSubtitleTrackSignature?.source === "downloaded") {
    return { start, bitmap };
  }

  // A catalog index names a track of the file the item page described only.
  const pickedOn = (fileId: number) =>
    pickedSubtitleTrack?.index !== undefined &&
    (pickedSubtitleTrack.fileId === undefined
      ? item.versions.length === 1
      : pickedSubtitleTrack.fileId === fileId);

  const audioPick =
    audioFileId !== undefined && audioTrackIndex !== undefined
      ? { fileId: audioFileId, index: audioTrackIndex }
      : null;
  const pickedAudioTrack =
    audioPick &&
    item.versions.find((version) => version.file_id === audioPick.fileId)?.audio_tracks?.[
      audioPick.index
    ];
  const pickedAudioLanguage = pickedAudioTrack?.language ?? null;

  for (const version of item.versions) {
    // Playback v3 assigns dense combined ordinals with sidecars first and
    // embedded tracks second. Catalog stream indexes are not those ordinals.
    const catalogTracks = (version.subtitle_tracks ?? []).map((track, catalogIndex) => ({
      ...track,
      index: track.index ?? catalogIndex,
    }));
    const orderedTracks = [
      ...catalogTracks.filter((track) => track.external),
      ...catalogTracks.filter((track) => !track.external),
    ];
    const tracks: PlayerSubtitleInfo[] = orderedTracks.map((track, index) => ({
      index,
      language: track.language?.trim() || UNTAGGED_SUBTITLE_LANGUAGE,
      codec: track.codec,
      label:
        track.title?.trim() ||
        track.embedded_title?.trim() ||
        track.file_name?.trim() ||
        track.language?.trim() ||
        // Keep matching legacy numbered labels, but let an empty signature
        // distinguish a genuinely untitled track from a named one.
        (preferredSubtitleTrackSignature?.label ? `Subtitle ${index + 1}` : ""),
      source: track.external ? "external" : "embedded",
      forced: track.forced,
      hearing_impaired: track.hearing_impaired,
      url: "",
    }));
    // The picked index names a track of one file. A switch to another version
    // plays the picked language when it has it, and otherwise the server's
    // choice, unless the pick keeps its position there.
    const isPickedFile = audioFileId === undefined || audioFileId === version.file_id;
    const playsPickedLanguage =
      !isPickedFile &&
      version.audio_tracks?.some(
        (track, _index, tracks) =>
          sameLanguageCode(track.language, pickedAudioLanguage) &&
          isAudioTrackEligible(track, tracks),
      );
    const pickedAudioTrackIndex = isPickedFile
      ? audioTrackIndex
      : audioPickIndexOn(version.file_id, audioPick, item.versions);
    const selectedAudioTrackIndex =
      pickedAudioTrackIndex ??
      version.effective_audio_track_index ??
      (version.audio_tracks?.length ? 0 : null);
    const selectedSubtitleTrackIndex = resolveSubtitleAutoSelect({
      mode: subtitleMode,
      tracks,
      preferredLanguage: preferredSubtitleLanguage,
      fallbackLanguage: fallbackSubtitleLanguage,
      preferredTrackSignature: preferredSubtitleTrackSignature,
      currentTrackIndex: pickedOn(version.file_id)
        ? tracks.find(
            (track, ordinal) =>
              track.source === preferredSubtitleTrackSignature?.source &&
              orderedTracks[ordinal]?.index === pickedSubtitleTrack?.index,
          )?.index
        : undefined,
      audioLanguage: playsPickedLanguage
        ? pickedAudioLanguage
        : resolveVersionAudioLanguage(version, selectedAudioTrackIndex),
      showForcedSubtitles,
    });
    if (selectedSubtitleTrackIndex === null) {
      continue;
    }
    const selectedTrack = tracks.find((track) => track.index === selectedSubtitleTrackIndex);
    start[version.file_id] = selectedSubtitleTrackIndex;
    // Tracks the server must burn in (DVD/DVB bitmaps, external bitmap
    // files) can be why a start is refused. Keep their ordinals separately so
    // a refused start can be retried without the subtitle. Successful starts
    // stay a single request, and the server owns remapping the selection when
    // it adapts to another file version.
    if (selectedTrack && subtitleNeedsBurnIn(selectedTrack)) {
      bitmap[version.file_id] = selectedSubtitleTrackIndex;
    }
  }

  return { start, bitmap };
}

export function buildWatchPageProps({
  request,
  item,
  currentProfile,
  seriesEpisodes,
  qualityPreference = currentProfileQualityFallback(currentProfile),
}: {
  request: WatchRouteRequest;
  item: WatchDetail;
  currentProfile?: Profile | null;
  seriesEpisodes?: EpisodeRef[];
  /**
   * The resolution cap from the settings contract, via useQualityPreference.
   * Passed in rather than read here because this is a pure builder: the
   * canonical value is where the quality picker writes, and the profile column
   * it falls back to is no longer updated by that picker.
   */
  qualityPreference?: string | null;
}): DerivedWatchPageProps {
  const basePreferredSubtitleLanguage =
    item.effective_subtitle_language !== undefined
      ? item.effective_subtitle_language
      : currentProfile?.subtitle_language || null;
  const fallbackSubtitleLanguage = item.effective_subtitle_fallback_language || null;
  const baseSubtitleMode = (item.effective_subtitle_mode ??
    currentProfile?.subtitle_mode ??
    "auto") as SubtitleMode;
  const showForcedSubtitles =
    item.effective_show_forced_subtitles ?? currentProfile?.show_forced_subtitles ?? true;

  const subtitles: PlayerSubtitleInfo[] = item.subtitles.map((subtitle, index) => ({
    index,
    language: subtitle.language,
    codec: subtitle.codec,
    label: subtitle.title || subtitle.language,
    source: subtitle.source === "external" ? "external" : "embedded",
    forced: subtitle.forced,
    hearing_impaired: subtitle.hearing_impaired,
    url: "",
  }));
  const preferredSubtitleTrackSignature: PlayerSubtitleTrackSignature | null =
    item.effective_subtitle_track_signature
      ? {
          source:
            item.effective_subtitle_track_signature.source === "downloaded"
              ? "downloaded"
              : item.effective_subtitle_track_signature.source === "external"
                ? "external"
                : item.effective_subtitle_track_signature.source === "embedded"
                  ? "embedded"
                  : undefined,
          language: item.effective_subtitle_track_signature.language,
          codec: item.effective_subtitle_track_signature.codec,
          label: item.effective_subtitle_track_signature.label,
          forced: item.effective_subtitle_track_signature.forced,
          hearing_impaired: item.effective_subtitle_track_signature.hearing_impaired,
        }
      : null;
  const requestSubtitleSelection = request.prePlaySubtitleSelection;
  const preferredSubtitleLanguage =
    request.prePlaySubtitleMode === "off"
      ? ""
      : request.prePlaySubtitleMode === "explicit" &&
          requestSubtitleSelection?.language !== UNTAGGED_SUBTITLE_LANGUAGE
        ? (requestSubtitleSelection?.language ?? null)
        : basePreferredSubtitleLanguage;
  const subtitleMode =
    request.prePlaySubtitleMode === "off"
      ? "off"
      : request.prePlaySubtitleMode === "explicit"
        ? "always"
        : baseSubtitleMode;
  const effectivePreferredSubtitleTrackSignature =
    request.prePlaySubtitleMode === "explicit" && requestSubtitleSelection
      ? ({
          source: requestSubtitleSelection?.source,
          language: requestSubtitleSelection?.language,
          codec: requestSubtitleSelection?.codec,
          label: requestSubtitleSelection?.label,
          forced: requestSubtitleSelection?.forced,
          hearing_impaired: requestSubtitleSelection?.hearing_impaired,
        } satisfies PlayerSubtitleTrackSignature)
      : request.prePlaySubtitleMode === "off"
        ? null
        : preferredSubtitleTrackSignature;
  const initialSubtitleTrackIndexes = buildInitialSubtitleTrackIndexes({
    item,
    audioTrackIndex: request.audioTrackIndex,
    audioFileId: request.fileId,
    subtitleMode,
    preferredSubtitleLanguage,
    fallbackSubtitleLanguage,
    preferredSubtitleTrackSignature: effectivePreferredSubtitleTrackSignature,
    pickedSubtitleTrack:
      request.prePlaySubtitleMode === "explicit"
        ? { fileId: request.fileId, index: requestSubtitleSelection?.track_index }
        : undefined,
    showForcedSubtitles,
  });

  const intro: PlayerTimeRange | null = item.intro ?? null;
  const credits: PlayerTimeRange | null = item.credits ?? null;
  const recap: PlayerTimeRange | null = item.recap ?? null;
  const preview: PlayerTimeRange | null = item.preview ?? null;
  // The profile DTO is the compatibility fallback for servers before settings
  // contract revision 7. WatchPlaybackHost replaces this with the canonical
  // enum whenever the connected server advertises it.
  const introSkipMode: IntroSkipMode = currentProfile?.auto_skip_intro ? "always" : "ask";
  const autoSkipRecap = currentProfile?.auto_skip_recap ?? false;
  // Watched items store position 0, so any nonzero position is a live resume
  // point — including a rewatch in flight (played stays true). A jump to a
  // time starts there, whatever the resume point is.
  const startAtZero = request.restart || request.startNextPart === true;
  // A part of a multipart item has its own clock. The server opens the part the
  // saved position is in when the start leaves the position out.
  const serverPlacesResume = mayPlayAPart(
    item.playback_variants,
    request.fileId ?? item.user_data?.last_file_id,
  );
  const savedPosition = item.user_data?.position_seconds ?? 0;
  const initialPosition =
    request.startSeconds ?? (startAtZero || serverPlacesResume ? 0 : savedPosition);
  // A start that names no file plays the last one. When that is a later part,
  // playing from the beginning opens the first part of the same version.
  const lastVersion = item.versions.find((v) => v.file_id === item.user_data?.last_file_id);
  const firstPart =
    lastVersion && (request.restart || savedPosition <= 0)
      ? selectedStartVersion(lastVersion, item.playback_variants, qualityPreference)
      : undefined;
  const fileId =
    request.fileId ??
    (firstPart?.file_id === lastVersion?.file_id ? undefined : firstPart?.file_id);

  const resumeHints: ResumeHints | undefined =
    item.user_data?.last_file_id != null ||
    item.user_data?.last_resolution != null ||
    item.user_data?.last_hdr != null ||
    item.user_data?.last_codec_video != null ||
    item.user_data?.last_edition_key != null
      ? {
          lastFileId: item.user_data.last_file_id,
          lastResolution: item.user_data.last_resolution,
          lastHDR: item.user_data.last_hdr,
          lastCodecVideo: item.user_data.last_codec_video,
          lastEditionKey: item.user_data.last_edition_key,
        }
      : item.effective_version_resolution !== undefined ||
          item.effective_version_hdr !== undefined ||
          item.effective_version_codec_video !== undefined ||
          item.effective_version_edition_key !== undefined
        ? {
            lastResolution: item.effective_version_resolution,
            lastHDR: item.effective_version_hdr,
            lastCodecVideo: item.effective_version_codec_video,
            lastEditionKey: item.effective_version_edition_key,
          }
        : undefined;

  return {
    contentId: request.contentId,
    // Only movies and episodes take issue reports from the player; extras don't.
    reportKind: item.type === "movie" || item.type === "episode" ? item.type : undefined,
    title: item.title,
    year: item.year,
    backdrop: { url: item.backdrop_url, thumbhash: item.backdrop_thumbhash },
    fileId,
    detailFileId: request.fileId,
    versionPicked: request.versionPicked,
    libraryId: request.libraryId,
    versions: item.versions,
    playbackVariants: item.playback_variants ?? [],
    subtitles,
    initialPosition,
    forceInitialPosition: startAtZero || request.startSeconds != null,
    lineSeconds: request.lineSeconds,
    returnTarget: request.returnTarget,
    qualityPreference,
    explicitAudioTrackIndex: request.audioTrackIndex ?? null,
    initialSubtitleTrackIndexByFileId: initialSubtitleTrackIndexes.start,
    initialBitmapSubtitleTrackIndexByFileId: initialSubtitleTrackIndexes.bitmap,
    preferredSubtitleLanguage,
    fallbackSubtitleLanguage,
    preferredSubtitleTrackSignature: effectivePreferredSubtitleTrackSignature,
    subtitleMode,
    showForcedSubtitles,
    intro,
    introSkipMode,
    credits,
    recap,
    preview,
    autoSkipRecap,
    seriesContext: item.series_id
      ? {
          seriesId: item.series_id,
          seriesTitle: item.series_title,
          currentSeason: item.season_number ?? 0,
          currentEpisode: item.episode_number ?? 0,
          episodes: seriesEpisodes ?? [],
          episodeLabels: item.episode_labels,
          currentAirDate: item.air_date,
        }
      : undefined,
    resumeHints,
    watchTogetherRoomId: request.roomId ?? null,
    watchTogetherRoomToken: request.roomToken ?? null,
  };
}
