package intromarkers

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/models"
)

// AlgorithmVersion keys the fingerprint cache; changing it discards every
// stored fingerprint. Bump AnalysisBehaviorVersion instead to re-run season
// comparisons over cached fingerprints.
//
// The algorithm identifiers are persisted with each marker. A new version
// needs a rank in markers.scannerAlgorithmPriority above the one it replaces,
// or re-analysis cannot overwrite markers the old version wrote.
const (
	AlgorithmVersion            = 1
	AnalysisBehaviorVersion     = 10
	ChapterAlgorithm            = "chapter:v1"
	ChapterSilenceAlgorithm     = "chapter:silence:v2"
	EpisodeVersionCopyAlgorithm = "episode-version-copy:v1"
	ChromaprintAlgorithm        = "chromaprint:v5"
	ChromaprintFormat           = "chromaprint:raw:uint32le"
	DefaultPointHopSeconds      = 0.123

	// ChromaprintAnchorAlgorithm marks an intro placed from another episode's
	// known intro (anchor.go). The marker writer treats it and
	// ChromaprintAlgorithm as one detector version, so each replaces the other
	// when a season's anchors come or go.
	ChromaprintAnchorAlgorithm = "chromaprint:anchor:v5"

	// This season match disproved the file's own chapter and outranks it.
	ChromaprintRecapAlgorithm = markers.ChromaprintRecapAlgorithm

	// Credits algorithm identifiers. Credits season comparisons are keyed by
	// CreditsAnalysisConfigHash; bump CreditsBehaviorVersion to re-run them
	// over cached credits fingerprints.
	CreditsBehaviorVersion      = 5
	CreditsChapterAlgorithm     = "credits-chapter:v1"
	CreditsVersionCopyAlgorithm = "credits-version-copy:v1"
	CreditsAudioAlgorithm       = "credits-audio:v2" //nolint:gosec // G101: a detector identifier, not a credential.
	CreditsAudioVideoAlgorithm  = "credits-audio:video:v2"
	CreditsVideoAlgorithm       = "credits-video:v2"

	// chromaprintAlgorithmFamily prefixes every Chromaprint intro identifier
	// local analysis has stored, current and superseded, including the
	// subtitle-refined ones markers.scannerAlgorithmPriority ranks.
	chromaprintAlgorithmFamily = "chromaprint:"

	// legacyChapterSilenceAlgorithm extended chapter ends by up to 30 seconds.
	// The silence backfill revisits its markers under the current limit.
	legacyChapterSilenceAlgorithm = "chapter:silence:v1"
)

type Config struct {
	FFmpegPath                     string
	MaxParallelFFmpeg              int
	AnalysisPercent                int
	AnalysisLengthLimitMinutes     int
	MinimumIntroDurationSeconds    int
	MaximumIntroDurationSeconds    int
	SilenceRefinementEnabled       bool
	SilenceWindowBeforeSeconds     float64
	SilenceWindowAfterSeconds      float64
	SilenceMinimumDurationSeconds  float64
	SilenceNoiseThresholdDB        *int
	SilenceMinimumExtensionSeconds float64
	SilenceMaximumExtensionSeconds float64
	SilenceBackfillLimit           int
	SilenceBackfillMaxDuration     time.Duration
	// HWAccel and HWDevice are the playback.hw_accel and playback.hw_device
	// settings. Credits tail passes decode keyframes on the hardware they
	// resolve to and fall back to software (see hwdecode.go). They shape no
	// artifact or hash.
	HWAccel  string
	HWDevice string

	// attemptTimeout, when positive, replaces every analysis run's deadline
	// (see analysisDeadline). Tests set it.
	attemptTimeout time.Duration
}

// Intro duration bounds for a Chromaprint match. A match usually comes out a
// few seconds shorter than the intro, so a floor of twelve seconds missed
// most intros under fifteen. In replay against authored chapters, eight
// instead of twelve found about one more intro in twenty, nearly all of them
// under twenty seconds long, for about seven more matches in the wrong place
// per thousand; going below eight found no more. A match under
// shortIntroSeconds still needs two partner episodes. Three minutes covers
// long drama openings, inside TheIntroDB's limit.
const (
	defaultMinimumIntroDurationSeconds = 8
	defaultMaximumIntroDurationSeconds = 180
)

