/**
 * Types for the player module. From app code it takes only the request that starts another file.
 */

import type { ReactNode } from "react";

import type { WatchPlaybackStartInput } from "@/pages/watchRouteHelpers";
import type { PlaybackNetworkTier } from "./bandwidth-probe";
import type { BufferingMode } from "./buffering-quality";

/** Subtitle display mode. */
export type SubtitleMode = "off" | "auto" | "always";

/** How the video frame is sized within the player viewport. */
export type VideoFitMode = "contain" | "cover";

/** What the player does when it enters a detected intro. */
export type IntroSkipMode = "never" | "ask" | "always";

/** A file version available for playback. */
export interface PlayerFileVersion {
  file_id: number;
  file_name?: string;
  resolution: string;
  codec_video: string;
  codec_audio: string;
  hdr: boolean;
  container: string;
  file_size: number;
  duration: number;
  bitrate: number;
  edition_raw?: string;
  edition_key?: string;
  presentation_kind?: string;
  presentation_group_key?: string;
  presentation_part_index?: number;
  presentation_part_total?: number;
  multi_episode_start?: number;
  multi_episode_end?: number;
  effective_audio_track_index?: number;
  effective_audio_language?: string;
  audio_channels?: number;
  video_tracks?: PlayerVideoTrack[];
  audio_tracks?: PlayerAudioTrack[];
  chapters?: PlayerChapter[];
  intro?: PlayerMarkerRange | null;
  credits?: PlayerMarkerRange | null;
  recap?: PlayerMarkerRange | null;
  preview?: PlayerMarkerRange | null;
  marker_segments?: PlayerMarkerSegment[];
  /** Seek-bar previews are published for this file. */
  trickplay_available?: boolean;
}

export interface PlayerPlaybackVariantPart {
  part_index: number;
  default_file_id?: number;
  total_duration?: number;
  versions: PlayerFileVersion[];
}

export interface PlayerPlaybackVariant {
  variant_id: string;
  edition_raw?: string;
  edition_key?: string;
  presentation_kind?: string;
  presentation_group_key?: string;
  part_count: number;
  total_duration?: number;
  default_file_id?: number;
  parts: PlayerPlaybackVariantPart[];
}

export interface PlayerChapter {
  index: number;
  title: string;
  start_seconds: number;
  end_seconds: number;
  source: string;
  thumbnail_url?: string;
  thumbnail_thumbhash?: string;
}

export interface PlayerVideoTrack {
  title?: string;
  codec?: string;
  dolby_vision?: string;
  profile?: string;
  level?: number;
  width?: number;
  height?: number;
  aspect_ratio?: string;
  interlaced?: boolean;
  frame_rate?: string;
  bitrate?: number;
  video_range?: string;
  color_range?: string;
  color_primaries?: string;
  color_space?: string;
  color_transfer?: string;
  bit_depth?: number;
  pixel_format?: string;
  reference_frames?: number;
}

export interface PlayerAudioTrack {
  title?: string;
  embedded_title?: string;
  language?: string;
  codec?: string;
  profile?: string;
  layout?: string;
  channels?: number;
  bitrate?: number;
  sample_rate?: number;
  bit_depth?: number;
  default?: boolean;
}

