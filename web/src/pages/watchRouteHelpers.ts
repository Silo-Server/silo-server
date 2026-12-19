import type { Profile, VersionAudioTrack, WatchDetail } from "@/api/types";
import type {
  EpisodeRef,
  IntroSkipMode,
  PrePlaySubtitleSelection,
  PlayerSubtitleInfo,
  PlayerSubtitleTrackSignature,
  PlayerTimeRange,
  ResumeHints,
  SubtitleMode,
  WatchPageProps,
} from "@/player";
import { languageIdentity } from "@/lib/languageTags";
import { resolveVersionAudioLanguage } from "@/player/utils/effectiveAudioLanguage";
import {
  isMultipartPart,
  isMultipartVariant,
  multipartResume,
} from "@/player/utils/multipartTimeline";
import { subtitleNeedsBurnIn } from "@/player/utils/subtitleCodecs";
import { resolveSubtitleAutoSelect, UNTAGGED_SUBTITLE_LANGUAGE } from "@/player/utils/subtitleSort";

/**
 * The file a saved position resumes from when playback names none: the last
 * file played, while the item still lists it, else the first file of an item
 * whose every version is in parts. Undefined when neither applies.
 */
function multipartResumeFallbackFileId(item: WatchDetail): number | undefined {
  const variants = item.playback_variants ?? [];
  const lastFileId = item.user_data?.last_file_id ?? undefined;
  const listed = (fileId: number) =>
    variants.some((variant) =>
      variant.parts.some((part) => part.versions.some((version) => version.file_id === fileId)),
    );
  if (lastFileId != null && listed(lastFileId)) return lastFileId;
  if (variants.length > 0 && variants.every(isMultipartVariant)) {
    return variants[0]?.default_file_id ?? variants[0]?.parts[0]?.versions[0]?.file_id;
  }
  return undefined;
}

/**
 * The index on toFileId of the audio track picked at index on fromFileId: the
 * same position when it holds the same track, else the track with the same
 * language and role, preferring the title over the codec and channel count.
 * Undefined when nothing matches, so the server's audio preference
 * decides rather than an ordinal that means another track there.
 */
function rebindAudioTrackIndex(
  item: WatchDetail,
  index: number | undefined,
  fromFileId: number,
  toFileId: number,
): number | undefined {
  if (index == null) return undefined;
  const tracksOf = (fileId: number) =>
    item.versions.find((version) => version.file_id === fileId)?.audio_tracks;
  const picked = tracksOf(fromFileId)?.[index];
  const candidates = tracksOf(toFileId);
  if (!picked || !candidates) return undefined;
  const role = (track: VersionAudioTrack) => {
    const title = [track.title, track.embedded_title].join(" ");
    if (/comment/i.test(title)) return "commentary";
    return /descripti/i.test(title) ? "description" : "main";
  };
  const pickedRole = role(picked);
  const language = languageIdentity(picked.language ?? "");
  const matches = (track: VersionAudioTrack) =>
    role(track) === pickedRole && languageIdentity(track.language ?? "") === language;
  const sameFormat = (track: VersionAudioTrack) =>
    track.codec === picked.codec && track.channels === picked.channels;
  const title = picked.title || picked.embedded_title;
  const sameTitle = (track: VersionAudioTrack) => title === (track.title || track.embedded_title);
  const samePosition = candidates[index];
  if (samePosition && matches(samePosition) && sameFormat(samePosition) && sameTitle(samePosition))
    return index;
  const exact = candidates.findIndex(
    (track) => matches(track) && sameFormat(track) && sameTitle(track),
  );
  if (exact >= 0) return exact;
  if (title) {
    const named = candidates.findIndex((track) => matches(track) && sameTitle(track));
    if (named >= 0) return named;
  }
  const format = candidates.findIndex((track) => matches(track) && sameFormat(track));
  if (format >= 0) return format;
  const fallback = candidates.findIndex(matches);
  return fallback >= 0 ? fallback : undefined;
}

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
  audioTrackIndex?: number;
  prePlaySubtitleMode?: "auto" | "off" | "explicit";
  prePlaySubtitleSelection?: PrePlaySubtitleSelection | null;
  /** The viewer chose fileId, so Auto must not swap in another version. */
  versionPicked?: boolean;
  returnHref?: string;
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
  audioTrackIndex?: number;
  prePlaySubtitleMode?: "auto" | "off" | "explicit";
  prePlaySubtitleSelection?: PrePlaySubtitleSelection | null;
  versionPicked?: boolean;
  returnHref?: string;
}

function parseOptionalInt(value: string | null): number | undefined {
  if (!value) return undefined;

  const parsed = Number.parseInt(value, 10);
  return Number.isFinite(parsed) ? parsed : undefined;
}