// The fingerprint cache key once hashed the intro duration bounds, which do not
// shape a fingerprint. They are hashed as these fixed values so the bounds can
// change without discarding every cached fingerprint.
const (
	fingerprintKeyMinimumIntroSeconds = 15
	fingerprintKeyMaximumIntroSeconds = 120
)

// defaultSilenceMaximumExtensionSeconds bounds how far a silence may move an
// authored intro chapter's end. Short extensions catch music that rings past
// the chapter mark; against Chromaprint's audio match, extensions of five
// seconds or more mostly overshot the chapter end into the episode.
const defaultSilenceMaximumExtensionSeconds = 5

// DefaultDetectionWorkers is how many seasons intro detection analyzes at
// once, and so how many ffmpeg processes it runs, unless an administrator
// raises markers.detection_workers. One keeps a shared server's storage and
// CPU free for playback.
const DefaultDetectionWorkers = 1

func DefaultConfig(ffmpegPath string) Config {
	if strings.TrimSpace(ffmpegPath) == "" {
		ffmpegPath = "ffmpeg"
	}
	return Config{
		FFmpegPath:                     ffmpegPath,
		MaxParallelFFmpeg:              DefaultDetectionWorkers,
		AnalysisPercent:                25,
		AnalysisLengthLimitMinutes:     10,
		MinimumIntroDurationSeconds:    defaultMinimumIntroDurationSeconds,
		MaximumIntroDurationSeconds:    defaultMaximumIntroDurationSeconds,
		SilenceRefinementEnabled:       true,
		SilenceWindowBeforeSeconds:     3,
		SilenceWindowAfterSeconds:      30,
		SilenceMinimumDurationSeconds:  0.33,
		SilenceNoiseThresholdDB:        intPtr(-50),
		SilenceMinimumExtensionSeconds: 0.5,
		SilenceMaximumExtensionSeconds: defaultSilenceMaximumExtensionSeconds,
		SilenceBackfillLimit:           2000,
		SilenceBackfillMaxDuration:     45 * time.Minute,
	}
}

func (c Config) normalized() Config {
	if strings.TrimSpace(c.FFmpegPath) == "" {
		c.FFmpegPath = "ffmpeg"
	}
	if c.MaxParallelFFmpeg <= 0 {
		c.MaxParallelFFmpeg = 1
	}
	if c.AnalysisPercent <= 0 {
		c.AnalysisPercent = 25
	}
	if c.AnalysisLengthLimitMinutes <= 0 {
		c.AnalysisLengthLimitMinutes = 10
	}
	if c.MinimumIntroDurationSeconds <= 0 {
		c.MinimumIntroDurationSeconds = defaultMinimumIntroDurationSeconds
	}
	if c.MaximumIntroDurationSeconds <= 0 {
		c.MaximumIntroDurationSeconds = defaultMaximumIntroDurationSeconds
	}
	if c.SilenceWindowBeforeSeconds <= 0 {
		c.SilenceWindowBeforeSeconds = 3
	}
	if c.SilenceWindowAfterSeconds <= 0 {
		c.SilenceWindowAfterSeconds = 30
	}
	if c.SilenceMinimumDurationSeconds <= 0 {
		c.SilenceMinimumDurationSeconds = 0.33
	}
	if c.SilenceNoiseThresholdDB == nil || *c.SilenceNoiseThresholdDB > 0 {
		c.SilenceNoiseThresholdDB = intPtr(-50)
	}
	if c.SilenceMinimumExtensionSeconds <= 0 {
		c.SilenceMinimumExtensionSeconds = 0.5
	}
	if c.SilenceMaximumExtensionSeconds <= 0 {
		c.SilenceMaximumExtensionSeconds = defaultSilenceMaximumExtensionSeconds
	}
	if c.SilenceBackfillLimit <= 0 {
		c.SilenceBackfillLimit = 2000
	}
	if c.SilenceBackfillMaxDuration <= 0 {
		c.SilenceBackfillMaxDuration = 45 * time.Minute
	}
	return c
}

func intPtr(value int) *int {
	return &value
}

