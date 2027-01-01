package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ArtworkBackendAuto selects S3 when a public bucket is configured and local
// storage otherwise. It is the artwork.storage_backend default.
const ArtworkBackendAuto = "auto"

// ServerConfig holds HTTP server settings.
type ServerConfig struct {
	Listen    string
	Mode      string
	LogLevel  string
	LogFormat string
	LogQuiet  string
	PublicURL string
	// LANDiscovery advertises the API server on the local network with
	// DNS-SD (see internal/landiscovery). Settings key server.lan_discovery.
	LANDiscovery bool
	// LocalURL is the API server's local-network address for signed-in
	// clients. Settings key server.local_url; empty when unset.
	LocalURL string
}

// DatabaseConfig holds the primary PostgreSQL connection settings.
type DatabaseConfig struct {
	URL            string
	MaxConnections int
}

// S3BucketSettings holds the common configuration needed to access a bucket.
type S3BucketSettings struct {
	Endpoint  string
	Region    string
	PathStyle bool
	Bucket    string
	KeyPrefix string
	AccessKey string
	SecretKey string
}

// S3PublicAssetsSettings holds client-facing asset storage configuration.
// The bucket may still be private when URLAuth is set to presigned.
type S3PublicAssetsSettings struct {
	S3BucketSettings
	ReadEndpoint string // custom domain / public read endpoint for public or tokenized reads
	URLAuth      string // "presigned" (default), "public", or "cloudflare_token"
	TokenSecret  string // HMAC secret for cloudflare_token auth
	TokenParam   string // query param name (default: "verify")
	TokenTTL     int    // token lifetime in seconds (default: 10800)
}

// S3Config holds S3-compatible object storage settings.
type S3Config struct {
	Public                S3PublicAssetsSettings
	Private               S3BucketSettings
	UserDB                S3BucketSettings
	MetadataPresignExpiry time.Duration
}

// UserDBConfig holds per-user database pool settings.
type UserDBConfig struct {
	Backend           string // "postgres" (default) or "sqlite"
	PoolMaxOpen       int
	IdleTimeout       time.Duration
	LitestreamSync    time.Duration
	StaleGraceSeconds int
}

// ScannerConfig holds media scanner settings.
type ScannerConfig struct {
	Workers                int
	MaxConcurrentLibraries int
	MaxConcurrentScoped    int
	EmptyTrashAfterScan    bool
	FileRemovalGrace       time.Duration
	// RealtimeMonitoring is the server-wide real-time monitoring switch
	// (scanner.realtime_monitoring). It hot-reloads; each library also has
	// its own switch.
	RealtimeMonitoring bool
}

// MatcherConfig holds metadata matching settings.
type MatcherConfig struct {
	Workers                 int
	BatchSize               int
	EnableTVSeriesRootQueue bool
}

// PlaybackConfig holds transcoding and playback settings.
type PlaybackConfig struct {
	FFmpegPath              string
	TranscodeDir            string
	SegmentRetentionSeconds int
	HWAccel                 string
	// HWDevice is the GPU render device for hardware transcodes. A single
	// path pins every GPU workload to that device; a comma-separated list
	// (e.g. "/dev/dri/renderD128,/dev/dri/renderD129") balances workloads
	// least-loaded across the listed devices. Empty auto-detects.
	//
	// Supported topology: balancing applies to QSV/VAAPI render devices
	// only (NVENC identifies GPUs by CUDA index/UUID and always uses the
	// first entry). The value is cluster-wide — every transcode node reads
	// it — so multi-node deployments must expose the listed devices at
	// identical paths on every node; devices absent on a node fall out of
	// that node's rotation. The admin hw-accel endpoint reports each node's
	// inventory so the UI can flag divergence.
	HWDevice                     string
	ChapterThumbnailWorkers      int
	ChapterThumbnailExecution    string
	ChapterThumbnailNodeCapacity int
	// SubtitleSyncNodeCapacity is how many media sampling runs (subtitle sync
	// speech decoding) one transcode node admits at once, across every API
	// server that sends it work (subtitles.sync_node_capacity).
	SubtitleSyncNodeCapacity int
	// TrickplayNodeCapacity is how many seek-preview runs one transcode node
	// admits at once, across every API server that sends it work
	// (playback.trickplay_node_capacity).
	TrickplayNodeCapacity int
	TranscodeEnabled      bool
	TranscodePreset       string
	Routing               PlaybackRoutingPolicy
	// KeyframePlaylist is playback.copy_keyframe_playlist: copy-remux HLS
	// packaged as fMP4 from one complete keyframe-planned playlist (#1466).
	// A native MPEG-TS copy always asks for one (KeyframePlaylistFor).
	KeyframePlaylist bool
	// AutomaticBandwidthProbeOff is playback.bandwidth_probe_automatic turned
	// off, so a zero config keeps automatic speed tests on.
	AutomaticBandwidthProbeOff bool
	// BandwidthProbeMaxAgeDays is playback.bandwidth_probe_max_age_days; 0
	// means DefaultBandwidthProbeMaxAgeDays.
	BandwidthProbeMaxAgeDays int
}