/** Subtitle track information. */
export interface PlayerSubtitleInfo {
  /**
   * The server's combined ordinal for this track, copied verbatim from the
   * plan's subtitle inventory. It is the identity echoed back on a track
   * change; it is never derived by counting or summing track arrays.
   */
  index: number;
  /** Media file whose subtitle inventory assigned this track index. */
  media_file_id?: number;
  /**
   * The server publishes this track but cannot deliver it as a sidecar, so
   * selecting it asks the server to composite it into the video instead of
   * rendering it in the browser.
   */
  burn_in_only?: boolean;
  /** Server-assigned track identity, echoed back on a track change. */
  track_id?: string;
  language: string;
  codec?: string;
  label: string;
  source?: "external" | "embedded" | "downloaded";
  forced?: boolean;
  hearing_impaired?: boolean;
  /** Names the track to the subtitle sync operations; absent when it can't be synced. */
  sync_key?: string;
  /** Stored row identity, also present when the track has no URL or timing support. */
  stored_subtitle_id?: number;
  url: string;
  /**
   * Optional endpoint returning base64-encoded container font attachments for
   * ASS/SSA rendering. Present for embedded ASS tracks when the backend can
   * extract attachments from the source media file.
   */
  font_bundle_url?: string;
  /**
   * When true, this is an in-progress AI translation whose cues arrive over the
   * realtime websocket rather than from `url`. `useSubtitleTracks` feeds it from
   * the `liveCues` source instead of fetching.
   */
  live?: boolean;
}

export interface PlayerSubtitleTrackSignature {
  source?: "external" | "embedded" | "downloaded";
  language?: string;
  codec?: string;
  label?: string;
  forced?: boolean;
  hearing_impaired?: boolean;
}

export interface PrePlaySubtitleSelection {
  source: "embedded" | "external" | "downloaded";
  language?: string;
  codec?: string;
  label?: string;
  forced?: boolean;
  hearing_impaired?: boolean;
  external_subtitle_path?: string;
  downloaded_subtitle_id?: number;
  /** Backend track index, carried so the selection can persist as a preference. */
  track_index?: number;
}

/** A time range (intro start/end or credits start/end). */
export interface PlayerTimeRange {
  start: number;
  end: number;
}

/**
 * Where a marker came from, as the server recorded it beside the range.
 *
 * Provenance is per file and kind, not per occurrence: one row holds one
 * origin for intro, so every occurrence of a kind shares it.
 *
 * [confidence] is absent rather than 0 for an unrated marker — the server
 * stores "nobody rated this" as 0, and rendering that as a real "0%" would
 * invent a measurement. It also has no single scale: local detection, a
 * chapter, and each provider each rate on their own, so it is only meaningful
 * shown next to the source it came from.
 */
export interface PlayerMarkerProvenance {
  source?: string | null;
  provider?: string | null;
  confidence?: number | null;
  algorithm?: string | null;
}

/** A marker range with the provenance recorded beside it. */
export interface PlayerMarkerRange extends PlayerTimeRange, PlayerMarkerProvenance {}

/**
 * The four editable marker/segment kinds. Note "credits" is what the
 * Jellyfin-compatible API exposes as "Outro" — there is no separate outro kind.
 */
export type MarkerKind = "intro" | "recap" | "credits" | "preview";

/** Every occurrence in the v2 marker inventory. An empty array means no markers. */
export interface PlayerMarkerSegment {
  thumbnail_url?: string;
  thumbnail_thumbhash?: string;
  thumbnail_capture_seconds?: number;
  kind: MarkerKind;
  start_seconds: number;
  end_seconds: number;
}

/** A full set of editable marker ranges for one file (null = no marker). */
export interface MarkerDraft {
  intro: PlayerTimeRange | null;
  recap: PlayerTimeRange | null;
  credits: PlayerTimeRange | null;
  preview: PlayerTimeRange | null;
}

/** A marker range positioned on the seek bar, tagged with its kind for color. */
export interface MarkerRegionView extends PlayerMarkerProvenance {
  thumbnail_url?: string;
  thumbnail_thumbhash?: string;
  thumbnail_capture_seconds?: number;
  kind: MarkerKind;
  start: number;
  end: number;
}

/** Hints from the last playback session for version selection on resume. */
export interface ResumeHints {
  lastFileId?: number;
  lastResolution?: string;
  lastHDR?: boolean;
  lastCodecVideo?: string;
  lastEditionKey?: string;
}