// ConfigHash keys the fingerprint cache. Only the analysis window shapes a
// fingerprint.
func (c Config) ConfigHash() string {
	c = c.normalized()
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%d:%d:%d",
		c.AnalysisPercent,
		c.AnalysisLengthLimitMinutes,
		fingerprintKeyMinimumIntroSeconds,
		fingerprintKeyMaximumIntroSeconds,
	)))
	return hex.EncodeToString(sum[:])[:16]
}

// AnalysisConfigHash keys season analysis state: the fingerprint key plus
// every setting that changes a season's result without changing its
// fingerprints.
func (c Config) AnalysisConfigHash() string {
	c = c.normalized()
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%d:%d",
		c.ConfigHash(),
		AnalysisBehaviorVersion,
		c.MinimumIntroDurationSeconds,
		c.MaximumIntroDurationSeconds,
	)))
	return hex.EncodeToString(sum[:])[:16]
}

// SilenceConfigHash identifies the settings a chapter silence refinement runs
// with, so a recorded attempt stops matching when any of them change. It does
// not cover the refiner's code: bump ChapterSilenceAlgorithm when a change to
// RefineChapterEnd should re-run files already recorded as no improvement.
func (c Config) SilenceConfigHash() string {
	c = c.normalized()
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%.3f:%.3f:%.3f:%d:%.3f:%.3f",
		ChapterSilenceAlgorithm,
		c.SilenceWindowBeforeSeconds,
		c.SilenceWindowAfterSeconds,
		c.SilenceMinimumDurationSeconds,
		*c.SilenceNoiseThresholdDB,
		c.SilenceMinimumExtensionSeconds,
		c.SilenceMaximumExtensionSeconds,
	)))
	return hex.EncodeToString(sum[:])[:16]
}

type Candidate struct {
	ContentID       string
	ExtraID         string
	SeasonNumber    int
	EpisodeNumber   int
	FileModifiedAt  *time.Time
	FileID          int
	EpisodeID       string
	SeasonID        string
	MediaFolderID   int
	FilePath        string
	FileHash        string
	FileSize        int64
	DurationSeconds float64
	// MarkersInvalidatedAt is when the database last cleared the file's
	// derived markers because its identity changed; nil when it never did.
	MarkersInvalidatedAt *time.Time
	// CodecVideo and CodecAudio are the probed codecs of the file's first
	// video and audio streams, empty when it has none.
	CodecVideo string
	CodecAudio string
	// VideoBitDepth is the probed bit depth of the first video stream, zero
	// when unknown. Hardware decoding on VideoToolbox needs it.
	VideoBitDepth int
	EditionKey    string
	// AudioLanguage is the language the file is grouped by: its own audio's,
	// or, when that has none, the one groupUntaggedAudio gave it.
	AudioLanguage string
	Chapters      []models.MediaChapter
	ChaptersHash  string
	// SubtitleInventory lists the file's subtitles for InputSignature
	// (subtitleInventory).
	SubtitleInventory      string
	IntroStart             *float64
	IntroEnd               *float64
	IntroMarkersSource     *string
	IntroMarkersConfidence *float64
	IntroMarkersAlgorithm  *string
	IntroMarkersDetectedAt *time.Time
	// Used to check a chapter against a pair and admit the file to comparison.
	// Provider times never place or anchor a local marker.
	ProviderIntros []models.MarkerSegment
	// The season group sets this hint before the fingerprint cache lookup.
	recap recapChapter
	// Credits fields let each marker kind be judged on its own; see
	// Candidate.marker.
	CreditsStart             *float64
	CreditsEnd               *float64
	CreditsMarkersSource     *string
	CreditsMarkersConfidence *float64
	CreditsMarkersAlgorithm  *string
	// PreviewStart is where the file's preview marker starts, which ends
	// any credits it starts inside.
	PreviewStart  *float64
	MarkersSource *string
}

// expectedFile preserves the file identity, intro and chapter evidence an
// analysis read before a concurrent scan or probe can change them.
func (c Candidate) expectedFile() *models.MediaFile {
	return &models.MediaFile{
		ID:             c.FileID,
		ContentID:      c.ContentID,
		EpisodeID:      c.EpisodeID,
		ExtraID:        c.ExtraID,
		SeasonNumber:   c.SeasonNumber,
		EpisodeNumber:  c.EpisodeNumber,
		FileHash:       c.FileHash,
		FileSize:       c.FileSize,
		FileModifiedAt: c.FileModifiedAt,
		Duration:       int(c.DurationSeconds),
		Chapters:       c.Chapters,

		IntroStart:             c.IntroStart,
		IntroEnd:               c.IntroEnd,
		IntroMarkersAlgorithm:  c.IntroMarkersAlgorithm,
		IntroMarkersConfidence: c.IntroMarkersConfidence,
		IntroMarkersDetectedAt: c.IntroMarkersDetectedAt,
	}
}

