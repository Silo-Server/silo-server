// Package issues holds the issues people report on movies, series, seasons
// and episodes: what they report, the admin queue, and mirroring to an
// issue_tracker.v1 plugin. Silo is always the system of record. See
// docs/architecture/media-issues.md.
package issues

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// Target kinds.
const (
	KindMovie   = "movie"
	KindSeries  = "series"
	KindSeason  = "season"
	KindEpisode = "episode"
)

// Categories. The set is open on the wire: clients render an unknown value
// as other.
const (
	CategoryVideo     = "video"
	CategoryAudio     = "audio"
	CategorySubtitles = "subtitles"
	CategoryMetadata  = "metadata"
	CategoryVersion   = "version"
	CategoryOther     = "other"
)

// Categories lists the categories a report may name, in display order.
var Categories = []string{CategoryVideo, CategoryAudio, CategorySubtitles, CategoryMetadata, CategoryVersion, CategoryOther}

// Issue statuses.
const (
	StatusOpen      = "open"
	StatusResolved  = "resolved"
	StatusDismissed = "dismissed"
)

// Tracker states of an issue.
const (
	TrackerNone        = "none"
	TrackerPending     = "pending"
	TrackerSent        = "sent"
	TrackerUnsupported = "unsupported"
	TrackerFailed      = "failed"
	TrackerDetached    = "detached"
)

// Activity kinds, audiences and authors.
const (
	ActivityComment = "comment"
	ActivityStatus  = "status"

	AudienceReporters = "reporters"
	AudienceReport    = "report"
	AudienceAdmins    = "admins"

	AuthorReporter = "reporter"
	AuthorAdmin    = "admin"
	AuthorTracker  = "tracker"
	AuthorSystem   = "system"
)

// Limits.
const (
	MaxTextRunes             = 2000
	MaxOpenReportsPerAccount = 20
	// MaxCommentsPerReport bounds a reporter's comments on one report.
	MaxCommentsPerReport = 100
	// MaxDailyReporterWrites bounds what an account's reporting leaves in a
	// day: issues its reports opened, and its comments and status changes.
	MaxDailyReporterWrites = 100
	MaxPageSize            = 100
)

// Errors the service returns. Callers map them to problems.
var (
	ErrDisabled        = errors.New("issues: reporting is turned off")
	ErrNotFound        = errors.New("issues: not found")
	ErrQuota           = errors.New("issues: open report limit reached")
	ErrCommentLimit    = errors.New("issues: comment limit reached")
	ErrDailyLimit      = errors.New("issues: daily limit reached")
	ErrConflict        = errors.New("issues: another open issue covers the same problem")
	ErrNotSoleReporter = errors.New("issues: other people reported this problem too")
	ErrSubmissionReuse = errors.New("issues: submission id already used for a different report")
	ErrStale           = errors.New("issues: changed since it was read")
	ErrInvalidState    = errors.New("issues: not allowed in the current state")
)

// DailyLimitError is ErrDailyLimit with how long until the account's oldest
// counted write ages out of the day.
type DailyLimitError struct{ RetryAfter time.Duration }

func (e *DailyLimitError) Error() string { return ErrDailyLimit.Error() }
func (e *DailyLimitError) Unwrap() error { return ErrDailyLimit }

// FieldError is a validation failure on one input field.
type FieldError struct {
	Field   string
	Code    string
	Message string
}

func (e *FieldError) Error() string { return fmt.Sprintf("issues: %s: %s", e.Field, e.Message) }

func invalid(field, code, message string) error {
	return &FieldError{Field: field, Code: code, Message: message}
}

// Viewer is the profile acting on its own reports.
type Viewer struct {
	UserID    int
	ProfileID string
	Access    catalog.AccessFilter
}

// Admin is the administrator acting on the queue.
type Admin struct {
	UserID    int
	ProfileID string
}

// Target names what a report is about.
type Target struct {
	Kind      string
	ContentID string
}

// Snapshot is what the server records about a target when it is reported, so
// the issue stays readable and forwardable after the title leaves the
// library.
type Snapshot struct {
	Kind               string
	ContentID          string
	SeriesContentID    string
	SeasonNumber       *int
	EpisodeNumber      *int
	Numbering          string
	Title              string
	Year               *int
	EpisodeTitle       string
	EpisodeAirDate     *time.Time
	ProviderIDs        map[string]string
	EpisodeProviderIDs map[string]string
}

