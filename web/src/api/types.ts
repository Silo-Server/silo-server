import { getDefaultQuerySortOrder, normalizeQuerySortField } from "@/lib/querySortOptions";
import type { SchemaOption } from "@/components/admin/plugins/schemaFormUtils";
import type { components as V2Components } from "@/api/v2/schema";

// Auth
export interface LoginRequest {
  username: string;
  password: string;
  provider?: string;
}

export interface LoginResponse {
  access_token: string;
  refresh_token: string;
  expires_in: number;
  user: User;
}

export interface DeviceLoginStartResponse {
  device_code: string;
  user_code: string;
  match_code: string;
  verification_uri: string;
  verification_uri_complete: string;
  expires_at: string;
  expires_in: number;
  interval: number;
  device_name: string;
  device_platform: string;
}

export interface DeviceLoginLookupResponse {
  status: "pending" | "approved" | "denied" | "expired" | "consumed";
  user_code?: string;
  match_code?: string;
  device_name?: string;
  device_platform?: string;
  ip_address_hint?: string;
  expires_at?: string;
}

export interface DeviceLoginPollResponse {
  status: "pending" | "approved" | "denied" | "expired" | "consumed";
  poll_after: number;
  access_token?: string;
  refresh_token?: string;
  expires_in?: number;
  user?: User;
}

export interface RefreshRequest {
  refresh_token: string;
}

export interface RefreshResponse {
  access_token: string;
  refresh_token: string;
  expires_in: number;
}

export interface AccountPasswordCapability {
  schema_version: number;
  change_password: boolean;
  requires_current_password: boolean;
  minimum_password_length: number;
  maximum_password_bytes: number;
}

export interface AuthProviderOption {
  id: string;
  display_name: string;
  mode: string;
  default: boolean;
  icon_url?: string;
  installation_id?: number;
}

export interface SetupStatusResponse {
  needs_setup: boolean;
}

export interface SetupRequest {
  username: string;
  email: string;
  password: string;
  create_default_profile?: boolean;
  default_profile_name?: string;
}

export interface SignupRequest {
  username: string;
  email: string;
  password: string;
  invite_code: string;
  create_default_profile?: boolean;
  default_profile_name?: string;
}

export interface ImpersonationInfo {
  active: boolean;
  impersonator_user_id: number;
  impersonator_username: string;
}

export interface User {
  id: number;
  username: string;
  email: string;
  role: string;
  permissions: string[];
  download_allowed: boolean;
  /** The account holds a temporary password: until it is changed, the session may only change it. */
  password_change_required?: boolean;
  impersonation?: ImpersonationInfo | null;
}

export interface AuthSession {
  id: string;
  device_name: string;
  ip_address: string;
  created_at: string;
  expires_at: string;
  revoked_at: string | null;
}

export type JellyfinCompatWebState =
  | "missing"
  | "installing"
  | "removing"
  | "installed"
  | "failed"
  | "update_available";

export interface JellyfinCompatInstallerPrerequisite {
  name: string;
  command: string;
  available: boolean;
  path?: string;
  message?: string;
}

export type JellyfinCompatOperationPhase =
  | "preparing"
  | "downloading"
  | "installing_dependencies"
  | "building"
  | "staging"
  | "activating"
  | "persisting_settings"
  | "removing";

export interface JellyfinCompatOperationStatus {
  id: string;
  kind: "install" | "remove";
  state: "running" | "succeeded" | "failed";
  started_at: string;
  completed_at?: string;
  phase?: JellyfinCompatOperationPhase;
  progress_percent?: number;
  message?: string;
  error?: string;
}

/** Account-facing compat connection details from GET /compat/connect-info. */
export interface CompatConnectInfo {
  jellyfin: {
    /** Whether a listener is accepting connections now, not what is configured. */
    enabled: boolean;
    /** An admin changed the enabled setting; it applies on the next restart. */
    pending_restart: boolean;
    public_url: string;
    server_name: string;
  };
  account: {
    /**
     * False when the account's own Silo password can't sign in: SSO/plugin-provisioned
     * accounts, accounts that aren't break-glass while the server turns
     * password sign-in off, and accounts a network provider refuses.
     */
    password_login_available: boolean;
    /**
     * True when a password sign-in without a provider (a Jellyfin app's) goes
     * to the server's directory (LDAP) for this account. Absent on older servers.
     */
    directory_login_available?: boolean;
    /** The account's username at that directory, when one is linked. */
    directory_username?: string;
  };
}

export interface JellyfinCompatStatus {
  enabled: boolean;
  api_state: "disabled" | "enabled" | "error";
  listen: string;
  public_url: string;
  emulated_server_version: string;
  server_name: string;
  web_enabled: boolean;
  web_state: JellyfinCompatWebState;
  pinned_version: string;
  installed_version?: string;
  source_url: string;
  tag?: string;
  commit_sha?: string;
  checksum?: string;
  install_root: string;
  install_path: string;
  installed_at?: string;
  license_present: boolean;
  provenance_present: boolean;
  installer_ready: boolean;
  prerequisites: JellyfinCompatInstallerPrerequisite[];
  operation?: JellyfinCompatOperationStatus;
  last_error?: string;
  restart_required: boolean;
}

export interface JellyfinCompatSettingsPatch {
  enabled?: boolean;
  public_url?: string;
  server_name?: string;
  emulated_server_version?: string;
  web_enabled?: boolean;
  web_version?: string;
  web_dir?: string;
  web_install_dir?: string;
}

export interface JellyfinCompatWebInstallRequest {
  version?: string;
  source_url?: string;
}

// Profiles
export interface Profile {
  id: string;
  sync_id?: string | null;
  name: string;
  avatar: string;
  avatar_url?: string;
  avatar_source?: "preset" | "upload" | "none";
  has_pin: boolean;
  is_child: boolean;
  is_primary: boolean;
  max_content_rating: string;
  /**
   * Advisory-age limit: titles whose advisory age (e.g. Common Sense Media's
   * "13+") is above it are hidden. Null or absent means no limit.
   */
  max_advisory_age?: number | null;
  /**
   * Hide titles with no advisory age as well, so only titles rated at or under
   * max_advisory_age are shown. No effect without a limit.
   */
  require_advisory_age?: boolean;
  /**
   * Whether the profile may use requests and request discovery. Absent on a
   * server that predates the switch, which allows every profile.
   */
  requests_allowed?: boolean;
  /**
   * Custom tags whose titles the profile cannot see. Absent on a server that
   * predates custom tags.
   */
  excluded_tags?: string[];
  quality_preference: string;
  language: string;
  preferred_metadata_language?: string;
  subtitle_language: string;
  subtitle_mode: string;
  show_forced_subtitles?: boolean;
  auto_skip_intro: boolean;
  auto_skip_credits: boolean;
  auto_skip_recap?: boolean;
  auto_play_next_preview?: boolean;
  library_restrictions_enabled: boolean;
  allowed_library_ids: number[] | null;
  max_playback_quality: string;
  created_at: string;
  updated_at: string;
}

// History Import
export interface HistoryImportSource {
  needs_reconfiguration?: boolean;
  etag?: string;
  id: number;
  name: string;
  source_type: string;
  base_url?: string;
  system_id?: string;
  enabled: boolean;
  sort_order: number;
  has_admin_token: boolean;
  created_at: string;
  updated_at: string;
}

export interface HistoryImportConnectServer {
  server_id: string;
  name: string;
  system_id?: string;
  has_remote_url: boolean;
  has_local_address: boolean;
}

export interface EmbyConnectLoginRequest {
  username: string;
  password: string;
}

export interface EmbyConnectLoginResponse {
  connect_session_id: string;
  servers: HistoryImportConnectServer[];
  expires_at: string;
}

export interface PlexPinResponse {
  session_id: string;
  pin_code: string;
  auth_url: string;
  expires_at: string;
}

export interface PlexCheckRequest {
  session_id: string;
}

export interface PlexCheckResponse {
  authenticated: boolean;
  servers?: PlexServer[];
}

export interface PlexServer {
  name: string;
  client_identifier: string;
  owned: boolean;
  has_remote_url: boolean;
  has_local_url: boolean;
}

export interface WebhookSyncConnection {
  id: string;
  user_id?: number;
  provider: "plex" | "emby" | "jellyfin";
  server_id: string;
  server_name: string;
  default_profile_id: string;
  webhook_url?: string;
  user_count?: number;
  account_discovery_available?: boolean;
  last_webhook_received_at?: string | null;
  last_webhook_error_at?: string | null;
  last_webhook_error_message?: string | null;
  created_at?: string;
  updated_at?: string;
}

export interface WebhookSyncEventLog {
  id: number;
  connection_id?: string;
  received_at: string;
  request_id?: string;
  http_status: number;
  outcome: "applied" | "ignored" | "unmatched" | "skipped" | "rejected" | "error";
  summary: string;
  error_message?: string | null;
  body_excerpt?: string | null;
  attrs?: Record<string, unknown>;
}

export interface WebhookSyncProfileMapping {
  id: number;
  connection_id?: string;
  external_user_id: string;
  external_user_name: string;
  silo_profile_id?: string | null;
  last_seen_at?: string;
  created_at?: string;
  updated_at?: string;
}

export interface WebhookSyncDiscoveredUser {
  external_user_id: string;
  external_user_name: string;
}

export interface WebhookSyncProfileMappingsResponse {
  mappings: WebhookSyncProfileMapping[];
  discovered_users?: WebhookSyncDiscoveredUser[];
  account_discovery_available?: boolean;
}

export type CreateWebhookSyncConnectionRequest =
  | {
      provider: "plex";
      server_id: string;
      server_name: string;
      base_url: string;
      access_token: string;
      default_profile_id: string;
    }
  | {
      provider: "emby" | "jellyfin";
      server_name: string;
      default_profile_id: string;
    };

export interface CreateWebhookSyncConnectionResponse {
  connection: WebhookSyncConnection;
  webhook_url: string;
}

export interface RotateWebhookSyncWebhookResponse {
  webhook_url: string;
}

export interface UpdateWebhookSyncConnectionRequest {
  server_name?: string;
  default_profile_id?: string;
}

export interface UpdateWebhookSyncProfileMappingsRequest {
  mappings: Array<{
    external_user_id: string;
    external_user_name: string;
    silo_profile_id: string | null;
  }>;
}

export interface HistoryImportUnmatchedSample {
  kind: string;
  title: string;
  year?: number;
  reason: string;
}

export interface HistoryImportRun {
  id: string;
  user_id: number;
  profile_id: string;
  source_type: string;
  connection_mode: string;
  status: "queued" | "running" | "completed" | "failed" | "cancelled";
  mapping_id?: number;
  fetched: number;
  matched: number;
  unmatched: number;
  progress_updated: number;
  history_created: number;
  watchlist_added: number;
  favorites_imported: number;
  ratings_imported: number;
  skipped: number;
  warnings: string[];
  unmatched_samples: HistoryImportUnmatchedSample[];
  error_message?: string;
  created_at: string;
  started_at?: string;
  completed_at?: string;
}

export interface ScanRunResult {
  new: number;
  updated: number;
  unchanged: number;
  missing: number;
  files_deleted: number;
  memberships_removed: number;
  items_deleted: number;
  matched_files: number;
  retried_items: number;
  still_unmatched_warnings: number;
  skipped: number;
  errors: number;
  phase?: string;
  message?: string;
  current_scope?: string;
  total_files?: number;
  files_discovered?: number;
  files_processed?: number;
}

export interface ScanRun {
  id: string;
  library_id: number;
  mode: "library" | "subtree" | "file";
  path?: string;
  trigger: string;
  status: "accepted" | "running" | "completed" | "failed" | "cancelled";
  started_at?: string;
  completed_at?: string;
  error_message?: string;
  result?: ScanRunResult;
}

export interface CreateHistoryImportRunRequest {
  profile_id: string;
  source: "emby" | "jellyfin" | "plex";
  connect_session_id?: string;
  server_id?: string;
  source_id?: number;
  emby_base_url?: string;
  username?: string;
  password?: string;
  jellyfin_base_url?: string;
  jellyfin_username?: string;
  jellyfin_password?: string;
  plex_session_id?: string;
  plex_server_id?: string;
  plex_base_url?: string;
  plex_base_urls?: string[];
  plex_token?: string;
  plex_account_token?: string;
}

export interface CreateHistoryImportSourceRequest {
  name: string;
  source_type: "emby" | "jellyfin" | "plex";
  base_url: string;
  system_id?: string;
  enabled: boolean;
  sort_order: number;
  admin_token?: string;
}

export interface UpdateHistoryImportSourceRequest {
  admin_token?: string;
  name?: string;
  base_url?: string;
  system_id?: string;
  enabled?: boolean;
  sort_order?: number;
}

export interface SetHistoryImportAdminTokenRequest {
  token: string;
}

export interface HistoryImportExternalUser {
  id: string;
  name: string;
}

export interface HistoryImportUserMapping {
  etag?: string;
  id: number;
  source_id: number;
  external_user_id: string;
  external_user_name: string;
  silo_user_id: number;
  silo_profile_id: string;
  silo_username?: string;
  silo_profile_name?: string;
  last_imported_at?: string;
  created_at: string;
  updated_at: string;
}

export interface CreateHistoryImportMappingRequest {
  source_id: number;
  external_user_id: string;
  external_user_name: string;
  silo_user_id: number;
  silo_profile_id: string;
}

export interface UpdateHistoryImportMappingRequest {
  expected_profile_name?: string;
  silo_user_id?: number;
  silo_profile_id?: string;
}

export interface AdminHistoryImportBulkRunResult {
  runs: HistoryImportRun[];
  skipped: number;
  errors: number;
}

// Person
export interface Person {
  id: string;
  name: string;
  bio?: string;
  birth_date?: string;
  death_date?: string;
  birthplace?: string;
  homepage?: string;
  photo_url?: string;
  photo_thumbhash?: string;
  tmdb_id?: string;
  imdb_id?: string;
  tvdb_id?: string;
  plex_guid?: string;
}

export interface UpdatePersonRequest {
  name?: string;
  bio?: string;
  birth_date?: string | null;
  death_date?: string | null;
  birthplace?: string;
  homepage?: string;
  tmdb_id?: string;
  imdb_id?: string;
  tvdb_id?: string;
}

// Cast & Crew (served inline from API)
export interface CastMember {
  name: string;
  character: string;
  order: number;
  person_id: string;
  tmdb_id?: string;
  tvdb_id?: string;
  imdb_id?: string;
  plex_guid?: string;
  photo_url?: string;
  photo_thumbhash?: string;
}

export interface CrewMember {
  name: string;
  job: string;
  person_id: string;
  tmdb_id?: string;
  tvdb_id?: string;
  imdb_id?: string;
  plex_guid?: string;
  photo_url?: string;
  photo_thumbhash?: string;
}

export interface AudiobookPerson {
  person_id?: string;
  name: string;
  photo_url?: string;
  photo_thumbhash?: string;
}

export interface AudiobookRelatedItem {
  content_id: string;
  title: string;
  year?: number;
  poster_url?: string;
  poster_thumbhash?: string;
  series_index?: number;
  /** Audiobooks only: total listening time in seconds. */
  duration_seconds?: number;
  /** The profile finished this book; absent when not. */
  played?: boolean;
  /** 0-1, only while the book is started and not played. */
  progress_ratio?: number;
}

export interface AudiobookSeriesGroup {
  name?: string;
  entries: AudiobookRelatedItem[];
}

export interface AudiobookNarration {
  content_id: string;
  title: string;
  year?: number;
  narrators: string[];
}

export interface AudiobookDetailExtension {
  authors: AudiobookPerson[];
  narrators: AudiobookPerson[];
  publisher?: string;
  total_duration_seconds: number;
  series?: AudiobookSeriesGroup;
  other_narrations: AudiobookNarration[];
  related: {
    also_by_author: AudiobookRelatedItem[];
    similar: AudiobookRelatedItem[];
  };
}

export interface EbookDetailExtension {
  authors: AudiobookPerson[];
  publisher?: string;
  series?: AudiobookSeriesGroup;
  related: {
    also_by_author: AudiobookRelatedItem[];
    similar: AudiobookRelatedItem[];
  };
}

// MangaChapter mirrors the host catalog.MangaChapter struct. Each chapter is a
// readable type='ebook' item; the manga reader links to the ebook reader by
// content_id alone (file_id is optional and resolved server-side).
export interface MangaChapter {
  content_id: string;
  title: string;
  chapter_index?: number;
  volume?: string;
  // True when the current viewer has finished this chapter (ebook read state).
  // Seeds the row's mark-read toggle on load.
  read?: boolean;
  // Viewer reading position as a 0..1 fraction (absent when never opened).
  progress?: number;
  // Presigned cover thumbnail extracted from the chapter file.
  poster_url?: string;
}

// MangaChapterFile is one local file backing a chapter, for the series
// "View Details" dialog. file_path/folder paths are stripped server-side for
// viewers without file-path visibility.
export interface MangaChapterFile {
  content_id: string;
  title: string;
  chapter_index?: number;
  volume?: string;
  file_path?: string;
  file_name: string;
  file_size: number;
  container?: string;
}

export interface MangaSeriesFiles {
  folder_paths?: string[];
  files: MangaChapterFile[];
}

// MangaDetailExtension mirrors the host catalog.MangaDetailExtension struct;
// present only when ItemDetail.type === "manga".
export interface MangaDetailExtension {
  chapters: MangaChapter[];
}

// Seasons / Watched State
export interface LeafItemUserData {
  played: boolean;
  is_in_progress?: boolean;
  position_seconds?: number;
  duration_seconds?: number;
  last_file_id?: number;
  last_resolution?: string;
  last_hdr?: boolean;
  last_codec_video?: string;
  last_edition_key?: string;
}

export interface SeasonUserData {
  played: boolean;
  watched_count: number;
  unplayed_count: number;
  in_progress_count: number;
}

export type ItemUserData = LeafItemUserData | SeasonUserData;

const LEAF_USER_DATA_KEYS = [
  "position_seconds",
  "duration_seconds",
  "is_in_progress",
  "last_file_id",
  "last_resolution",
  "last_hdr",
  "last_codec_video",
  "last_edition_key",
] as const;

/**
 * Narrows user data to the leaf shape. The server omits a zero position, so a
 * movie whose only state is its remembered version carries `last_file_id`
 * without `position_seconds`; any leaf-only field identifies it.
 */
export function leafUserData(userData: ItemUserData | undefined): LeafItemUserData | undefined {
  if (!userData) return undefined;
  return LEAF_USER_DATA_KEYS.some((key) => key in userData)
    ? (userData as LeafItemUserData)
    : undefined;
}

export interface Season {
  content_id: string;
  play_content_id?: string;
  season_number: number;
  is_specials: boolean;
  title: string;
  overview: string;
  air_date: string | null;
  episode_count: number;
  poster_url: string;
  poster_thumbhash: string;
  user_data?: SeasonUserData;
  availability?: { have: number; total: number } | null;
  /** Localized fields whose text was machine-translated by AI. */
  machine_translated_fields?: string[];
}

export interface SeasonsResponse {
  seasons: Season[];
}

export interface SeasonDetailResponse {
  season: Season;
}

// Keep legacy alias for backwards compatibility
export type SeasonSummary = Season;

// Overlay summary from media file analysis
export interface OverlaySummary {
  resolution?: string;
  hdr?: string;
  audio?: string;
  audio_channels?: string;
  video_codec?: string;
  container?: string;
  aspect_ratio?: string;
  release_type?: string;
  edition?: string;
  multi_audio?: boolean;
  multi_sub?: boolean;
}

// Browse
export interface MediaItemUserState {
  played: boolean;
  is_favorite: boolean;
  in_watchlist: boolean;
  /** The profile marked the movie or series Not interested. */
  not_interested?: boolean;
  /**
   * Episodes watched and episodes left, on a series or season the profile
   * has not finished. Absent on everything else.
   */
  watched_count?: number;
  unplayed_count?: number;
}

export interface BrowseItemSortMetrics {
  release_date?: string;
  runtime_minutes?: number;
  resolution?: string;
  bitrate_kbps?: number;
  progress_ratio?: number;
  viewed_at?: string;
  play_count?: number;
  author?: string;
  narrator?: string;
  series_name?: string;
}