// AnalysisGroupKey names the files of a season that detection compares with
// each other: those of one edition and audio language, with the files whose
// audio has no language (groupUntaggedAudio). A file's presentation
// group does not split them: the candidate query leaves out the parts of a
// split episode, and a file with a part in its name but no part total ("The
// Story, Part 1") counts as a whole episode (scanner's variantPartTotals).
// The leading "default" keeps the keys stored in season state.
func (c Candidate) AnalysisGroupKey() string {
	edition := strings.TrimSpace(c.EditionKey)
	if edition == "" {
		edition = "default"
	}
	audio := strings.TrimSpace(c.AudioLanguage)
	if audio == "" {
		audio = undeterminedLanguage
	}
	return "default|" + edition + "|" + audio
}

// undeterminedLanguage is the ISO 639 code for audio of unknown language, and
// the language in the group key of files without one.
const undeterminedLanguage = "und"

// audioUntagged reports that the file's audio names no language.
func (c Candidate) audioUntagged() bool {
	language := strings.TrimSpace(c.AudioLanguage)
	return language == "" || strings.EqualFold(language, undeterminedLanguage)
}

// groupUntaggedAudio puts the candidates whose audio has no language in the
// group of the season's most common one: the language most episodes of their
// season, library, and edition have, the first by name on a tie. A missing tag
// says nothing about the audio, and a file left alone for it is compared with
// nothing. A dub that shares no audio with the group still matches only its own
// episodes, though its theme counts toward the length usual in the season
// (usualIntroDuration). Candidates of a season without a language keep a group
// of their own.
//
// season must hold every eligible file of the candidates' seasons, so that a
// file is in the same group however its analysis started. It may be candidates.
func groupUntaggedAudio(candidates, season []Candidate) {
	// Each group of untagged files, with the episodes that have each language.
	groups := map[seasonGroupID]map[string]map[string]struct{}{}
	for i := range candidates {
		if candidates[i].audioUntagged() {
			groups[untaggedGroupKey(candidates[i])] = map[string]map[string]struct{}{}
		}
	}
	if len(groups) == 0 {
		return
	}
	for i := range season {
		if season[i].audioUntagged() {
			continue
		}
		languages, ok := groups[untaggedGroupKey(season[i])]
		if !ok {
			continue
		}
		language := strings.TrimSpace(season[i].AudioLanguage)
		if languages[language] == nil {
			languages[language] = map[string]struct{}{}
		}
		languages[language][season[i].EpisodeID] = struct{}{}
	}
	for i := range candidates {
		if !candidates[i].audioUntagged() {
			continue
		}
		common, episodes := "", 0
		for language, having := range groups[untaggedGroupKey(candidates[i])] {
			if len(having) > episodes || len(having) == episodes && language < common {
				common, episodes = language, len(having)
			}
		}
		candidates[i].AudioLanguage = common
	}
}

// untaggedGroupKey is the season group candidate would be in without an audio
// language.
func untaggedGroupKey(candidate Candidate) seasonGroupID {
	candidate.AudioLanguage = ""
	return seasonGroupKey(candidate)
}

type Segment struct {
	Start      float64
	End        float64
	Confidence float64
	Algorithm  string
}

// MarkerPatch is a detected marker of one kind to write onto a file.
type MarkerPatch struct {
	Kind         markerKind
	ExpectedFile *models.MediaFile
	FileID       int
	Start        float64
	End          float64
	Source       string
	Confidence   float64
	Algorithm    string
	DetectedAt   time.Time

	ReplaceScannerIntro bool
	IntroCopySource     *models.MediaFile
}

// MarkerWithdrawal takes back a file's marker of one kind that local analysis
// wrote with Algorithm, when its current rules no longer produce it.
type MarkerWithdrawal struct {
	Kind         markerKind
	ExpectedFile *models.MediaFile
	FileID       int
	Algorithm    string
}