// AccessContentID is the catalog item whose access decides who may see the
// target: the movie or series itself, or a season's or episode's series.
func (s Snapshot) AccessContentID() string {
	if s.SeriesContentID != "" {
		return s.SeriesContentID
	}
	return s.ContentID
}

// VersionSnapshot names one version (file) of a movie or episode.
type VersionSnapshot struct {
	FileID     int    `json:"file_id"`
	FilePath   string `json:"file_path,omitempty"`
	EditionKey string `json:"edition_key,omitempty"`
	EditionRaw string `json:"edition_raw,omitempty"`
	Resolution string `json:"resolution,omitempty"`
	HDR        bool   `json:"hdr,omitempty"`
	VideoCodec string `json:"video_codec,omitempty"`
	AudioCodec string `json:"audio_codec,omitempty"`
	Container  string `json:"container,omitempty"`
	FileSize   int64  `json:"file_size,omitempty"`
	PartIndex  int    `json:"part_index,omitempty"`
	PartTotal  int    `json:"part_total,omitempty"`
	// Width, Height and DynamicRange come from the primary video track;
	// DynamicRange is a tonemap label ("sdr", "hdr10", "hdr10_plus", "hlg",
	// "dolby_vision") or empty when unknown. Snapshots taken before they
	// were recorded leave them empty.
	Width        int    `json:"width,omitempty"`
	Height       int    `json:"height,omitempty"`
	DynamicRange string `json:"dynamic_range,omitempty"`
	// LibraryID and LibraryName are the library the file was in when the
	// issue was reported, for a tracker plugin that routes by library.
	// LibraryRoot is the library folder (one of the library's configured
	// paths) that held the file, for one that routes by folder. Snapshots
	// taken before it was recorded leave it empty; filing fills it from the
	// file then.
	LibraryID   int    `json:"library_id,omitempty"`
	LibraryName string `json:"library_name,omitempty"`
	LibraryRoot string `json:"library_root,omitempty"`
}

// trackerVersion is what a tracker that routes by quality is told about the
// version.
func (v *VersionSnapshot) trackerVersion() *pluginv1.TrackerVersion {
	if v == nil {
		return nil
	}
	edition := strings.TrimSpace(v.EditionRaw)
	if edition == "" {
		edition = v.EditionKey
	}
	out := &pluginv1.TrackerVersion{
		Resolution: strings.ToLower(strings.TrimSpace(v.Resolution)), Width: int32Of(v.Width), Height: int32Of(v.Height),
		DynamicRange: v.DynamicRange, VideoCodec: strings.ToLower(v.VideoCodec), Edition: edition,
		LibraryName: v.LibraryName, LibraryRoot: v.LibraryRoot,
	}
	if v.LibraryID > 0 {
		out.LibraryId = strconv.Itoa(v.LibraryID)
	}
	return out
}

// Label names the version for people and trackers, such as
// "Director's Cut · 2160p HDR · HEVC". It is English: it is also sent to
// trackers, and clients build their own label from the fields.
func (v VersionSnapshot) Label() string {
	var parts []string
	if edition := strings.TrimSpace(v.EditionRaw); edition != "" {
		parts = append(parts, edition)
	} else if v.EditionKey != "" {
		parts = append(parts, v.EditionKey)
	}
	quality := strings.TrimSpace(v.Resolution)
	if v.HDR {
		quality = strings.TrimSpace(quality + " HDR")
	}
	if quality != "" {
		parts = append(parts, quality)
	}
	if v.VideoCodec != "" {
		parts = append(parts, strings.ToUpper(v.VideoCodec))
	}
	if v.PartTotal > 1 {
		parts = append(parts, fmt.Sprintf("part %d of %d", v.PartIndex, v.PartTotal))
	}
	return strings.Join(parts, " · ")
}