// BandwidthProbeMaxAge is how long a connection speed reading lasts.
func (c PlaybackConfig) BandwidthProbeMaxAge() time.Duration {
	days := c.BandwidthProbeMaxAgeDays
	if days <= 0 {
		days = DefaultBandwidthProbeMaxAgeDays
	}
	return time.Duration(days) * 24 * time.Hour
}

// KeyframePlaylistFor reports whether a native copy remux asks for a keyframe
// playlist. A copy packaged as MPEG-TS (copyVideoMPEGTS), which only Roku
// players ask for, always does; an fMP4 copy does when KeyframePlaylist is on.
func (c PlaybackConfig) KeyframePlaylistFor(copyVideoMPEGTS bool) bool {
	return copyVideoMPEGTS || c.KeyframePlaylist
}

// RedisConfig holds Redis connection settings.
type RedisConfig struct {
	// URL names one Redis server or a Sentinel deployment; see ParseRedisURL.
	URL string
	// DB is the redis.db setting. When it is not empty it replaces the
	// database number in URL; see Options.
	DB string
}

// RateLimitConfig holds rate limiting infrastructure settings.
type RateLimitConfig struct {
	Enabled bool
	Backend string // "memory" or "redis"
}

// AuthConfig holds authentication and token settings.
type AuthConfig struct {
	JWTSecret          string
	AccessTokenExpiry  time.Duration
	RefreshTokenExpiry time.Duration
}

// AudiobookshelfCompatConfig holds the dedicated ABS-compat listener setting.
// The listener binds its own port (ABS_PORT, default :13378, ABS's
// conventional port) and serves the full ABS protocol — login, libraries,
// items, sessions — without colliding with silo's SPA on the main listener.
// An empty Listen means the listener is disabled.
type AudiobookshelfCompatConfig struct {
	Listen string
}

// WithBootstrapListen returns the config of a process started with ABS_PORT:
// an enabled listener moves to listen, a disabled one stays disabled. An empty
// listen changes nothing.
func (c AudiobookshelfCompatConfig) WithBootstrapListen(listen string) AudiobookshelfCompatConfig {
	if c.Listen != "" && listen != "" {
		c.Listen = listen
	}
	return c
}

// JellyfinCompatConfig holds compatibility proxy settings.
type JellyfinCompatConfig struct {
	Enabled               bool
	Listen                string
	PublicURL             string
	EmulatedServerVersion string
	ServerID              string
	ServerName            string
	WebEnabled            bool
	WebVersion            string
	WebDir                string
	WebInstallDir         string
	SessionTTL            time.Duration
	PlaybackSessionTTL    time.Duration
}

// RecommendationsConfig holds AI recommendation engine settings.
type RecommendationsConfig struct {
	Enabled                bool
	EmbeddingProviderID    string // resolved into EmbeddingBaseURL and EmbeddingAuthToken
	EmbeddingBaseURL       string
	EmbeddingModel         string
	EmbeddingAuthToken     string
	EmbeddingsCron         string
	TasteProfilesCron      string
	RecommendationsCron    string
	TasteDecayHalfLifeDays float64
	DiversityLambda        float64
	CowatchCron            string
	// EmbeddingsJobTimeout bounds a single embedding backfill run. A local
	// CPU embedder over a large catalog needs hours, so this defaults to 24h
	// (replacing a hardcoded 30m that truncated large first-run backfills).
	EmbeddingsJobTimeout time.Duration
	// ExternalEnabled turns on recommendations of titles the library does
	// not have; ExternalMaxTitles caps the outside titles stored, and
	// ExternalCron schedules the job that fetches, embeds and ranks them.
	ExternalEnabled   bool
	ExternalMaxTitles int
	ExternalCron      string
}