type Fingerprint struct {
	MediaFileID           int
	FileHash              string
	FileSize              int64
	DurationSeconds       float64
	WindowStartSeconds    float64
	WindowEndSeconds      float64
	AlgorithmVersion      int
	ConfigHash            string
	FingerprintFormat     string
	SampleDurationSeconds float64
	Points                []uint32
	// Silences are the silences of an intro fingerprint's window, in media
	// seconds, when FingerprintFormat is chromaprintSilenceFormat.
	Silences []mediasample.Interval
}

type SeasonState struct {
	SeasonID         string
	MediaFolderID    int
	AnalysisGroupKey string
	InputSignature   string
	EpisodeCount     int
	FileCount        int
	Status           string
	MarkersWritten   int
	LastError        string
	AnalyzedAt       time.Time
}

const (
	seasonStatusComplete = "complete"
	seasonStatusNotFound = "not_found"
	seasonStatusFailed   = "failed"
	// seasonStatusPartial marks a group analyzed while some fingerprint
	// extractions failed. It is retried after partialSeasonRetryInterval
	// even when its inputs have not changed.
	seasonStatusPartial = "partial"
	// seasonStatusAttempted is the status of the rows under seasonAttemptHash.
	seasonStatusAttempted = "attempted"

	partialSeasonRetryInterval = 7 * 24 * time.Hour
)

// seasonAttemptHash keys, in place of an analysis hash, the row that holds when
// a scheduled run last started to analyze a season group for kind. It only sets
// the order of the work (ListEpisodeSeasons, sortGroupJobs). Whether an analysis
// still stands is decided from the rows under the analysis hashes, which an
// attempt never touches.
func seasonAttemptHash(kind markerKind) string {
	return "attempt:" + kind.String()
}

// settled reports whether a stored analysis still stands for unchanged
// inputs at now.
func (s SeasonState) settled(now time.Time) bool {
	switch s.Status {
	case seasonStatusComplete, seasonStatusNotFound:
		return true
	case seasonStatusPartial:
		return now.Sub(s.AnalyzedAt) < partialSeasonRetryInterval
	default:
		return false
	}
}

// standsFor reports whether s, which may be nil, is an analysis that still
// stands at now for a group whose inputs have signature.
func (s *SeasonState) standsFor(signature string, now time.Time) bool {
	return s != nil && s.InputSignature == signature && s.settled(now)
}

const (
	silenceAttemptNoImprovement = "no_improvement"
	silenceAttemptFailed        = "failed"
)

// SilenceRefinementAttempt records a chapter silence refinement that kept the
// chapter boundary, together with the inputs it ran against.
type SilenceRefinementAttempt struct {
	MediaFileID     int
	ConfigHash      string
	FileHash        string
	FileSize        int64
	DurationSeconds float64
	ChaptersHash    string
	IntroStart      float64
	IntroEnd        float64
	Status          string
	RecordedBy      string
	FailureCount    int
	LastError       string
	AttemptedAt     time.Time
	RetryAfter      *time.Time
}

func (a SilenceRefinementAttempt) sameInputs(other SilenceRefinementAttempt) bool {
	return a.MediaFileID == other.MediaFileID &&
		a.ConfigHash == other.ConfigHash &&
		a.FileHash == other.FileHash &&
		a.FileSize == other.FileSize &&
		a.DurationSeconds == other.DurationSeconds &&
		a.ChaptersHash == other.ChaptersHash &&
		a.IntroStart == other.IntroStart &&
		a.IntroEnd == other.IntroEnd
}

