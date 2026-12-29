// Package translation translates catalog descriptions (overviews, taglines)
// into the localization tables with an OpenAI-compatible chat model, via the
// shared AI core. Jobs are triggered manually from the metadata editor or
// automatically after a metadata refresh when the library opts in and the
// providers had no localization for its language. Results are ordinary
// localization rows (marked source='ai'), so every client receives them
// through the existing localized detail responses with no client changes.
package translation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/ai/jobrunner"
)

var (
	// ErrNotConfigured is returned when metadata translation is requested but
	// the feature is disabled or the AI endpoint is missing required settings.
	ErrNotConfigured = errors.New("metadata AI translation is not configured")
	// ErrInvalidRequest wraps caller-input validation failures so handlers can
	// map them to 400 rather than 500.
	ErrInvalidRequest = errors.New("invalid metadata translation request")
	// ErrJobNotFound is returned for unknown job IDs.
	ErrJobNotFound = errors.New("metadata translation job not found")
)

// TargetKind identifies what a job translates.
type TargetKind string

const (
	// TargetItem covers a movie or series; for series, IncludeChildren expands
	// the job to every season and episode overview.
	TargetItem TargetKind = "item"
	// TargetSeason covers one season; IncludeChildren adds the overviews of
	// that season's episodes.
	TargetSeason  TargetKind = "season"
	TargetEpisode TargetKind = "episode"
	// TargetLibrary prewarms every item of a library (with its seasons and
	// episodes) that misses a localization; ContentID is LibraryContentID.
	TargetLibrary TargetKind = "library"
)

const libraryContentIDPrefix = "library:"

// LibraryContentID is the content_id a library prewarm job is stored under.
// The prefix keeps it apart from catalog content IDs.
func LibraryContentID(libraryID int) string {
	return libraryContentIDPrefix + strconv.Itoa(libraryID)
}