/** Local playback snapshot captured when the user exits the player. */
export interface PlaybackExitState {
  positionSeconds: number;
  durationSeconds?: number;
  lastFileId?: number | null;
  lastResolution?: string;
  lastHDR?: boolean;
  lastCodecVideo?: string;
  lastEditionKey?: string;
  /** The file that ended was one the viewer chose; its next part keeps the choice. */
  versionPinned?: boolean;
  /**
   * The server said the media ends where this play did, so an end well before
   * the stored duration is not a stream that broke off.
   */
  mediaEndConfirmed?: boolean;
  destinationHref?: string;
}

export type PlayerDisplayMode = "foreground" | "detached" | "postroll";

export interface PlayerPictureInPictureChange {
  active: boolean;
  playbackContinues: boolean;
}

export interface PlayerPlaybackStateChange {
  currentTime: number;
  duration: number;
  playing: boolean;
  /** The end is no longer current after a replay or a seek back, even while paused. */
  ended?: boolean;
  /** The file playing now, once the player has chosen one. */
  fileId?: number;
}

export interface PlayerPlaybackTransport {
  playPause: () => void | Promise<void>;
  seekBy: (secondsDelta: number) => void;
  skipBack: () => void;
  skipForward: () => void;
  seekTo: (seconds: number) => void;
  togglePictureInPicture: () => void | Promise<void>;
}

/**
 * What started a playback. `viewer`: the viewer asked for it here, with a Play
 * button, a card, an episode pick or the next-episode prompt's Play Now.
 * `automatic`: the app started it on its own, for a Watch Party selection, an
 * autoplay countdown or the next part of a multi-part file. Only a viewer's
 * start times `first_frame_ms`; an automatic one still reports `first_frame`.
 */
export type PlaybackStartTrigger = "viewer" | "automatic";

/** A title's backdrop, as the watch detail sends it. */
export interface PlayerBackdrop {
  url?: string;
  thumbhash?: string;
}

/** Where a file sits in its title, as the way back to it names it. */
export type PlayerPlace = { part: number } | { season: number; episode: number };

/**
 * The title, file and moment a question was asked at, while the player plays an earlier line its
 * answer cited.
 */
export type PlayerReturnTarget = PlayerPlace & {
  contentId: string;
  fileId: number;
  /** Seconds from the start of the file. */
  seconds: number;
};

/** Why a channel's play did not start, or stopped. */
export interface PlayerStartFailure {
  /**
   * The same play may work in a moment: the server could not be reached or
   * failed, or it said its refusal is worth repeating (`retryable`).
   */
  transient: boolean;
  /** The server's reason for refusing the plan, when it refused one. */
  reason?: string;
  /** Why, in words for the viewer, as a library title's error card says it. */
  message?: string;
  /** How long the server asked to wait first (`Retry-After`), when it said. */
  retryAfterSeconds?: number;
}

/** What the player tells a channel's overlay each time it draws it. */
export interface PlayerLiveOverlayState {
  controlsVisible: boolean;
  playing: boolean;
  /**
   * The browser refused to start the picture without a press (its autoplay
   * rule, as on a channel address opened directly): the play waits, paused,
   * for the viewer.
   */
  playBlocked: boolean;
  /** Seconds into the file the picture is at. */
  position: number;
  /** The video's width over its height; 0 until its metadata loads. */
  pictureAspect: number;
  /** How the picture is fitted to the player. */
  videoFit: VideoFitMode;
  /** Toggles the same play from the picture or its dock. */
  onPlayPause: () => void;
}

/**
 * Channel mode: the player shows a tuned TV channel, not a library title.
 *
 * The channel moves on while the viewer pauses or rewinds, so the player lets
 * them fall behind it and never seek past it, whatever asks for the seek. It
 * plays what the schedule says from where the schedule is, so everything that
 * belongs to a library title is off: skip prompts and marker editing, episode
 * navigation, resume, the version and speed pickers, picture-in-picture and
 * minimize.
 */