/**
 * A movie box set: the movies TMDB lists in one collection that a viewer can
 * see in one library. `id` is the TMDB collection ID.
 */
export interface BoxSetSummary {
  id: string;
  library_id: string;
  title: string;
  overview?: string;
  poster_url?: string;
  poster_thumbhash?: string;
  backdrop_url?: string;
  backdrop_thumbhash?: string;
  movie_count: number;
  played_count: number;
  first_year?: number;
  last_year?: number;
}

export interface CustomOverlayCardEntry {
  id: string;
  value?: string;
  rank?: number;
}

export interface BrowseItem {
  content_id: string;
  play_content_id?: string;
  type: "movie" | "series" | "season" | "episode" | "audiobook" | "ebook" | "manga" | "podcast";
  title: string;
  /** On a Continue Watching or Next Up row's card: in_progress or next_up. */
  item_source?: string;
  progress_updated_at?: string;
  series_id?: string;
  series_title?: string;
  season_number?: number | null;
  episode_number?: number | null;
  year: number;
  runtime?: number;
  genres: string[];
  studios?: string[];
  networks?: string[];
  content_rating: string;
  /** Display-only advisory age; see ItemDetail.advisory_age. */
  advisory_age?: number | null;
  advisory_source?: string;
  status: "pending" | "matched" | "unmatched" | "ambiguous";
  show_status?: string;
  /** "air_date" when the series labels episodes by date; see formatEpisodeLabel. */
  episode_labels?: string;
  /** An episode card's air date, sent when episode_labels is air_date. */
  air_date?: string | null;
  rating_imdb: number | null;
  rating_tmdb?: number | null;
  rating_rt_critic?: number | null;
  rating_rt_audience?: number | null;
  original_language?: string;
  overview: string;
  poster_is_episode_still?: boolean;
  backdrop_is_episode_still?: boolean;
  poster_url: string;
  poster_thumbhash: string;
  backdrop_url: string;
  backdrop_thumbhash: string;
  added_at?: string;
  release_date?: string | null;
  last_air_date?: string | null;
  overlay_summary?: OverlaySummary | null;
  availability?: { have: number; total: number } | null;
  custom_overlays?: CustomOverlayCardEntry[];
  sort_metrics?: BrowseItemSortMetrics | null;
  user_state?: MediaItemUserState;
  /** Audiobook and ebook browse cards: up to three author names in credit order. */
  authors?: string[];
  /**
   * The profile's resume position and the length it is measured against, in
   * seconds, on a title it has started and not finished.
   */
  position_seconds?: number;
  duration_seconds?: number;
  // Manga-only count chips. The host populates these only for type='manga'
  // browse items; they are absent (undefined) for every other media type.
  // chapter count = loose chapters without a volume token; volume count =
  // distinct volumes ("12 Volumes · 3 Chapters").
  manga_chapter_count?: number;
  manga_volume_count?: number;
}

export interface BrowseResponse {
  total: number;
  total_exact?: boolean;
  has_more: boolean;
  items: BrowseItem[];
}

export type CatalogSource =
  | "query"
  | "section"
  | "library_collection"
  | "user_collection"
  | "favorites"
  | "watchlist"
  | "history"
  | "person";

export interface CatalogResponse extends BrowseResponse {
  source?: CatalogSource;
  title?: string;
  snapshot?: string;
  /**
   * The order a collection or personal-list source actually resolved in after
   * saved/default precedence was applied. Absent for other sources and when
   * the source kept its own order.
   */
  effective_sort?: QuerySort;
}

export interface ItemFiltersResponse {
  genres: string[];
  studios: string[];
  networks: string[];
  countries: string[];
  content_ratings: string[];
}

export interface CatalogFiltersResponse extends ItemFiltersResponse {
  resolutions?: string[];
  audio_languages?: string[];
  subtitle_languages?: string[];
  original_languages?: string[];
  // Audiobook-native facets — populated when the scope contains audiobook
  // items, empty otherwise. The UI gates these on libraryType=audiobook[s].
  authors?: string[];
  narrators?: string[];
  series?: string[];
}

// Grouped audiobook browse (Library tab Authors / Narrators / Series axes).
// `name` round-trips into the matching catalog filter field (author /
// narrator / series), which match case-insensitively.
export interface AudiobookGroup {
  name: string;
  item_count: number;
  total_duration_seconds: number;
  in_progress_count: number;
  finished_count: number;
  poster_urls: string[];
}

// Item Detail
export interface FileVersion {
  file_id: number;
  file_name?: string;
  file_path?: string;
  resolution: string;
  codec_video: string;
  codec_audio: string;
  hdr: boolean;
  container: string;
  file_size: number;
  duration: number;
  bitrate: number;
  added_at?: string;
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
  video_tracks?: VersionVideoTrack[];
  audio_tracks?: VersionAudioTrack[];
  subtitle_tracks?: VersionSubtitleTrack[];
  chapters?: VersionChapter[];
  intro?: TimeRange | null;
  credits?: TimeRange | null;
  recap?: TimeRange | null;
  preview?: TimeRange | null;
  marker_segments?: MarkerOccurrence[];
  /** Seek-bar previews are published for this file (read them with getWatchTrickplay). */
  trickplay_available?: boolean;
}

export interface PlaybackVariantPart {
  part_index: number;
  default_file_id?: number;
  total_duration?: number;
  versions: FileVersion[];
}

export interface PlaybackVariant {
  variant_id: string;
  edition_raw?: string;
  edition_key?: string;
  presentation_kind?: string;
  presentation_group_key?: string;
  part_count: number;
  total_duration?: number;
  default_file_id?: number;
  parts: PlaybackVariantPart[];
}

export interface VersionChapter {
  index: number;
  title: string;
  start_seconds: number;
  end_seconds: number;
  source: string;
  thumbnail_url?: string;
  thumbnail_thumbhash?: string;
}

export interface VersionVideoTrack {
  title?: string;
  codec?: string;
  dolby_vision?: string;
  dv_profile?: number;
  dv_bl_compat_id?: number;
  dv_el_present?: boolean;
  hdr10_plus?: boolean;
  profile?: string;
  level?: number;
  width?: number;
  height?: number;
  aspect_ratio?: string;
  interlaced?: boolean;
  frame_rate?: string;
  bitrate?: number;
  video_range?: string;
  video_range_type?: string;
  color_range?: string;
  color_primaries?: string;
  color_space?: string;
  color_transfer?: string;
  bit_depth?: number;
  pixel_format?: string;
  reference_frames?: number;
}

export interface VersionAudioTrack {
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

export interface VersionSubtitleTrack {
  index?: number;
  language?: string;
  codec?: string;
  title?: string;
  embedded_title?: string;
  resolution?: string;
  forced?: boolean;
  default?: boolean;
  hearing_impaired?: boolean;
  external?: boolean;
  file_name?: string;
}

export interface SubtitleInfo {
  source: string;
  language: string;
  codec: string;
  forced: boolean;
  hearing_impaired?: boolean;
  title: string;
}

export interface SubtitleTrackSignature {
  source?: string;
  language?: string;
  codec?: string;
  label?: string;
  forced?: boolean;
  hearing_impaired?: boolean;
}

export interface TimeRange {
  start: number;
  end: number;
  /**
   * Where the marked range came from, carried through the v1-shaped view model
   * the player reads. Absent for a server that does not report provenance, and
   * absent rather than 0 for a marker nobody rated.
   */
  source?: string | null;
  provider?: string | null;
  confidence?: number | null;
  algorithm?: string | null;
}

/** The four editable marker kinds. "credits" is exposed as Jellyfin's "Outro". */
export type MarkerKind = "intro" | "credits" | "recap" | "preview";

export interface MarkerOccurrence {
  thumbnail_url?: string;
  thumbnail_thumbhash?: string;
  thumbnail_capture_seconds?: number;
  kind: MarkerKind;
  start_seconds: number;
  end_seconds: number;
}

/** A marker segment with provenance, as returned by the markers API. */
export interface MarkerSegment {
  start: number | null;
  end: number | null;
  source: string | null;
  provider: string | null;
  confidence: number | null;
  algorithm: string | null;
  detected_at: string | null;
}

/** Response shape from GET/PUT /markers/{items,files}/{id}. */
export interface FileMarkersResponse {
  file_id: string;
  intro: MarkerSegment;
  credits: MarkerSegment;
  recap: MarkerSegment;
  preview: MarkerSegment;
  marker_segments?: MarkerOccurrence[];
}

export interface MarkerEditAuditEntry {
  id: string;
  media_file_id: string;
  item_id?: string;
  item_type?: string;
  media_title?: string;
  file_path?: string;
  segment: MarkerKind;
  action: "set" | "clear";
  before: MarkerSegment | null;
  after: MarkerSegment | null;
  user_id?: string;
  username?: string;
  impersonator_user_id?: string;
  impersonator_username?: string;
  api_key_id?: string;
  request_id?: string;
  client_ip?: string;
  user_agent?: string;
  created_at: string;
}

export interface MarkerEditAuditResponse {
  history: MarkerEditAuditEntry[];
}

/** A single segment in a set-markers request: object to set, null to clear. */
export type MarkerSegmentInput = { start?: number | null; end?: number | null };

/**
 * Request body for PUT /markers/{items,files}/{id}. Only present keys are
 * acted on: an object sets the segment, null clears it, an absent key is
 * left unchanged.
 */
export type SetMarkersRequest = Partial<Record<MarkerKind, MarkerSegmentInput | null>>;

/**
 * Remote provider video (trailer, teaser, featurette, ...) attached to an
 * item. Kinds: "trailer", "teaser", "featurette", "clip", "behind_the_scenes",
 * "bloopers", "deleted_scene", "other".
 */
export interface ItemVideo {
  kind: string;
  site: string;
  site_key: string;
  name?: string;
  language?: string;
  is_official: boolean;
}

/** Local extras file attached to an item; content_id is a watchable target. */
export interface ItemExtra {
  content_id: string;
  kind: string;
  title?: string;
  duration_seconds?: number;
  file_id?: number;
  /** 16:9 image: a sidecar beside the file, or a frame of the video. */
  still_url?: string;
  still_thumbhash?: string;
}

/**
 * One external rating as the server builds it for a title page: IMDb and
 * TMDB, plus the sources an administrator turned on. `display` is already
 * formatted on the source's own scale ("8.5", "93%").
 */
export type DisplayRating = V2Components["schemas"]["CatalogRating"];

export interface ItemDetail {
  themes?: {
    owner_id: string;
    items: { id: string; title: string; duration_seconds: number; container: string }[];
  };
  content_id: string;
  play_content_id?: string;
  /** The season of `play_content_id` when it is an episode. */
  play_season_number?: number;
  type: "movie" | "series" | "season" | "episode" | "audiobook" | "ebook" | "manga" | "podcast";
  status?: "pending" | "matched" | "unmatched" | "ambiguous";

  // Metadata (served inline from Postgres).
  title: string;
  sort_title?: string;
  original_title?: string;
  year: number;
  overview: string;
  tagline?: string;
  /**
   * When set, the viewer's presentation language is missing a localized
   * description; on-view AI translation (auto or button, per server config)
   * keys off this.
   */
  pending_translation_language?: string;
  /**
   * Localized fields ("overview", "tagline") whose text was machine-translated
   * by AI rather than supplied by a metadata provider or a person.
   */
  machine_translated_fields?: string[];
  runtime: number;
  content_rating: string;
  /**
   * Recommended minimum viewer age from an advisory service, with
   * advisory_source naming who recommended it. It is not the certification:
   * content_rating still drives the content-rating ceiling, and a profile's
   * separate max_advisory_age limit compares against this age. Absent means
   * "no advisory fetched", never "suitable for everyone".
   */
  advisory_age?: number | null;
  advisory_source?: string;
  genres: string[];
  rating_imdb: number | null;
  rating_tmdb: number | null;
  rating_rt_critic: number | null;
  rating_rt_audience: number | null;
  /** The external ratings the title page shows, chosen and formatted by the server. */
  ratings: DisplayRating[];
  imdb_id: string;
  tmdb_id: string;
  tvdb_id: string;
  cast: CastMember[];
  crew: CrewMember[];
  studios: string[];
  networks: string[];
  countries: string[];
  /** A movie's or series' custom tags; sent only to metadata curators. */
  custom_tags?: string[];
  locked_fields?: number[];
  release_date: string | null;
  first_air_date: string | null;
  // Publication/airing status ("Ongoing", "Completed", "Continuing", "Ended").
  show_status?: string;
  /** "air_date" when the series (or the series of this season or episode) labels episodes by date. */
  episode_labels?: string;
  last_air_date: string | null;
  air_time?: string | null;
  air_timezone?: string | null;

  // Presigned image URLs.
  poster_is_episode_still?: boolean;
  backdrop_is_episode_still?: boolean;
  poster_url: string;
  poster_thumbhash: string;
  backdrop_url: string;
  backdrop_thumbhash: string;
  logo_url: string;

  // Series-specific.
  season_count: number | null;

  // Season-specific.
  series_id?: string;
  series_title?: string;
  season_number?: number | null;
  episode_number?: number | null;
  episode_count?: number | null;
  air_date?: string | null;
  is_specials?: boolean;
  user_data?: ItemUserData;
  user_state?: MediaItemUserState;
  /** The profile's rating, 1 to 10 (half stars). */
  user_rating?: number | null;

  // Root folder paths for series items (admin-only).
  folder_paths?: string[];

  // Remote provider videos, pre-sorted (trailers first, official first).
  videos?: ItemVideo[];
  // Local extras files, pre-sorted by kind.
  extras?: ItemExtra[];