// Bounds of recommendations.external.max_titles. The default holds the
// shared sets plus about eight profiles' lists; the upper bound keeps one
// run's TMDB and embedding work within a few nights of budget.
const (
	DefaultExternalRecommendationsMaxTitles = 5000
	MinExternalRecommendationsMaxTitles     = 500
	MaxExternalRecommendationsMaxTitles     = 50000
)

// AIConfig holds the shared connection settings for Silo's AI features
// (subtitle translation, metadata translation, Whisper ASR): one
// OpenAI-compatible endpoint the operator can point at OpenAI, Groq, a local
// Ollama/llama.cpp server, etc., with an optional separate endpoint for audio
// transcription (operators often run a dedicated Whisper server). Settings
// load from the ai.* keys, falling back to the legacy subtitle_ai.* rows.
type AIConfig struct {
	AuthMode        string
	ReasoningEffort string
	ServiceTier     string
	// TextProviderID selects the API-key text provider in ai.providers;
	// BaseURL and APIKey are its resolved chat endpoint and key.
	TextProviderID string
	BaseURL        string
	APIKey         string
	ChatModel      string
	// SpeechProviderID selects the speech-to-text provider; ASRBaseURL and
	// ASRAPIKey are its resolved endpoint and key, empty when none is chosen.
	SpeechProviderID  string
	ASRBaseURL        string
	ASRAPIKey         string
	ASRModel          string
	MaxConcurrentJobs int // one shared bound across all AI job services
}

// SubtitleAIConfig holds the subtitle-AI feature toggles and tuning. The
// endpoint connection lives in AIConfig.
type SubtitleAIConfig struct {
	Enabled           bool // on-demand translation
	TranscribeEnabled bool // Whisper ASR generation
	BatchSize         int
	ContextNeighbors  int
	// ASRChunkSeconds is the audio chunk length per transcription request
	// (15..600). Shorter chunks bound Whisper timestamp drift on long files;
	// longer chunks mean fewer requests and fewer boundary word-clips.
	ASRChunkSeconds int
	// LiveASRChunkSeconds is the smaller per-request chunk length for
	// session-attached live subtitle jobs (15..600).
	LiveASRChunkSeconds int
	// TranscribeQuotaJobs caps how many transcription jobs each non-admin user
	// may start per rolling quota period (0 = unlimited).
	TranscribeQuotaJobs int
	// TranscribeQuotaPeriod is the rolling quota window: "day", "week", "month".
	TranscribeQuotaPeriod string
}

// MetadataAIConfig holds the metadata translation feature toggles. The
// endpoint connection lives in AIConfig.
type MetadataAIConfig struct {
	Enabled bool
	// OnView controls viewer-triggered description translation on detail
	// pages: "off" (default), "button" (explicit chip), or "auto" (translate
	// on view with a loading animation).
	OnView string
}

// UnderstoryConfig holds Understory's server switch.
type UnderstoryConfig struct {
	// Enabled offers Understory to viewers. Sending subtitle text to
	// the AI provider also needs the library's own opt-in.
	Enabled bool
}

// DownloadConfig holds server-wide download policy settings.
type DownloadConfig struct {
	Enabled              bool
	ServerBandwidthBPS   int64         // server-wide bytes/sec cap (0 = unlimited)
	UserBandwidthBPS     int64         // per-user bytes/sec across all their downloads (0 = unlimited)
	MaxConcurrentPerUser int           // max downloads per user being prepared, queued at account level, or sent (0 = unlimited)
	MaxPerPeriod         int           // max downloads per user per period (0 = unlimited)
	PeriodDuration       time.Duration // rolling window for MaxPerPeriod

	// Downloads v2 (offline sync for mobile). The prepare-to-file pipeline that
	// consumes these ships in Phase 3; they are parsed default-off from Phase 0.
	TranscodeEnabled      bool   // server gate for transcode-to-file (default false)
	ArtifactDir           string // prepared-artifact output volume ("" = default under the transcode dir)
	MaxConcurrentPrepares int    // encode/remux worker-pool size (default 2)
	ArtifactMaxBytes      int64  // storage budget for prepared artifacts at each location (0 = none)
	// ArtifactCacheHours is how long a prepared file no download is waiting
	// on stays after its last use; 0 deletes it once nothing needs it and it
	// has gone unused for ten minutes, the grace that protects a download
	// being linked to it.
	ArtifactCacheHours int
	// ArtifactDiskCeilingPercent is the filesystem fill at which clean-up
	// deletes cached prepared files early, whatever the budget says.
	ArtifactDiskCeilingPercent int

	// Playback transcode switches that also govern converted downloads, read
	// from their playback setting keys so both surfaces follow one toggle.
	Allow4KTranscode  bool // allow_4k_transcode: 4K sources may be converted
	AllowHEVCEncoding bool // playback.allow_hevc_encoding: HEVC output when the device decodes it
}