// PlaybackContext is the server's snapshot of the reporter's playback
// session, copied when the report is made. Only columns the playback stores
// persist; never the client address, device id or node URLs.
type PlaybackContext struct {
	SessionID         string                    `json:"session_id"`
	Ended             bool                      `json:"ended"`
	PlayMethod        string                    `json:"play_method,omitempty"`
	ClientName        string                    `json:"client_name,omitempty"`
	ClientVersion     string                    `json:"client_version,omitempty"`
	ClientBuild       string                    `json:"client_build,omitempty"`
	DevicePlatform    string                    `json:"device_platform,omitempty"`
	AdaptationReasons []string                  `json:"adaptation_reasons,omitempty"`
	AudioTrackIndex   *int                      `json:"audio_track_index,omitempty"`
	Subtitle          *playback.SessionSubtitle `json:"subtitle,omitempty"`
	TargetResolution  string                    `json:"target_resolution,omitempty"`
	TargetVideoCodec  string                    `json:"target_video_codec,omitempty"`
	TargetAudioCodec  string                    `json:"target_audio_codec,omitempty"`
	TargetBitrateKbps int                       `json:"target_bitrate_kbps,omitempty"`
	OutputContainer   string                    `json:"output_container,omitempty"`
	OutputProtocol    string                    `json:"output_protocol,omitempty"`
	HardwareAccel     string                    `json:"hardware_accel,omitempty"`
	ToneMapMode       string                    `json:"tone_map_mode,omitempty"`
	PlanID            string                    `json:"plan_id,omitempty"`
	VideoDecision     string                    `json:"video_decision,omitempty"`
	AudioDecision     string                    `json:"audio_decision,omitempty"`
	EndReason         string                    `json:"end_reason,omitempty"`
}

// SessionSnapshot is a playback session as the issues service needs it: who
// played what, and the context to copy.
type SessionSnapshot struct {
	UserID      int
	ProfileID   string
	MediaFileID int
	Context     PlaybackContext
}

// ClientObservations are facts only the client has, shown to admins as
// client-reported. Each field is bounded.
type ClientObservations struct {
	SubtitleDelayMS *int   `json:"subtitle_delay_ms,omitempty"`
	DroppedFrames   *int   `json:"dropped_frames,omitempty"`
	DecodeEngine    string `json:"decode_engine,omitempty"`
}

func (o *ClientObservations) validate() error {
	if o == nil {
		return nil
	}
	if o.SubtitleDelayMS != nil && (*o.SubtitleDelayMS < -600000 || *o.SubtitleDelayMS > 600000) {
		return invalid("client_observations.subtitle_delay_ms", "out_of_range", "Subtitle delay must be within ten minutes.")
	}
	if o.DroppedFrames != nil && (*o.DroppedFrames < 0 || *o.DroppedFrames > 100000000) {
		return invalid("client_observations.dropped_frames", "out_of_range", "Dropped frames is out of range.")
	}
	if len(o.DecodeEngine) > 64 {
		return invalid("client_observations.decode_engine", "out_of_range", "Decode engine is at most 64 characters.")
	}
	if strings.ContainsRune(o.DecodeEngine, 0) {
		return invalid("client_observations.decode_engine", "invalid", "Decode engine can't contain a null character.")
	}
	return nil
}

// Issue is one problem.
type Issue struct {
	ID string
	Snapshot
	MediaFileID       *int
	Version           *VersionSnapshot
	Category          string
	Status            string
	ResolutionNote    string
	ResolvedByUserID  *int
	ResolvedAt        *time.Time
	Revision          int64
	CreatedAt         time.Time
	UpdatedAt         time.Time
	ReportCount       int
	PosterPath        string
	LatestDescription string
	Tracker           TrackerLink
}

// TrackerLink is an issue's mirroring state.
type TrackerLink struct {
	ConnectionID string
	State        string
	ExternalID   string
	ExternalURL  string
	LastError    string
	SyncedAt     *time.Time
	// SharesComments says comments on the issue go to its tracker: it
	// mirrors to a connection that shares comments.
	SharesComments bool
}

// Report is one person's submission about an issue.
type Report struct {
	ID                 string
	IssueID            string
	UserID             int
	ProfileID          string
	SubmissionID       string
	Description        string
	PositionMS         *int64
	PlaybackContext    *PlaybackContext
	ClientObservations *ClientObservations
	CreatedAt          time.Time
	ReporterName       string
	// RelayState is the state of the copy of the report's words queued for
	// the tracker (a report that joined a filed issue), or empty.
	// Administrators only.
	RelayState string
}

// Activity is one timeline entry.
type Activity struct {
	ID              string
	IssueID         string
	Kind            string
	Audience        string
	ReportID        string
	AuthorKind      string
	AuthorUserID    *int
	AuthorProfileID string
	AuthorName      string
	Body            string
	StatusFrom      string
	StatusTo        string
	CreatedAt       time.Time
	// RelayState is the state of the copy queued for the tracker
	// (OutboxPending, OutboxSent, OutboxFailed, OutboxCanceled), or empty
	// when the entry was never shared. Administrators only.
	RelayState string
}