  // Playback.
  versions: FileVersion[];
  playback_variants?: PlaybackVariant[];
  subtitles: SubtitleInfo[];
  intro: TimeRange | null;
  credits: TimeRange | null;
  recap?: TimeRange | null;
  preview?: TimeRange | null;
  effective_subtitle_language?: string;
  effective_subtitle_mode?: string;
  effective_show_forced_subtitles?: boolean;
  effective_subtitle_track_signature?: SubtitleTrackSignature;
  effective_version_resolution?: string;
  effective_version_hdr?: boolean;
  effective_version_codec_video?: string;
  effective_version_edition_key?: string;
  audiobook?: AudiobookDetailExtension;
  ebook?: EbookDetailExtension;
  manga?: MangaDetailExtension;
}

export interface WatchDetail {
  content_id: string;
  /** "air_date" when the episode's series labels episodes by date. */
  episode_labels?: string;
  /** The episode's air date, sent when episode_labels is air_date. */
  air_date?: string | null;
  type: string;
  title: string;
  year?: number;
  overview: string;
  versions: FileVersion[];
  playback_variants?: PlaybackVariant[];
  subtitles: SubtitleInfo[];
  intro: TimeRange | null;
  credits: TimeRange | null;
  recap?: TimeRange | null;
  preview?: TimeRange | null;
  user_data?: LeafItemUserData;
  series_id?: string;
  series_title?: string;
  season_number?: number;
  episode_number?: number;
  effective_subtitle_language?: string;
  effective_subtitle_mode?: string;
  effective_show_forced_subtitles?: boolean;
  effective_subtitle_track_signature?: SubtitleTrackSignature;
  effective_version_resolution?: string;
  effective_version_hdr?: boolean;
  effective_version_codec_video?: string;
  effective_version_edition_key?: string;
  /** The item's backdrop (an episode's series backdrop), for loading screens. */
  backdrop_url?: string;
  backdrop_thumbhash?: string;
}

// Episodes
export interface Episode {
  content_id: string;
  season_number: number;
  episode_number: number;
  imdb_id?: string;
  tmdb_id?: string;
  tvdb_id?: string;
  still_url: string;
  still_thumbhash: string;
}

export interface EpisodeFile {
  file_id: number;
  resolution: string;
  codec_video: string;
  hdr: boolean;
  audio_channels: number;
  container: string;
  file_size: number;
  /** True when the server could not read the file (empty, corrupt, or truncated). */
  unreadable?: boolean;
}

export interface EpisodeListItem {
  content_id: string;
  season_number: number;
  episode_number: number;
  title: string;
  overview: string;
  air_date: string | null;
  runtime: number;
  imdb_id?: string;
  tmdb_id?: string;
  tvdb_id?: string;
  still_is_episode_still?: boolean;
  still_url: string;
  still_thumbhash: string;
  user_data?: LeafItemUserData;
  files: EpisodeFile[];
  overlay_summary?: OverlaySummary | null;
  /** Localized fields whose text was machine-translated by AI. */
  machine_translated_fields?: string[];
  /** This profile's language when the episode's description is not in it yet. */
  pending_translation_language?: string;
  /** The last episode number a multi-episode file's row plays (S01E02-E03 gives 3). */
  episode_number_end?: number;
  /** The later episodes a multi-episode row plays, listed here instead of as rows. */
  spanned_episodes?: SpannedEpisode[];
}

/** An episode a multi-episode row plays after its first one. */
export interface SpannedEpisode {
  content_id: string;
  episode_number: number;
  title: string;
  overview?: string;
  /** Fields of this episode machine-translated by AI, labeled in its tab. */
  machine_translated_fields?: string[];
}

export interface EpisodesResponse {
  episodes: EpisodeListItem[];
}

// Collections
export type UserCollectionType = "manual" | "smart" | "mdblist" | "tmdb";

export type UserCollectionSyncStatus = "" | "running" | "success" | "failed" | "warning";
// UI-only presets for the two display-filter dropdowns. They no longer map to
// dedicated API fields — the server stores the equivalent rules in
// `display_query_definition` (a filter-only QueryDefinition fragment).
export type UserCollectionWatchFilter = "all" | "unwatched" | "watched";
export type UserCollectionMediaFilter = "all" | "movie" | "series";
export type GroupSortMode = "manual" | "name_asc" | "name_desc" | "recent" | "most_items";
export type LibraryCollectionGroupKind = "regular" | "user_collections";

export interface Collection {
  id: string;
  profile_id: string;
  creator_profile_id: string;
  name: string;
  description?: string;
  collection_type: UserCollectionType;
  /** Every profile on the login sees the collection read-only; otherwise only its creator. */
  is_shared: boolean;
  query_definition: QueryDefinition;
  sort_config: Record<string, unknown>;
  /** Position in the creator's own order of collections. */
  sort_order: number;
  group_id?: string | null;
  source_url?: string;
  source_config?: Record<string, unknown>;
  sync_schedule?: string;
  /** The cadence `sync_schedule` names; "custom" for a schedule no name produces. */
  sync_cadence?: UserCollectionSyncCadence;
  next_sync_at?: string;
  last_sync_at?: string;
  last_sync_status?: UserCollectionSyncStatus;
  last_sync_message?: string;
  /** Filter-only QueryDefinition fragment for the profile-scoped display filters. */
  display_query_definition?: DisplayQueryDefinition;
  item_count?: number;
  include_in_server_collections?: boolean;
  poster_url?: string;
  poster_thumbhash?: string;
  /** `poster_url` is the collage the server made of its titles, not an uploaded or imported image. */
  poster_is_collage?: boolean;
  /** Whether it holds the list's `contains_item` title; only on the profile's own manual collections. */
  contains?: boolean;
  created_at: string;
  updated_at: string;
}

export interface ServerVisibleUserCollection {
  id: string;
  creator_profile_id: string;
  name: string;
  description?: string;
  collection_type: UserCollectionType;
  item_count: number;
  poster_url?: string;
  poster_thumbhash?: string;
  created_at: string;
  updated_at: string;
}

export interface CollectionItem {
  collection_id: string;
  media_item_id: string;
  position: number;
  added_at: string;
}

export interface CollectionsListResponse {
  /** The profile's own collections in its order, then other profiles' shared ones. */
  collections: Collection[];
}

export interface CollectionCapabilitiesResponse {
  display_filter_fields: string[];
  display_filter_presets: {
    watched: UserCollectionWatchFilter[];
    media: UserCollectionMediaFilter[];
  };
  collection_default_sort?: boolean;
  collection_sort_preferences?: boolean;
  effective_collection_sort?: boolean;
  /**
   * The collection_kind values this server accepts on the sort-preference
   * endpoints. Absent on servers predating the personal-list kinds, where only
   * "library" and "user" may be assumed.
   */
  sort_preference_kinds?: string[];
}

export interface QueryRule {
  field: string;
  op: string;
  value: string | number | boolean | [string | number, string | number];
}

export interface QueryGroup {
  match: "all" | "any";
  rules: QueryRule[];
}

export interface DisplayQueryDefinition {
  match: "all" | "any";
  groups: QueryGroup[];
}

/**
 * A collection's default sort. An empty object (or an absent field) means the
 * collection keeps the order its source supplied.
 */
export interface CollectionSortConfig {
  field?: string;
  order?: "asc" | "desc";
  // Index signature keeps this assignable to the `Record<string, unknown>`
  // sort_config fields on the collection request types, which predate it.
  [key: string]: unknown;
}

export interface QuerySort {
  field:
    | "title"
    | "added_at"
    | "release_date"
    | "last_air_date"
    | "latest_episode_added"
    | "year"
    | "content_rating"
    | "runtime"
    | "rating_imdb"
    | "rating_tmdb"
    | "rating_rt_critic"
    | "rating_rt_audience"
    | "resolution"
    | "bitrate"
    | "progress"
    | "date_viewed"
    | "plays"
    | "author"
    | "narrator"
    | "series"
    | "relevance";
  order: "asc" | "desc";
}

export interface QueryDefinition {
  library_ids: number[];
  media_scope?: "movie" | "series" | "episode" | "audiobook" | "ebook" | "manga" | "video";
  match: "all" | "any";
  groups: QueryGroup[];
  sort: QuerySort;
  limit?: number;
}

export interface QueryDefinitionInput {
  library_ids?: number[];
  media_scope?: QueryDefinition["media_scope"] | string;
  match?: QueryDefinition["match"] | string;
  groups?: QueryGroup[];
  sort?: {
    field?: string;
    order?: string;
  } | null;
  limit?: number;
}

export interface CollectionPreviewRequest {
  query_definition: QueryDefinition;
  limit?: number;
}

export interface CollectionPreviewItem {
  content_id: string;
  title: string;
  type: string;
}

export interface CollectionPreviewResponse {
  items: CollectionPreviewItem[];
  total: number;
}

export interface CreateCollectionRequest {
  name: string;
  /** Accepted when collection capabilities report `create_description`. */
  description?: string;
  collection_type?: "manual" | "smart";
  is_shared?: boolean;
  query_definition?: QueryDefinition;
  sort_config?: Record<string, unknown>;
  /** Filter-only QueryDefinition fragment; omit for no display filter. */
  display_query_definition?: DisplayQueryDefinition;
  include_in_server_collections?: boolean;
  poster_source_url?: string;
}

export interface UpdateCollectionRequest {
  name?: string;
  description?: string;
  is_shared?: boolean;
  query_definition?: QueryDefinition;
  sort_config?: Record<string, unknown>;
  source_url?: string;
  /** 0 = unlimited; otherwise a positive cap. */
  max_items?: number;
  library_ids?: number[];
  /** Filter-only QueryDefinition fragment; omit for no display filter. */
  display_query_definition?: DisplayQueryDefinition;
  include_in_server_collections?: boolean;
  poster_source_url?: string;
  group_id?: string | null;
  /** A synced list's cadence; "" stops scheduled syncs. */
  sync_schedule?: UserCollectionSyncSchedule;
}

export interface LibraryCollection {
  id: string;
  library_id: number;
  library_ids: number[];
  slug: string;
  title: string;
  description: string;
  collection_type: "manual" | "smart" | "mdblist" | "tmdb";
  visibility: "visible" | "hidden";
  sort_order: number;
  group_id?: string | null;
  featured: boolean;
  poster_url: string;
  backdrop_url: string;
  poster_thumbhash?: string;
  backdrop_thumbhash?: string;
  /** `poster_url` is the collage the server made of its members, not an uploaded or template image. */
  poster_is_collage?: boolean;
  source_url: string;
  query_definition: QueryDefinition;
  sort_config: Record<string, unknown>;
  source_config: Record<string, unknown>;
  management_mode?: LibraryCollectionManagementMode;
  management_source?: string;
  management_key?: string;
  last_sync_status: "idle" | "running" | "success" | "failed" | "warning";
  last_sync_message: string;
  last_sync_at?: string;
  sync_schedule?: string;
  next_sync_at?: string;
  item_count: number;
  /** Admin list only: turned-on Home rows that show it. */
  home_row_count?: number;
  /** Admin list only: Home and library page rows that show it, turned-off ones included. */
  row_count?: number;
  created_at: string;
  updated_at: string;
}

export type LibraryCollectionManagementMode = "manual" | "section" | "template_bundle";

export interface LibraryCollectionGroup {
  id: string;
  library_id: number;
  name: string;
  slug: string;
  kind: LibraryCollectionGroupKind;
  default_sort_mode: GroupSortMode;
  sort_order: number;
}

export interface LibraryCollectionsListResponse {
  collections: LibraryCollection[];
  groups?: LibraryCollectionGroup[];
}

export interface LibraryCollectionSyncRun {
  id: string;
  collection_id: string;
  status: "running" | "success" | "failed" | "warning";
  message: string;
  items_added: number;
  items_removed: number;
  items_matched: number;
  items_unmatched: number;
  warnings: string[];
  started_at?: string;
  completed_at?: string;
  created_at: string;
}

export interface CreateLibraryCollectionRequest {
  library_id?: number;
  library_ids?: number[];
  slug?: string;
  title: string;
  description?: string;
  collection_type?: "manual" | "smart" | "mdblist" | "tmdb";
  visibility?: "visible" | "hidden";
  sort_order?: number;
  group_id?: string | null;
  featured?: boolean;
  poster_url?: string;
  backdrop_url?: string;
  poster_source_url?: string;
  backdrop_source_url?: string;
  source_url?: string;
  query_definition?: QueryDefinition;
  sort_config?: Record<string, unknown>;
  source_config?: Record<string, unknown>;
  management_mode?: LibraryCollectionManagementMode;
  management_source?: string;
  management_key?: string;
  sync_schedule?: string;
}

export interface UpdateLibraryCollectionRequest extends Partial<CreateLibraryCollectionRequest> {}

export interface LibraryTabCollection {
  id: string;
  title: string;
  poster_url: string;
  poster_thumbhash?: string;
  item_count: number;
  featured?: boolean;
  creator_profile_id?: string | null;
}

export interface LibraryTabGroup {
  id: string;
  name: string;
  kind: LibraryCollectionGroupKind;
  sort_mode: GroupSortMode;
  sort_order: number;
  collections: LibraryTabCollection[];
}

export interface LibraryTabUngrouped {
  sort_order: number;
  collections: LibraryTabCollection[];
}

export interface LibraryTabResponse {
  library_id: number;
  collections?: LibraryCollection[];
  groups: LibraryTabGroup[];
  ungrouped?: LibraryTabUngrouped;
}

// One library's bucket of server (admin-curated) collections in the aggregated
// server-collections response. `collections` is a capped teaser slice;
// `total_count` is the full visible count.
export interface ServerCollectionsLibrary {
  library_id: number;
  library_name: string;
  total_count: number;
  collections: LibraryTabCollection[];
}

export interface ServerCollectionsResponse {
  libraries: ServerCollectionsLibrary[];
}

export interface ImportMDBListCollectionRequest {
  library_id?: number;
  library_ids?: number[];
  title: string;
  description?: string;
  url: string;
  limit?: number;
  featured?: boolean;
  poster_url?: string;
  poster_source_url?: string;
  backdrop_source_url?: string;
  sync_schedule?: string;
  management_mode?: LibraryCollectionManagementMode;
  management_source?: string;
  management_key?: string;
  /** Default order viewers land on; `{}` keeps the source list's own order. */
  sort_config?: CollectionSortConfig;
}

export interface ImportMDBListCollectionResponse {
  collection: LibraryCollection;
  sync_run?: LibraryCollectionSyncRun;
}

/**
 * Imports a public TMDB list. `url` is the list page
 * (https://www.themoviedb.org/list/{id}-{slug}) or its numeric ID; the body is
 * otherwise the same as an MDBList import.
 */
export type ImportTMDBListCollectionRequest = ImportMDBListCollectionRequest;

export interface ImportTMDBCollectionRequest {
  library_id?: number;
  library_ids?: number[];
  title: string;
  description?: string;
  preset:
    | "trending"
    | "popular"
    | "top_rated"
    | "now_playing"
    | "upcoming"
    | "airing_today"
    | "on_the_air";
  time_window?: "day" | "week";
  media_type: "movie" | "tv" | "all";
  limit?: number;
  featured?: boolean;
  poster_url?: string;
  poster_source_url?: string;
  backdrop_source_url?: string;
  sync_schedule?: string;
  management_mode?: LibraryCollectionManagementMode;
  management_source?: string;
  management_key?: string;
  /** Default order viewers land on; `{}` keeps the source list's own order. */
  sort_config?: CollectionSortConfig;
}

export interface ImportTMDBCollectionResponse {
  collection: LibraryCollection;
  sync_run?: LibraryCollectionSyncRun;
}

// User-facing imports omit library_ids / featured / visibility (server-wide
// concerns). sync_schedule is restricted to a fixed set so we can guarantee
// the >=24h minimum interval without parsing user-supplied cron.
export type UserCollectionSyncSchedule = "" | "daily" | "weekly" | "monthly";
export type UserCollectionSyncCadence = UserCollectionSyncSchedule | "custom";

export interface UserImportSharedFields {
  title: string;
  description?: string;
  limit?: number;
  sync_schedule?: UserCollectionSyncSchedule;
  is_shared?: boolean;
  poster_url?: string;
  /** Filter-only QueryDefinition fragment for the profile-scoped display filters. */
  display_query_definition?: DisplayQueryDefinition;
  /** Restrict resolution to these libraries; omitted/empty = entire catalog the user can see. */
  library_ids?: number[];
  /** Default order viewers land on; `{}` keeps the source list's own order. */
  sort_config?: CollectionSortConfig;
}

export interface MDBListListSummary {
  id: number;
  user_id: number;
  user_name: string;
  name: string;
  slug: string;
  description: string;
  mediatype: string;
  items: number;
  likes: number;
  /** Canonical mdblist.com page URL; append /json to fetch list contents. */
  url: string;
}

export interface MDBListDiscoveryResponse {
  /** False when no apikey is set on the server — UI should hide the search box. */
  configured: boolean;
  lists: MDBListListSummary[];
}

// A completed sync always has a non-empty status; the empty-string variant in
// UserCollectionSyncStatus only appears on un-synced rows.
export type UserCollectionSyncResultStatus = Exclude<UserCollectionSyncStatus, "">;

export interface UserCollectionSyncResult {
  status: UserCollectionSyncResultStatus;
  message: string;
  items_matched: number;
  items_unmatched: number;
  started_at: string;
  completed_at: string;
}

// Media Requests
export type RequestMediaType = "movie" | "series";
export type RequestSearchMediaType = RequestMediaType | "all";
export type MediaRequestStatus = "pending" | "approved" | "queued" | "downloading" | "completed";
export type MediaRequestOutcome = "active" | "declined" | "cancelled" | "failed";
export type RequestAvailability = "missing" | "available";
/** The one request state the server derives for users (v2 `state`). */
export type RequestUserState =
  | "pending"
  | "approved"
  | "processing"
  | "partially_available"
  | "available"
  | "declined"
  | "cancelled"
  | "failed";
export type RequestLimitMode = "inherit" | "custom" | "unlimited" | "blocked";
export type RequestApprovalMode = "inherit" | "manual" | "auto" | "blocked";

export interface RequestState {
  status?: MediaRequestStatus;
  requestable: boolean;
  reason?: string;
  request_id?: string;
  /** The viewer is notified when the title becomes available: they requested or follow it. */
  following?: boolean;
  /** The viewing profile made the active request, so there is nothing to follow. */
  requested_by_viewer?: boolean;
  /** User-facing state of the active request. */
  state?: RequestUserState;
  /** How far the active request's downloads are. Only the title detail carries it. */
  download?: RequestDownload;
}

/**
 * How far a request's downloads are, while its download server reports them:
 * for one server on a target, summed over its servers on a request.
 */
export interface RequestDownload {
  /**
   * queued, downloading, paused, stalled, importing or import_blocked. The
   * server may add phases; read one this client does not know as downloading.
   */
  phase: string;
  /** Rounded down; absent while the size is unknown. */
  percent?: number;
  bytes_total?: number;
  bytes_left?: number;
  /** Absent when the download server cannot tell. */
  estimated_completion_at?: string;
  /** Distinct downloads in flight; a season pack counts once. */
  downloads: number;
  /** When the server last heard from the download server. */
  updated_at: string;
}

export interface RequestMediaResult {
  media_type: RequestMediaType;
  tmdb_id: number;
  title: string;
  year?: number;
  overview?: string;
  poster_path?: string;
  backdrop_path?: string;
  release_date?: string;
  popularity?: number;
  vote_average?: number;
  availability: RequestAvailability;
  library_content_id?: string;
  request: RequestState;
  /**
   * The title is on the viewer's watchlist, as an entry for a title the
   * library doesn't have or as its library item. Absent from servers without
   * watchlist titles.
   */
  in_watchlist?: boolean;
}

export interface RequestMediaPage {
  page: number;
  total_pages: number;
  total_results: number;
  results: RequestMediaResult[];
}

export interface RequestMediaCastMember {
  name: string;
  character?: string;
  profile_path?: string;
  order: number;
}

export interface RequestMediaDetail {
  media_type: RequestMediaType;
  tmdb_id: number;
  imdb_id?: string;
  tvdb_id?: number;
  title: string;
  original_title?: string;
  tagline?: string;
  overview?: string;
  poster_path?: string;
  backdrop_path?: string;
  release_date?: string;
  year?: number;
  runtime?: number;
  genres?: string[];
  vote_average?: number;
  vote_count?: number;
  status?: string;
  homepage?: string;
  content_rating?: string;
  production_companies?: string[];
  number_of_seasons?: number;
  number_of_episodes?: number;
  first_air_date?: string;
  last_air_date?: string;
  networks?: string[];
  cast?: RequestMediaCastMember[];
  director?: string;
  creators?: string[];
  recommendations?: RequestMediaResult[];
  /** Series: the regular seasons with library availability and request coverage. */
  seasons?: RequestMediaSeason[];
  availability: RequestAvailability;
  library_content_id?: string;
  request: RequestState;
  /** The title is on the viewer's watchlist; see RequestMediaResult.in_watchlist. */
  in_watchlist?: boolean;
}

/** One regular season of a series, as the request detail reports it. */
export interface RequestMediaSeason {
  season_number: number;
  name?: string;
  /** YYYY-MM-DD; absent until TMDB dates the season. */
  air_date?: string;
  /** Episodes TMDB lists for the season, aired or not. */
  episode_count: number;
  poster_path?: string;
  /** Whether every aired episode is in the library. */
  availability: "missing" | "partial" | "available";
  /** The title's active request covers this season. */
  requested: boolean;
}

/** How far one requested season is, once the series is in the library. */
export interface RequestSeasonProgress {
  season_number: number;
  /** Aired episodes by the library's own metadata; 0 when it has no air dates yet. */
  episodes_aired: number;
  episodes_available: number;
}

export interface RequestDiscoverySection extends RequestMediaPage, SectionTitleKey {
  key: string;
  title: string;
  /**
   * The page to ask for next when a rating-restricted viewer's page read
   * several TMDB pages (page + 1 would repeat them). Absent when page + 1
   * applies, or when a restricted viewer has reached the end.
   */
  next_page?: number;
}

/** One row of the Discover layout, in page order. */
export interface RequestDiscoverRowRef extends SectionTitleKey {
  key: string;
  /**
   * tmdb_chart, tmdb_discover, tmdb_list or mdblist for a row of titles;
   * studios, networks or genres for a brand row. The server may add more.
   */
  type: string;
  title: string;
}

/** The Discover page: every row in order, and each title row's first page. */
export interface RequestDiscoverLayout {
  rows: RequestDiscoverRowRef[];
  sections: RequestDiscoverySection[];
}

export interface DiscoverBrandCard {
  tmdb_id?: number;
  slug: string;
  display_name: string;
  logo_url?: string | null;
  gradient_from?: string;
  gradient_to?: string;
  series_supported?: boolean;
}

export interface DiscoverStudiosResponse {
  studios: DiscoverBrandCard[];
}

export interface DiscoverNetworksResponse {
  networks: DiscoverBrandCard[];
}

export interface DiscoverGenresResponse {
  genres: DiscoverBrandCard[];
}

export type DiscoverBrowseKind = "studio" | "network" | "genre";

export interface DiscoverBrowseResponse {
  kind: DiscoverBrowseKind;
  slug: string;
  display_name: string;
  logo_url?: string | null;
  media_type: RequestMediaType;
  sort: "popularity" | "vote_average" | "release_date";
  page: number;
  total_pages: number;
  results: RequestMediaResult[];
}

export type RequestVersion = "standard" | "uhd" | "both";

export interface RequestCopyProfile {
  version: "standard" | "uhd";
  editable: boolean;
  label?: string;
  selected_by?: "requester" | "approver";
}

export interface RequestVersionOffer {
  available_seasons?: number[];
  profiles?: RequestCopyProfile[];
  version: RequestVersion;
  offer: string;
  requires_approval: boolean;
  includes?: string[];
  options: RequestOption[];
}

/** The result ID is opaque. Only the label and companion labels are display text. */
export type RequestResultOffer = V2Components["schemas"]["RequestResultOffer"];

export interface RequestSelection {
  id: string;
  version: RequestVersion | "automatic";
  result_labels?: string[];
  status: string;
  seasons?: number[];
  requested_by_viewer: boolean;
  following: boolean;
  can_cancel: boolean;
}

export interface RequestOptionOffer {
  upgrade?: boolean;
  selections?: RequestSelection[];
  profiles?: RequestCopyProfile[];
  automatic_unavailable?: boolean;
  versions?: RequestVersionOffer[];
  result_offers?: RequestResultOffer[];
  result_labels?: string[];
  requested_version?: RequestVersion;
  included_versions?: string[];
  /** Snapshot the approver is confirming, including read-only selections. */
  saved?: RequestOptionChoice[];
  review_required?: boolean;
  requester_reselection_required?: boolean;
  offer: string;
  options: RequestOption[];
}

export interface RequestOption {
  single_profile?: boolean;
  version?: "standard" | "uhd";
  /** Opaque and scoped to one destination within this offer. */
  key: string;
  label: string;
  destination?: string;
  default?: string;
  choices: { value: string; label: string }[];
}

export interface RequestOptionsToSend {
  intent?: { version: 1; selection: RequestVersion; offer: string };
  result_intent?: V2Components["schemas"]["RequestResultIntent"];
  options: Record<string, string>;
  options_offer: string;
}

export interface RequestOptionChoice {
  quality_profile?: boolean;
  version?: "standard" | "uhd";
  label: string;
  value_label: string;
  destination?: string;
  by_admin?: boolean;
}

export interface CreateMediaRequestInput extends Partial<RequestOptionsToSend> {
  media_type: RequestMediaType;
  tmdb_id: number;
  tvdb_id?: number;
  imdb_id?: string;
  title: string;
  year?: number;
  overview?: string;
  poster_path?: string;
  backdrop_path?: string;
  /** Series only: the seasons to request. Omitted: every aired season not yet in the library. */
  seasons?: number[];
}

/** The download server details (integration_*, instance_name, route_name, external_*, last_error) reach admins only. */
export interface RequestTarget {
  can_close?: boolean;
  attempt?: number;
  closed?: boolean;
  id: number;
  request_id: string;
  integration_id?: string;
  integration_kind?: string;
  instance_name?: string;
  /** The routing rule that sent this target to its server, as named when it was sent. */
  route_name?: string;
  quality: "" | "1080p" | "2160p";
  variant?: string;
  /** Admin only. Absent for legacy targets and scoped monitoring. */
  dispatch?: string;
  /** Delivery of this version does not block the rest of the request. */
  optional?: boolean;
  /** Per-copy catalog match on legacy requests with more than one target. */
  library_verified?: boolean;
  is_anime: boolean;
  external_id?: string;
  external_status?: string;
  status: MediaRequestStatus | "failed";
  last_error?: string;
  download?: RequestDownload;
  created_at: string;
  updated_at: string;
}

/** integration_kind, external_id, external_status and last_error reach admins only. */
export interface MediaRequest {
  result_labels?: string[];
  requested_version?: RequestVersion;
  included_versions?: string[];
  options?: RequestOptionChoice[];
  can_withdraw_prepared?: boolean;
  can_retry_required?: boolean;
  can_close?: boolean;
  id: string;
  provider: string;
  media_type: RequestMediaType;
  tmdb_id: number;
  tvdb_id?: number;
  imdb_id?: string;
  title: string;
  year?: number;
  overview?: string;
  poster_path?: string;
  backdrop_path?: string;
  status: MediaRequestStatus;
  outcome: MediaRequestOutcome;
  /** The one state to show users; derived by the server from status, outcome and library presence. */
  state?: RequestUserState;
  /** Why the request was declined or cancelled, when a reason was given. */
  outcome_reason?: string;
  requested_by_app?: string;
  requested_by_user_id?: number;
  requested_by_profile_id?: string;
  is_anime?: boolean;
  /** Series: the requested seasons; empty means the whole series. */
  seasons?: number[];
  /** Series season requests: each requested season's episodes, once the series is in the library. */
  season_progress?: RequestSeasonProgress[];
  targets?: RequestTarget[];
  /** Over every server of the request: the phase that needs the most attention, the latest estimate. */
  download?: RequestDownload;
  integration_kind?: string;
  external_id?: string;
  external_status?: string;
  library_content_id?: string;
  last_error?: string;
  /**
   * What created the request: direct (the Request button) or watchlist
   * (adding the title to a watchlist). The server may add values.
   */
  source?: string;
  created_at: string;
  updated_at: string;
  approved_at?: string;
  completed_at?: string;
}

export interface MediaRequestsListResponse {
  requests: MediaRequest[];
}

export interface RequestFeatureStatus {
  requests_enabled: boolean;
}

export type RequestVersionRule = V2Components["schemas"]["RequestVersionRule"];
export type RequestVersionPolicy = V2Components["schemas"]["RequestVersionPolicy"];

export interface RequestSettings {
  version_policy?: RequestVersionPolicy;
  /** Validator captured when this editor representation was loaded. */
  etag?: string;
  requests_enabled: boolean;
  global_max_requests: number;
  global_window_days: number;
  global_auto_approval_enabled: boolean;
  force_dual_quality: boolean;
  /**
   * Adding a title the library doesn't have to a watchlist also requests it.
   * Absent from servers that predate it; left out of an update, the stored
   * value is kept.
   */
  watchlist_requests?: boolean;
  updated_at: string;
}

export interface RequestUserLimit {
  version_policy?: RequestVersionPolicy;
  /** Validator captured when this editor representation was loaded. */
  etag?: string;
  user_id: number;
  limit_mode: RequestLimitMode;
  max_requests?: number | null;
  window_days?: number | null;
  approval_mode: RequestApprovalMode;
  updated_at?: string;
}

export type RequestProfilePolicy = V2Components["schemas"]["RequestProfilePolicy"];

export interface RequestIntegration {
  profile_policies?: Record<string, RequestProfilePolicy>;
  /** Missing keys stay locked. An empty map explicitly clears all permissions. */
  request_options?: Record<string, string>;
  /** Validator captured when this editor representation was loaded. */
  etag?: string;
  id: string;
  name: string;
  enabled: boolean;
  base_url: string;
  api_key_ref?: string;
  has_api_key?: boolean;
  /** Stored provider identity, including when the installation is absent. */
  plugin_id?: string;
  capability_id?: string;
  installation_id?: number;
  supported_media_types?: string[];
  plugin_config?: Record<string, unknown>;
  last_check_at?: string | null;
  last_check_status?: string;
  last_check_error?: string;
  updated_at?: string;
}

export type RequestIntegrationOptions = Record<string, SchemaOption[]>;

export interface RequestIntegrationValidationError {
  error: "validation_failed";
  field_errors?: Record<string, string>;
  form_error?: string;
}

export interface LoadRequestIntegrationOptionsRequest {
  // Vestigial: the backend resolves the plugin via installation_id +
  // plugin_config and ignores this. Optional and no longer sent by the client.
  kind?: "radarr" | "sonarr";
  base_url: string;
  api_key_ref?: string;
  // For unsaved connections the host cannot backfill from a stored row, so the
  // body must carry enough to resolve the plugin (installation + capability +
  // arr-specific config) when testing the connection.
  capability_id?: string;
  installation_id?: number;
  plugin_config?: Record<string, unknown>;
}

export interface RequestIntegrationsResponse {
  integrations: RequestIntegration[];
}

// --- Autoscan v2 types (matched to autoscan.go handler DTOs) ---

export interface AutoscanSettings {
  enabled: boolean;
  default_poll_interval_seconds: number;
  debounce_seconds: number;
}

export interface AutoscanConnection {
  id: string;
  name: string;
  kind: string;
  base_url?: string;
  request_integration_id?: string | null;
  has_api_key: boolean;
}

export interface AutoscanConnectionInput {
  name: string;
  kind: string;
  base_url?: string;
  api_key_ref?: string;
  request_integration_id?: string | null;
}

export interface AutoscanConnectionsResponse {
  connections: AutoscanConnection[];
}

export interface AutoscanPathRewrite {
  from: string;
  to: string;
}

export type AutoscanDeliveryMode = "poll" | "webhook";

export type AutoscanWebhookProvider = "auto" | "sonarr" | "radarr";

export interface AutoscanSource {
  id: string;
  plugin_id: string;
  capability_id: string;
  connection_id: string | null;
  enabled: boolean;
  delivery_mode: AutoscanDeliveryMode;
  poll_interval_seconds: number | null;
  last_run_at: string | null;
  last_error: string | null;
  path_rewrites: AutoscanPathRewrite[];
  source_config: Record<string, string>;
  label: string;
  webhook_configured: boolean;
  webhook_url?: string;
  webhook_secret_suffix?: string;
  webhook_last_received_at?: string;
  webhook_last_error_at?: string;
  webhook_last_error_message?: string;
}

export interface AutoscanSourceInput {
  connection_id: string | null;
  enabled: boolean;
  delivery_mode?: AutoscanDeliveryMode;
  poll_interval_seconds: number | null;
  path_rewrites?: AutoscanPathRewrite[];
  source_config?: Record<string, string>;
  label?: string;
}

export interface AutoscanSourcesResponse {
  sources: AutoscanSource[];
}

/** Whether a scan source needs upstream credentials to reach its provider. */
export type AutoscanConnectionRequirement = "none" | "optional" | "required";

/**
 * The setup contract for one scan source, declared by its plugin manifest and
 * resolved host-side. The Add-source flow builds its steps from this rather
 * than branching on plugin ids, so a new plugin configures itself.
 *
 * The host always populates this, substituting defaults (poll + optional
 * connection) for capabilities that declare nothing.
 */
export interface AutoscanScanSourceDescriptor {
  delivery_modes: AutoscanDeliveryMode[];
  connection: AutoscanConnectionRequirement;
  connection_kinds?: string[];
  /** Plugin already emits Silo-native paths, so path rewrites can be skipped. */
  emits_native_paths?: boolean;
  summary?: string;
  icon_url?: string;
  /** Per-source config fields, rendered by the shared plugin SchemaForm. */
  config_form?: PluginAdminForm;
}

export interface AutoscanAvailableSource {
  plugin_id: string;
  capability_id: string;
  display_name: string;
  description?: string;
  /** Optional: an older server omits it, and descriptorFor falls back. */
  descriptor?: AutoscanScanSourceDescriptor;
}

export interface AutoscanAvailableSourcesResponse {
  plugins: AutoscanAvailableSource[];
}

export interface AutoscanSourceCreateInput {
  plugin_id: string;
  capability_id: string;
  connection_id?: string | null;
  enabled: boolean;
  delivery_mode?: AutoscanDeliveryMode;
  poll_interval_seconds?: number | null;
  path_rewrites: AutoscanPathRewrite[];
  source_config?: Record<string, string>;
  label?: string;
}

export interface AutoscanConnectionTestInput {
  connection_id?: string;
  base_url?: string;
  api_key_ref?: string;
  request_integration_id?: string | null;
}

export interface AutoscanConnectionTestResult {
  ok: boolean;
  version?: string;
  error?: string;
}

export interface AutoscanProposedRewrite {
  from: string;
  to: string;
  match_depth: number;
}

export interface AutoscanAmbiguousRoot {
  root: string;
  candidates: string[];
}

export interface AutoscanRewriteSuggestions {
  proposed: AutoscanProposedRewrite[];
  unmatched: string[];
  ambiguous: AutoscanAmbiguousRoot[];
  covered: string[];
}

export interface AutoscanStatusSource {
  id: string;
  plugin_id: string;
  capability_id: string;
  connection_id: string | null;
  enabled: boolean;
  label: string;
  last_run_at: string | null;
  last_error: string | null;
}

export interface AutoscanRunningPoll {
  id: string | number;
  source_id: string | null;
  plugin_id: string;
  capability_id: string;
  started_at: string;
  elapsed_ms: number;
  marker_before?: string;
}

export interface AutoscanStatus {
  enabled: boolean;
  sources: AutoscanStatusSource[];
  running_polls: AutoscanRunningPoll[];
  active_scans: number;
  accepted_scans: number;
  running_scans: number;
  latest_event_at?: string;
}

export type AutoscanEventStatus = "running" | "success" | "error" | "unresolved";

/** Outcome counters of a completed autoscan scan run. */
export interface AutoscanScanResult {
  new: number;
  updated: number;
  unchanged: number;
  missing: number;
  missing_skipped_protected: number;
  files_deleted: number;
  items_deleted: number;
  memberships_removed: number;
  errors: number;
  /** Non-zero when the run did not scan because an overlapping scan was in progress. */
  skipped: number;
}

export type AutoscanChangeOutcome =
  | "queued"
  | "joined"
  | "suppressed"
  | "unresolved"
  | "ignored"
  | "error";

/** One change an autoscan event received and what the host did with it. */
export interface AutoscanEventChange {
  source_path: string;
  rewritten_path: string;
  scope?: string;
  /** A known outcome, or the raw value a newer server sent. */
  outcome: AutoscanChangeOutcome | (string & {});
  reason?: string;
  detail?: string;
  library_id?: number;
  target_mode?: string;
  target_path?: string;
  scan_run_id?: string;
}

export interface AutoscanEventScanRun {
  id: string;
  library_id: number;
  mode: "library" | "subtree" | "file";
  path?: string;
  trigger: string;
  status: "accepted" | "running" | "completed" | "failed" | "cancelled";
  requested_at?: string;
  started_at?: string;
  completed_at?: string;
  error_message?: string;
  result?: AutoscanScanResult;
}

export interface AutoscanEvent {
  id: number;
  source_id: string | null;
  plugin_id: string;
  capability_id: string;
  started_at: string;
  completed_at: string;
  duration_ms: number;
  status: AutoscanEventStatus;
  delivery_mode?: AutoscanDeliveryMode;
  provider_event_type?: string;
  changes_returned: number;
  changes_resolved: number;
  targets_claimed: number;
  scans_created: number;
  scans_reused: number;
  scans_suppressed: number;
  error_message?: string;
  scan_runs: AutoscanEventScanRun[];
  changes: AutoscanEventChange[];
  changes_truncated: boolean;
}

export interface AutoscanEventsResponse {
  events: AutoscanEvent[];
  total: number;
  limit: number;
  offset: number;
}

export type AutoscanScanStatus = "accepted" | "running" | "completed" | "failed" | "cancelled";

export interface AutoscanScan {
  id: string;
  library_id: number;
  mode: "library" | "subtree" | "file";
  path?: string;
  trigger: string;
  status: AutoscanScanStatus;
  error_message?: string;
  requested_at?: string;
  started_at?: string;
  completed_at?: string;
  autoscan_event_id?: number;
  source_id?: string;
  plugin_id?: string;
  capability_id?: string;
  event_status?: AutoscanEventStatus;
  event_completed_at?: string;
  result?: AutoscanScanResult;
}

export interface AutoscanScansResponse {
  scans: AutoscanScan[];
  total: number;
  limit: number;
  offset: number;
}

export interface RequestListParams {
  status?: MediaRequestStatus | "all";
  outcome?: MediaRequestOutcome | "all";
  limit?: number;
  offset?: number;
}

// Admin
export interface AccessGroup {
  id: number;
  name: string;
  description: string;
  library_ids: number[] | null;
  max_playback_quality: string;
  download_allowed: boolean;
  download_transcode_allowed: boolean;
  transcode_allowed: boolean;
  audio_transcode_allowed: boolean;
  max_streams: number;
  max_transcodes: number;
  max_remote_stream_bitrate_kbps: number;
  max_local_stream_bitrate_kbps: number;
  /** Household profiles each member account may have, unless it overrides it. */
  max_profiles: number;
  allowed_permissions: string[] | null;
  requests_allowed: boolean;
  is_default: boolean;
  member_count: number;
  created_at: string;
  updated_at: string;
}

export interface AccessGroupInput {
  name?: string;
  description?: string;
  library_ids?: number[] | null;
  max_playback_quality?: string;
  download_allowed?: boolean;
  download_transcode_allowed?: boolean;
  transcode_allowed?: boolean;
  audio_transcode_allowed?: boolean;
  max_streams?: number;
  max_transcodes?: number;
  max_remote_stream_bitrate_kbps?: number;
  max_local_stream_bitrate_kbps?: number;
  max_profiles?: number;
  allowed_permissions?: string[] | null;
  requests_allowed?: boolean;
  is_default?: boolean;
}

// Stored per-user policy overrides are nullable: null means the field is
// inherited from the access group. effective_policy carries the resolved
// values the server enforces.
export interface AdminUserEffectivePolicy {
  library_ids: number[] | null;
  max_playback_quality: string;
  max_streams: number;
  max_transcodes: number;
  max_remote_stream_bitrate_kbps: number;
  max_local_stream_bitrate_kbps: number;
  max_profiles: number;
  transcode_allowed: boolean;
  audio_transcode_allowed: boolean;
  download_allowed: boolean;
  download_transcode_allowed: boolean;
  requests_allowed: boolean;
  permissions: string[];
}

// The built-in layer an ungrouped account resolves its unset policy fields to
// (GET /api/v2/admin/users/policy-defaults).
export type AdminPolicyDefaultLayer = Omit<AdminUserEffectivePolicy, "permissions">;
export interface AdminPolicyDefaults {
  admin: AdminPolicyDefaultLayer;
  ungrouped: AdminPolicyDefaultLayer;
}

export interface AdminUser {
  id: number;
  username: string;
  email: string;
  role: string;
  permissions: string[];
  enabled: boolean;
  library_ids: number[] | null;
  access_group_id: number | null;
  max_playback_quality: string | null;
  max_streams: number | null;
  max_transcodes: number | null;
  max_remote_stream_bitrate_kbps: number | null;
  max_local_stream_bitrate_kbps: number | null;
  transcode_allowed: boolean | null;
  audio_transcode_allowed: boolean | null;
  max_profiles: number | null;
  download_allowed: boolean | null;
  download_transcode_allowed: boolean | null;
  requests_allowed: boolean | null;
  /** Signs in with a local password; false when an external provider manages sign-in. */
  password_login: boolean;
  /** Holds a temporary password it must replace at its next sign-in. */
  password_change_required: boolean;
  /** The server Owner: only the Owner may change this account. */
  is_owner: boolean;
  /**
   * A break-glass admin keeps local password sign-in while the server turns
   * it off (auth.local_password_login).
   */
  break_glass: boolean;
  /**
   * The server lets the account sign in with a local password now, by password
   * sign-in's server-and-account-state rule: a sign-in link can be made for it.
   */
  local_password_allowed: boolean;
  effective_policy: AdminUserEffectivePolicy;
  created_at: string;
  updated_at: string;
  last_active_at?: string;
}

// Policy fields left undefined at create inherit from the access group.
export interface CreateUserRequest {
  username: string;
  email: string;
  password: string;
  /** The password is temporary: the account must replace it at its first sign-in. */
  require_password_change?: boolean;
  role: string;
  permissions?: string[];
  create_default_profile?: boolean;
  default_profile_name?: string;
  /** The account's access group; omitted, a regular account joins the default group. */
  access_group_id?: number | null;
  library_ids?: number[] | null;
  max_playback_quality?: string;
  max_streams?: number;
  max_transcodes?: number;
  max_remote_stream_bitrate_kbps?: number;
  max_local_stream_bitrate_kbps?: number;
  transcode_allowed?: boolean;
  audio_transcode_allowed?: boolean;
  max_profiles?: number;
  download_allowed?: boolean;
  download_transcode_allowed?: boolean;
  requests_allowed?: boolean;
}

// Policy fields are tri-state on update: absent leaves the stored value
// alone, an explicit null clears the override back to inherit, and a value
// stores an explicit override.
export interface UpdateUserRequest {
  username?: string;
  email?: string;
  password?: string;
  /** Only with password: make it temporary, replaced at the next sign-in. */
  require_password_change?: boolean;
  /** Admin accounts only; only the server Owner may set or clear it. */
  break_glass?: boolean;
  role?: string;
  permissions?: string[];
  enabled?: boolean;
  library_ids?: number[] | null;
  access_group_id?: number | null;
  max_playback_quality?: string | null;
  max_streams?: number | null;
  max_transcodes?: number | null;
  max_remote_stream_bitrate_kbps?: number | null;
  max_local_stream_bitrate_kbps?: number | null;
  transcode_allowed?: boolean | null;
  audio_transcode_allowed?: boolean | null;
  max_profiles?: number | null;
  download_allowed?: boolean | null;
  download_transcode_allowed?: boolean | null;
  requests_allowed?: boolean | null;
}

export interface AdminStats {
  total_items: number;
  total_files: number;
  total_users: number;
  total_movies: number;
  total_movie_files?: number;
  total_shows: number;
  total_show_files?: number;
  /** Movies and series that carry an advisory age. */
  advisory_titles?: number;
  active_streams: number;
  total_storage_bytes: number;
  /**
   * One entry per watch provider, ordered by `provider`. Covers every provider
   * registered on the server — including ones a plugin contributes at runtime,
   * which appear with zeros — plus any provider that still has stored activity
   * after its plugin was removed (`registered: false`).
   */
  watch_providers: WatchProviderStats[];
}

export interface WatchProviderStats {
  provider: string;
  display_name: string;
  registered: boolean;
  scrobbling: boolean;
  exporting: boolean;
  connected_profiles: number;
  enabled_profiles: number;
  export_enabled_profiles: number;
  scrobble_enabled_profiles: number;
  last_sync_completed_at?: string;
  sync_runs_24h: number;
  sync_errors_24h: number;
  imported_watched_24h: number;
  imported_progress_24h: number;
  exported_watched_24h: number;
  pending_exports: number;
  failed_exports: number;
  open_scrobbles: number;
  scrobbles_24h: number;
}

export interface AdminSession {
  session_id: string;
  user_id: number;
  username: string;
  profile_id: string;
  profile_name?: string;
  media_file_id: number;
  requested_media_file_id: number;
  /** Catalog content id of what is playing: the episode for an episode. */
  media_item_id?: string;
  /** Episode or item title, as admin playback history names it. */
  media_title: string;
  /** `episode`, or the catalog item type. */
  media_type: string;
  /** Series title for an episode; absent otherwise. */
  series_title?: string;
  season_number?: number | null;
  episode_number?: number | null;
  poster_url?: string;
  play_method: string;
  reporting_node: string;
  node_display_name?: string;
  file_duration: number | null;
  started_at: string;
  updated_at: string;
  position_seconds: number;
  /** When position_seconds was observed; absent when the server does not know. */
  position_updated_at?: string;
  is_paused: boolean;
  /** Number of the session's last lifecycle transition; absent before lifecycle numbers existed. */
  lifecycle_seq?: number | null;
  has_playback_control?: boolean;
  client_ip?: string;
  /** Server classification used to select the local or remote stream bitrate policy. */
  stream_location?: "local" | "remote";
  client_name?: string;
  client_version?: string;
  client_build?: string;
  client_channel?: string;
  client_label?: string;
  client_label_full?: string;
  client_user_agent?: string;
  /** Device the client declared when playback started; absent when none was. */
  device_id?: string;
  /** Platform the client declared; never derived from the user agent. */
  device_platform?: string;
  audio_track_index: number;
  transcode_audio: boolean;
  stream_bitrate_kbps: number | null;
  target_resolution?: string;
  target_video_codec?: string;
  target_audio_codec?: string;
  /** Channel count the transcode actually encodes. Absent when the reporting
   * node did not know it — render the target codec with no channel layout
   * rather than falling back to `source_audio_channels`. */
  target_audio_channels?: number | null;
  target_bitrate_kbps: number | null;
  transcode_hw_accel?: string;
  tone_map_mode?: string;
  source_container?: string;
  output_container?: string;
  output_protocol?: string;
  source_bitrate_kbps: number | null;
  source_video_codec?: string;
  source_video_resolution?: string;
  source_video_height?: number;
  source_audio_codec?: string;
  source_audio_channels: number | null;
  source_audio_language?: string;
  source_audio_title?: string;
  source_audio_layout?: string;
  requested_video_codec?: string;
  requested_video_resolution?: string;
  video_decision?: string;
  audio_decision?: string;
  /** Server-computed activity bucket: direct | remux | direct_stream | transcode.
   * Absent when the per-stream decisions are unknown. */
  effective_play_method?: string;
  /** Why the route converts or repackages the file, video causes first.
   * Absent for direct play, older servers, and Jellyfin-protocol sessions. */
  adaptation_reasons?: string[];
  /** Server-side identification of Jellyfin-ecosystem clients (the JF pill). */
  is_jellyfin_client?: boolean;
  /** Resolved playback workload and route. Node IDs/names are omitted when
   * that phase runs on the integrated API process (or direct play has no
   * executor). */
  /** Empty means default network; absent means unknown (older session). */
  routing_network_provider?: string;
  routing_workload?: string;
  routing_execution?: string;
  routing_execution_node_id?: number;
  routing_execution_node_name?: string;
  routing_egress?: string;
  routing_egress_node_id?: number;
  routing_egress_node_name?: string;
}

export interface OperationalLogEntry {
  id: number;
  timestamp: string;
  level: string;
  component: string;
  message: string;
  request_id?: string;
  user_id?: number | null;
  session_id?: string;
  playback_session_id?: string;
  client_ip?: string;
  node_id?: string;
  attrs?: Record<string, unknown>;
}

export interface AuditLogEntry {
  action?: string;
  target_type?: string;
  target_id?: string;
  changes?: { field: string; before?: string; after?: string }[];
  id: number;
  timestamp: string;
  client_ip: string;
  user_id?: number | null;
  impersonator_user_id?: number | null;
  session_id?: string;
  playback_session_id?: string;
  request_id?: string;
  node_id?: string;
  method: string;
  path: string;
  path_pattern?: string;
  status_code: number;
  user_agent?: string;
  duration_ms: number;
}

export interface OperationalLogListResponse {
  entries: OperationalLogEntry[];
  next_cursor?: string;
}

export interface AuditLogListResponse {
  entries: AuditLogEntry[];
  next_cursor?: string;
}

export type DiagnosticAvailabilityStatus = "available" | "disabled" | "storage_unavailable";

export interface DiagnosticStatus {
  status: DiagnosticAvailabilityStatus;
  server_instance_id: string;
  accepted_schema_versions: number[];
  max_bundle_bytes: number;
  max_manifest_bytes: number;
  retention_days: number;
  consent_notice_version: number;
}

export type DiagnosticReportState = "receiving" | "ready" | "failed";
export type DiagnosticReportType =
  | "crash"
  | "anr"
  | "native_crash"
  | "hang"
  | "abnormal_exit"
  | "manual";
export type DiagnosticPlatform = "android" | "android-tv" | "ios" | "tvos" | "roku";

export interface ClientDiagnosticManifest {
  schema_version: number;
  report: {
    type: DiagnosticReportType;
    captured_at: string;
    capture_session_id: string;
    app_version: string;
    app_build: string;
    platform: DiagnosticPlatform;
    os_version: string;
    profile_id?: string;
    occurrence_count?: number;
    [key: string]: unknown;
  };
  destination: {
    server_instance_id: string;
    [key: string]: unknown;
  };
  consent: {
    mode: "prompt" | "always" | "manual";
    notice_version: number;
    [key: string]: unknown;
  };
  crash?: {
    summary: string;
    stack_excerpt?: string;
    thread?: string;
    foreground?: boolean;
    source: "ueh" | "exit_info" | "metrickit" | "exit_sentinel" | "watchdog";
    provenance: "pre_failure" | "post_restart" | "metric_reporting_period";
    occurred_at: string;
    [key: string]: unknown;
  };
  device_summary: {
    manufacturer: string;
    model: string;
    os: string;
    form_factor: string;
    [key: string]: unknown;
  };
  playback_session_ids: string[];
  log_summary: {
    lines: number;
    bytes_gz: number;
    dropped_lines: number;
    categories: string[];
    debug_logging: boolean;
    [key: string]: unknown;
  };
  archive: {
    entries: string[];
    bytes: number;
    uncompressed_bytes: number;
    sha256: string;
    [key: string]: unknown;
  };
  [key: string]: unknown;
}

// DiagnosticReportSummary is the shape returned by the admin list endpoint,
// which omits the full manifest JSONB for cheap paging. `app_build` is projected
// out of the manifest server-side so rows can still show the build number.
export interface DiagnosticReportSummary {
  id: string;
  short_id: string;
  user_id: string | number; // v2 uses opaque strings; bridge fixtures may still supply numbers.
  profile_id?: string;
  state: DiagnosticReportState;
  captured_at: string;
  received_at: string;
  report_type: DiagnosticReportType;
  platform: DiagnosticPlatform;
  app_version: string;
  app_build: string;
  crash_summary?: string;
  playback_session_ids: string[];
  blob_bucket?: string;
  blob_key?: string;
  blob_bytes?: number;
  uncompressed_bytes?: number;
  blob_sha256?: string;
}

// DiagnosticReport is the full detail shape (GetByID), which additionally
// includes the parsed manifest for the detail pane.
export interface DiagnosticReport extends DiagnosticReportSummary {
  manifest: ClientDiagnosticManifest;
}

export interface DiagnosticReportListResponse {
  reports: DiagnosticReportSummary[];
  next_cursor?: string;
}

export interface DiagnosticDownloadResponse {
  download_url: string;
  expires_at: string;
}

export type AdminLogStream = "app" | "audit";

export interface AdminLogSnapshotMessage {
  type: "snapshot";
  stream: AdminLogStream;
  entries: OperationalLogEntry[] | AuditLogEntry[];
  next_cursor?: string;
}

export interface AdminLogAppendMessage {
  type: "append";
  stream: AdminLogStream;
  entry: OperationalLogEntry | AuditLogEntry;
}

export interface AdminLogErrorMessage {
  type: "error";
  stream: AdminLogStream;
  code: string;
  message: string;
}

export type EventChannel =
  | "catalog"
  | "jobs"
  | "sessions"
  | "tasks"
  | "scans"
  | "history_import"
  | "user_state"
  // Per-account settings changed somewhere (another device, or an admin
  // editing this account). Identity only, never a value — see
  // useSettingValuesRealtime.
  | "user_settings"
  | "settings"
  | "notifications"
  // Admin-only changes to the offline-download preparation queue.
  | "download_preparations"
  // Admin-only download.changed for managed device downloads.
  | "downloads";

export interface NotificationReasonFlags {
  // episode.available reasons
  favorite?: boolean;
  watchlist?: boolean;
  continue_watching?: boolean;
  next_up?: boolean;
  // request.* operational payload (title/year/reason ride on
  // request.approved / request.declined, which have no catalog item yet).
  // watchlist.available carries tmdb_id and media_type ("movie" | "series").
  request_id?: string;
  tmdb_id?: number;
  media_type?: string;
  title?: string;
  year?: number;
  reason?: string;
  /** request.fulfilled sent to a profile that followed the title, not requested it. */
  follower?: boolean;
  // issue.resolved / issue.dismissed / issue.reply: the report it is about.
  // title, the season and episode, and note are present only while the
  // recipient can still open the title.
  activity_id?: string;
  issue_id?: string;
  report_id?: string;
  category?: string;
  target_kind?: string;
  season_number?: number;
  episode_number?: number;
  episode_title?: string;
  note?: string;
}

export interface AppNotification {
  id: string;
  type: string;
  profile_id: string;
  library_id?: number;
  series_id?: string;
  episode_id?: string;
  series_title?: string;
  episode_title?: string;
  season_number?: number;
  episode_number?: number;
  poster_path?: string;
  poster_url?: string;
  poster_thumbhash?: string;
  reason_flags: NotificationReasonFlags;
  created_at: string;
  read_at: string | null;
}

export interface NotificationListResponse {
  notifications: AppNotification[];
  next_cursor?: string;
}

export interface NotificationSyncResponse {
  notifications: AppNotification[];
  next_cursor?: string;
  unread_count: number;
}

export interface NotificationUnreadCountResponse {
  count: number;
}

export interface NotificationPreferences {
  profile_id: string;
  enabled: boolean;
  notify_next_up: boolean;
}

export interface NotificationReadEventPayload {
  profile_id: string;
  id?: string;
  all?: boolean;
}

export type NotificationWebhookType = "discord" | "generic";

export interface NotificationWebhook {
  etag?: string;
  id: string;
  name: string;
  type: NotificationWebhookType;
  url_host: string;
  enabled: boolean;
  notify_next_up: boolean;
  notify_requests: boolean;
  consecutive_failures: number;
  disabled_reason: string | null;
  last_success_at: string | null;
  last_failure_at: string | null;
  last_failure_status: number | null;
  last_failure_message: string | null;
  /** Present only in create / rotate-secret responses; shown exactly once. */
  signing_secret?: string;
}

export interface NotificationWebhookInput {
  name?: string;
  url?: string;
  type?: NotificationWebhookType;
  enabled?: boolean;
  notify_next_up?: boolean;
  notify_requests?: boolean;
}

export interface NotificationWebhookTestResult {
  ok: boolean;
  http_status?: number;
  duration_ms: number;
  message?: string;
}

/** Admin-owned broadcast destination ("community channel"). */
export interface ServerNotificationChannel {
  id: string;
  name: string;
  type: NotificationWebhookType;
  url_host: string;
  enabled: boolean;
  notify_new_movies: boolean;
  notify_new_episodes: boolean;
  notify_new_audiobooks: boolean;
  notify_new_ebooks: boolean;
  notify_request_submitted: boolean;
  notify_request_approved: boolean;
  notify_request_declined: boolean;
  notify_request_fulfilled: boolean;
  consecutive_failures: number;
  disabled_reason: string | null;
  last_success_at: string | null;
  last_failure_at: string | null;
  last_failure_status: number | null;
  last_failure_message: string | null;
  created_at: string;
  /** Present only in create / rotate-secret responses; shown exactly once. */
  signing_secret?: string;
}

export interface ServerNotificationChannelInput {
  name?: string;
  url?: string;
  type?: NotificationWebhookType;
  enabled?: boolean;
  notify_new_movies?: boolean;
  notify_new_episodes?: boolean;
  notify_new_audiobooks?: boolean;
  notify_new_ebooks?: boolean;
  notify_request_submitted?: boolean;
  notify_request_approved?: boolean;
  notify_request_declined?: boolean;
  notify_request_fulfilled?: boolean;
}

/** An account-level digest channel (email, Discord DMs). */
export interface NotificationAccountChannelCapability {
  available: boolean;
  modes: string[];
  digest_hour: number;
}

export interface NotificationCapability {
  in_app: { enabled: boolean };
  apple_push: { available: boolean; provider: string; supported_modes: string[] };
  android_push: { available: boolean; provider: string; supported_modes: string[] };
  web_push: { available: boolean; public_key?: string };
  webhooks: { available: boolean; max_per_profile: number; supported_types: string[] };
  email: NotificationAccountChannelCapability;
  discord: NotificationAccountChannelCapability;
}

export type NotificationChannelMode =
  | "off"
  | "per_episode"
  | "daily_digest"
  | "per_episode_and_digest";
export type NotificationEmailMode = NotificationChannelMode;
export type NotificationDiscordMode = NotificationChannelMode;

/**
 * Profile-scoped email channel state. Each profile verifies its own
 * destination address and receives nothing until it has one — there is no
 * account-email fallback.
 */
export interface NotificationEmailPreferences {
  mode: NotificationEmailMode;
  /** Verified destination; "" = none, channel inert. */
  custom_email: string;
  /** Address awaiting link-click verification. */
  pending_email: string;
  /** False for child profiles, which cannot set addresses. */
  can_edit_address: boolean;
}

/** PUT /notifications/email-preferences body: only the mode is writable. */
export interface NotificationEmailPreferencesUpdate {
  mode: NotificationEmailMode;
}

/** Account-level Discord DM channel: link state, mode, and delivery health. */
export interface NotificationDiscordPreferences {
  linked: boolean;
  discord_username?: string;
  mode: NotificationDiscordMode;
  /** Last DM delivery failure, surfaced as link health. Empty when healthy. */
  link_failure?: string;
}

export interface NotificationDiscordLinkInit {
  url: string;
}

export interface WebPushSubscriptionView {
  id: string;
  endpoint: string;
  device_name?: string;
  enabled: boolean;
  created_at: string;
  last_success_at: string | null;
  last_failure_at: string | null;
}

export interface EventsHelloMessage {
  type: "hello";
  schema_version: number;
  connection_id: string;
  available_channels: EventChannel[];
  /**
   * "none" when the connection already holds at least one subscription,
   * declared as ?channels= on the URL. "subscribe" when it still owes a
   * subscribe frame — including when it declared channels but none of them
   * resolved, since such a connection is subscribed to nothing and is closed
   * after the grace period like any other silent one.
   */
  required_action: "subscribe" | "none";
}

export interface EventsSubscribeMessage {
  type: "subscribe";
  request_id?: string;
  channels: EventChannel[];
}

export interface EventsRejectedChannel {
  channel: EventChannel;
  code: string;
  message: string;
}

export interface EventsSubscribedMessage {
  type: "subscribed";
  request_id?: string;
  channels: EventChannel[];
  rejected?: EventsRejectedChannel[];
}

export interface EventsSnapshotMessage<T = unknown> {
  type: "snapshot";
  channel: EventChannel;
  timestamp: string;
  data: T;
}

export interface EventsEventMessage<T = unknown> {
  type: "event";
  channel: EventChannel;
  event: string;
  event_id: string;
  timestamp: string;
  data: T;
}

export interface EventsErrorMessage {
  type: "error";
  code: string;
  message: string;
}

/**
 * The access the connection was opened under changed (access group,
 * permissions, playback quality, role, or profile verification). The server
 * closes the socket right after it with EVENTS_ACCESS_CHANGED_CLOSE_CODE.
 */
export interface EventsAccessChangedMessage {
  type: "access_changed";
}

export type EventsStreamMessage =
  | EventsHelloMessage
  | EventsSubscribedMessage
  | EventsSnapshotMessage
  | EventsEventMessage
  | EventsErrorMessage
  | EventsAccessChangedMessage;

export type AdminLogStreamMessage =
  | AdminLogSnapshotMessage
  | AdminLogAppendMessage
  | AdminLogErrorMessage;

export interface AdminPlaybackHistorySubtitle {
  track_id: string;
  language: string | null;
  codec: string | null;
  format: string | null;
  source: "embedded" | "external" | "downloaded";
  delivery: "burn_in" | "embedded" | "hls_rendition" | "sidecar";
  forced: boolean;
  hearing_impaired: boolean;
}

export interface AdminPlaybackHistoryItem {
  session_id: string;
  user_id: number;
  username: string;
  profile_id: string;
  profile_name: string;
  media_item_id: string;
  media_file_id: number;
  media_title: string;
  media_type: string;
  play_method: string;
  started_at: string;
  ended_at: string;
  /** Where the play ended, not how long it was watched. */
  end_position_seconds: number;
  duration_seconds: number | null;
  completed: boolean;
  /** Measured watch time; null for a play recorded before it was measured. */
  played_seconds: number | null;
  measured?: boolean;
  start_position_seconds?: number | null;
  paused_seconds?: number | null;
  measured_since?: string | null;
  measured_until?: string | null;
  client_ip?: string | null;
  device_id?: string | null;
  device_platform?: string | null;
  client_name?: string | null;
  client_version?: string | null;
  video_decision?: "direct" | "remux" | "transcode" | null;
  audio_decision?: "direct" | "remux" | "transcode" | null;
  end_reason?: "stopped" | "terminated" | "expired" | "aborted" | "replaced" | null;
  series_title: string;
  season_number: number | null;
  episode_number: number | null;
  subtitle?: AdminPlaybackHistorySubtitle | null;
  target_video_codec?: string | null;
  target_resolution?: string | null;
  target_audio_codec?: string | null;
  target_audio_channels?: number | null;
  output_container?: string | null;
  output_protocol?: string | null;
  target_bitrate_kbps?: number | null;
  transcode_hw_accel?: string | null;
  tone_map_mode?: string | null;
  adaptation_reasons?: string[];
  reporting_node?: string | null;
  stream_location?: "local" | "remote" | null;
  compat_origin?: boolean | null;
  is_jellyfin_client?: boolean;
  routing_execution?: string | null;
  routing_execution_node_id?: number | null;
  routing_execution_node_name?: string | null;
  routing_egress?: string | null;
  routing_egress_node_id?: number | null;
  routing_egress_node_name?: string | null;
  route_facts_recorded?: boolean;
  source_video_codec?: string | null;
  source_resolution?: string | null;
  source_audio_codec?: string | null;
  source_audio_channels?: number | null;
  source_container?: string | null;
  source_bitrate_kbps?: number | null;
  source_hdr?: boolean | null;
  source_video_range_type?: string | null;
  library_id?: number | null;
  library_name?: string | null;
}

export interface AdminUserProfile {
  id: string;
  name: string;
}

export interface AdminSettingEntry {
  key: string;
  value: string;
}

export interface AdminDeviceProfileSummary {
  profile_id: string;
  profile_name: string;
  override_count: number;
  last_updated: string;
}

/** One device the signed-in viewer watches on. */
export interface UserDevice {
  device_id: string;
  /** The name the device reports for itself. */
  device_name: string;
  /** The name the profile gave the device; absent when it has none. */
  custom_name?: string;
  device_platform: string;
  last_seen_at: string;
  profile_id: string;
  profile_name: string;
  /** True for the device this browser is. */
  is_current_device: boolean;
  /** How many settings this (profile, device) pair overrides. */
  changed_count: number;
}

export interface UserDeviceListResponse {
  devices: UserDevice[];
}

export interface AdminDeviceSummary {
  user_id: number;
  username: string;
  email: string;
  device_id: string;
  device_name: string;
  device_platform: string;
  override_count: number;
  profile_count: number;
  profiles: AdminDeviceProfileSummary[];
  last_updated: string;
}

export interface AdminDeviceDetail {
  connections?: V2Components["schemas"]["AdminDeviceConnection"][];
  user_id: number;
  username: string;
  email: string;
  device_id: string;
  device_name: string;
  device_platform: string;
  override_count: number;
  profile_count: number;
  profiles: AdminDeviceProfileSummary[];
  last_updated: string;
  settings: {
    user_id: number;
    profile_id: string;
    profile_name?: string;
    device_id: string;
    device_name: string;
    device_platform: string;
    key: string;
    value: string;
    updated_at: string;
  }[];
}

export interface UnmatchedFile {
  id: number;
  media_folder_id: number;
  file_path: string;
  file_size: number;
  container: string;
}

// Libraries
export interface Library {
  id: number;
  paths: string[];
  type: string;
  name: string;
  enabled: boolean;
  metadata_language: string;
  auto_translate_metadata: boolean;
  chapter_thumbnails_enabled: boolean;
  chapter_thumbnails_supported: boolean;
  intro_detection_enabled: boolean;
  /** Generate seek-bar previews for the library's video files. Absent from servers without seek previews. */
  trickplay_enabled?: boolean;
  /** Make previews with FFmpeg for files without a usable sidecar; false imports sidecars only. Absent from servers without sidecar import. */
  trickplay_generate?: boolean;
  /** The server can generate seek-bar previews (public asset storage is configured). Absent from servers without seek previews. */
  trickplay_supported?: boolean;
  /** Gather movies of one TMDB collection into a box set for movie pages and search. Absent from servers without box sets. */
  box_sets_enabled?: boolean;
  /** The fewest of a collection's movies that form a box set. */
  box_set_min_movies?: number;
  /** List matching box sets in search. */
  box_sets_in_search?: boolean;
  /** Allow-list of video kinds fetched during metadata refresh; empty disables. */
  trailer_kinds: string[];
  /**
   * The library's own real-time monitoring switch. It only takes effect while
   * the server-wide scanner.realtime_monitoring setting is on.
   */
  realtime_monitoring: boolean;
  /** tvdb, tmdb, or "" to follow the library's provider order for episodes. */
  episode_order_provider?: string;
  sort_order: number;
  poster_url?: string;
  last_scanned_at: string | null;
  scan_warning_code?: string | null;
  scan_warning_message?: string | null;
  scan_warning_at?: string | null;
}

export interface LibraryMountCheckRoot {
  path: string;
  reachable: boolean;
  error_code:
    | "not_found"
    | "permission_denied"
    | "not_directory"
    | "stat_failed"
    | "read_failed"
    | "probe_timeout"
    | null;
  error_message: string | null;
  suspect_empty: boolean;
}

export interface LibraryMountCheckResponse {
  status: "ok";
  library_id: number;
  library_name: string;
  healthy: boolean;
  checked_at: string;
  summary: string;
  roots: LibraryMountCheckRoot[];
}

export interface LibraryMetadataMatchQueueStatus {
  library_id: number;
  movie_count: number;
  series_count: number;
  raw_file_count: number;
  total_count: number;
  pending_count: number;
  parked_count: number;
}

export interface LibraryMetadataMatchFailureDetail {
  message?: string;
  decision?: {
    outcome: string;
    candidate_count: number;
    threshold: number;
    /** The rule behind a candidate_rejected outcome, such as "lone_candidate". */
    rejection?: string;
    /** The score that rule required, when the rule is a score bar. */
    required_score?: number;
    top_candidates?: Array<{
      title: string;
      matched_title?: string;
      year?: number;
      score: number;
      provider_ids?: Record<string, string>;
      sources?: string[];
      reasons?: string[];
    }>;
  };
  [key: string]: unknown;
}

export interface LibrarySkippedRoot {
  library_id: number;
  library_name: string;
  root_path: string;
  reason: string;
  sample_file_path: string;
  file_count: number;
  first_seen_at: string;
  last_seen_at: string;
}

export interface LibraryRootOverride {
  forced_type?: string;
  forced_title?: string;
  forced_year?: number;
  forced_tmdb_id?: string;
  forced_imdb_id?: string;
  forced_tvdb_id?: string;
  note?: string;
}

export interface LibraryRoot {
  library_id: number;
  library_name: string;
  root_path: string;
  state: "resolved" | "ambiguous";
  inferred_type: "movie" | "series" | string;
  type_confidence: "low" | "medium" | "high" | string;
  title: string;
  year: number;
  tmdb_id?: string;
  imdb_id?: string;
  tvdb_id?: string;
  observed_file_count: number;
  sample_file_path?: string;
  evidence_json?: Record<string, unknown>;
  override_source?: string;
  first_seen_at: string;
  last_seen_at: string;
  active_override?: LibraryRootOverride;
  /** Catalog item this group matched to, when known. */
  content_id?: string;
}

export interface UpsertLibraryRootOverrideRequest extends LibraryRootOverride {
  library_id: number;
  root_path: string;
}

export interface DeleteLibraryRootOverrideRequest {
  library_id: number;
  root_path: string;
}

export interface StaleMediaID {
  content_id: string;
  library_id: number;
  library_name: string;
  title: string;
  year: number;
  content_type: string;
  provider: string;
  provider_id: string;
  first_seen_at: string;
  last_seen_at: string;
}

export interface CreateLibraryRequest {
  providers?: SetLibraryChainRequest;
  paths: string[];
  type: string;
  name: string;
  enabled?: boolean;
  metadata_language?: string;
  auto_translate_metadata?: boolean;
  chapter_thumbnails_enabled?: boolean;
  intro_detection_enabled?: boolean;
  /** Sent only when it changes, so a server without seek previews never sees it. */
  trickplay_enabled?: boolean;
  /** Sent only when it changes, so a server without sidecar import never sees it. */
  trickplay_generate?: boolean;
  /** The box set settings are sent only when they change, like trickplay_enabled. */
  box_sets_enabled?: boolean;
  box_set_min_movies?: number;
  box_sets_in_search?: boolean;
  trailer_kinds?: string[];
  /** Omitted on create means on. */
  realtime_monitoring?: boolean;
  /** Update only, and sent only when it changes: tvdb, tmdb, or "" for the provider order. */
  episode_order_provider?: string;
}

/**
 * Effective real-time monitoring state of one library, from
 * getLibraryRealtimeMonitoring. The first four states are derived from
 * settings and report freshness; the rest come from a server node's report.
 */
export type LibraryRealtimeMonitoringState =
  | "server_disabled"
  | "library_disabled"
  | "monitoring_off"
  | "not_reporting"
  | "starting"
  | "monitoring"
  | "unsupported_filesystem"
  | "unsupported_platform"
  | "limit_reached"
  | "root_unavailable"
  | "error";

export interface LibraryRealtimeMonitoringEntry {
  library_id: number;
  /** The library's own switch. */
  enabled: boolean;
  state: LibraryRealtimeMonitoringState;
  /** "inotify", "fanotify", or empty. */
  backend: string;
  detail: string;
  directories: number;
  /** Present only with a fresh node report. */
  node_id?: string;
  updated_at?: string;
}

export interface LibraryRealtimeMonitoring {
  /** The server-wide scanner.realtime_monitoring setting. */
  server_enabled: boolean;
  libraries: LibraryRealtimeMonitoringEntry[];
}

export interface ScanRequest {
  library_id?: number;
  path?: string;
}

export interface ScanResponse {
  status: "accepted";
  mode: "library" | "subtree" | "file";
  library_id: number;
}

export interface CatalogPathRewrite {
  from: string;
  to: string;
}

export interface CatalogSeedExportRequest {
  library_ids?: number[];
}

export interface CatalogSeedExportResult {
  format_version: number;
  schema_version: number;
  libraries_exported: number;
  items_exported: number;
  cast_exported: number;
  crew_exported: number;
  seasons_exported: number;
  episodes_exported: number;
  files_exported: number;
  library_links_exported: number;
}

export interface CatalogSeedImportRequest {
  source: "local_path" | "export_job" | "bucket_artifact" | "remote_url";
  local_path?: string;
  export_job_id?: string;
  artifact_key?: string;
  remote_url?: string;
  conflict_mode: "skip_existing" | "overwrite_existing";
  path_rewrites: CatalogPathRewrite[];
}

export interface CatalogSeedImportSource {
  key: string;
  size_bytes: number;
  last_modified?: string;
}

export interface CatalogSeedImportSourcesResponse {
  sources: CatalogSeedImportSource[];
}

export interface CatalogSeedImportResponse {
  libraries_created: number;
  libraries_matched: number;
  items_created: number;
  items_updated: number;
  seasons_created: number;
  seasons_updated: number;
  episodes_created: number;
  episodes_updated: number;
  files_created: number;
  files_updated: number;
  links_created: number;
  credits_replaced: number;
  skipped: number;
  unmatched_roots?: string[];
}

export type AdminJobStatus = "queued" | "running" | "completed" | "failed" | "cancelled";

export type StorageTransitionPhase =
  | "queued"
  | "checking_target"
  | "copying"
  | "verifying"
  | "committing"
  | "restart_pending"
  | "completed"
  | "failed"
  | "canceled";

export type StorageTransitionFailureCategory =
  | "preparation_failed"
  | "target_check_failed"
  | "copy_failed"
  | "verification_failed"
  | "commit_failed"
  | "unknown";

export interface StorageTransitionJobResult {
  manual_restart_required?: boolean;
  phase?: StorageTransitionPhase;
  verified_objects?: number;
  failure_category?: StorageTransitionFailureCategory;
}

export interface LibraryRefreshJobRequest {
  library_id: number;
  library_name?: string;
}

export interface LibraryRefreshJobResult {
  library_id: number;
  library_name?: string;
  total_items: number;
  items_with_ids: number;
  items_without_ids: number;
  refreshed_ok: number;
  refreshed_failed: number;
  pipeline_ok: number;
  pipeline_failed: number;
}

export interface AdminJob {
  id: string;
  job_type: string;
  status: AdminJobStatus;
  created_by_user_id: number;
  request_payload: CatalogSeedExportRequest | LibraryRefreshJobRequest | Record<string, unknown>;
  result_payload:
    | CatalogSeedExportResult
    | LibraryRefreshJobResult
    | StorageTransitionJobResult
    | Record<string, unknown>;
  message: string;
  error_message?: string;
  progress_current: number;
  progress_total: number;
  artifact_size_bytes: number;
  public_url?: string;
  /**
   * Whether this server can mint a shareable seven-day link. False when exports
   * are stored locally: only storage-side presigning produces a URL that works
   * off this server. Undefined on responses that predate the field.
   */
  public_link_supported?: boolean;
  requested_at: string;
  started_at?: string;
  completed_at?: string;
  heartbeat_at?: string;
  expires_at?: string;
  published_at?: string;
  download_url?: string;
  download_expires_at?: string;
}

export interface AdminJobsResponse {
  jobs: AdminJob[];
}

// Library Provider Chain
export interface LibraryProviderChainEntry {
  plugin_installation_id: number;
  capability_id: string;
  provider_slug: string;
  priority: number;
  enabled: boolean;
  /** The built-in local metadata provider (.nfo files and sidecar artwork), always first. */
  local: boolean;
}

export interface LibraryProviderChainResponse {
  levels: Record<string, LibraryProviderChainEntry[]>;
}

export interface SetLibraryChainRequest {
  levels: Record<
    string,
    Array<{
      plugin_installation_id: number;
      capability_id: string;
      priority: number;
      enabled: boolean;
    }>
  >;
}

export interface PluginConfigSchema {
  key: string;
  title: string;
  description?: string;
  json_schema: string;
  required: boolean;
  admin_form?: PluginAdminForm;
}

export interface ConnectionCheckResponse {
  success: boolean;
  message: string;
}

export interface AdminSettingsConnectionCheckRequest {
  values: Record<string, string>;
  dirty_keys: string[];
}

export interface PluginAdminForm {
  fields: PluginAdminFormField[];
  submit_label?: string;
  sections?: PluginAdminFormSection[];
}

export interface PluginAdminFormFieldOption {
  value: string;
  label: string;
  description?: string;
}

export interface PluginAdminFormCondition {
  field: string;
  equals: string[];
}

export interface PluginAdminFormValidation {
  has_min?: boolean;
  min?: number;
  has_max?: boolean;
  max?: number;
  pattern?: string;
  min_length?: number;
  max_length?: number;
}

export interface PluginAdminFormSection {
  key: string;
  title: string;
  description?: string;
  collapsible: boolean;
  collapsed_default: boolean;
  field_keys: string[];
  show_when?: PluginAdminFormCondition[];
}

export interface PluginAdminFormField {
  key: string;
  label: string;
  description?: string;
  control: "TEXT" | "TEXTAREA" | "PASSWORD" | "NUMBER" | "SWITCH" | "SELECT" | "MULTI_SELECT";
  placeholder?: string;
  required: boolean;
  secret: boolean;
  multiline: boolean;
  default_value?: unknown;
  options?: PluginAdminFormFieldOption[];
  rows?: number;
  dynamic_options?: boolean;
  show_when?: PluginAdminFormCondition[];
  validation?: PluginAdminFormValidation;
  exclusive_group_field?: string;
  /**
   * Names a host-known value this field can be populated from in one click.
   * Used by autoscan source config so a path field can be filled from Silo's
   * own library paths without the UI knowing which plugin owns it. Unknown
   * values render no action.
   */
  fill_from?: string;
}

export interface PluginCapability {
  env_managed?: string[];
  type: string;
  id: string;
  display_name: string;
  description?: string;
  subscriptions?: string[];
  config_schema?: PluginConfigSchema[];
  metadata?: Record<string, unknown>;
  /** How an auth_provider.v1 capability signs people in; absent for other types. */
  sign_in_mode?: "oauth" | "credentials" | "network";
  /** An installation's OAuth sign-in capability: the redirect URI to register at the provider. */
  callback_url?: string;
  /** An installation's OAuth sign-in capability: the post-logout redirect URI to register. */
  post_logout_redirect_url?: string;
  /** A scheduled_task.v1 capability: its manifest default schedule, when the server can run it. */
  default_schedule?: TriggerConfig;
  /** A request_router.v1 capability: the request server fields its plugin can do without. */
  request_router?: {
    api_key_optional: boolean;
    base_url_optional: boolean;
    fulfillment_revision?: number;
    supports_results?: boolean;
  };
}

export interface PluginRoute {
  id: string;
  method: string;
  path: string;
  access: string;
  navigable: boolean;
  navigation_label: string;
  navigation_kind: string;
  static_asset: boolean;
}

export interface PluginAsset {
  path: string;
  content_type: string;
  integrity?: string;
}

export interface PluginConfigValue {
  key: string;
  value: Record<string, unknown>;
  /** Secret fields saved on the server but redacted from value. */
  configured_secrets?: string[];
}

export interface PluginAuthBinding {
  env_managed?: string[];
  callback_mode?: "installation" | "stable";
  callback_pending?: boolean;
  capability_id: string;
  enabled: boolean;
  display_order: number;
  auto_provision: boolean;
  default_login: boolean;
  /** Redirect URI to register at an OAuth (OIDC) provider; empty for LDAP or without a public URL. */
  callback_url?: string;
  /** Post-logout redirect URI to register for provider logout; empty like callback_url. */
  post_logout_redirect_url?: string;
  created_at: string;
  updated_at: string;
}

export interface PluginTaskBinding {
  capability_id: string;
  enabled: boolean;
  trigger: Record<string, unknown>;
  created_at: string;
  updated_at: string;
}

export interface PluginRepository {
  id: number;
  url: string;
  display_name: string;
  enabled: boolean;
  source_kind: "silo" | "approved_community" | "external";
  managed: boolean;
  last_fetched_at?: string | null;
  created_at?: string;
  updated_at?: string;
}

export interface PluginPresentation {
  display_name: string;
  summary: string;
  description_markdown: string;
  setup_markdown: string;
  homepage_url: string;
  source_url: string;
  support_url: string;
  changelog_url: string;
  publisher_name: string;
  publisher_url: string;
  license_spdx: string;
}

export interface PluginCatalogEntry {
  repository_id: number;
  plugin_id: string;
  version: string;
  archive_url: string;
  source_kind: "silo" | "approved_community" | "external";
  repository_name: string;
  repo_url?: string;
  presentation?: PluginPresentation;
  capabilities: PluginCapability[];
  global_config_schema: PluginConfigSchema[];
  user_config_schema: PluginConfigSchema[];
  routes: PluginRoute[];
  assets: PluginAsset[];
  metadata?: Record<string, unknown>;
}

export type PluginRuntimeState = "stopped" | "starting" | "running" | "backoff" | "failed";

/**
 * Process state of one installation. `resident` marks a plugin the server
 * supervises (started at boot, restarted after a crash); `backoff` and
 * `failed` only occur for those.
 */
export interface PluginRuntime {
  resident: boolean;
  state: PluginRuntimeState;
  restart_count: number;
  last_error?: string;
  last_started_at?: string;
  next_restart_at?: string;
}

/** The last automatic update Silo refused to install, and why. */
export interface PluginUpdateFailure {
  version: string;
  reason: string;
  failed_at: string;
}

export type PluginSignature = V2Components["schemas"]["AdminPluginSignature"];

export type PluginProvisionOwnership = V2Components["schemas"]["AdminPluginProvisionOwnership"];

export interface PluginInstallation {
  env_managed?: PluginProvisionOwnership;
  id: number;
  repository_id?: number | null;
  plugin_id: string;
  version: string;
  install_path: string;
  enabled: boolean;
  runtime: PluginRuntime;
  capabilities: PluginCapability[];
  global_config_schema: PluginConfigSchema[];
  user_config_schema: PluginConfigSchema[];
  routes: PluginRoute[];
  assets: PluginAsset[];
  metadata?: Record<string, unknown>;
  global_configs: PluginConfigValue[];
  auth_bindings: PluginAuthBinding[];
  task_bindings: PluginTaskBinding[];
  update_policy: string;
  available_version?: string | null;
  source_kind: "silo" | "approved_community" | "external";
  repository_name?: string;
  repo_url?: string;
  presentation?: PluginPresentation;
  updates_paused: boolean;
  /** The last automatic update that failed; absent when the last check did not fail. */
  update_failure?: PluginUpdateFailure | null;
  /** The release signature check of the installed package. */
  signature: PluginSignature;
  /** Whether the config test endpoint has a connection check to run for this plugin. */
  connection_check_supported: boolean;
  legacy_metadata_import_types?: string[];
  created_at?: string;
  updated_at?: string;
}

export interface PluginCatalogSettings {
  include_approved_community_plugins: boolean;
  approved_community_plugin_count: number;
  installed_community_plugin_count: number;
  migrated_plugin_count: number;
  community_updates_paused: boolean;
}

export interface UpdatePluginCatalogSettingsRequest {
  include_approved_community_plugins: boolean;
}

export interface CreatePluginRepositoryRequest {
  url: string;
  display_name: string;
  enabled?: boolean;
}

export interface UpdatePluginRepositoryRequest {
  url?: string;
  display_name?: string;
  enabled?: boolean;
}

export interface InstallPluginRequest {
  repository_id?: number;
  plugin_id?: string;
  version?: string;
  archive_url?: string;
}

export interface UpdatePluginInstallationRequest {
  enabled?: boolean;
  update_policy?: string;
}

export interface SavePluginConfigRequest {
  key: string;
  value: Record<string, unknown>;
  /** Explicitly clear these manifest-declared secret fields. */
  clear_secrets?: string[];
}

export interface SavePluginAuthBindingRequest {
  capability_id: string;
  enabled: boolean;
  display_order: number;
  auto_provision: boolean;
  default_login: boolean;
}

export interface SavePluginTaskBindingRequest {
  enabled: boolean;
  trigger: Record<string, unknown>;
}

export interface PluginTaskBindingUpdateResponse {
  restart_required: boolean;
}

// Stream Nodes

/** One render device in a node's stored capability report. */
export interface NodeRenderDevice {
  path: string;
  /** sysfs PCI slot (e.g. "0000:03:00.0"); absent for a non-PCI device. */
  pci_address?: string;
  /** NVIDIA's permanent GPU identity; only present with nvidia-smi installed. */
  gpu_uuid?: string;
  description: string;
}

/** One hardware backend with candidate devices, plus its probe outcome. */
export interface NodeDetectedBackend {
  backend: string;
  /** A real single-frame encode passed, not just an FFmpeg build-flag listing. */
  verified: boolean;
  devices?: string[];
  /** The candidate that passed. Empty for NVENC, which selects via CUDA. */
  device?: string;
  /** Why verification failed, attributed per device when several were tried. */
  reason?: string;
  /**
   * No probe was attempted: none of the backend's candidate devices is
   * accessible to this node (e.g. a proxy reading the cluster-wide hw_device).
   * Not a driver failure; reason lists the skipped devices.
   */
  skipped?: boolean;
}

/**
 * A node's stored hardware capability report — the body its /hw-capabilities
 * endpoint served, including its extraction and tone-map advertisements.
 */
export interface NodeCapabilities {
  transport_features?: string[];
  /** Backend that would actually be used: nvenc, qsv, vaapi, or none. */
  resolved?: string;
  render_devices?: string[] | null;
  render_device_details?: NodeRenderDevice[] | null;
  intel_detected?: boolean;
  detected_backends?: NodeDetectedBackend[];
  /** Kernel boot identity (Linux only); scopes pci_address to one boot. */
  boot_id?: string;
  /**
   * Every GPU nvidia-smi reports, sorted. Independent of
   * render_device_details: an NVIDIA container often has /dev/nvidia* and the
   * toolkit but no /dev/dri, so this is the only identity such a host has.
   */
  nvidia_gpu_uuids?: string[];
  /** "sha256:<hex>" over the report's hardware identity and capabilities. */
  capability_hash?: string;
  source?: string;
  node_url?: string;
}

/** One sampled mount inside a resource sample. */
export interface HostDiskStats {
  /**
   * Where the mount is. Present only on credentialed surfaces — a node's
   * `/status` and `GET /admin/system/resources`. A node's `/health` takes no
   * credential and therefore omits it, so anything rendered from `last_stats`
   * must fall back to `role`.
   */
  path?: string;
  /**
   * What the mount is for: `scratch` for the transcode working directory,
   * `library-N` positionally for each media root. Assigned server-side when the
   * sample is built, so it names the same mount on every surface.
   */
  role?: string;
  /** Capacity in GiB. `used_gb` counts filesystem-reserved blocks, as `df` does. */
  used_gb?: number;
  /**
   * Capacity usable by the node process — used plus still-available. Blocks a
   * filesystem reserves for root are in neither, so this reads lower than the
   * device's nameplate size, and `used_gb`/`total_gb` is `df`'s Use%.
   */
  total_gb?: number;
  /** Real numbers carried over from an earlier pass because the probe has not returned. */
  stale?: boolean;
  /** Never measured on this host: `used_gb`/`total_gb` are meaningless. */
  unavailable?: boolean;
  /**
   * The node's transcode working directory — the one mount whose filling up
   * breaks transcoding rather than browsing. Set on at most one entry per
   * sample; a media root sharing that volume is deduplicated onto it. Absent on
   * every other mount, and on a node predating the flag.
   */
  scratch?: boolean;
}

/**
 * A host's CPU/memory/disk/network sample. Every field is optional: sampling is
 * Linux-only, individual probes degrade independently, and a server predating
 * resource sampling sends none of this.
 */
export interface HostSystemStats {
  /**
   * Aggregate busy percentage across all cores over the sampling interval, 0-100.
   * Under a cgroup it is that container's own usage against its own quota.
   */
  cpu_pct?: number;
  /** 1-minute load average; unlike cpu_pct it also counts tasks blocked on storage. */
  load1?: number;
  /** CPUs this host may use: the cgroup quota where one is set, otherwise the kernel's count. */
  cores?: number;
  mem_used_mb?: number;
  mem_total_mb?: number;
  /** Scratch dir first, then media roots; deduplicated by filesystem. */
  disks?: HostDiskStats[] | null;
  /** Aggregate throughput in *bits* per second, loopback excluded. */
  net_rx_bps?: number;
  net_tx_bps?: number;
}

/** One GPU's sample. */
export interface HostGPUStats {
  /** Render node path (/dev/dri/renderD128), a PCI address, or "cuda:N". */
  device?: string;
  vendor?: string;
  /** Workloads this host has pinned to the device, from the playback balancer. */
  sessions?: number;
  /** Engine busy percentages over the sampling interval. */
  video_busy_pct?: number;
  render_busy_pct?: number;
  /** Whole-GPU utilization including other tenants. Absent is not zero. */
  total_busy_pct?: number | null;
  vram_used_mb?: number | null;
  vram_total_mb?: number | null;
  /** "fdinfo", "nvidia-smi", "fdinfo+nvidia-smi", or "unavailable". */
  source?: string;
}

/**
 * A node's most recent resource sample, written by the same health check that
 * writes `active_jobs`, from the answer to the check `last_health_check`
 * records. That field is when the check was sent, so the sample can be up to
 * the check's five-second timeout newer than it. Absent on a node that reports
 * none, and on every server
 * predating resource sampling.
 */
export interface NodeLastStats {
  sampled_at?: string;
  attribution?: ResourceAttribution | null;
  system?: HostSystemStats | null;
  gpu?: HostGPUStats[] | null;
  /**
   * The build the node was running at its last health check, in the same
   * shape as the API's own build info. Absent on a node predating the field.
   */
  build?: NodeBuildInfo | null;
  /**
   * The node's last look at the folders its path mappings name. Absent
   * without mappings, with source access through the API servers, and on a
   * node predating the field.
   */
  path_mappings?: NodePathMappingsCheck | null;
}

/** How many path mappings a node reads with, and which folders it could not open. */
export interface NodePathMappingsCheck {
  count: number;
  /** Positions in the node's path_mappings of folders that are absent or did not answer. */
  missing?: number[];
  /** Positions of folders the node sees but may not read. */
  denied?: number[];
  /** Names the list the node checked, without its paths. */
  fingerprint?: string;
}

/** Where a transcode node reads a folder of the library. */
export interface NodePathMapping {
  /** The folder as the server's library paths name it. */
  server_path: string;
  /** The same folder on the node. */
  node_path: string;
}

/** A node's build identity as reported on its health response. */
export interface NodeBuildInfo {
  /** Short revision, `+dirty` when built from a modified tree, or "unavailable". */
  display?: string;
  revision?: string;
  dirty?: boolean;
  build_number?: number;
  built_at?: string;
  available?: boolean;
}

/**
 * The API host's own sample (GET /admin/system/resources) — the counterpart to
 * a node's `last_stats`. `available` is false on a host that cannot be sampled
 * (non-Linux, no sampler, or before the first sample lands), in which case the
 * rest is absent.
 */
export interface ResourceSource {
  scope?: string;
  source?: string;
  available?: boolean;
}

export interface ResourceAttribution {
  instance_id?: string;
  sample_interval_seconds?: number;
  cpu?: ResourceSource;
  memory?: ResourceSource;
  load?: ResourceSource;
  network?: ResourceSource;
  process?: {
    resident_bytes?: number | null;
    heap_live_bytes?: number | null;
    open_fds?: number | null;
    max_fds?: number | null;
    goroutines?: number | null;
  } | null;
  cgroup_memory?: {
    scope?: string;
    current_bytes?: number | null;
    limit_bytes?: number | null;
    pressure_some_pct?: number | null;
  } | null;
}

export interface SystemResources {
  stale?: boolean;
  attribution?: ResourceAttribution | null;
  available?: boolean;
  sampled_at?: string;
  system?: HostSystemStats | null;
  gpu?: HostGPUStats[] | null;
}

export interface StreamNode {
  config_etag?: string;
  id: string | number; // v2 IDs are opaque strings; bridge mutations and fixtures retain numbers.
  name: string;
  type: string;
  url: string;
  /**
   * Client-facing base URL when it differs from `url`. `url` is the backend
   * address the server and nodes dial; this is what stream and download URLs
   * are built on for proxy nodes. Absent or null means clients use `url`.
   */
  public_url?: string | null;
  enabled: boolean;
  healthy: boolean;
  active_jobs: number;
  group: string | null;
  max_jobs: number | null;
  max_bandwidth_kbps: number | null;
  egress_kbps: number;
  last_health_check: string | null;
  created_at: string;
  // Capability fields are owned by the background health sweep and are absent
  // until one report has been stored — and on every server predating them.
  capabilities?: NodeCapabilities | null;
  capabilities_hash?: string;
  /**
   * The hash the node named on its last health check, present only once a check
   * has happened. It differs from `capabilities_hash` while a refetch is
   * outstanding or failing, which is the one case a fresh `last_health_check`
   * cannot rule out; it is present and empty when the node answers with no hash
   * at all, as a build predating capability reports does. Absent means nothing
   * has asked yet, which says nothing about the stored report.
   */
  advertised_capabilities_hash?: string;
  /** When `capabilities` was fetched: the age of the inventory, not the health check. */
  capabilities_refreshed_at?: string;
  /** Stable per-GPU identities; two nodes sharing one share hardware. */
  physical_gpu_keys?: string[];
  /** The node's resource sample from the last health check. */
  last_stats?: NodeLastStats | null;
  /**
   * This node's own acceleration policy. Absent or null is the normal case:
   * the node inherits the cluster-wide playback.hw_accel / playback.hw_device
   * settings. A value here is what the node resolves against from its next
   * config reload, and what remote transcodes to it are dispatched with.
   */
  hw_accel_override?: string | null;
  /** Comma-separated render device paths pinned to this node; null inherits. */
  hw_device_override?: string | null;
  /** This node's own prepared-download directory; absent when inherited. */
  download_artifact_dir_override?: string | null;
  /** This node's own prepared-download budget in bytes (0 for none); absent when inherited. */
  download_artifact_max_bytes_override?: number | null;
  /**
   * Human-readable note describing how this node's hardware got worse at the
   * last capability refetch: a backend that used to pass its probe and now
   * fails, or a render device that is gone. Absent means the last refetch found
   * no regression — it is not a latched incident, and a repaired node loses the
   * note on its next refetch. Nothing routes on it.
   */
  capability_drift?: string | null;
  /**
   * An administrator asked this transcode node to drain: placement skips it
   * while its sessions finish. Absent on servers that predate draining.
   */
  drain_requested?: boolean;
  /**
   * What the node reported on its last health check: draining while it takes
   * no new work, drained once it has none left. Absent on older servers.
   */
  drain_state?: "none" | "draining" | "drained";
  /**
   * A key has been issued to this transcode node. A transcode node without
   * one takes no work. Always false for a proxy; absent on older servers.
   */
  key_issued?: boolean;
  /**
   * The API servers' deployment configuration lists this transcode node and
   * supplies its key, so the key is not issued and the node is not deleted
   * here. Absent on older servers.
   */
  deployment_managed?: boolean;
  /**
   * How this transcode node reads source media: through its own library
   * mount, or over HTTP from the API servers. Absent on proxies and on older
   * servers.
   */
  source_access?: NodeSourceAccess;
  /**
   * Where this transcode node reads library folders that it mounts at other
   * paths than the server. Absent when it has none, on proxies and on older
   * servers.
   */
  path_mappings?: NodePathMapping[];
  /**
   * Update-body field names the node declares from its own environment. The
   * server refuses a change to any of them, so the editor shows them
   * read-only. Absent on servers that predate node declarations.
   */
  env_managed?: string[];
}

/** How a transcode node reads source media. */
export type NodeSourceAccess = "local" | "core";

export interface CreateNodeRequest {
  name: string;
  type: "proxy" | "transcode";
  url: string;
  // Client-facing base URL, proxy nodes only; empty means clients use `url`.
  public_url?: string;
  group?: string;
  max_jobs?: number;
  max_bandwidth_kbps?: number;
  // Transcode nodes only, with the source_access node capability; absent is local.
  source_access?: NodeSourceAccess;
  // Transcode nodes only, with the path_mappings node capability.
  path_mappings?: NodePathMapping[];
}

export interface UpdateNodeRequest {
  name?: string;
  url?: string;
  // An omitted public_url leaves the stored value alone; an explicit null (or
  // an empty string) sends clients back to `url`.
  public_url?: string | null;
  enabled?: boolean;
  // Empty string clears the group; 0 clears the caps (unlimited).
  group?: string;
  max_jobs?: number;
  max_bandwidth_kbps?: number;
  // An omitted override leaves the stored value alone; an explicit null (or an
  // empty string) restores inheritance of the cluster-wide playback setting.
  hw_accel_override?: string | null;
  hw_device_override?: string | null;
  // Same convention: null restores the inherited directory or budget. The
  // directory applies when the node restarts.
  download_artifact_dir_override?: string | null;
  download_artifact_max_bytes_override?: number | null;
  // Transcode nodes only; applies to jobs the node starts after the change.
  source_access?: NodeSourceAccess;
  // Transcode nodes only; replaces the list, and null or [] removes it.
  path_mappings?: NodePathMapping[] | null;
}

export interface CheckNodeResponse {
  healthy: boolean;
  active_jobs: number;
  egress_kbps: number;
}

/**
 * Answer to POST /admin/nodes/{id}/reprobe. The call is always 200: a node that
 * refused or could not be reached is reported as `status: "error"` here rather
 * than as an HTTP status, matching the per-node check route.
 */
export interface ReprobeNodeResult {
  node_id: number;
  node_name: string;
  status: "ok" | "error";
  error?: string;
  /** Backend the node picked after re-probing: nvenc, qsv, vaapi, or none. */
  resolved?: string;
  /** Hash of the snapshot the node published; compare against `capabilities_hash`. */
  capability_hash?: string;
  /**
   * This server also refetched and stored the node's new inventory before
   * answering. False means the stored row catches up on a later health sweep.
   */
  capabilities_refreshed: boolean;
}

// User-facing library (simplified, no admin fields)
export interface UserLibrary {
  id: number;
  name: string;
  type: string;
  sort_order: number;
  poster_url?: string;
  /** The library gathers a TMDB collection's movies into a box set for movie pages and search. */
  box_sets_enabled?: boolean;
}

// Sections
export interface SectionItemUpcomingEvent {
  type: "movie" | "episode" | "season_premiere";
  air_date: string;
  air_time?: string;
  air_at?: string | null;
  air_timezone?: string | null;
  local_air_date?: string;
  episode_title?: string | null;
  season_number?: number | null;
  episode_number?: number | null;
  badges: string[];
}

export interface SectionItem {
  content_id: string;
  play_content_id?: string;
  type: "movie" | "series" | "season" | "episode" | "audiobook" | "ebook";
  title: string;
  series_id?: string;
  series_title?: string;
  season_number?: number | null;
  episode_number?: number | null;
  year: number;
  runtime?: number;
  genres: string[];
  studios?: string[];
  networks?: string[];
  content_rating?: string;
  /** Display-only advisory age; see ItemDetail.advisory_age. */
  advisory_age?: number | null;
  advisory_source?: string;
  status: "pending" | "matched" | "unmatched" | "ambiguous";
  show_status?: string;
  /** "air_date" when the series labels episodes by date; see formatEpisodeLabel. */
  episode_labels?: string;
  /** An episode card's air date, sent when episode_labels is air_date. */
  air_date?: string | null;
  rating_imdb: number | null;
  rating_tmdb?: number | null;
  rating_rt_critic?: number | null;
  rating_rt_audience?: number | null;
  original_language?: string;
  overview: string;
  item_source?: string;
  position_seconds?: number;
  duration_seconds?: number;
  progress_updated_at?: string;
  poster_is_episode_still?: boolean;
  backdrop_is_episode_still?: boolean;
  poster_url: string;
  poster_thumbhash: string;
  backdrop_url: string;
  backdrop_thumbhash: string;
  logo_url: string;
  overlay_summary?: OverlaySummary | null;
  availability?: { have: number; total: number } | null;
  custom_overlays?: CustomOverlayCardEntry[];
  badges?: string[];
  user_state?: MediaItemUserState;
  upcoming_event?: SectionItemUpcomingEvent | null;
  /** This profile's language when the card's description is not in it yet. */
  pending_translation_language?: string;
  /** Localized fields whose text was machine-translated by AI. */
  machine_translated_fields?: string[];
}

/**
 * A section title the server wrote itself carries its key in the shared
 * catalog, so a client can translate it (docs/catalog-api.md, "Section
 * titles"). Absent on titles an administrator or profile typed; see
 * `useSectionTitle`.
 */
export interface SectionTitleKey {
  title_key?: string;
  title_args?: Record<string, string>;
}

/** One collection on a row of collections (section_type collection_posters). */
export interface SectionCollectionCard {
  id: string;
  source: "library" | "user";
  title: string;
  poster_url: string;
  poster_thumbhash?: string;
  poster_is_collage: boolean;
  item_count: number;
  /** A server collection's library, for its page link. */
  library_id?: number;
  /** A personal collection's owner. */
  creator_profile_id?: string;
}

export interface ResolvedSection extends SectionTitleKey {
  id: string;
  section_type: string;
  title: string;
  featured: boolean;
  item_limit: number;
  total_count: number;
  is_custom: boolean;
  customized: boolean;
  items: SectionItem[];
  /** A row of collections' cards; such a row has no items. Absent on other rows. */
  collections?: SectionCollectionCard[];
  /**
   * The row was read with an item_limit and holds more cards than `items`
   * (see homeRowLimit). Absent when false.
   */
  has_more?: boolean;
  /**
   * The one library the row's filter names. Home opens the row's cards in it,
   * so their detail pages honor the "versions from all libraries" setting.
   */
  library_id?: number;
}

export interface SectionsResponse {
  sections: ResolvedSection[];
}

export interface ResolvedSectionLayout extends SectionTitleKey {
  id: string;
  section_type: string;
  title: string;
  featured: boolean;
  item_limit: number;
  is_custom: boolean;
  customized: boolean;
}

export interface HomeLayoutResponse {
  sections: ResolvedSectionLayout[];
}

export interface LibraryLayoutResponse {
  sections: ResolvedSectionLayout[];
}

export interface HomeSectionItemsResponse {
  section: ResolvedSection;
  /**
   * The row was read with an item_limit and the server reported it holds
   * more cards than `section.items` (has_more; see homeRowLimit).
   */
  partial?: boolean;
  /**
   * The row was completed after showing this many of its first cards (see
   * homeRowLimit's completeHomeRow).
   */
  shown?: number;
  /**
   * When the row was completed, in epoch milliseconds. Home restores its
   * cached rows' duplicate-filter order by it, since a cache edit rewrites
   * every row's updated time.
   */
  shownAt?: number;
}

export interface CollectionSectionConfig {
  library_collection_id: string;
}

export function isFilterSectionConfig(
  config: Record<string, unknown>,
): config is FilterConfig & Record<string, unknown> {
  return config != null && "match" in config && "groups" in config;
}

export interface PageSectionConfig extends SectionTitleKey {
  id: string;
  scope: string;
  library_id: number | null;
  position: number;
  section_type: string;
  title: string;
  featured: boolean;
  item_limit: number;
  config: Record<string, unknown>;
  enabled: boolean;
  /** The hero banner is kept off the apps. Absent from a server that predates it. */
  web_only?: boolean;
  created_at: string;
  updated_at: string;
}

export interface PageSectionListResponse {
  sections: PageSectionConfig[];
}

export interface FilterRule {
  field: string;
  op: string;
  value: string | number | boolean | [string | number, string | number];
}

export interface FilterGroup {
  match: "all" | "any";
  rules: FilterRule[];
}

export interface FilterConfig {
  match: "all" | "any";
  groups: FilterGroup[];
  sort?: string;
  order?: string;
}

export function createEmptyQueryDefinition(): QueryDefinition {
  return {
    library_ids: [],
    match: "all",
    groups: [],
    sort: { field: "added_at", order: "desc" },
  };
}

export function normalizeQueryDefinition(value?: QueryDefinitionInput | null): QueryDefinition {
  const normalizeField = (field?: string) => normalizeQuerySortField(field) ?? field;

  return {
    library_ids: [...(value?.library_ids ?? [])],
    media_scope:
      value?.media_scope === "movie" ||
      value?.media_scope === "series" ||
      value?.media_scope === "episode" ||
      value?.media_scope === "audiobook" ||
      value?.media_scope === "ebook" ||
      value?.media_scope === "manga" ||
      value?.media_scope === "video"
        ? value.media_scope
        : undefined,
    match: value?.match === "any" ? "any" : "all",
    groups: (value?.groups ?? []).map((group) => ({
      match: group.match === "any" ? "any" : "all",
      rules: group.rules.map((rule) => ({
        ...rule,
        field: normalizeField(rule.field) ?? rule.field,
      })),
    })),
    sort: {
      field: normalizeQuerySortField(value?.sort?.field) ?? "added_at",
      order:
        value?.sort?.order === "asc" || value?.sort?.order === "desc"
          ? value.sort.order
          : getDefaultQuerySortOrder(value?.sort?.field),
    },
    limit: value?.limit,
  };
}

export function queryDefinitionFromSectionConfig(
  config?: Record<string, unknown>,
): QueryDefinition {
  if (!config) {
    return createEmptyQueryDefinition();
  }

  const libraryIds: number[] = [];
  if (Array.isArray(config.library_ids)) {
    for (const value of config.library_ids) {
      if (typeof value === "number" && Number.isInteger(value) && !libraryIds.includes(value)) {
        libraryIds.push(value);
      }
    }
  }
  if (Array.isArray(config.filter_library_ids)) {
    for (const value of config.filter_library_ids) {
      if (typeof value === "number" && Number.isInteger(value) && !libraryIds.includes(value)) {
        libraryIds.push(value);
      }
    }
  }
  if (
    typeof config.filter_library_id === "number" &&
    Number.isInteger(config.filter_library_id) &&
    !libraryIds.includes(config.filter_library_id)
  ) {
    libraryIds.push(config.filter_library_id);
  }

  const maybeGroups = Array.isArray(config.groups) ? (config.groups as QueryGroup[]) : [];
  const mediaScope =
    config.media_scope === "movie" || config.filter_type === "movie"
      ? "movie"
      : config.media_scope === "series" || config.filter_type === "series"
        ? "series"
        : config.media_scope === "episode" || config.filter_type === "episode"
          ? "episode"
          : config.media_scope === "audiobook" || config.filter_type === "audiobook"
            ? "audiobook"
            : config.media_scope === "ebook" || config.filter_type === "ebook"
              ? "ebook"
              : config.media_scope === "manga" || config.filter_type === "manga"
                ? "manga"
                : config.media_scope === "video"
                  ? "video"
                  : undefined;

  const legacySortField = typeof config.sort === "string" ? config.sort : undefined;
  const legacySortOrder = typeof config.order === "string" ? config.order : undefined;

  return normalizeQueryDefinition({
    library_ids: libraryIds,
    media_scope: mediaScope,
    match: config.match === "any" ? "any" : "all",
    groups: maybeGroups,
    sort:
      config.sort && typeof config.sort === "object"
        ? (config.sort as QuerySort)
        : {
            field: (legacySortField as QuerySort["field"] | undefined) ?? "added_at",
            order: (legacySortOrder as QuerySort["order"] | undefined) ?? "desc",
          },
  });
}

export function queryDefinitionToSectionConfig(query: QueryDefinition): Record<string, unknown> {
  const normalized = normalizeQueryDefinition(query);
  return {
    library_ids: normalized.library_ids,
    media_scope: normalized.media_scope,
    match: normalized.match,
    groups: normalized.groups,
    sort: normalized.sort,
  };
}

export interface SectionOverride {
  id?: string;
  section_id?: string;
  position?: number;
  hidden?: boolean;
  section_type?: string;
  title?: string;
  featured?: boolean;
  item_limit?: number;
  config?: Record<string, unknown>;
  removed?: boolean;
}

export interface SettingsSectionEntry extends SectionTitleKey {
  id: string;
  section_type: string;
  title: string;
  /** The admin row's own title; empty for a profile-built row. Absent on entries built locally. */
  default_title?: string;
  /** The catalog key of `default_title` while it is the server's own title (see `SectionTitleKey`). */
  default_title_key?: string;
  default_title_args?: Record<string, string>;
  featured: boolean;
  item_limit: number;
  hidden: boolean;
  is_custom: boolean;
  customized: boolean;
  position: number;
  config?: Record<string, unknown>;
}

// Sidebar Pins
export interface SidebarPin {
  type: "section" | "collection";
  id: string;
  label: string;
}

export type SidebarPins = Record<string, SidebarPin[]>;

// Signup
export interface SignupRequest {
  username: string;
  email: string;
  password: string;
  invite_code: string;
}

export interface SignupStatusResponse {
  enabled: boolean;
}

// Invite Codes
export interface InviteCode {
  id: number;
  code: string;
  label: string;
  max_uses: number;
  use_count: number;
  created_by: number;
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

export interface CreateInviteCodeRequest {
  code?: string;
  label: string;
  max_uses: number;
}

export interface UpdateInviteCodeRequest {
  label?: string;
  max_uses?: number;
  enabled?: boolean;
}

export interface TopUpInviteCodeRequest {
  additional_uses: number;
}

// Emailed invitations
// Onboarding tour (server-driven manifest)
export interface OnboardingSettingOption {
  value: string;
  label: string;
}

export interface OnboardingSettingSpec {
  target: "profile_field" | "setting" | "device_setting";
  key: string;
  control: "segmented" | "toggle" | "select";
  options?: OnboardingSettingOption[];
  default?: string;
  label?: string;
}

export interface OnboardingStepLink {
  label: string;
  url: string;
}

export interface OnboardingStep {
  id: string;
  // Open string: the client renders kinds it knows and skips the rest.
  kind: string;
  title?: string;
  body?: string;
  illustration?: string;
  setting?: OnboardingSettingSpec;
  route?: string;
  action_label?: string;
  links?: OnboardingStepLink[];
}

export interface OnboardingFlow {
  version: number;
  tour_id: string;
  steps: OnboardingStep[];
}

export interface OnboardingState {
  tour_id: string;
  last_step?: string;
  completed_at?: string;
  skipped_at?: string;
  done: boolean;
}

// Rate Limiting
export interface RateLimitTierConfig {
  requests_per_second: number;
  requests_per_minute: number;
  burst: number;
}

export interface RateLimitAuthEndpointConfig {
  requests_per_minute: number;
  burst: number;
}

export interface RateLimitConfig {
  enabled: boolean;
  backend: string;
  global_requests_per_second: number;
  tiers: Record<string, RateLimitTierConfig>;
  ip_requests_per_second: number;
  ip_requests_per_minute: number;
  ip_burst: number;
  auth_endpoints: Record<string, RateLimitAuthEndpointConfig>;
  /** Hourly token bucket per sign-in session; absent from servers that predate it. */
  session_quota?: RateLimitSessionQuota;
  /** Whether a limiter is running in this process (GET responses only). */
  active?: boolean;
  /** Backend the running limiter uses; may differ from `backend` until restart. */
  active_backend?: string;
  /**
   * Whether the Redis backend can be selected at all (GET responses only).
   * REDIS_URL deployments have no stored `redis.url`, so only the server can
   * answer this.
   */
  redis_available?: boolean;
}

export type RateLimitSessionQuota = V2Components["schemas"]["AdminRateLimitSessionQuota"];

export interface RateLimitUpdateResponse {
  status: string;
  restart_required?: boolean;
}

/** Response of PUT /admin/settings/{key}. */
export interface AdminSettingUpdateResponse {
  key: string;
  /** Empty for sensitive keys. */
  value?: string;
  /** True when the saved value only takes effect after a server restart. */
  restart_required?: boolean;
}

/** Response of the atomic PUT /admin/settings endpoint. */
export interface AdminSettingsUpdateResponse {
  /** Saved non-sensitive values. Secret values are intentionally omitted. */
  values: Record<string, string>;
  restart_required: boolean;
  restart_required_keys?: string[];
}

// Admin dashboard layout (per admin account, server-persisted).
//
// The server stores the document verbatim and validates only its size and that
// it is a JSON object: widget ids, column spans and row heights are the web
// client's vocabulary. `layout` is therefore typed as `unknown` on the read
// side so callers must sanitize it before use — a layout written by a newer or
// older build can name widgets this one does not have, or omit `rows`, which
// predates two-axis resizing.
export interface AdminDashboardLayoutEntry {
  id: string;
  span: number;
  rows: number;
}

export interface AdminDashboardLayoutDocument {
  version: number;
  entries: AdminDashboardLayoutEntry[];
}

export interface AdminDashboardLayoutResponse {
  layout: unknown;
  updated_at: string | null;
}

// One backing service on the admin health strip. `configured: false` means the
// deployment runs without it — a supported single-node shape for Redis — and
// `ok` is then absent rather than false, so "not present" and "present but
// broken" stay distinguishable.
export interface AdminHealthComponent {
  configured: boolean;
  ok?: boolean;
  latency_ms?: number;
}

export interface AdminServerHealth {
  postgres: AdminHealthComponent;
  redis: AdminHealthComponent;
  errors_24h: number;
  warnings_24h: number;
}

export interface AdminServerStatus {
  started_at: string;
  restart_required: boolean;
  restart_required_at?: string;
  restart_required_reason?: string;
  /**
   * Every distinct reason marked since boot ("setting:<key>" for settings
   * saves), so pending restarts can be scoped per subsystem. The singular
   * field only remembers the last save.
   */
  restart_required_reasons?: string[];
  /** Increments on every restart-required save; re-arms the dismissed banner. */
  restart_mark_count?: number;
  restart_requested: boolean;
  restart_requested_at?: string;
  /** Absent on servers predating the dashboard health summary. */
  health?: AdminServerHealth;
  /**
   * Resolved artwork backend and whether artwork.storage_backend is locked to
   * it. Absent on servers predating local artwork storage.
   */
  artwork_storage?: AdminArtworkStorageStatus;
}

export interface AdminArtworkStorageStatus {
  backend?: string;
  locked: boolean;
  private_locked?: boolean;
}

// GET /admin/stats/playback-activity. `buckets` carries only hours that saw a
// session, so the client zero-fills the window before charting it.
export interface AdminPlaybackActivityBucket {
  hour: string;
  direct: number;
  remux: number;
  transcode: number;
}

// Time-to-first-frame and failed-start counts are deliberately absent: nothing
// records playback start events yet. See docs/admin-api.md.
export interface AdminPlaybackReliability {
  sessions_started: number;
  transcode_starts: number;
  finalized_sessions: number;
  completed_sessions: number;
  completion_rate: number;
  unique_profiles: number;
}

// `bucket_seconds` is 3600 up to a two-day window and 86400 beyond it; the
// client zero-fills the window on that grid. `hour` on a bucket is its start
// instant at either width.
export interface AdminPlaybackActivity {
  hours: number;
  bucket_seconds: number;
  // The window on the server's clock; the chart anchors its bucket grid on
  // `to` so client clock skew cannot misplace the boundary buckets. Optional
  // because responses predating the fields lack them.
  from?: string;
  to?: string;
  buckets: AdminPlaybackActivityBucket[];
  reliability: AdminPlaybackReliability;
  profiles_active_24h: number;
}

// GET /admin/stats/timeseries. One point per sampled minute; minutes the
// sampler missed are absent rather than zero, so charts draw them as gaps.
export interface AdminTimeseriesPoint {
  t: string;
  streams: number;
  direct: number;
  remux: number;
  transcode: number;
  egress_kbps: number;
  // File-transfer subset of `egress_kbps` (offline/direct downloads, ebook and
  // ABS file fetches, API-served only). Always <= egress_kbps; playback egress
  // is the difference. Optional because responses predating the split lack it,
  // and 0 on samples written before the split — "not measured", not "no
  // downloads".
  download_egress_kbps?: number;
  // `egress_kbps` split by `AdminTimeseries.egress_sources` key, read from the
  // bucket's peak-egress minute. The parts add up to no more than
  // `egress_kbps`; the remainder is egress no source accounts for. v2 only
  // (the `egress_by_source` dashboard capability).
  egress_by_source?: Record<string, number>;
  // `streams` split by play method, read from the bucket's peak-streams minute
  // so the parts add up to no more than `streams` and can be stacked. The
  // point's own `direct`/`remux`/`transcode` are each their own peak and may
  // come from different minutes. Sessions with any other play method are the
  // remainder. v2 only (the `streams_by_method` dashboard capability).
  streams_by_method?: AdminTimeseriesStreamsByMethod;
}

export interface AdminTimeseriesStreamsByMethod {
  direct: number;
  remux: number;
  transcode: number;
}

// One key of `AdminTimeseriesPoint.egress_by_source`: every API process
// together ("api") or one stream node ("node:<node_id>").
export interface AdminTimeseriesEgressSource {
  key: string;
  kind: "api" | "node";
  node_id?: string;
  name: string;
  // Served over the whole window, integrated from every sampled minute. Rank
  // sources by this: the per-point split shows only each bucket's peak minute.
  egress_bytes: number;
}

// `oldest_sample_at` is null until the sampler has written anything, which is
// what the "collecting data" chart state keys off. `resolution_seconds` is the
// bucket the server aggregated into, which widens with the requested window —
// read it rather than assuming the sampler's minute.
export interface AdminTimeseries {
  resolution_seconds: number;
  from: string;
  to: string;
  oldest_sample_at: string | null;
  // Data transferred over the whole window, integrated server-side from every
  // sampled minute (not from `points`, which are per-bucket peaks). An estimate:
  // node egress is a rolling average and unsampled minutes count as nothing.
  // v2 only (advertised by the `egress_totals` dashboard capability); optional
  // because older servers do not send it.
  egress_bytes?: number;
  download_egress_bytes?: number;
  // The API source first, then nodes by name. v2 only.
  egress_sources?: AdminTimeseriesEgressSource[];
  points: AdminTimeseriesPoint[];
}

// GET /admin/stats/downloads. Headline numbers and top_users count active
// managed device entries (media somebody keeps offline); the 24h counters also
// include one-shot web downloads. All zeros with an empty top_users on a
// deployment where nobody downloads — the widget's empty state, not an error.
export interface AdminDownloadsUser {
  user_id: string | number; // v2 IDs are opaque strings; bridge fixtures retain numbers.
  username: string;
  downloads: number;
  total_bytes: number;
}

export interface AdminDownloadsStats {
  users_with_downloads: number;
  active_downloads: number;
  total_bytes: number;
  downloads_started_24h: number;
  downloads_completed_24h: number;
  limit: number;
  top_users: AdminDownloadsUser[];
}

// IP visibility
export interface UserIPEntry {
  client_ip: string;
  first_seen: string;
  last_seen: string;
  request_count: number;
}

export interface IPUserEntry {
  user_id: number;
  username: string;
  first_seen: string;
  last_seen: string;
  request_count: number;
}

// API Error
export interface ApiError {
  error: string;
  message: string;
  retry_after_seconds?: number;
  unmatched_roots?: string[];
  active_job_id?: string;
  active_job?: AdminJob;
}

// Subtitle search types
export interface SubtitleSearchRequest {
  media_file_id: number;
  languages: string[];
}

export interface SubtitleResult {
  id: string;
  provider: string;
  language: string;
  release_name: string;
  format: string;
  score: number;
  downloads: number;
  hearing_impaired: boolean;
  upload_date?: string;
}

export interface SubtitleSearchResponse {
  results: SubtitleResult[];
  warnings?: string[];
}

export interface SubtitleDownloadRequest {
  media_file_id: number;
  provider: string;
  subtitle_id: string;
  language: string;
  release_name: string;
  format: string;
  score: number;
  hearing_impaired: boolean;
}

export interface SubtitleUploadRequest {
  media_file_id: number;
  file: File;
  language?: string;
  language_override?: boolean;
  release_name?: string;
  hearing_impaired?: boolean;
}

export interface SubtitleLanguageDetection {
  language: string;
  source: "filename" | "metadata" | "content" | "manual";
}

export interface DownloadedSubtitle {
  id: number;
  media_file_id: number;
  provider: string;
  language: string;
  format: string;
  release_name: string;
  score: number;
  hearing_impaired: boolean;
  created_at: string;
}

export interface AdminDownloadedSubtitle {
  id: number;
  media_file_id: number;
  media_content_id?: string;
  provider: string;
  language: string;
  format: string;
  release_name: string;
  score: number;
  hearing_impaired: boolean;
  created_at: string;
  downloaded_by?: number;
  uploader_username: string;
  media_title: string;
  media_type: string;
  file_path: string;
}

export interface AdminDownloadedSubtitlesResponse {
  subtitles: AdminDownloadedSubtitle[];
  total: number;
  uploads: number;
  provider_downloads: number;
}

export interface AdminDownloadedSubtitlesFilters {
  provider?: string;
  language?: string;
  userId?: number;
  mediaFileId?: number;
  q?: string;
  limit?: number;
  offset?: number;
}

export interface AdminUpdateDownloadedSubtitleRequest {
  language?: string;
  release_name?: string;
  hearing_impaired?: boolean;
}

export interface SubtitleProviderConfig {
  provider_name: string;
  enabled: boolean;
  has_api_key: boolean;
  has_credentials: boolean;
  updated_at: string;
}

export interface SubtitleProviderUpdateRequest {
  enabled: boolean;
  api_key?: string;
  username?: string;
  password?: string;
  clear_credentials?: boolean;
}

export interface SubtitleProviderTestRequest {
  enabled?: boolean;
  api_key?: string;
  username?: string;
  password?: string;
}

export interface SubtitleProviderTestResponse {
  success: boolean;
  error?: string;
}

// --- Marker Providers ---

export type MarkerProviderConfig =
  import("@/api/v2/schema").components["schemas"]["AdminMarkerProvider"];

export interface MarkerProviderUpdateRequest {
  fetch_enabled?: boolean;
  fetch_priority?: number;
  fetch_min_confidence?: number;
  contribute_enabled?: boolean;
  contribute_auto_local?: boolean;
  contribute_min_confidence?: number;
}

export interface MarkerProviderListResponse {
  providers: MarkerProviderConfig[];
}

export interface MarkerUserStats {
  total: number;
  accepted: number;
  pending: number;
  rejected: number;
  acceptance_rate: number;
  current_streak: number;
  best_streak: number;
}

export interface MarkerProviderValidationResponse {
  valid: boolean;
  stats?: MarkerUserStats;
  error?: string;
}

// --- Task Framework ---

export type TaskInfo = import("@/api/v2/schema").components["schemas"]["AdminTask"];
export type TaskState = TaskInfo["state"];
export type TaskCategory = TaskInfo["category"];
export type TriggerConfig = import("@/api/v2/schema").components["schemas"]["AdminTaskTrigger"];
export type TriggerType = TriggerConfig["type"];
export type ExecutionResult = import("@/api/v2/schema").components["schemas"]["AdminTaskExecution"];

// Match dialog types
export interface MatchCandidate {
  title: string;
  original_title?: string;
  aliases?: Array<{ title: string; language?: string; kind: string; provider?: string }>;
  title_language?: string;
  title_is_fallback?: boolean;
  matched_title?: string;
  match_score?: number;
  match_reasons?: string[];
  year: number;
  content_type: string;
  provider_ids: Record<string, string>;
  image_url: string;
  overview: string;
  sources: string[];
  agreement_hints: string[];
}

export interface ItemMatchSearchRequest {
  title?: string;
  year?: number;
  imdb_id?: string;
  tmdb_id?: string;
  tvdb_id?: string;
  provider_ids?: Record<string, string>;
  library_id?: number;
}

export interface ItemMatchSearchResponse {
  candidates: MatchCandidate[];
}

export interface ItemMatchApplyRequest {
  provider_ids: Record<string, string>;
  library_id?: number;
}

// Split/merge (wrong version-grouping repair) types

export type ItemFile = import("@/api/v2/schema").components["schemas"]["AdminItemFile"];

export interface ItemFilesResponse {
  files: ItemFile[];
}

export type SplitHistoryMode = "evidence" | "keep" | "move_all";

export interface ItemSplitTarget {
  provider_ids?: Record<string, string>;
  content_id?: string;
  unmatched?: boolean;
  title?: string;
  year?: number;
}

export type ItemSplitRequest = import("@/api/v2/schema").components["schemas"]["AdminSplitRequest"];

export interface ReattributionReport {
  playback_session_log: number;
  downloads: number;
  progress_moved: number;
  progress_conflicts: number;
  history_moved: number;
  history_stayed: number;
  history_ambiguous: number;
  intent_moved: number;
  episode_pairs_moved: number;
  ambiguous_history?: {
    user_id: number;
    profile_id: string;
    watched_at: string;
  }[];
}

export type ItemSplitResponse = import("@/api/v2/schema").components["schemas"]["AdminSplitResult"];

// Image selector types
export type RemoteImage = import("@/api/v2/schema").components["schemas"]["ItemImageEntry"];
export type CurrentImages = import("@/api/v2/schema").components["schemas"]["CurrentImages"];

export interface ItemImagesResponse {
  images: RemoteImage[];
  current: CurrentImages;
  provider_errors?: Record<string, string>;
}

export interface ApplyItemImageRequest {
  original_url: string;
  type: string;
  provider_id: string;
}

export interface ApplyItemImageResponse {
  content_id: string;
  stored_path: string;
  thumbhash: string;
  image_url?: string;
  revision?: string;
}

export interface UnmatchedLibraryItem {
  content_id: string;
  title: string;
  year: number;
  content_type: string;
  library_id: number;
  library_name: string;
  status: string;
  /** When an admin marked the item as intentionally unmatched; absent unless ignored. */
  ignored_at?: string;
}

export interface FilesystemBrowseEntry {
  name: string;
  path: string;
}

export interface FilesystemBrowseResponse {
  path: string;
  parent: string;
  entries: FilesystemBrowseEntry[];
}

// --- Policy Engine ---

export interface PolicyCapability {
  enabled: boolean;
  editor_available: boolean;
  decision_types: string[];
  generation: number;
}