// PolicyConfig holds embedded policy engine settings.
type PolicyConfig struct {
	EvalTimeoutMS              int    // per-decision evaluation timeout in milliseconds
	EditorEnabled              bool   // advanced policy editor/API surface
	DecisionLogVerbosity       string // digest or verbose
	DecisionLogScopeSampleRate int    // log one successful scope decision in N
	DecisionLogRetentionDays   int    // policy decision log retention window
}

// MarkersConfig holds local marker detection settings.
type MarkersConfig struct {
	// DetectionWorkers is how many seasons intro detection analyzes at once,
	// which also bounds its ffmpeg processes.
	DetectionWorkers int
}

// MetadataConfig holds metadata pipeline settings.
type MetadataConfig struct {
	CacheImages bool
	// ImageWorkers is how many artwork encodes run at once. Zero means one
	// per CPU core.
	ImageWorkers int
	// PersonRefreshPerMinute caps background person metadata lookups per API
	// node (metadata.person_refresh_per_minute).
	PersonRefreshPerMinute int
	// FallbackLanguage is the language refreshes fall back to before the
	// original language (metadata.fallback_language). Empty means none: the
	// setting's "original" value. An empty stored setting is the default, en.
	FallbackLanguage string
	// SavedLanguages is the languages providers' titles and descriptions are
	// saved in (metadata.saved_languages).
	SavedLanguages string
}

// ClientIPConfig holds client IP resolution settings.
type ClientIPConfig struct {
	// TrustedProxies is the comma-separated CIDR list of reverse proxies
	// whose X-Forwarded-For headers are trusted ("" = built-in defaults).
	TrustedProxies string
}

type ArtworkConfig struct {
	StorageBackend string
	LocalPath      string
}

// Config is the top-level configuration for Silo.
type Config struct {
	Server               ServerConfig
	Database             DatabaseConfig
	S3                   S3Config
	UserDB               UserDBConfig
	Scanner              ScannerConfig
	Matcher              MatcherConfig
	Artwork              ArtworkConfig
	Metadata             MetadataConfig
	Markers              MarkersConfig
	Playback             PlaybackConfig
	Redis                RedisConfig
	RateLimit            RateLimitConfig
	Auth                 AuthConfig
	JellyfinCompat       JellyfinCompatConfig
	AudiobookshelfCompat AudiobookshelfCompatConfig
	Recommendations      RecommendationsConfig
	AI                   AIConfig
	SubtitleAI           SubtitleAIConfig
	MetadataAI           MetadataAIConfig
	Understory           UnderstoryConfig
	Download             DownloadConfig
	Policy               PolicyConfig
	ClientIP             ClientIPConfig
	TMDBAPIKey           string
	MDBListAPIKey        string
	// SyncEnabled permits new Silo Sync enrollment on this API process.
	SyncEnabled bool `json:"-"`
}

var validModes = map[string]bool{
	"integrated": true,
	"api":        true,
	"proxy":      true,
	"transcode":  true,
	"frontend":   true,
}

// dayRegexp matches duration strings with "d" suffix (e.g., "30d").
var dayRegexp = regexp.MustCompile(`^(\d+)d$`)

const playbackTranscodeDirSettingKey = "playback.transcode_dir"
const downloadArtifactDirSettingKey = "download.artifact_dir"