// ReportView is a reporter's view of their report: the report, the issue's
// status, and the activity addressed to them. Receipt is true when the
// viewer can no longer open the target (or it left the library); the view
// then carries no title and no activity bodies.
type ReportView struct {
	Report   Report
	Issue    Issue
	Receipt  bool
	Activity []Activity
}

// CreateInput is a new report.
type CreateInput struct {
	SubmissionID       string
	Target             Target
	MediaFileID        *int
	Category           string
	Description        string
	PositionMS         *int64
	PlaybackSessionID  string
	ClientObservations *ClientObservations
}

func (in CreateInput) validate() error {
	if len(in.SubmissionID) < 8 || len(in.SubmissionID) > 64 || strings.ContainsRune(in.SubmissionID, 0) {
		return invalid("submission_id", "invalid", "submission_id is 8 to 64 characters, such as a UUID.")
	}
	switch in.Target.Kind {
	case KindMovie, KindSeries, KindSeason, KindEpisode:
	default:
		return invalid("target.kind", "invalid", "Kind is movie, series, season or episode.")
	}
	if strings.TrimSpace(in.Target.ContentID) == "" {
		return invalid("target.content_id", "required", "content_id is required.")
	}
	if strings.ContainsRune(in.Target.ContentID, 0) {
		return invalid("target.content_id", "invalid", "content_id can't contain a null character.")
	}
	if strings.ContainsRune(in.PlaybackSessionID, 0) {
		return invalid("playback_session_id", "invalid", "playback_session_id can't contain a null character.")
	}
	if !slices.Contains(Categories, in.Category) {
		return invalid("category", "invalid", "Unknown category.")
	}
	if err := validateText("description", in.Description); err != nil {
		return err
	}
	if in.Category == CategoryOther && strings.TrimSpace(in.Description) == "" {
		return invalid("description", "required", "Describe the issue.")
	}
	if in.MediaFileID != nil && in.Target.Kind != KindMovie && in.Target.Kind != KindEpisode {
		return invalid("media_file_id", "invalid", "Only a movie or episode has versions.")
	}
	if in.PositionMS != nil && *in.PositionMS < 0 {
		return invalid("position_ms", "out_of_range", "position_ms is not negative.")
	}
	return in.ClientObservations.validate()
}

func validateText(field, text string) error {
	if len([]rune(text)) > MaxTextRunes {
		return invalid(field, "out_of_range", fmt.Sprintf("At most %d characters.", MaxTextRunes))
	}
	// Postgres text can't hold NUL; refuse it rather than fail the write.
	if strings.ContainsRune(text, 0) {
		return invalid(field, "invalid", "Text can't contain a null character.")
	}
	return nil
}

// AdminFilter selects issues for the admin queue.
type AdminFilter struct {
	Status         string // "", open, resolved, dismissed
	Category       string
	ContentID      string // matches the target or its series
	UserID         int
	TrackerState   string
	Query          string
	Limit          int
	AfterCreatedAt *time.Time
	AfterID        string
}

// Counts is the admin queue's count per status.
type Counts struct {
	Open      int
	Resolved  int
	Dismissed int
}

// IssueFile is one media file behind an issue, for administrators.
type IssueFile struct {
	VersionSnapshot
	Present bool
}

// IssueDetail is an issue with its files, reports and full timeline, for admins.
type IssueDetail struct {
	Issue       Issue
	Files       []IssueFile
	FolderPaths []string
	Reports     []Report
	Activity    []Activity
}

// ViewerFilter selects the viewer's reports.
type ViewerFilter struct {
	Status         string
	ContentID      string
	Limit          int
	AfterCreatedAt *time.Time
	AfterID        string
}

// Settings are the server-wide issue settings.
type Settings struct {
	Enabled                   bool
	ActiveTrackerConnectionID string
	Revision                  int64
	// ActiveTrackerSharesComments and ActiveTrackerCategories describe the
	// active connection (read only): whether it shares comments, and the
	// categories it takes (nil for every one).
	ActiveTrackerSharesComments bool
	ActiveTrackerCategories     []string
}