function buildWatchRouteRequestKey(
  contentId: string,
  fileId: number | undefined,
  libraryId: number | undefined,
  roomId: string | undefined,
  roomToken: string | undefined,
  shuffleId: string | undefined,
  restart: boolean,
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
  audioTrackIndex,
  prePlaySubtitleMode,
  prePlaySubtitleSelection,
  versionPicked = false,
  returnHref,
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
    audioTrackIndex,
    prePlaySubtitleMode,
    prePlaySubtitleSelection,
    versionPicked,
    returnHref,
    requestKey: buildWatchRouteRequestKey(
      contentId,
      fileId,
      libraryId,
      roomId,
      roomToken,
      shuffleId,
      restart,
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
  audioTrackIndexOverride,
  subtitleMode,
  preferredSubtitleLanguage,
  preferredSubtitleTrackSignature,
  pickedSubtitleTrack,
  showForcedSubtitles,
}: {
  item: WatchDetail;
  audioTrackIndex?: number;
  /** One file's own audio track, when it differs from audioTrackIndex. */
  audioTrackIndexOverride?: { fileId: number; index: number | undefined };
  subtitleMode: SubtitleMode;
  preferredSubtitleLanguage: string | null;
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
    const versionAudioTrackIndex =
      audioTrackIndexOverride?.fileId === version.file_id
        ? audioTrackIndexOverride.index
        : audioTrackIndex;
    const selectedAudioTrackIndex =
      versionAudioTrackIndex ??
      version.effective_audio_track_index ??
      (version.audio_tracks?.length ? 0 : null);
    const selectedSubtitleTrackIndex = resolveSubtitleAutoSelect({
      mode: subtitleMode,
      tracks,
      preferredLanguage: preferredSubtitleLanguage,
      preferredTrackSignature: preferredSubtitleTrackSignature,
      currentTrackIndex: pickedOn(version.file_id)
        ? tracks.find(
            (track, ordinal) =>
              track.source === preferredSubtitleTrackSignature?.source &&
              orderedTracks[ordinal]?.index === pickedSubtitleTrack?.index,
          )?.index
        : undefined,
      audioLanguage: resolveVersionAudioLanguage(version, selectedAudioTrackIndex),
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
  // Watched items store position 0, so any nonzero position is a live resume
  // point — including a rewatch in flight (played stays true).
  const startAtZero = request.restart || request.startNextPart === true;
  const savedPosition = startAtZero ? 0 : (item.user_data?.position_seconds ?? 0);
  // A multipart item saves one position across its parts; resume opens the
  // part it falls in, at the position inside that part.
  const resumeFromFileId = request.fileId ?? multipartResumeFallbackFileId(item);
  const partResume = multipartResume(item.playback_variants, resumeFromFileId, savedPosition, {
    explicitFile: request.fileId != null,
    versionPicked: request.versionPicked,
    savedDuration: item.user_data?.duration_seconds,
  });
  // A part whose timeline can't be mapped leaves the position to the server,
  // which maps it or starts the part over, rather than sending a whole-item
  // position as a position inside one part.
  // The same holds when the file to resume is unknown and the item has a
  // multipart version: the file playback picks may be one of its parts.
  const unmappedPart =
    !partResume &&
    (isMultipartPart(item.playback_variants, resumeFromFileId) ||
      (resumeFromFileId == null && (item.playback_variants ?? []).some(isMultipartVariant)));
  const initialPosition = partResume?.position ?? (unmappedPart ? 0 : savedPosition);
  // An audio track picked before Play belongs to the file playback asked for.
  // When resume opens another part, the same track there plays instead.
  const explicitAudioTrackIndex =
    partResume && resumeFromFileId != null && partResume.fileId !== resumeFromFileId
      ? rebindAudioTrackIndex(item, request.audioTrackIndex, resumeFromFileId, partResume.fileId)
      : request.audioTrackIndex;

  const initialSubtitleTrackIndexes = buildInitialSubtitleTrackIndexes({
    item,
    audioTrackIndex: request.audioTrackIndex,
    audioTrackIndexOverride: partResume
      ? { fileId: partResume.fileId, index: explicitAudioTrackIndex }
      : undefined,
    subtitleMode,
    preferredSubtitleLanguage,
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
    fileId: partResume?.fileId ?? request.fileId,
    versionPicked: request.versionPicked,
    libraryId: request.libraryId,
    versions: item.versions,
    playbackVariants: item.playback_variants ?? [],
    subtitles,
    initialPosition,
    // A mapped part position is sent even when it is zero: left out, the
    // server would resume from the saved position and could pick an earlier
    // part than the one starting.
    forceInitialPosition: startAtZero || partResume != null,
    qualityPreference,
    explicitAudioTrackIndex: explicitAudioTrackIndex ?? null,
    initialSubtitleTrackIndexByFileId: initialSubtitleTrackIndexes.start,
    initialBitmapSubtitleTrackIndexByFileId: initialSubtitleTrackIndexes.bitmap,
    preferredSubtitleLanguage,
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