// Prepared-download retention settings.
const (
	DownloadArtifactCacheHoursSettingKey      = "download.artifact_cache_hours"
	DownloadArtifactDiskCeilingSettingKey     = "download.artifact_disk_ceiling_percent"
	DefaultDownloadArtifactCacheHours         = 72
	MaxDownloadArtifactCacheHours             = 720
	DefaultDownloadArtifactDiskCeilingPercent = 85
	// The ceiling stays at or below the 95% scratch fill at which a node stops
	// taking playback sessions, so prepared files alone never trip it.
	MinDownloadArtifactDiskCeilingPercent = 50
	MaxDownloadArtifactDiskCeilingPercent = 95
)

// DefaultTranscodeDir is the fallback playback.transcode_dir; download
// artifacts default to a sibling directory (see EffectiveDownloadArtifactDir).
const DefaultTranscodeDir = "/tmp/silo-transcode"

// EffectiveDownloadArtifactDir resolves the shared prepared-download artifact
// root. Keeping this path rule in config lets API and transcode-node processes
// independently derive the same destination from the same live settings.
func EffectiveDownloadArtifactDir(artifactDir, transcodeDir string) string {
	if artifactDir != "" {
		return artifactDir
	}
	if transcodeDir == "" {
		transcodeDir = DefaultTranscodeDir
	}
	// Clean first: with a trailing slash, filepath.Dir("/srv/transcode/") is
	// "/srv/transcode", which would nest the artifact root INSIDE the transcode
	// dir — where the orphaned-transcode sweep deletes non-active
	// subdirectories, i.e. it would delete prepared downloads.
	return filepath.Join(filepath.Dir(filepath.Clean(transcodeDir)), "silo-download-artifacts")
}

const DefaultJellyfinCompatEmulatedServerVersion = "12.1.0"
const DefaultJellyfinWebVersion = "12.1"
const DefaultJellyfinWebInstallDir = "/var/lib/silo/compat/jellyfin-web"
const DefaultJellyfinWebDir = DefaultJellyfinWebInstallDir + "/current"

// defaultJellyfinCompatPlaybackSessionTTL matches playback.MaxTokenTTL, the
// lifetime the compat router gives a play session when nothing overrides it.
const defaultJellyfinCompatPlaybackSessionTTL = "24h"

// parseDuration parses a duration string that supports Go's time.ParseDuration
// formats plus a custom "Nd" format for days.
// ParseDuration reads a duration setting as the server does: a Go duration,
// or a whole number of days ("30d").
func ParseDuration(s string) (time.Duration, error) { return parseDuration(s) }

func parseDuration(s string) (time.Duration, error) {
	if s == "" {
		return 0, fmt.Errorf("empty duration string")
	}

	// Check for day format first (e.g., "30d")
	if matches := dayRegexp.FindStringSubmatch(s); matches != nil {
		days, err := strconv.Atoi(matches[1])
		if err != nil {
			return 0, fmt.Errorf("invalid day duration %q: %w", s, err)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}

	// Fall back to standard Go duration parsing
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: %w", s, err)
	}
	return d, nil
}

// Validate checks that all required fields are set and values are valid.
func (c *Config) Validate() error {
	var errs []string

	if c.Server.Mode == "" || !validModes[c.Server.Mode] {
		errs = append(errs, fmt.Sprintf("server.mode %q is invalid; must be one of: %s",
			c.Server.Mode, strings.Join(validModesList(), ", ")))
	}

	// Database required for integrated, api, proxy, and transcode modes.
	needsDB := c.Server.Mode == "integrated" || c.Server.Mode == "api" ||
		c.Server.Mode == "proxy" || c.Server.Mode == "transcode"
	if needsDB && c.Database.URL == "" {
		errs = append(errs, "database.url is required for "+c.Server.Mode+" mode")
	}

	// Redis required for proxy and transcode modes.
	needsRedis := c.Server.Mode == "proxy" || c.Server.Mode == "transcode"
	if needsRedis && c.Redis.URL == "" {
		errs = append(errs, "redis.url is required for "+c.Server.Mode+" mode")
	}

	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// validModesList returns the valid modes as a sorted slice for error messages.
func validModesList() []string {
	modes := make([]string, 0, len(validModes))
	for m := range validModes {
		modes = append(modes, m)
	}
	sort.Strings(modes)
	return modes
}