export interface PlayerLiveMode {
  /** Keep controls available for focus return from the guide or channel list. */
  browsing?: boolean;
  /** Seconds into the file where the channel is at the moment of the call. */
  livePosition: () => number;
  /** Drawn over the picture, above the controls' scrims. */
  renderOverlay?: (state: PlayerLiveOverlayState) => ReactNode;
  /**
   * Which channel this is and what it shows, drawn at the head of the bottom
   * controls in place of their own title. It shows and hides with them.
   */
  renderHeader?: () => ReactNode;
  /** The channel's live status and the way back to its current position. */
  renderLiveAction?: () => ReactNode;
  /**
   * The IANA zone the channel's times are shown in. The controls' own clock
   * time ("Ends 9:16 PM") uses it, so it agrees with the header's.
   */
  timeZone?: string;
  /**
   * That zone in a few letters ("CET"), written after the controls' clock
   * time: a viewer whose device is in another zone sees whose clock it is.
   */
  timeZoneLabel?: string;
  /**
   * The play did not start. The host shows the channel's own state in place
   * of the library player's error card and decides when to try again.
   */
  onStartFailed?: (failure: PlayerStartFailure) => void;
  /**
   * A play that had started lost its picture and the player cannot bring it
   * back: its stream failed, the server refused the plan that would replace
   * it, or the connection stayed lost. The host decides when to try again, so
   * the library player's "Go back" card never ends a channel.
   */
  onPlaybackFailed?: (failure: PlayerStartFailure) => void;
}

/** Props for the top-level WatchPage component. */
export interface WatchPageProps {
  contentId: string;
  /**
   * What "Report an issue" in the player reports: set for a movie or episode.
   * The page hosting the player takes the report (WatchIssueReport).
   */
  reportKind?: "movie" | "episode";
  title: string;
  year?: number;
  /** Shown dimmed behind the loading spinner. */
  backdrop?: PlayerBackdrop;
  fileId?: number;
  /** The file the page's watch-detail read is keyed by. It can differ from the file to start. */
  detailFileId?: number;
  /** The viewer chose fileId, so Auto must not swap in another version. */
  versionPicked?: boolean;
  libraryId?: number;
  versions: PlayerFileVersion[];
  playbackVariants?: PlayerPlaybackVariant[];
  subtitles: PlayerSubtitleInfo[];
  initialPosition?: number;
  forceInitialPosition?: boolean;
  /** The line a jump was started for; the recap or intro holding it is not auto-skipped. */
  lineSeconds?: number;
  /** Set while this play came from a cited line: the player offers the way back. */
  returnTarget?: PlayerReturnTarget;
  /** Forgets `returnTarget`: the viewer dismissed the way back. */
  onDropReturnTarget?: () => void;
  /** Starts another file from the player, as the viewer's own start. */
  onStartPlayback?: (start: WatchPlaybackStartInput) => void;
  qualityPreference?: string | null;
  /** Bandwidth cap in kbps from playback.max_bitrate_kbps; null/undefined is uncapped. */
  maxBitrateKbps?: number | null;
  /** Current network tier (`unmetered`, `metered`, `low_data`) for mid-session cap replans. */
  networkTier?: PlaybackNetworkTier;
  explicitAudioTrackIndex?: number | null;
  /** Initial server subtitle ordinal keyed by file ID. Missing entries mean subtitles start off. */
  initialSubtitleTrackIndexByFileId?: Record<number, number>;
  /**
   * The subset of initial subtitle ordinals that require bitmap burn-in. A
   * refused initial start is retried without these tracks so playback remains
   * available when the server cannot perform the required video conversion.
   */
  initialBitmapSubtitleTrackIndexByFileId?: Record<number, number>;
  preferredSubtitleLanguage?: string | null;
  fallbackSubtitleLanguage?: string | null;
  preferredSubtitleTrackSignature?: PlayerSubtitleTrackSignature | null;
  subtitleMode?: SubtitleMode;
  showForcedSubtitles?: boolean;
  intro: PlayerMarkerRange | null;
  /** null while the connected server's answer is still unknown; see VideoPlayer. */
  introSkipMode?: IntroSkipMode | null;
  /** Show the marker's confidence above the skip prompt. Off by default. */
  showMarkerConfidence?: boolean;
  /** Show which source the skip came from above the skip prompt. Off by default. */
  showMarkerSource?: boolean;
  /** Effective profile mode, seeded by the host before its settings read resolves. */
  bufferingMode?: BufferingMode;
  credits: PlayerTimeRange | null;
  recap?: PlayerTimeRange | null;
  preview?: PlayerTimeRange | null;
  autoSkipRecap?: boolean;
  canEditMarkers?: boolean;
  seriesContext?: SeriesContext;
  onNavigateEpisode?: (contentId: string, trigger: PlaybackStartTrigger) => void;
  onEnded?: (state?: PlaybackExitState) => void | Promise<void>;
  onExit: (state?: PlaybackExitState, roomAction?: "changeTitle") => void | Promise<void>;
  /**
   * `lateReport` is set when the position report was still on its way as the
   * player minimized. It resolves once the report settles, and never rejects.
   */
  onMinimize?: (state?: PlaybackExitState, lateReport?: Promise<void>) => void | Promise<void>;
  resumeHints?: ResumeHints;
  playbackRequestKey?: string;
  watchTogetherRoomId?: string | null;
  watchTogetherRoomToken?: string | null;
  /** Resolved profile intervals; the contract defaults on servers without shared seek settings. */
  seekIntervals: { back: number; forward: number };
  displayMode?: PlayerDisplayMode;
  onPictureInPictureChange?: (change: PlayerPictureInPictureChange) => void;
  autoEnterPictureInPicture?: boolean;
  onPlaybackStateChange?: (state: PlayerPlaybackStateChange) => void;
  onPlaybackTransportReady?: (transport: PlayerPlaybackTransport | null) => void;
  onReturnFromPostRoll?: () => void;
  /** Set when the player shows a tuned TV channel. */
  live?: PlayerLiveMode;
}