// ParseLibraryContentID returns the library ID of a LibraryContentID.
func ParseLibraryContentID(contentID string) (int, bool) {
	raw, ok := strings.CutPrefix(contentID, libraryContentIDPrefix)
	if !ok {
		return 0, false
	}
	id, err := strconv.Atoi(raw)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// JobStatus is the lifecycle state of a job, shared with the other AI job
// services via jobrunner.
type JobStatus = jobrunner.Status

// Job is a persisted metadata translation job. It is serialized to the API
// as-is.
type Job struct {
	ID              int64      `json:"id"`
	TargetKind      TargetKind `json:"target_kind"`
	ContentID       string     `json:"content_id"`
	IncludeChildren bool       `json:"include_children"`
	SourceLanguage  string     `json:"source_language"`
	TargetLanguage  string     `json:"target_language"`
	Engine          string     `json:"engine"`
	Model           string     `json:"model"`
	Status          JobStatus  `json:"status"`
	Progress        float64    `json:"progress"`
	ProgressMessage string     `json:"progress_message"`
	FieldsDone      int        `json:"fields_done"`
	FieldsTotal     int        `json:"fields_total"`
	Force           bool       `json:"force"`
	ErrorMessage    string     `json:"error_message,omitempty"`
	IdempotencyKey  string     `json:"-"`
	RequestedBy     *int       `json:"-"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	HeartbeatAt     time.Time  `json:"-"`
}

// JobRequest is the input to Service.Enqueue.
type JobRequest struct {
	TargetKind      TargetKind
	ContentID       string
	TargetLanguage  string
	IncludeChildren bool
	// Force re-translates fields an earlier AI translation filled. Provider
	// and manual values are never overwritten regardless.
	Force       bool
	RequestedBy *int
	// automatic marks a job a refresh queued, which nobody is waiting for.
	automatic bool
}

// JobRepository persists metadata translation jobs.
type JobRepository interface {
	InsertJob(ctx context.Context, job *Job) error
	GetJob(ctx context.Context, id int64) (*Job, error)
	// GetActiveJobByIdempotencyKey returns a pending/running job with the given
	// key, or nil if none exists.
	GetActiveJobByIdempotencyKey(ctx context.Context, key string) (*Job, error)
	ListJobsByContent(ctx context.Context, contentID string) ([]Job, error)
	UpdateProgress(ctx context.Context, id int64, status JobStatus, progress float64, message string, fieldsDone, fieldsTotal int) error
	CompleteJob(ctx context.Context, id int64, message string, fieldsDone, fieldsTotal int) error
	FailJob(ctx context.Context, id int64, status JobStatus, message string) error
	// CancelPendingJob and ClaimPendingJob report whether the job was still
	// pending and is now cancelled or running.
	CancelPendingJob(ctx context.Context, id int64, message string) (bool, error)
	ClaimPendingJob(ctx context.Context, id int64) (bool, error)
	Heartbeat(ctx context.Context, id int64) error
	ResetStaleJobs(ctx context.Context, before time.Time, message string) (int64, error)
}

// ItemText is the translatable base-row text of a movie or series.
type ItemText struct {
	ContentID       string
	Type            string
	Title           string
	Year            int
	Overview        string
	Tagline         string
	DefaultLanguage string
	// OverviewLanguage and TaglineLanguage are the languages the texts are
	// written in, which fallback text makes differ from DefaultLanguage.
	OverviewLanguage string
	TaglineLanguage  string
	// OverviewLocked is the admin's lock on the overview and tagline, which
	// then show over a provider's text in every language.
	OverviewLocked bool
}

// ChildText is the translatable base-row text of a season or episode.
// EpisodeNumber is zero for seasons.
type ChildText struct {
	ContentID     string
	SeasonNumber  int
	EpisodeNumber int
	Overview      string
	// DefaultLanguage is the language Overview is written in; a child already
	// in the target language is never sent for translation.
	DefaultLanguage string
}

// ContentReader loads the base-row text a job translates. Implementations
// return nil (not an error) for missing rows.
type ContentReader interface {
	ItemText(ctx context.Context, contentID string) (*ItemText, error)
	SeasonTexts(ctx context.Context, seriesID string) ([]ChildText, error)
	EpisodeTexts(ctx context.Context, seriesID string) ([]ChildText, error)
	// SeasonEpisodeTexts loads one season's episodes.
	SeasonEpisodeTexts(ctx context.Context, seasonContentID string) ([]ChildText, error)
	// SeasonByID / EpisodeByID also return the parent series content ID.
	SeasonByID(ctx context.Context, contentID string) (*ChildText, string, error)
	EpisodeByID(ctx context.Context, contentID string) (*ChildText, string, error)
	// CountMissingFields counts base fields (item overview/tagline, season and
	// episode overviews) that have source text but no localized value for the
	// language — the auto-translate trigger condition.
	CountMissingFields(ctx context.Context, itemContentID, language string) (int, error)
	// LibraryItemsMissing lists, in title order, the library's items whose
	// own or children's descriptions have source text in another language and
	// no localized value for language.
	LibraryItemsMissing(ctx context.Context, libraryID int, language string) ([]string, error)
}

// idempotencyKey derives the dedup key for a job. Two requests for the same
// target, language, model, scope, and force flag collapse to one in-flight job.
func idempotencyKey(kind TargetKind, contentID, targetLang, model string, includeChildren, force bool) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s|%s|%s|%s|%t|%t", kind, contentID, targetLang, model, includeChildren, force))
	return hex.EncodeToString(sum[:])
}

// legacyIdempotencyKey is the key format before scope and force were part of
// it. Active jobs a previous release created still carry it until they finish.
func legacyIdempotencyKey(kind TargetKind, contentID, targetLang, model string) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s|%s|%s|%s", kind, contentID, targetLang, model))
	return hex.EncodeToString(sum[:])
}

// covers reports whether an active job does at least the work req asks for.
func (j *Job) covers(req JobRequest) bool {
	return (j.IncludeChildren || !req.IncludeChildren) && (j.Force || !req.Force)
}

// coveringKeys lists the keys of every job that would do at least the work of
// a request: the same target with the same or wider scope, forced or not when
// the request is not forced. A forced request is only covered by a forced job,
// because a plain job skips fields that already have a value.
func coveringKeys(kind TargetKind, contentID, targetLang, model string, includeChildren, force bool) []string {
	keys := []string{idempotencyKey(kind, contentID, targetLang, model, includeChildren, force)}
	if !includeChildren {
		keys = append(keys, idempotencyKey(kind, contentID, targetLang, model, true, force))
	}
	if !force {
		keys = append(keys, idempotencyKey(kind, contentID, targetLang, model, includeChildren, true))
		if !includeChildren {
			keys = append(keys, idempotencyKey(kind, contentID, targetLang, model, true, true))
		}
	}
	return keys
}