type RunSummary struct {
	// failedSeasons are the seasons of the files addFileError noted.
	failedSeasons map[string]struct{}

	LibrariesScanned            int      `json:"libraries_scanned"`
	FilesConsidered             int      `json:"files_considered"`
	SeasonGroupsConsidered      int      `json:"season_groups_considered"`
	FingerprintsComputed        int      `json:"fingerprints_computed"`
	FingerprintCacheHits        int      `json:"fingerprint_cache_hits"`
	FingerprintExtractionErrors int      `json:"fingerprint_extraction_errors"`
	ChapterMarkersWritten       int      `json:"chapter_markers_written"`
	ChromaprintMarkersWritten   int      `json:"chromaprint_markers_written"`
	ChromaprintMarkersWithdrawn int      `json:"chromaprint_markers_withdrawn"`
	ChapterMarkersWithdrawn     int      `json:"chapter_markers_withdrawn"`
	GroupsNotFound              int      `json:"groups_not_found"`
	GroupsSkipped               int      `json:"groups_skipped"`
	Errors                      []string `json:"errors,omitempty"`
	ChromaprintSupported        bool     `json:"chromaprint_supported"`
	ChromaprintSupportMessage   string   `json:"chromaprint_support_message,omitempty"`
	SilenceRefinementsAttempted int      `json:"silence_refinements_attempted"`
	SilenceRefinementsApplied   int      `json:"silence_refinements_applied"`
	SilenceRefinementErrors     int      `json:"silence_refinement_errors"`
	EpisodeVersionMarkersCopied int      `json:"episode_version_markers_copied"`
	SilenceBackfillConsidered   int      `json:"silence_backfill_considered"`
	// AnchorMarkersWritten counts the ChromaprintMarkersWritten that were
	// placed from an anchor episode.
	AnchorMarkersWritten int `json:"anchor_markers_written"`
	// DisplacedChapterIntrosWithdrawn counts chapter intros cleared because the
	// season's own comparison found that block at a different placement in the
	// same file: the chapter list was authored for another cut of the episode.
	DisplacedChapterIntrosWithdrawn int `json:"displaced_chapter_intros_withdrawn"`
	// Credits counters. Credits season groups and tail fingerprints are
	// counted apart from the intro groups and fingerprints above.
	CreditsSeasonGroupsConsidered int `json:"credits_season_groups_considered"`
	CreditsGroupsNotFound         int `json:"credits_groups_not_found"`
	CreditsGroupsSkipped          int `json:"credits_groups_skipped"`
	CreditsChapterMarkersWritten  int `json:"credits_chapter_markers_written"`
	CreditsVersionMarkersCopied   int `json:"credits_version_markers_copied"`
	// CreditsChapterMarkersWithdrawn counts chapter credits cleared because
	// the file's chapters no longer produce them.
	CreditsChapterMarkersWithdrawn int `json:"credits_chapter_markers_withdrawn"`
	CreditsFingerprintsComputed    int `json:"credits_fingerprints_computed"`
	CreditsFingerprintCacheHits    int `json:"credits_fingerprint_cache_hits"`
	CreditsFingerprintErrors       int `json:"credits_fingerprint_errors"`
	CreditsAudioMarkersWritten     int `json:"credits_audio_markers_written"`
	CreditsRejected                int `json:"credits_rejected"`
	// Credits tail pass counters: keyframe statistics and silences of the
	// files whose credits are placed, and the markers video helped place.
	CreditsTailScansComputed        int `json:"credits_tail_scans_computed"`
	CreditsTailCacheHits            int `json:"credits_tail_cache_hits"`
	CreditsTailScanErrors           int `json:"credits_tail_scan_errors"`
	CreditsTailUnusable             int `json:"credits_tail_unusable"`
	CreditsAudioVideoMarkersWritten int `json:"credits_audio_video_markers_written"`
	CreditsVideoMarkersWritten      int `json:"credits_video_markers_written"`
	// Movie counters. Movies get credits only, from chapters and video; the
	// credits tail counters above include their tail passes.
	MoviesConsidered           int `json:"movies_considered"`
	MovieCreditsMarkersWritten int `json:"movie_credits_markers_written"`
	// MovieBudgetExhausted reports that the run stopped starting movies
	// when the movie budget ran out; the rest wait for the next run.
	MovieBudgetExhausted bool `json:"movie_budget_exhausted"`
	// EpisodeBudgetExhausted reports that the episodes stopped early to
	// leave the movies their share of the run's time limit; the rest wait
	// for the next run.
	EpisodeBudgetExhausted bool `json:"episode_budget_exhausted"`
}

// addFileError records an error that left work on c's file undone, so its
// season has to be checked again by the next run.
func (s *RunSummary) addFileError(c Candidate, err error) {
	s.Errors = append(s.Errors, fmt.Sprintf("file %d: %v", c.FileID, err))
	if s.failedSeasons == nil {
		s.failedSeasons = map[string]struct{}{}
	}
	s.failedSeasons[c.SeasonID] = struct{}{}
}