/** A quality option shown in the player settings menu. */
export interface QualityOption {
  id: string;
  label: string;
  sublabel: string;
  resolution: string;
  bitrateKbps: number;
}

/** Context for series playback (episode navigation). */
/** What the player knows when the viewer reports a problem with what's playing. */
export interface PlayerProblemReportContext {
  sessionId: string;
  positionSeconds: number;
  fileId?: number;
  subtitleDelayMs?: number;
  droppedFrames?: number;
  /** `browser` when the browser decode engine plays the stream, otherwise `native`. */
  decodeEngine?: string;
}

export interface SeriesContext {
  seriesId: string;
  seriesTitle?: string;
  currentSeason: number;
  currentEpisode: number;
  episodes: EpisodeRef[];
  /** The series' episode labels: "air_date" labels its episodes by date. */
  episodeLabels?: string;
  /** The current episode's air date. */
  currentAirDate?: string | null;
}

/** Minimal episode reference for the player. */
export interface EpisodeRef {
  contentId: string;
  seasonNumber: number;
  episodeNumber: number;
  /** The last episode a multi-episode video plays (E04–E05 gives 5). */
  episodeNumberEnd?: number;
  title: string;
  runtime: number;
  /** Optional display fields for post-roll / next-episode UI. */
  overview?: string;
  /** Localized fields whose text was machine-translated by AI. */
  machineTranslatedFields?: string[];
  stillUrl?: string;
  stillIsEpisodeStill?: boolean;
  stillThumbhash?: string;
  airDate?: string | null;
  /** The profile's watch state, for spoiler protection. */
  watchState?: { played?: boolean; is_in_progress?: boolean; position_seconds?: number };
  /** A shuffle can play a movie next; spoiler protection covers episodes only. */
  isMovie?: boolean;
}
