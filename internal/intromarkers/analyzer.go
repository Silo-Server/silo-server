package intromarkers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/buildinfo"
	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/mediaartifact"
	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/models"
)

type Analyzer struct {
	repo      introRepository
	extractor fingerprintExtractor
	refiner   boundaryRefiner
	config    Config
	logger    *slog.Logger
	// tailSampler runs credits tail passes. Nil leaves credits to chapters
	// and audio.
	tailSampler creditsTailSampler
	// movieSampler runs movie tail passes. Nil leaves movie credits to
	// chapters.
	movieSampler movieTailSampler
	// hardware is where the tail samplers decode keyframes; SetHardwareDecode
	// updates it. Nil when the samplers are replaced.
	hardware *mediasample.HardwareResolver
	// movieBudget bounds how long a scheduled run starts new movies; zero
	// means movieCreditsRunBudget. now, when set, replaces time.Now for it.
	movieBudget time.Duration
	now         func() time.Time
	// moviePageSize is how many movies a scheduled run lists at a time;
	// zero means movieCandidatePageSize.
	moviePageSize int
	// node names this server in recorded silence refinement failures, which
	// only defer retries on the server that recorded them.
	node string
	// build names the running build in recorded season checks
	// (buildIdentity). Empty records none and checks every season.
	build string
	// slotsMu guards workers and the ffmpegSlots pointer, which SetWorkers
	// sets when the markers.detection_workers setting changes.
	slotsMu sync.Mutex
	// workers is how many season groups, and silence backfill shares, run at
	// once. Zero falls back to config.MaxParallelFFmpeg.
	workers int
	// ffmpegSlots bounds the ffmpeg processes this analyzer runs at once across
	// the nightly run and its season workers, with a slot reserved for
	// analysis started from playback (see WithPlaybackPriority). Nil means no
	// shared bound.
	ffmpegSlots *mediasample.Limiter
	// lookupSlots bounds concurrent fingerprint cache reads across every group
	// being analyzed; see fingerprintLookupSlots.
	lookupOnce  sync.Once
	lookupSlots chan struct{}
	// tailWarnOnce logs once that ffmpeg cannot run the credits tail pass.
	tailWarnOnce sync.Once
	// movieWarnOnce logs once that ffmpeg cannot run the movie tail pass.
	movieWarnOnce sync.Once
}

// maxConcurrentFingerprintLookups caps the database connections fingerprint
// cache reads hold at once. Each candidate in a season looks up its cache
// entry concurrently, and several seasons run at once, so without a cap the
// nightly run could take the whole pool and starve API requests.
const maxConcurrentFingerprintLookups = 4

// WithPlaybackPriority marks analysis a viewer is waiting on, letting it use
// the ffmpeg slot reserved for playback and run ffmpeg at normal process
// priority. Background callers, such as admin refreshes, must not use it or
// they would queue ahead of playback.
func WithPlaybackPriority(ctx context.Context) context.Context {
	return mediasample.WithInteractive(ctx)
}

type introRepository interface {
	CountEnabledLibraries(ctx context.Context) (int, error)
	ListEpisodeSeasons(ctx context.Context) ([]string, error)
	ListEligibleCandidatePage(ctx context.Context, seasonIDs []string, rules seasonCheckRules) (episodeCandidatePage, error)
	RecordSeasonChecks(ctx context.Context, rules seasonCheckRules, checks []seasonCheck) error
	ListCandidatesForEpisode(ctx context.Context, episodeID string) ([]Candidate, error)
	ListCandidatesForGroup(ctx context.Context, mediaFolderID int, seasonID, analysisGroupKey string) ([]Candidate, error)
	ListChapterSilenceBackfillCandidates(ctx context.Context, limit int, cfg Config, node string) ([]Candidate, error)
	ListMovieCandidates(ctx context.Context, node string, after *movieCandidateCursor, limit int) ([]Candidate, *movieCandidateCursor, error)
	ListMovieCandidatesForItem(ctx context.Context, contentID string) ([]Candidate, error)
	ListMovieCandidatesForFile(ctx context.Context, fileID int) ([]Candidate, error)
	LoadSilenceRefinementAttempt(ctx context.Context, fileID int) (*SilenceRefinementAttempt, error)
	UpsertSilenceRefinementAttempt(ctx context.Context, attempt SilenceRefinementAttempt) error
	PatchMarker(ctx context.Context, patch MarkerPatch) (bool, error)
	WithdrawMarker(ctx context.Context, withdrawal MarkerWithdrawal) (bool, error)
	LoadSeasonState(ctx context.Context, state SeasonState, analysisHash string) (*SeasonState, error)
	UpsertSeasonState(ctx context.Context, state SeasonState, analysisHash string) error
	UnsettleSeasonState(ctx context.Context, state SeasonState, analysisHash string) error
	LoadFingerprint(ctx context.Context, candidate Candidate, cfg Config) (*Fingerprint, error)
	UpsertFingerprint(ctx context.Context, fp Fingerprint) error
	LoadArtifacts(ctx context.Context, fileIDs []int, key mediaartifact.Key) (map[int]mediaartifact.Artifact, error)
	UpsertArtifact(ctx context.Context, a mediaartifact.Artifact) error
	RecordArtifactFailure(ctx context.Context, failure mediaartifact.Failure) error
}

type fingerprintExtractor interface {
	Preflight(ctx context.Context) error
	// Extract fingerprints a candidate's opening audio for intros.
	Extract(ctx context.Context, candidate Candidate) (Fingerprint, bool, error)
	// ExtractCredits fingerprints a candidate's tail audio for credits.
	ExtractCredits(ctx context.Context, candidate Candidate) (Fingerprint, bool, error)
}

func NewAnalyzer(repo *Repository, config Config, logger *slog.Logger) *Analyzer {
	config = config.normalized()
	if logger == nil {
		logger = slog.Default()
	}
	node, _ := os.Hostname()
	if node == "" {
		node = "silo"
	}
	extractor := NewChromaprintExtractor(config)
	extractor.logger = logger
	return &Analyzer{
		repo:         repo,
		extractor:    extractor,
		tailSampler:  extractor,
		movieSampler: extractor,
		hardware:     extractor.hardware,
		refiner:      NewSilenceBoundaryRefiner(config),
		config:       config,
		logger:       logger,
		node:         node,
		build:        buildIdentity(buildinfo.Current()),
		workers:      config.MaxParallelFFmpeg,
		ffmpegSlots:  mediasample.NewLimiter(config.MaxParallelFFmpeg),
	}
}

// SetHardwareDecode applies the playback.hw_accel and playback.hw_device
// settings to the next credits tail pass without a restart.
func (a *Analyzer) SetHardwareDecode(accel, device string) {
	if a.hardware != nil {
		a.hardware.Set(accel, device)
	}
}

// SetWorkers applies the markers.detection_workers setting: how many season
// groups are analyzed at once and how many ffmpeg processes they may run. Less
// than one means DefaultDetectionWorkers. The change applies to new work
// without waiting for a run to finish; after a decrease, extractions already
// running finish before new ones start.
func (a *Analyzer) SetWorkers(n int) {
	if n <= 0 {
		n = DefaultDetectionWorkers
	}
	a.slotsMu.Lock()
	defer a.slotsMu.Unlock()
	if a.workers == n && a.ffmpegSlots != nil {
		return
	}
	a.workers = n
	if a.ffmpegSlots == nil {
		a.ffmpegSlots = mediasample.NewLimiter(n)
		return
	}
	a.ffmpegSlots.Resize(n)
}

// nodeName names this server in recorded analysis failures.
func (a *Analyzer) nodeName() string {
	if a.node != "" {
		return a.node
	}
	return "silo"
}

// workerCount is the current number of season workers.
func (a *Analyzer) workerCount() int {
	a.slotsMu.Lock()
	defer a.slotsMu.Unlock()
	if a.workers > 0 {
		return a.workers
	}
	return max(1, a.config.normalized().MaxParallelFFmpeg)
}

func (a *Analyzer) sharedSlots() *mediasample.Limiter {
	a.slotsMu.Lock()
	defer a.slotsMu.Unlock()
	return a.ffmpegSlots
}

// acquireFFmpeg waits for an ffmpeg slot and returns its release. Interactive
// analysis may also take the reserved slot, so it never waits behind the
// nightly queue for more than one extraction.
func (a *Analyzer) acquireFFmpeg(ctx context.Context) (func(), error) {
	slots := a.sharedSlots()
	if slots == nil {
		return func() {}, ctx.Err()
	}
	return slots.Acquire(ctx)
}

// fingerprintLookupSlots returns the analyzer-wide bound on concurrent
// fingerprint cache reads, created on first use so analyzers built without
// NewAnalyzer share one too.
func (a *Analyzer) fingerprintLookupSlots() chan struct{} {
	a.lookupOnce.Do(func() {
		a.lookupSlots = make(chan struct{}, maxConcurrentFingerprintLookups)
	})
	return a.lookupSlots
}

// fingerprintLookup is what the cache holds for a candidate's fingerprint.
type fingerprintLookup int

const (
	// fingerprintMissing means the fingerprint has to be extracted.
	fingerprintMissing fingerprintLookup = iota
	// fingerprintCached means a cached fingerprint was returned.
	fingerprintCached
	// fingerprintUnusable means the file has no audio to fingerprint.
	fingerprintUnusable
	// fingerprintDeferred means this server's last extraction failed and is
	// backing off.
	fingerprintDeferred
)

// withLookupSlot runs a fingerprint cache read within the lookup bound. The
// slot covers only the read, not the wait for ffmpeg that may follow a miss.
func (a *Analyzer) withLookupSlot(ctx context.Context, read func() error) error {
	slots := a.fingerprintLookupSlots()
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-slots }()
	return read()
}

// fingerprintLookupFunc returns how ensureFingerprints reads a candidate's
// cached intro fingerprint.
func (a *Analyzer) fingerprintLookupFunc() func(context.Context, Candidate) (*Fingerprint, fingerprintLookup, error) {
	return func(ctx context.Context, candidate Candidate) (*Fingerprint, fingerprintLookup, error) {
		var fp *Fingerprint
		err := a.withLookupSlot(ctx, func() error {
			var err error
			fp, err = a.repo.LoadFingerprint(ctx, candidate, a.config)
			return err
		})
		if err != nil || fp == nil || len(fp.Points) == 0 {
			return nil, fingerprintMissing, err
		}
		return fp, fingerprintCached, nil
	}
}

// ffmpegAcquirer returns how one analysis waits for an ffmpeg slot.
// Analyzers built without NewAnalyzer have no shared limiter; each analysis
// then bounds its own ffmpeg processes.
func (a *Analyzer) ffmpegAcquirer() func(context.Context) (func(), error) {
	if a.sharedSlots() == nil {
		local := &Analyzer{ffmpegSlots: mediasample.NewLimiter(a.workerCount())}
		return local.acquireFFmpeg
	}
	return a.acquireFFmpeg
}

type ProgressFunc func(percent float64, message string)

// Preflight reports what this server's ffmpeg lacks for Chromaprint
// comparison. Without it, Run still reads chapters and refines them with
// silence, but compares no season groups. The error matches
// mediasample.ErrUnsupported only when ffmpeg's capability listing succeeded
// and lacks Chromaprint.
func (a *Analyzer) Preflight(ctx context.Context) error {
	return a.extractor.Preflight(ctx)
}

// Run analyzes every library with marker detection enabled for the kinds
// selected: episodes for intros, credits, or both, then movies for credits
// within the movie budget. Movies are skipped when credits are not
// selected.
func (a *Analyzer) Run(ctx context.Context, kinds EpisodeMarkerKinds, progress ProgressFunc) (RunSummary, error) {
	return a.run(ctx, kinds, progress, runPasses{episodes: true, movies: true})
}

// RunEpisodes analyzes the episodes of every library with marker detection
// enabled for the kinds selected, as Run does, and leaves movies alone. A
// server without Chromaprint runs it outside the cluster lock, then
// RunMovies under it, so the movie pass stays on one server.
func (a *Analyzer) RunEpisodes(ctx context.Context, kinds EpisodeMarkerKinds, progress ProgressFunc) (RunSummary, error) {
	return a.run(ctx, kinds, progress, runPasses{episodes: true})
}

// RunMovies analyzes the movies of every library with marker detection
// enabled for credits within the movie budget, as Run does after the
// episodes, and leaves episodes alone. It does nothing when kinds leaves
// credits out.
func (a *Analyzer) RunMovies(ctx context.Context, kinds EpisodeMarkerKinds, progress ProgressFunc) (RunSummary, error) {
	return a.run(ctx, kinds, progress, runPasses{movies: true})
}

// runPasses selects the passes of a scheduled run.
type runPasses struct {
	episodes, movies bool
}

func (a *Analyzer) run(ctx context.Context, kinds EpisodeMarkerKinds, progress ProgressFunc, passes runPasses) (RunSummary, error) {
	report := func(percent float64, message string) {
		if progress != nil {
			progress(percent, message)
		}
	}

	summary := RunSummary{}
	// Movies are checked for credits only.
	movies := passes.movies && kinds.Credits
	if !passes.episodes && !movies {
		report(100, "Credits detection is turned off")
		return summary, nil
	}
	// With credits on, movies follow the episodes: in this run, or in the
	// RunMovies pass a server without Chromaprint runs after RunEpisodes.
	// Their share of the time limit is reserved now, so the library lookup
	// comes out of the episodes' share.
	episodeCtx, stopEpisodes := ctx, context.CancelFunc(func() {})
	if passes.episodes && kinds.Credits {
		episodeCtx, stopEpisodes = a.episodeContext(ctx)
	}
	defer stopEpisodes()
	libraries, err := a.repo.CountEnabledLibraries(ctx)
	if err != nil {
		return summary, err
	}
	summary.LibrariesScanned = libraries
	if libraries == 0 {
		report(100, "No libraries with marker detection enabled")
		return summary, nil
	}
	if !kinds.Any() {
		report(100, "Intro and credits detection are turned off")
		return summary, nil
	}

	if !movies {
		if err := a.runEpisodeShare(episodeCtx, kinds, report, &summary); err != nil {
			return summary, err
		}
		// The episodes' share ending is not an error, but the run's own end
		// still is, when it comes at the same time.
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		if passes.movies {
			report(100, "Intro detection completed; credits detection is turned off")
		}
		return summary, nil
	}

	// With both passes, episodes take the first 85 percent of the progress
	// bar and movies the rest.
	moviesFrom := 0.0
	if passes.episodes {
		moviesFrom = 85
		err := a.runEpisodeShare(episodeCtx, kinds, func(percent float64, message string) {
			report(percent*moviesFrom/100, message)
		}, &summary)
		if err != nil {
			return summary, err
		}
	}

	report(moviesFrom, "Checking movies for credits")
	movieSummary, err := a.runMovies(ctx, func(done int, budgetUsed float64) {
		report(moviesFrom+budgetUsed*(100-moviesFrom), fmt.Sprintf("Checked %d movies for credits", done))
	})
	mergeRunSummary(&summary, movieSummary)
	if err != nil {
		return summary, err
	}
	switch {
	case summary.EpisodeBudgetExhausted && summary.MovieBudgetExhausted:
		report(100, "Marker detection completed; remaining episodes and movies wait for the next run")
	case summary.EpisodeBudgetExhausted:
		report(100, "Marker detection completed; remaining episodes wait for the next run")
	case summary.MovieBudgetExhausted:
		report(100, "Marker detection completed; remaining movies wait for the next run")
	default:
		report(100, "Marker detection completed")
	}
	return summary, nil
}

// errEpisodeBudgetSpent is the cause of an episode pass stopped to leave the
// movies their share of the run's time.
var errEpisodeBudgetSpent = errors.New("episode share of the run's time limit spent")

// episodeContext bounds the episode pass of a run that has a deadline, such
// as a scheduled run with a max runtime, so the episodes cannot use the whole
// run and leave none for the movies after them. It reserves the movie budget
// before the deadline, or half the time left when that is shorter. A run
// without a deadline, or with no movie to analyze, gets ctx unchanged.
func (a *Analyzer) episodeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok || !a.moviesPending(ctx) {
		return ctx, func() {}
	}
	reserve := min(a.movieRunBudget(), time.Until(deadline)/2)
	return context.WithDeadlineCause(ctx, deadline.Add(-reserve), errEpisodeBudgetSpent)
}

// moviesPending reports whether the movie pass would list a movie, so a
// server whose movies need no analysis, such as one with only TV libraries,
// gives its episodes the whole run. A failed lookup counts as pending; the
// movie pass then reports the error.
func (a *Analyzer) moviesPending(ctx context.Context) bool {
	candidates, _, err := a.repo.ListMovieCandidates(ctx, a.nodeName(), nil, 1)
	return err != nil || len(candidates) > 0
}

// runEpisodeShare runs the episodes under episodeCtx, from episodeContext,
// and merges them into summary. Episodes stopped at the end of their share
// are not an error: they stopped where a cancel stops them, the season groups
// they finished are saved, and the next run resumes there. Any other error,
// such as a repository failure, is returned.
func (a *Analyzer) runEpisodeShare(episodeCtx context.Context, kinds EpisodeMarkerKinds, report ProgressFunc, summary *RunSummary) error {
	episodeSummary, err := a.runEpisodes(episodeCtx, kinds, report)
	mergeRunSummary(summary, episodeSummary)
	if errors.Is(context.Cause(episodeCtx), errEpisodeBudgetSpent) && (err == nil || errors.Is(err, context.DeadlineExceeded)) {
		summary.EpisodeBudgetExhausted = true
		return nil
	}
	return err
}

// A comparison can keep a page's backing array alive while the next page
// loads. Start small and widen the check only when the last page loaded at
// most one file per season on average, as on a mostly unchanged library.
const (
	episodeCandidateSeasonsPerPage = 100
	episodeCheckSeasonsPerPage     = 500
)

// runEpisodes analyzes the episodes of every enabled library for kinds,
// reporting progress from 0 to 100. It loads the episodes a page of seasons
// at a time: each page gets its chapter passes, then its season groups go to
// the workers, and the next page loads once the workers have taken them all.
// A season nothing changed in since a run found nothing to do is not loaded.
//
// Pages follow ListEpisodeSeasons and the groups within them sortGroupJobs, so
// a run that is cut short while it analyzes groups leaves the next one to start
// with those it did not reach. Progress counts the seasons of the pages reached
// so far, whether or not their groups are analyzed yet.
func (a *Analyzer) runEpisodes(ctx context.Context, kinds EpisodeMarkerKinds, report ProgressFunc) (RunSummary, error) {
	summary := RunSummary{}
	seasonIDs, err := a.repo.ListEpisodeSeasons(ctx)
	if err != nil {
		return summary, err
	}
	total := len(seasonIDs)

	// Pages and workers both report, so progress is serialized and follows
	// the seasons checked so far.
	var progressMu sync.Mutex
	checked := 0
	progress := func(message string) {
		progressMu.Lock()
		defer progressMu.Unlock()
		report(5+90*float64(checked)/float64(max(1, total)), message)
	}
	progress("Checking FFmpeg Chromaprint support")
	supportErr := a.extractor.Preflight(ctx)
	creditsTail := kinds.Credits && a.creditsTailReady(ctx)
	rules := a.seasonCheckRules(kinds, creditsTail, supportErr == nil)
	progress("Checking episode files")
	var (
		loadErr error
		sawJobs bool
	)
	// The feed runs on this goroutine, so it alone writes summary until
	// analyzeGroups returns.
	groupSummary := a.analyzeGroups(ctx, analyzeGroupOptions{persistState: true, creditsTail: creditsTail}, func(done int) {
		progress(fmt.Sprintf("Analyzed %d season groups", done))
	}, func(send func(groupJob) bool) {
		pageSize := episodeCandidateSeasonsPerPage
		for len(seasonIDs) > 0 {
			// Keep the original 500-season boundaries so widening after a
			// quiet page cannot combine busy seasons from adjacent pages.
			offset := total - len(seasonIDs)
			untilBoundary := episodeCheckSeasonsPerPage - offset%episodeCheckSeasonsPerPage
			n := min(pageSize, untilBoundary, len(seasonIDs))
			pageSeasons := seasonIDs[:n:n]
			seasonIDs = seasonIDs[n:]
			page, err := a.repo.ListEligibleCandidatePage(ctx, pageSeasons, rules)
			if err != nil {
				loadErr = err
				return
			}
			pageSize = episodeCandidateSeasonsPerPage
			if len(page.candidates) <= n {
				pageSize = episodeCheckSeasonsPerPage
			}
			pageSummary, jobs := a.checkEpisodePage(ctx, kinds, creditsTail, page.candidates)
			mergeRunSummary(&summary, pageSummary)
			mergeRunSummary(&summary, page.skipped)
			progressMu.Lock()
			checked += len(pageSeasons)
			progressMu.Unlock()
			progress(fmt.Sprintf("Checked %d episode files", summary.FilesConsidered))
			if ctx.Err() != nil {
				return
			}
			countGroupJobs(&summary, jobs)
			sawJobs = sawJobs || summary.SeasonGroupsConsidered+summary.CreditsSeasonGroupsConsidered > 0
			// Without Chromaprint no group can be compared, so none is left open.
			var triage groupTriage
			if supportErr == nil {
				triage = a.triageGroupJobs(page.states, jobs, creditsTail, pageSummary.failedSeasons)
				mergeRunSummary(&summary, triage.skipped)
			}
			a.recordQuietSeasons(ctx, rules, quietSeasons(page, jobs, triage, pageSummary.failedSeasons))
			sortGroupJobs(triage.open, pageSeasons, page.states)
			for _, job := range triage.open {
				if !send(job) {
					return
				}
			}
		}
	})
	mergeRunSummary(&summary, groupSummary)
	if sawJobs && supportErr != nil {
		summary.ChromaprintSupportMessage = supportErr.Error()
	}
	summary.ChromaprintSupported = sawJobs && supportErr == nil
	if loadErr != nil {
		return summary, loadErr
	}
	if err := ctx.Err(); err != nil {
		return summary, err
	}
	if summary.FilesConsidered == 0 {
		report(100, "No eligible episode files")
		return summary, nil
	}

	backfillSummary, err := a.runSilenceBackfill(ctx, kinds)
	mergeRunSummary(&summary, backfillSummary)
	if err != nil {
		return summary, err
	}
	switch {
	case !sawJobs:
		report(100, "No season groups eligible for Chromaprint")
	case supportErr != nil:
		report(100, "Chromaprint unsupported; chapter detection completed")
	default:
		report(100, "Episode marker detection completed")
	}
	return summary, nil
}

// sortGroupJobs puts a page's jobs in the order of seasonIDs, and a season's
// jobs in the order they were last attempted according to states, those never
// attempted first. A run can be cut short anywhere in a page, even after its
// first job: in any other order the same seasons could go first every time, or
// a season's intros could keep its credits or another group waiting for good.
func sortGroupJobs(jobs []groupJob, seasonIDs []string, states map[seasonStateKey]SeasonState) {
	position := make(map[string]int, len(seasonIDs))
	for i, seasonID := range seasonIDs {
		position[seasonID] = i
	}
	attemptedAt := func(job groupJob) time.Time {
		return states[job.stateKey(seasonAttemptHash(job.kind))].AnalyzedAt
	}
	slices.SortStableFunc(jobs, func(a, b groupJob) int {
		if order := position[a.group.SeasonID] - position[b.group.SeasonID]; order != 0 {
			return order
		}
		return attemptedAt(a).Compare(attemptedAt(b))
	})
}

// checkEpisodePage runs the chapter passes over one page of episode files and
// returns the season group jobs for the kinds local analysis owns. A page
// holds whole seasons, so every version of an episode and every file of a
// season group is in it.
func (a *Analyzer) checkEpisodePage(ctx context.Context, kinds EpisodeMarkerKinds, creditsTail bool, candidates []Candidate) (RunSummary, []groupJob) {
	summary := RunSummary{FilesConsidered: len(candidates)}
	if len(candidates) == 0 {
		return summary, nil
	}
	var chapterIntros map[int]MarkerPatch
	var withdrawnIntros map[int]struct{}
	if kinds.Intro {
		var chapterSummary RunSummary
		chapterSummary, withdrawnIntros, chapterIntros = a.processChapterCandidates(ctx, candidates, chapterProcessingOptions{
			allowEpisodeCopy: true,
			openingNamed:     openingNamedGroups(candidates),
			withdrawStale:    true,
		})
		mergeRunSummary(&summary, chapterSummary)
		if ctx.Err() != nil {
			return summary, nil
		}
	}
	var withdrawnCredits map[int]struct{}
	if kinds.Credits {
		var chapterSummary RunSummary
		chapterSummary, withdrawnCredits = a.processCreditsChapters(ctx, candidates)
		mergeRunSummary(&summary, chapterSummary)
		if ctx.Err() != nil {
			return summary, nil
		}
	}

	// Each kind compares the files whose marker of that kind local analysis
	// may write, so an online intro does not keep a file out of the credits
	// comparison.
	var jobs []groupJob
	groupFiles := seasonGroupFiles(candidates)
	for _, kind := range kinds.markerKinds() {
		unsettled := withdrawnCredits
		if kind == kindIntro {
			unsettled = withdrawnIntros
		}
		for _, group := range groupCandidates(groupFiles, kind, minimumGroupEpisodes(kind, creditsTail)) {
			job := groupJob{kind: kind, group: group, unsettledFileIDs: unsettled}
			if kind == kindIntro {
				job.chapterIntros = chapterIntros
			}
			jobs = append(jobs, job)
		}
	}
	return summary, jobs
}

// EpisodeMarkerKinds selects the marker kinds an episode analysis looks for.
type EpisodeMarkerKinds struct {
	Intro   bool
	Credits bool
}

// Any reports whether k selects at least one kind.
func (k EpisodeMarkerKinds) Any() bool { return k.Intro || k.Credits }

// And returns the kinds both k and other select.
func (k EpisodeMarkerKinds) And(other EpisodeMarkerKinds) EpisodeMarkerKinds {
	return EpisodeMarkerKinds{Intro: k.Intro && other.Intro, Credits: k.Credits && other.Credits}
}

// Or returns the kinds either k or other selects.
func (k EpisodeMarkerKinds) Or(other EpisodeMarkerKinds) EpisodeMarkerKinds {
	return EpisodeMarkerKinds{Intro: k.Intro || other.Intro, Credits: k.Credits || other.Credits}
}

// Without returns the kinds k selects that other does not.
func (k EpisodeMarkerKinds) Without(other EpisodeMarkerKinds) EpisodeMarkerKinds {
	return EpisodeMarkerKinds{Intro: k.Intro && !other.Intro, Credits: k.Credits && !other.Credits}
}

// markerKinds lists the kinds k selects, intro first.
func (k EpisodeMarkerKinds) markerKinds() []markerKind {
	var out []markerKind
	if k.Intro {
		out = append(out, kindIntro)
	}
	if k.Credits {
		out = append(out, kindCredits)
	}
	return out
}

// allMarkerKinds selects every kind local analysis finds.
var allMarkerKinds = EpisodeMarkerKinds{Intro: true, Credits: true}

// SettingsReader reads server settings.
type SettingsReader interface {
	Get(ctx context.Context, key string) (string, error)
}

// snapshotSettingsReader reads several settings in one snapshot; keys without
// a value are absent from the map. *catalog.EncryptedSettingsRepo implements
// it.
type snapshotSettingsReader interface {
	GetMany(ctx context.Context, keys ...string) (map[string]string, error)
}

// EnabledMarkerKinds reads markers.detect_intros and markers.detect_credits:
// the kinds local detection finds server-wide. A nil reader enables both.
// The settings are read on every call, so a change applies to the next
// analysis without a restart. Both are read in one snapshot, so a save that
// changes them together is never seen half-applied.
func EnabledMarkerKinds(ctx context.Context, settings SettingsReader) (EpisodeMarkerKinds, error) {
	if settings == nil {
		return allMarkerKinds, nil
	}
	// Separate reads could straddle a save that changes both settings
	// together, so a store without snapshot reads is an error.
	snapshot, ok := settings.(snapshotSettingsReader)
	if !ok {
		return EpisodeMarkerKinds{}, fmt.Errorf("loading %s and %s: settings store does not support snapshot reads", markers.SettingDetectIntros, markers.SettingDetectCredits)
	}
	values, err := snapshot.GetMany(ctx, markers.SettingDetectIntros, markers.SettingDetectCredits)
	if err != nil {
		return EpisodeMarkerKinds{}, fmt.Errorf("loading %s and %s: %w", markers.SettingDetectIntros, markers.SettingDetectCredits, err)
	}
	return EpisodeMarkerKinds{
		Intro:   markers.DetectionToggleEnabled(values[markers.SettingDetectIntros]),
		Credits: markers.DetectionToggleEnabled(values[markers.SettingDetectCredits]),
	}, nil
}

// AnalyzeEpisode analyzes the season groups of an episode's files for every
// marker kind, as AnalyzeEpisodeKinds does. It is the all-kinds shorthand.
func (a *Analyzer) AnalyzeEpisode(ctx context.Context, episodeID string) (RunSummary, error) {
	return a.AnalyzeEpisodeKinds(ctx, episodeID, allMarkerKinds)
}

// AnalyzeEpisodeKinds analyzes the season groups of an episode's files for
// the kinds selected, comparing each group again even when its stored
// analysis still stands. Admin refresh and re-detection use it.
func (a *Analyzer) AnalyzeEpisodeKinds(ctx context.Context, episodeID string, kinds EpisodeMarkerKinds) (RunSummary, error) {
	return a.analyzeEpisode(ctx, episodeID, kinds, true)
}

// AnalyzeEpisodeForPlayback analyzes only the marker kinds a played file
// lacks. Intro groups are compared again as in AnalyzeEpisode. A credits
// group whose stored analysis still stands is skipped: most episodes have no
// credits local analysis can find, and playback would otherwise repeat the
// season comparison on every start.
func (a *Analyzer) AnalyzeEpisodeForPlayback(ctx context.Context, episodeID string, kinds EpisodeMarkerKinds) (RunSummary, error) {
	return a.analyzeEpisode(ctx, episodeID, kinds, false)
}

func (a *Analyzer) analyzeEpisode(ctx context.Context, episodeID string, kinds EpisodeMarkerKinds, forceCredits bool) (RunSummary, error) {
	summary := RunSummary{}
	if !kinds.Any() {
		return summary, nil
	}
	candidates, err := a.repo.ListCandidatesForEpisode(ctx, episodeID)
	if err != nil {
		return summary, err
	}
	summary.FilesConsidered = len(candidates)
	if len(candidates) == 0 {
		return summary, nil
	}

	var jobKinds []markerKind
	var chapterIntros map[int]MarkerPatch
	var withdrawnIntros map[int]struct{}
	seasonCandidates := map[seasonGroupID][]Candidate{}
	if kinds.Intro {
		openingNamed, err := a.loadOpeningNamedGroups(ctx, candidates, seasonCandidates)
		if err != nil {
			return summary, err
		}
		chapterSummary, withdrawn, introPlacements := a.processChapterCandidates(ctx, candidates, chapterProcessingOptions{
			forceExistingScanner: true,
			allowEpisodeCopy:     true,
			openingNamed:         openingNamed,
			withdrawStale:        true,
		})
		chapterIntros = introPlacements
		withdrawnIntros = withdrawn
		mergeRunSummary(&summary, chapterSummary)
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		jobKinds = append(jobKinds, kindIntro)
	}
	var withdrawnCredits map[int]struct{}
	if kinds.Credits {
		var chapterSummary RunSummary
		chapterSummary, withdrawnCredits = a.processCreditsChapters(ctx, candidates)
		mergeRunSummary(&summary, chapterSummary)
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		jobKinds = append(jobKinds, kindCredits)
	}

	creditsTail := kinds.Credits && a.creditsTailReady(ctx)
	var jobs []groupJob
	for _, kind := range jobKinds {
		remaining := ownCandidates(candidates, kind)
		if len(remaining) == 0 {
			continue
		}
		groups, err := a.episodeGroups(ctx, kind, remaining, seasonCandidates, minimumGroupEpisodes(kind, creditsTail))
		if err != nil {
			return summary, err
		}
		targetFileIDs := candidateFileIDs(remaining)
		unsettled := withdrawnCredits
		if kind == kindIntro {
			unsettled = withdrawnIntros
		}
		for _, group := range groups {
			job := groupJob{kind: kind, group: group, patchFileIDs: targetFileIDs, unsettledFileIDs: unsettled}
			if kind == kindIntro {
				job.chapterIntros = chapterIntros
			}
			jobs = append(jobs, job)
		}
	}
	if len(jobs) == 0 {
		return summary, nil
	}

	if err := a.extractor.Preflight(ctx); err != nil {
		summary.ChromaprintSupported = false
		summary.ChromaprintSupportMessage = err.Error()
		return summary, nil //nolint:nilerr // missing Chromaprint support is reported in the summary, as the library-wide run does
	}
	summary.ChromaprintSupported = true

	countGroupJobs(&summary, jobs)
	for _, job := range jobs {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		groupSummary, err := a.analyzeJob(ctx, job, analyzeGroupOptions{
			force:            job.kind == kindIntro || forceCredits,
			patchFileIDs:     job.patchFileIDs,
			creditsTail:      creditsTail,
			unsettledFileIDs: job.unsettledFileIDs,
		})
		mergeRunSummary(&summary, groupSummary)
		if err != nil {
			a.logger.WarnContext(ctx, "marker episode group analysis failed",
				"kind", job.kind.String(),
				"episode_id", episodeID,
				"season_id", job.group.SeasonID,
				"media_folder_id", job.group.MediaFolderID,
				"group_key", job.group.AnalysisGroupKey,
				"error", err)
		}
	}

	return summary, nil
}

// episodeGroups returns the season groups an episode's remaining files of
// kind belong to, each holding every file of the group whose marker of kind
// local analysis may write, so a file's result and confidence do not depend
// on how its analysis started. Groups with fewer than minEpisodes episodes
// are left out. seasonCandidates caches each group's files by key across
// kinds.
func (a *Analyzer) episodeGroups(ctx context.Context, kind markerKind, remaining []Candidate, seasonCandidates map[seasonGroupID][]Candidate, minEpisodes int) ([]candidateGroup, error) {
	groupsByKey := map[seasonGroupID]candidateGroup{}
	for _, candidate := range remaining {
		key := seasonGroupKey(candidate)
		if _, ok := groupsByKey[key]; ok {
			continue
		}
		groupCandidates, loaded := seasonCandidates[key]
		if !loaded {
			var err error
			groupCandidates, err = a.repo.ListCandidatesForGroup(ctx, candidate.MediaFolderID, candidate.SeasonID, candidate.AnalysisGroupKey())
			if err != nil {
				return nil, err
			}
			seasonCandidates[key] = groupCandidates
		}
		if len(groupCandidates) == 0 {
			continue
		}
		group := newCandidateGroup(groupCandidates, kind)
		if !group.hasEpisodes(minEpisodes) {
			continue
		}
		groupsByKey[key] = group
	}
	groups := make([]candidateGroup, 0, len(groupsByKey))
	for _, group := range groupsByKey {
		groups = append(groups, group)
	}
	sortCandidateGroups(groups)
	return groups, nil
}

type chapterProcessingOptions struct {
	forceExistingScanner bool
	allowEpisodeCopy     bool
	deadline             time.Time
	// openingNamed holds the season group keys whose files name an opening
	// song chapter (openingNamedGroups), where an Intro chapter is a cold
	// open. Every caller passes the whole season groups of its candidates,
	// so a file's chapters read the same in every pass.
	openingNamed map[seasonGroupID]bool
	// withdrawStale withdraws intros placed from chapters that no longer
	// produce one (staleChapterIntro). Only the episode passes set it: they
	// read chapters against the whole season group and compare the groups of
	// the files they withdraw again.
	withdrawStale bool
}

type chapterSourceMarker struct {
	candidate Candidate
	segment   Segment
}

const episodeVersionCopyDurationToleranceSeconds = 3.0

// processChapterCandidates writes intros from authored chapters and copies
// them to other versions of the same episode. It also withdraws intros placed
// from chapters that no longer produce one, and returns the IDs of those
// files, whose season groups must be compared again to replace them, and the
// intros it wrote.
func (a *Analyzer) processChapterCandidates(ctx context.Context, candidates []Candidate, opts chapterProcessingOptions) (RunSummary, map[int]struct{}, map[int]MarkerPatch) {
	summary := RunSummary{}
	// remaining are the indexes of the files without an intro of their own.
	remaining := make([]int, 0, len(candidates))
	directByEpisode := map[string][]chapterSourceMarker{}
	directFileIDs := map[int]struct{}{}
	// ownPending holds the files whose own chapters produce an intro that this
	// run did not store. They wait for their own chapter, not a sibling's copy.
	ownPending := map[int]struct{}{}
	withdrawn := map[int]struct{}{}
	// Group candidates can predate the chapter pass. Keep the exact markers
	// it wrote so a later comparison can replace them under the row lock.
	chapterIntros := map[int]MarkerPatch{}
	detected, found, chapterSources := detectChapterIntros(candidates, opts.openingNamed)

	for i, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			summary.Errors = append(summary.Errors, err.Error())
			return summary, withdrawn, chapterIntros
		}
		if !opts.deadline.IsZero() && time.Now().After(opts.deadline) {
			return summary, withdrawn, chapterIntros
		}
		segment, ok := detected[i], found[i]
		if !a.chapterMayPlaceIntro(ctx, candidate, segment, ok, chapterSources[candidate.EpisodeID], opts, &summary, withdrawn) {
			addStoredChapterSource(directByEpisode, candidate, segment, ok)
			continue
		}
		if !ok {
			remaining = append(remaining, i)
			continue
		}

		segment, refined := a.refineChapterSegment(ctx, candidate, segment, opts.deadline, &summary)
		if !refined {
			// The run's time budget ran out while waiting for an ffmpeg slot.
			ownPending[candidate.FileID] = struct{}{}
			remaining = append(remaining, i)
			continue
		}
		patch := introPatch(candidate, segment)
		// A new probe can supersede a correction. Check that this is still
		// the chapter list we read before replacing the audio marker.
		patch.ReplaceScannerIntro = candidate.holdsDisplacedCorrection()
		applied, patchErr := a.repo.PatchMarker(ctx, patch)
		if patchErr != nil {
			summary.addFileError(candidate, patchErr)
			a.logger.WarnContext(ctx, "intro marker chapter patch failed", "file_id", candidate.FileID, "error", patchErr)
			ownPending[candidate.FileID] = struct{}{}
			remaining = append(remaining, i)
			continue
		}
		if applied {
			summary.ChapterMarkersWritten++
			patch.ExpectedFile = nil
			chapterIntros[candidate.FileID] = patch
			candidate.applyIntroPatch(patch)
		}
		directFileIDs[candidate.FileID] = struct{}{}
		addStoredChapterSource(directByEpisode, candidate, segment, true)
	}

	if !opts.allowEpisodeCopy || len(directByEpisode) == 0 || len(remaining) == 0 {
		return summary, withdrawn, chapterIntros
	}
	a.copyChapterIntrosToVersions(ctx, candidates, remaining, directByEpisode, directFileIDs, ownPending, opts, &summary, chapterIntros)
	return summary, withdrawn, chapterIntros
}

// detectChapterIntros runs DetectChapterIntro over candidates, each read
// against its season group's openingNamed entry, and returns by episode the
// files whose chapters produce an intro, with that intro.
func detectChapterIntros(candidates []Candidate, openingNamed map[seasonGroupID]bool) ([]Segment, []bool, map[string][]chapterSourceMarker) {
	detected := make([]Segment, len(candidates))
	found := make([]bool, len(candidates))
	sources := map[string][]chapterSourceMarker{}
	for i := range candidates {
		candidate := &candidates[i]
		if len(candidate.Chapters) == 0 {
			continue
		}
		named := len(openingNamed) > 0 && openingNamed[seasonGroupKey(*candidate)]
		detected[i], found[i] = DetectChapterIntro(candidate.Chapters, named)
		if found[i] {
			addChapterSource(sources, *candidate, detected[i])
		}
	}
	return detected, found, sources
}

// chapterMayPlaceIntro reports whether the chapter pass may go on with
// candidate: place its chapter intro when ok, or hand it on when not. A
// stored intro its chapters no longer produce is withdrawn first (see
// staleChapterIntro) when opts.withdrawStale is set, and its file added to
// withdrawn. sources are the files of candidate's episode whose chapters
// produce an intro (detectChapterIntros).
func (a *Analyzer) chapterMayPlaceIntro(ctx context.Context, candidate Candidate, segment Segment, ok bool, sources []chapterSourceMarker, opts chapterProcessingOptions, summary *RunSummary, withdrawn map[int]struct{}) bool {
	if candidate.hasHigherPriority(kindIntro, models.MarkerSourceScanner) {
		return ok && candidate.yieldsToChapter(kindIntro, segment)
	}
	hasIntro := candidate.marker(kindIntro).present()
	effectiveSource := candidate.effectiveSource(kindIntro)
	if hasIntro && effectiveSource != "" && effectiveSource != models.MarkerSourceScanner {
		return false
	}
	if opts.withdrawStale && hasIntro && staleChapterIntro(candidate, segment, ok, sources) && a.withdrawChapterIntro(ctx, candidate, summary) {
		withdrawn[candidate.FileID] = struct{}{}
		hasIntro = false
	}
	// A later season comparison may have replaced a recap correction with
	// an ordinary theme match. A forced chapter pass would undo that work
	// before the comparison gets to run.
	if hasIntro && ok && candidate.IntroMarkersAlgorithm != nil &&
		strings.HasPrefix(*candidate.IntroMarkersAlgorithm, chromaprintAlgorithmFamily) &&
		candidate.IntroMarkersConfidence != nil && *candidate.IntroMarkersConfidence >= chromaprintInconsistentConfidence &&
		markers.LeadingRecapEnd(candidate.Chapters, segment.Start) > 0 {
		return false
	}
	if hasIntro && candidate.holdsDisplacedCorrection() {
		// A refresh without audio must not reinstate a rejected copy.
		own, _ := candidate.correctionChapter(opts.openingNamed[seasonGroupKey(candidate)])
		return ok && !candidate.audioContradicts(own, a.config)
	}
	return !hasIntro || opts.forceExistingScanner
}

// copyChapterIntrosToVersions copies the chapter intros placed on an episode
// to its other versions of a matching duration, among the candidates at the
// indexes in remaining. A file in ownPending gets no copy: its own chapters
// produce an intro, which a later run places.
func (a *Analyzer) copyChapterIntrosToVersions(ctx context.Context, candidates []Candidate, remaining []int, directByEpisode map[string][]chapterSourceMarker, directFileIDs, ownPending map[int]struct{}, opts chapterProcessingOptions, summary *RunSummary, chapterIntros map[int]MarkerPatch) {
	for _, index := range remaining {
		candidate := candidates[index]
		if err := ctx.Err(); err != nil {
			summary.Errors = append(summary.Errors, err.Error())
			continue
		}
		if !opts.deadline.IsZero() && time.Now().After(opts.deadline) {
			continue
		}
		if _, ok := directFileIDs[candidate.FileID]; ok {
			continue
		}
		if _, ok := ownPending[candidate.FileID]; ok {
			continue
		}
		source, ok := bestChapterSource(directByEpisode[candidate.EpisodeID], candidate)
		if !ok || candidate.hasHigherPriority(kindIntro, models.MarkerSourceScanner) {
			continue
		}
		if candidate.marker(kindIntro).present() && candidate.effectiveSource(kindIntro) != models.MarkerSourceScanner {
			continue
		}

		confidence := 0.85
		if source.segment.Algorithm == ChapterSilenceAlgorithm {
			confidence = 0.90
		}
		if candidate.holdsDisplacedCorrection() {
			continue
		}
		patch := introPatch(candidate, Segment{Start: source.segment.Start, End: source.segment.End,
			Confidence: confidence, Algorithm: EpisodeVersionCopyAlgorithm})
		patch.IntroCopySource = source.candidate.expectedFile()
		applied, patchErr := a.repo.PatchMarker(ctx, patch)
		if patchErr != nil {
			summary.addFileError(candidate, patchErr)
			a.logger.WarnContext(ctx, "intro marker episode version copy failed", "file_id", candidate.FileID, "source_file_id", source.candidate.FileID, "error", patchErr)
			continue
		}
		if applied {
			summary.EpisodeVersionMarkersCopied++
			patch.ExpectedFile = nil
			patch.IntroCopySource = nil
			chapterIntros[candidate.FileID] = patch
		}
	}
}

// loadOpeningNamedGroups returns openingNamedGroups over the whole season
// groups of the candidates that have a chapter a release may give its cold
// open, loading each group once; the rule changes nothing for the other
// files. seasonCandidates caches the groups by seasonGroupKey, as
// episodeGroups does.
func (a *Analyzer) loadOpeningNamedGroups(ctx context.Context, candidates []Candidate, seasonCandidates map[seasonGroupID][]Candidate) (map[seasonGroupID]bool, error) {
	var groupFiles []Candidate
	seen := map[seasonGroupID]struct{}{}
	for _, candidate := range candidates {
		if !hasColdOpenChapter(candidate.Chapters) {
			continue
		}
		key := seasonGroupKey(candidate)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		group, loaded := seasonCandidates[key]
		if !loaded {
			var err error
			group, err = a.repo.ListCandidatesForGroup(ctx, candidate.MediaFolderID, candidate.SeasonID, candidate.AnalysisGroupKey())
			if err != nil {
				return nil, err
			}
			seasonCandidates[key] = group
		}
		groupFiles = append(groupFiles, group...)
	}
	// The candidates themselves count even if the group listing missed them.
	return openingNamedGroups(append(groupFiles, candidates...)), nil
}

// seasonGroupID identifies a season group.
type seasonGroupID struct {
	mediaFolderID    int
	seasonID         string
	analysisGroupKey string
}

// seasonGroupKey identifies the season group a candidate is compared in.
func seasonGroupKey(candidate Candidate) seasonGroupID {
	return seasonGroupID{mediaFolderID: candidate.MediaFolderID, seasonID: candidate.SeasonID, analysisGroupKey: candidate.AnalysisGroupKey()}
}

// refineChapterSegment runs silence refinement on a chapter intro. It returns
// false, leaving the file untouched, when deadline passed while it waited for
// an ffmpeg slot.
func (a *Analyzer) refineChapterSegment(ctx context.Context, candidate Candidate, segment Segment, deadline time.Time, summary *RunSummary) (Segment, bool) {
	if a.refiner == nil || !a.config.normalized().SilenceRefinementEnabled {
		return segment, true
	}
	release, err := a.acquireFFmpeg(ctx)
	if err != nil {
		summary.SilenceRefinementsAttempted++
		summary.SilenceRefinementErrors++
		return segment, true
	}
	if !deadline.IsZero() && time.Now().After(deadline) {
		release()
		return segment, false
	}
	summary.SilenceRefinementsAttempted++
	refined, ok, err := a.refiner.RefineChapterEnd(ctx, candidate, segment)
	release()
	if err != nil {
		summary.SilenceRefinementErrors++
		a.logger.WarnContext(ctx, "intro marker silence refinement failed", "file_id", candidate.FileID, "path", candidate.FilePath, "error", err)
		if ctx.Err() == nil {
			a.recordSilenceAttempt(ctx, candidate, segment, err, summary)
		}
		return segment, true
	}
	if ok {
		summary.SilenceRefinementsApplied++
		return refined, true
	}
	a.recordSilenceAttempt(ctx, candidate, segment, nil, summary)
	return segment, true
}

// recordSilenceAttempt persists a refinement that kept the chapter boundary so
// the backfill stops spending its budget on the same unchanged file every run.
// A clean no-improvement result stands until the inputs change; a failure is
// retried with exponential backoff.
func (a *Analyzer) recordSilenceAttempt(ctx context.Context, candidate Candidate, segment Segment, refineErr error, summary *RunSummary) {
	attempt := SilenceRefinementAttempt{
		MediaFileID:     candidate.FileID,
		ConfigHash:      a.config.SilenceConfigHash(),
		FileHash:        candidate.FileHash,
		FileSize:        candidate.FileSize,
		DurationSeconds: candidate.DurationSeconds,
		ChaptersHash:    candidate.ChaptersHash,
		IntroStart:      segment.Start,
		IntroEnd:        segment.End,
		Status:          silenceAttemptNoImprovement,
		RecordedBy:      a.node,
		AttemptedAt:     time.Now().UTC(),
	}
	if refineErr != nil {
		previous, err := a.repo.LoadSilenceRefinementAttempt(ctx, candidate.FileID)
		if err != nil {
			summary.addFileError(candidate, err)
			a.logger.WarnContext(ctx, "intro marker silence attempt load failed", "file_id", candidate.FileID, "error", err)
			return
		}
		attempt.Status = silenceAttemptFailed
		attempt.LastError = refineErr.Error()
		attempt.FailureCount = 1
		retryAfter := attempt.AttemptedAt.Add(mediaartifact.RetryDelay(1))
		// Backoff escalates only for this server's own consecutive failures; a
		// failure recorded elsewhere may come from that server's environment.
		if previous != nil && previous.Status == silenceAttemptFailed && previous.RecordedBy == attempt.RecordedBy &&
			previous.sameInputs(attempt) {
			if previous.RetryAfter != nil && attempt.AttemptedAt.Before(*previous.RetryAfter) {
				// A forced episode analysis failed inside the backoff window. That
				// is not a retry, so it must not escalate the backoff.
				attempt.FailureCount = previous.FailureCount
				retryAfter = *previous.RetryAfter
			} else {
				attempt.FailureCount = previous.FailureCount + 1
				retryAfter = attempt.AttemptedAt.Add(mediaartifact.RetryDelay(attempt.FailureCount))
			}
		}
		attempt.RetryAfter = &retryAfter
	}
	if err := a.repo.UpsertSilenceRefinementAttempt(ctx, attempt); err != nil {
		summary.addFileError(candidate, err)
		a.logger.WarnContext(ctx, "intro marker silence attempt record failed", "file_id", candidate.FileID, "error", err)
	}
}

// A skipped write may mean either that the chapter already matched or
// that a newer correction won. Only offer a stored chapter for copying.
// Legacy silence extensions can run far past the actual chapter.
func addStoredChapterSource(sources map[string][]chapterSourceMarker, c Candidate, segment Segment, ok bool) {
	if kept, current := currentChapterIntro(c, segment, ok); current && kept.Algorithm != legacyChapterSilenceAlgorithm {
		addChapterSource(sources, c, kept)
	}
}

func addChapterSource(sources map[string][]chapterSourceMarker, candidate Candidate, segment Segment) {
	// Two versions can have the same runtime and different recap metadata.
	if markers.LeadingRecapEnd(candidate.Chapters, segment.Start) > 0 {
		return
	}
	sources[candidate.EpisodeID] = append(sources[candidate.EpisodeID], chapterSourceMarker{candidate: candidate, segment: segment})
}

// bestChapterSource returns the highest ranked of sources whose duration
// matches target's, the first of equal rank.
func bestChapterSource(sources []chapterSourceMarker, target Candidate) (chapterSourceMarker, bool) {
	var best chapterSourceMarker
	found := false
	for _, source := range sources {
		if !compatibleEpisodeVersionDuration(source.candidate, target) {
			continue
		}
		if !found || chapterSourceRank(source.segment) > chapterSourceRank(best.segment) {
			best, found = source, true
		}
	}
	return best, found
}

func chapterSourceRank(segment Segment) int {
	if segment.Algorithm == ChapterSilenceAlgorithm {
		return 2
	}
	if segment.Algorithm == ChapterAlgorithm {
		return 1
	}
	return 0
}

func compatibleEpisodeVersionDuration(source, target Candidate) bool {
	if source.DurationSeconds <= 0 || target.DurationSeconds <= 0 {
		return false
	}
	diff := source.DurationSeconds - target.DurationSeconds
	if diff < 0 {
		diff = -diff
	}
	return diff <= episodeVersionCopyDurationToleranceSeconds
}

// runSilenceBackfill refines chapter intros that were written before silence
// refinement ran. It is intro work, so it waits while kinds leaves intros out.
func (a *Analyzer) runSilenceBackfill(ctx context.Context, kinds EpisodeMarkerKinds) (RunSummary, error) {
	summary := RunSummary{}
	cfg := a.config.normalized()
	if !kinds.Intro || !cfg.SilenceRefinementEnabled || cfg.SilenceBackfillLimit <= 0 {
		return summary, nil
	}
	candidates, err := a.repo.ListChapterSilenceBackfillCandidates(ctx, cfg.SilenceBackfillLimit, cfg, a.node)
	if err != nil {
		return summary, err
	}
	summary.SilenceBackfillConsidered = len(candidates)
	if len(candidates) == 0 {
		return summary, nil
	}
	// Chapters are read against their season groups here too, so a file
	// whose chapters changed since the episode pass is not refined into a
	// cold open. The backfill withdraws nothing: it does not compare season
	// groups again, and the episode pass that runs just before it has
	// already withdrawn the chapter intros chapters no longer produce.
	openingNamed, err := a.loadOpeningNamedGroups(ctx, candidates, map[seasonGroupID][]Candidate{})
	if err != nil {
		return summary, err
	}
	// Backfill files are independent: no episode-version copies are made, so
	// the candidates split across workers.
	opts := chapterProcessingOptions{
		forceExistingScanner: true,
		deadline:             time.Now().Add(cfg.SilenceBackfillMaxDuration),
		openingNamed:         openingNamed,
	}
	workers := min(len(candidates), a.workerCount())
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	for w := range workers {
		share := make([]Candidate, 0, len(candidates)/workers+1)
		for i := w; i < len(candidates); i += workers {
			share = append(share, candidates[i])
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			shareSummary, _, _ := a.processChapterCandidates(ctx, share, opts)
			mu.Lock()
			mergeRunSummary(&summary, shareSummary)
			mu.Unlock()
		}()
	}
	wg.Wait()
	return summary, nil
}

// groupJob is one marker kind's analysis of one season group.
type groupJob struct {
	kind  markerKind
	group candidateGroup
	// patchFileIDs limits which files the analysis may write; nil allows
	// every file in the group.
	patchFileIDs map[int]struct{}
	// unsettledFileIDs are the files of the job's page whose chapter marker
	// of the job's kind was just withdrawn; analyzeGroups passes them as the
	// job's analyzeGroupOptions.unsettledFileIDs.
	unsettledFileIDs map[int]struct{}
	// chapterIntros are the intros the page's chapter pass placed, including
	// the ones it wrote in this run: the group's candidates were read before
	// those writes, so they do not carry them.
	chapterIntros map[int]MarkerPatch
}

// changedByChapters reports whether the page's chapter pass wrote or withdrew
// a marker of the job's kind on a file of the group since it was read.
func (j groupJob) changedByChapters() bool {
	for i := range j.group.Candidates {
		fileID := j.group.Candidates[i].FileID
		if _, ok := j.unsettledFileIDs[fileID]; ok {
			return true
		}
		if _, ok := j.chapterIntros[fileID]; ok {
			return true
		}
	}
	return false
}

// stateKey is the key of the group's stored state under hash.
func (j groupJob) stateKey(hash string) seasonStateKey {
	return seasonStateKey{
		group:        seasonGroupID{mediaFolderID: j.group.MediaFolderID, seasonID: j.group.SeasonID, analysisGroupKey: j.group.AnalysisGroupKey},
		analysisHash: hash,
	}
}

// inputSignature is the signature of what the job's analysis reads.
func (j groupJob) inputSignature() string {
	if j.kind == kindCredits {
		return creditsInputSignature(j.group.Candidates)
	}
	return groupInputSignature(j.group)
}

// countGroupJobs counts the season groups each marker kind considers.
func countGroupJobs(summary *RunSummary, jobs []groupJob) {
	for _, job := range jobs {
		if job.kind == kindCredits {
			summary.CreditsSeasonGroupsConsidered++
		} else {
			summary.SeasonGroupsConsidered++
		}
	}
}

// analyzeJob analyzes a season group for the job's marker kind.
func (a *Analyzer) analyzeJob(ctx context.Context, job groupJob, opts analyzeGroupOptions) (RunSummary, error) {
	if job.kind == kindCredits {
		return a.analyzeCreditsGroup(ctx, job.group, opts)
	}
	shared := true
	for i := range job.group.Candidates {
		fileID := job.group.Candidates[i].FileID
		patch, placed := job.chapterIntros[fileID]
		_, withdrawn := job.unsettledFileIDs[fileID]
		if !placed && !withdrawn {
			continue
		}
		if shared {
			// The credits job of the same files may be reading them.
			job.group.Candidates = slices.Clone(job.group.Candidates)
			shared = false
		}
		c := &job.group.Candidates[i]
		if placed {
			c.applyIntroPatch(patch)
		} else {
			// The chapter pass already cleared this marker. The comparison
			// can now write an ordinary match against the empty slot.
			c.IntroStart, c.IntroEnd = nil, nil
			c.IntroMarkersSource, c.IntroMarkersAlgorithm = nil, nil
			c.IntroMarkersConfidence, c.IntroMarkersDetectedAt = nil, nil
		}
	}
	return a.analyzeGroup(ctx, job.group, opts)
}

// groupTriage splits a page's jobs by whether their group needs analysis.
type groupTriage struct {
	// open are the jobs whose group has no stored analysis that still stands.
	open []groupJob
	// skipped counts the others.
	skipped RunSummary
	// recheckAt is, by season ID, when the first partial analysis among the
	// others stops standing.
	recheckAt map[string]time.Time
}

// triageGroupJobs finds the jobs of a page that need analysis, from the season
// states read with it. analyzeJob decides again from the current state, so a
// group left open is never analyzed for nothing. A group whose chapter markers
// this run changed, or failed to change, always stays open: the states may be
// out of date for it.
func (a *Analyzer) triageGroupJobs(states map[seasonStateKey]SeasonState, jobs []groupJob, creditsTail bool, failed map[string]struct{}) groupTriage {
	triage := groupTriage{open: make([]groupJob, 0, len(jobs)), recheckAt: map[string]time.Time{}}
	introHashes, creditsHashes := []string{a.config.AnalysisConfigHash()}, creditsSettledHashes(creditsTail)
	now := time.Now()
	for _, job := range jobs {
		hashes, skipped := introHashes, &triage.skipped.GroupsSkipped
		if job.kind == kindCredits {
			hashes, skipped = creditsHashes, &triage.skipped.CreditsGroupsSkipped
		}
		seasonID := job.group.SeasonID
		_, undone := failed[seasonID]
		if undone || job.changedByChapters() {
			triage.open = append(triage.open, job)
			continue
		}
		state, stands := standingGroupState(job, states, hashes, now)
		if !stands {
			triage.open = append(triage.open, job)
			continue
		}
		*skipped++
		if state.Status == seasonStatusPartial {
			due := state.AnalyzedAt.Add(partialSeasonRetryInterval)
			if first, ok := triage.recheckAt[seasonID]; !ok || due.Before(first) {
				triage.recheckAt[seasonID] = due
			}
		}
	}
	return triage
}

// standingGroupState returns the state that still stands for job among those
// stored for its group, under hashes with the run's own first.
func standingGroupState(job groupJob, states map[seasonStateKey]SeasonState, hashes []string, now time.Time) (SeasonState, bool) {
	signature := ""
	for i, hash := range hashes {
		state, ok := states[job.stateKey(hash)]
		if !ok {
			continue
		}
		if signature == "" {
			signature = job.inputSignature()
		}
		if job.kind == kindCredits && creditsStateStands(&state, i == 0, signature, now) ||
			job.kind == kindIntro && state.standsFor(signature, now) {
			return state, true
		}
	}
	return SeasonState{}, false
}

// analyzeGroups runs the season group jobs feed sends on workerCount workers
// with opts. Many jobs are served from cached fingerprints, so workers keep
// the ffmpeg slots busy while other jobs compare or wait on the database. feed runs on the calling goroutine; send blocks until a worker
// takes the job and reports false once ctx is done, so feed can load more
// jobs only as the workers free up. progress is called with the number of
// jobs finished.
func (a *Analyzer) analyzeGroups(ctx context.Context, opts analyzeGroupOptions, progress func(done int), feed func(send func(groupJob) bool)) RunSummary {
	var (
		mu      sync.Mutex
		summary RunSummary
		done    int
		wg      sync.WaitGroup
	)
	work := make(chan groupJob)
	for range a.workerCount() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range work {
				jobOpts := opts
				jobOpts.unsettledFileIDs = job.unsettledFileIDs
				groupSummary, err := a.analyzeJob(ctx, job, jobOpts)
				if err != nil {
					a.logger.WarnContext(ctx, "marker group analysis failed",
						"kind", job.kind.String(),
						"season_id", job.group.SeasonID,
						"media_folder_id", job.group.MediaFolderID,
						"group_key", job.group.AnalysisGroupKey,
						"error", err)
				}
				mu.Lock()
				mergeRunSummary(&summary, groupSummary)
				done++
				if progress != nil {
					progress(done)
				}
				mu.Unlock()
			}
		}()
	}
	feed(func(job groupJob) bool {
		select {
		case work <- job:
			return true
		case <-ctx.Done():
			return false
		}
	})
	close(work)
	wg.Wait()
	return summary
}

type candidateGroup struct {
	SeasonID         string
	MediaFolderID    int
	AnalysisGroupKey string
	// Candidates are the group's files whose marker of the analyzed kind
	// local analysis may write. The slice may be shared with the group of the
	// other kind, so clone it before changing a file.
	Candidates []Candidate
	// HeldOut reports that some file of the group was left out of
	// Candidates because a higher-priority source holds its marker, so the
	// comparison may lack partners that confirmed an earlier result.
	HeldOut bool
	// ManualAnchors are the files of an intro group left out of Candidates
	// because a person set their intro. Their bounds place the intros of
	// Candidates (anchor.go); analysis never writes to them.
	ManualAnchors []Candidate
	// ChaptersHeldOut reports that a held-out file of an intro group other
	// than a manual anchor has chapters. Its chapter may have placed an
	// intro while analysis still owned the file, and is not read now.
	ChaptersHeldOut bool
	// OpeningNamed is the group's openingNamedGroups entry, read over every
	// file of the group, held-out ones included.
	OpeningNamed bool
}

// newCandidateGroup builds the season group of kind from files, which must be
// every file of one season group.
func newCandidateGroup(files []Candidate, kind markerKind) candidateGroup {
	group := candidateGroup{
		SeasonID:         files[0].SeasonID,
		MediaFolderID:    files[0].MediaFolderID,
		AnalysisGroupKey: files[0].AnalysisGroupKey(),
	}
	group.OpeningNamed = slices.ContainsFunc(files, func(c Candidate) bool { return chaptersNameOpening(c.Chapters) })
	var recaps map[int]recapChapter
	if kind == kindIntro {
		recaps = recapChapters(files, group.OpeningNamed)
	}
	if recaps == nil && ownsEveryMarker(files, kind) {
		group.Candidates = files[:len(files):len(files)]
		return group
	}
	for _, candidate := range files {
		candidate.recap = recaps[candidate.FileID]
		if candidate.ownsMarker(kind) {
			group.Candidates = append(group.Candidates, candidate)
			continue
		}
		group.HeldOut = true
		if kind != kindIntro {
			continue
		}
		if candidate.hasManualMarker(kindIntro) {
			group.ManualAnchors = append(group.ManualAnchors, candidate)
		} else if len(candidate.Chapters) > 0 {
			group.ChaptersHeldOut = true
		}
	}
	return group
}

// hasEpisodes reports whether the group has a file to analyze and at least
// minEpisodes episodes its analysis can use: those of Candidates, and for an
// intro group those of its manual anchors, which can place a lone remaining
// episode.
func (g candidateGroup) hasEpisodes(minEpisodes int) bool {
	if len(g.Candidates) == 0 {
		return false
	}
	seen := make(map[string]struct{}, minEpisodes)
	for _, files := range [][]Candidate{g.Candidates, g.ManualAnchors} {
		for i := range files {
			seen[files[i].EpisodeID] = struct{}{}
			if len(seen) >= minEpisodes {
				return true
			}
		}
	}
	return false
}

type analyzeGroupOptions struct {
	force        bool
	patchFileIDs map[int]struct{}
	persistState bool
	// creditsTail runs the credits tail pass; see Analyzer.creditsTailReady.
	creditsTail bool
	// unsettledFileIDs are files whose chapter marker of the job's kind was
	// just withdrawn. A group holding one is analyzed again even when its
	// stored analysis still stands, so Chromaprint, audio, or video can
	// replace it.
	unsettledFileIDs map[int]struct{}
}

// anyCandidateIn reports whether any candidate's file is in fileIDs.
func anyCandidateIn(candidates []Candidate, fileIDs map[int]struct{}) bool {
	for _, candidate := range candidates {
		if _, ok := fileIDs[candidate.FileID]; ok {
			return true
		}
	}
	return false
}

// minimumGroupEpisodes is how many episodes a season group of kind needs to
// be analyzed. Intros and credits audio compare episodes, so they need two;
// with the credits tail pass, a lone episode can still get credits from
// video.
func minimumGroupEpisodes(kind markerKind, creditsTail bool) int {
	if kind == kindCredits && creditsTail {
		return 1
	}
	return 2
}

// creditsTailReady reports whether credits analysis can run tail passes: the
// analyzer has a sampler and ffmpeg offers what the pass needs. Without it,
// credits come from chapters and audio alone.
func (a *Analyzer) creditsTailReady(ctx context.Context) bool {
	if a.tailSampler == nil {
		return false
	}
	if err := a.tailSampler.PreflightCreditsTail(ctx); err != nil {
		if ctx.Err() == nil {
			a.tailWarnOnce.Do(func() {
				a.logger.WarnContext(ctx, "credits visuals unavailable; credits use chapters and audio only", "error", err)
			})
		}
		return false
	}
	return true
}

// seasonGroupFiles splits candidates, which must hold whole season groups, by
// season group, keeping their order. A page lists a season's files of one
// library together, so most groups are a stretch of candidates and share its
// memory.
func seasonGroupFiles(candidates []Candidate) [][]Candidate {
	groups := map[seasonGroupID]int{}
	var members [][]int
	for i := range candidates {
		key := seasonGroupKey(candidates[i])
		group, ok := groups[key]
		if !ok {
			group = len(members)
			groups[key] = group
			members = append(members, nil)
		}
		members[group] = append(members[group], i)
	}
	files := make([][]Candidate, len(members))
	for group, indexes := range members {
		first, last := indexes[0], indexes[len(indexes)-1]
		if last-first+1 == len(indexes) {
			files[group] = candidates[first : last+1 : last+1]
			continue
		}
		files[group] = make([]Candidate, len(indexes))
		for i, index := range indexes {
			files[group][i] = candidates[index]
		}
	}
	return files
}

// groupCandidates builds the season group of kind from each group's files
// (seasonGroupFiles), leaving out groups with fewer than minEpisodes episodes
// whose marker of kind local analysis may write.
func groupCandidates(groupFiles [][]Candidate, kind markerKind, minEpisodes int) []candidateGroup {
	groups := make([]candidateGroup, 0, len(groupFiles))
	for _, files := range groupFiles {
		group := newCandidateGroup(files, kind)
		if !group.hasEpisodes(minEpisodes) {
			continue
		}
		groups = append(groups, group)
	}
	sortCandidateGroups(groups)
	return groups
}

func sortCandidateGroups(groups []candidateGroup) {
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].MediaFolderID != groups[j].MediaFolderID {
			return groups[i].MediaFolderID < groups[j].MediaFolderID
		}
		if groups[i].SeasonID != groups[j].SeasonID {
			return groups[i].SeasonID < groups[j].SeasonID
		}
		return groups[i].AnalysisGroupKey < groups[j].AnalysisGroupKey
	})
}

// recordAttempt stores that a scheduled run is about to analyze state's group
// for kind. An analysis the run does not live to finish stores nothing else, and
// without this it would go first again in every run.
func (a *Analyzer) recordAttempt(ctx context.Context, kind markerKind, state SeasonState) error {
	state.Status = seasonStatusAttempted
	return a.repo.UpsertSeasonState(ctx, state, seasonAttemptHash(kind))
}

// A pending reread can outlive a failed marker write. The chapter may
// already fit the refreshed files on the next comparison.
const pendingOpeningReread = "opening reread incomplete"

func (a *Analyzer) analyzeGroup(ctx context.Context, group candidateGroup, opts analyzeGroupOptions) (RunSummary, error) {
	summary := RunSummary{}
	state := SeasonState{
		SeasonID:         group.SeasonID,
		MediaFolderID:    group.MediaFolderID,
		AnalysisGroupKey: group.AnalysisGroupKey,
		InputSignature:   groupInputSignature(group),
		EpisodeCount:     distinctEpisodeCount(group.Candidates),
		FileCount:        len(group.Candidates),
	}
	analysisHash := a.config.AnalysisConfigHash()
	existing, err := a.repo.LoadSeasonState(ctx, state, analysisHash)
	if err != nil {
		return summary, err
	}
	if !opts.force && !anyCandidateIn(group.Candidates, opts.unsettledFileIDs) && existing.standsFor(state.InputSignature, time.Now()) {
		summary.GroupsSkipped++
		return summary, nil
	}
	if opts.persistState {
		if err := a.recordAttempt(ctx, kindIntro, state); err != nil {
			return summary, err
		}
	}

	// A manual anchor needs its fingerprint to be found in the other files,
	// so it is read with them. It is no comparison partner and gets no result.
	fingerprinted, counts, err := a.ensureFingerprints(ctx, slices.Concat(group.Candidates, group.ManualAnchors))
	inputs, manualInputs := splitInputs(fingerprinted, candidateFileIDs(group.ManualAnchors))
	summary.FingerprintCacheHits += counts.hits
	summary.FingerprintsComputed += counts.computed
	summary.FingerprintExtractionErrors += counts.failed
	retryOpenings := opts.persistState && existing != nil &&
		(existing.LastError == pendingOpeningReread || strings.HasPrefix(existing.LastError, pendingOpeningReread+": "))
	persist := func(status string) error {
		if !opts.persistState {
			return nil
		}
		settleSeasonState(&state, status, counts)
		// Keep the outstanding reread alongside the latest failure. Its
		// status still decides whether to retry now or after the backoff.
		if retryOpenings {
			if state.LastError == "" {
				state.LastError = pendingOpeningReread
			} else {
				state.LastError = pendingOpeningReread + ": " + state.LastError
			}
		}
		return a.repo.UpsertSeasonState(ctx, state, analysisHash)
	}
	fail := func(err error) (RunSummary, error) {
		state.LastError = err.Error()
		_ = persist(seasonStatusFailed)
		summary.Errors = append(summary.Errors, err.Error())
		return summary, err
	}
	if err != nil {
		return fail(err)
	}
	if distinctFingerprintEpisodeCount(fingerprinted) < 2 {
		state.LastError = "too few fingerprints"
		if err := persist(seasonStatusNotFound); err != nil {
			return summary, err
		}
		summary.GroupsNotFound++
		return summary, nil
	}

	// Only a comparison over every file of the season group may withdraw an
	// intro: a file whose extraction failed, or one held out because another
	// source marked it, could be the partner that confirms it.
	fingerprintsComplete := counts.failed == 0 && counts.deferred == 0
	complete := fingerprintsComplete && !group.HeldOut
	segments, needSilences := group.seasonIntros(inputs, manualInputs, a.config, complete)
	needsReread := slices.ContainsFunc(needSilences, func(fileID int) bool {
		return shouldPatchGroupFile(fileID, opts.patchFileIDs)
	})
	if complete && (retryOpenings || needsReread) {
		// A cached opening can make the chapter fit before all its peers
		// are read. If the run stops there, the next run must retry now.
		if opts.persistState && !retryOpenings {
			pending := state
			pending.Status, pending.LastError = seasonStatusFailed, pendingOpeningReread
			if err := a.repo.UpsertSeasonState(ctx, pending, analysisHash); err != nil {
				return summary, err
			}
		}
		read, allRead, err := a.readMissingSilences(ctx, inputs)
		summary.FingerprintsComputed += read.computed
		summary.FingerprintExtractionErrors += read.failed
		retryOpenings = !allRead
		if err != nil {
			return fail(err)
		}
		// When an opening could not be read, the first comparison stands and
		// the group is partial. Beside unsplit matches, split ones would lower
		// the confidence of intros that are not in question. The openings that
		// were read are stored, so the retry reads only the rest.
		if retryOpenings {
			fingerprintsComplete, complete = false, false
		} else if read.computed > 0 {
			segments, _ = group.seasonIntros(inputs, manualInputs, a.config, complete)
		}
	}
	var corrected map[int]bool
	writeFailures := 0
	for _, input := range inputs {
		candidate := input.Candidate
		if !shouldPatchGroupFile(candidate.FileID, opts.patchFileIDs) {
			continue
		}
		segment, found := segments[candidate.FileID]
		if !found {
			// Held-out manual anchors are read in this analysis, so an
			// intro an anchor placed that none places now is stale even in a
			// group with held-out files, unless one of those has chapters:
			// its chapter is not read and may be what placed the intro.
			staleAnchor := fingerprintsComplete && !group.ChaptersHeldOut && candidate.holdsAnchorIntro()
			if (complete || staleAnchor) && a.reconcileUnmatchedIntro(ctx, candidate, group.OpeningNamed, &summary) != nil {
				writeFailures++
			}
			continue
		}
		// A missing partner could still confirm the earlier theme.
		if !complete && candidate.holdsRecapCorrection() && segment.Algorithm != ChromaprintRecapAlgorithm {
			continue
		}
		restored := segment.Algorithm == ChapterAlgorithm
		if candidate.holdsDisplacedCorrection() && !restored && !markers.IsDisplacedIntro(segment.Algorithm) &&
			segment.Algorithm != ChromaprintRecapAlgorithm {
			continue
		}
		patch := introPatch(candidate, segment)
		// A revision depends on the same chapter evidence as the first correction.
		patch.ReplaceScannerIntro = restored || markers.IsDisplacedIntro(segment.Algorithm)
		applied, patchErr := a.repo.PatchMarker(ctx, patch)
		if patchErr != nil {
			writeFailures++
			summary.addFileError(candidate, patchErr)
			a.logger.WarnContext(ctx, "intro marker chromaprint patch failed", "file_id", candidate.FileID, "path", candidate.FilePath, "error", patchErr)
			continue
		}
		if applied && restored {
			summary.ChapterMarkersWritten++
			summary.ChromaprintMarkersWithdrawn++
		} else if applied {
			summary.ChromaprintMarkersWritten++
			if patch.ReplaceScannerIntro && chapterClassIntro(candidate) {
				summary.DisplacedChapterIntrosWithdrawn++
				if corrected == nil {
					corrected = make(map[int]bool)
				}
				corrected[candidate.FileID] = true
			}
			if segment.Algorithm == ChromaprintAnchorAlgorithm {
				summary.AnchorMarkersWritten++
			}
		}
	}

	status := seasonStatusComplete
	if len(segments) == 0 {
		status = seasonStatusNotFound
		summary.GroupsNotFound++
	}
	if opts.persistState {
		if retryOpenings && !group.HeldOut {
			status = seasonStatusPartial
		}
		if len(corrected) > 0 {
			// Save the markers we actually wrote. A later refresh can put
			// the rejected chapter back without changing the file.
			state.InputSignature = groupInputSignatureAfter(group, corrected)
		}
		// A settled group is skipped until its inputs change, so a failed
		// write leaves it failed, to be analyzed again by the next run.
		if writeFailures > 0 {
			status = seasonStatusFailed
			state.LastError = fmt.Sprintf("%d intro marker write(s) failed", writeFailures)
		}
		state.MarkersWritten = summary.ChromaprintMarkersWritten
		if err := persist(status); err != nil {
			return summary, err
		}
	}
	return summary, nil
}

// groupInputSignature is the signature of what an intro analysis of group
// reads. A group with held-out files withdraws nothing, so its signature
// differs from the same files' signature without them: once none is held out,
// as after the held-out file is deleted, the group is compared again in full.
// Manual anchors add their files and bounds, so the group is analyzed again
// after a person sets, moves, or clears one of them. Chapters place and snap
// intros too, so a group with any adds what the analysis reads of them. A
// file whose probe names no audio is skipped (ensureFingerprints), so a group
// with any names them: a probe repair that finds the audio analyzes the group
// again (#5628 review). A group whose files all have audio keeps its
// signature.
func groupInputSignature(group candidateGroup) string {
	return groupInputSignatureAfter(group, nil)
}

func groupInputSignatureAfter(group candidateGroup, corrected map[int]bool) string {
	signature := InputSignature(group.Candidates)
	if group.HeldOut {
		signature += ":held-out"
	}
	// Manual anchors are fingerprinted with the group, so they count too.
	var noAudio []string
	for _, files := range [][]Candidate{group.Candidates, group.ManualAnchors} {
		for i := range files {
			if !files[i].hasAudio() {
				noAudio = append(noAudio, strconv.Itoa(files[i].FileID))
			}
		}
	}
	if len(noAudio) > 0 {
		sort.Strings(noAudio)
		signature += ":no-audio=" + strings.Join(noAudio, ",")
	}
	if digest := chapterDigest(group.Candidates); digest != "" {
		signature += ":chapters=" + digest
	}
	signature += group.introReviewSignature(corrected)
	if group.OpeningNamed {
		signature += ":opening-named"
	}
	if group.ChaptersHeldOut {
		signature += ":chapters-held-out"
	}
	if len(group.ManualAnchors) > 0 {
		parts := make([]string, 0, len(group.ManualAnchors))
		for _, anchor := range group.ManualAnchors {
			parts = append(parts, fmt.Sprintf("%d:%.3f:%.3f", anchor.FileID, *anchor.IntroStart, *anchor.IntroEnd))
		}
		sort.Strings(parts)
		signature += ":anchors=" + InputSignature(group.ManualAnchors) + ":" + strings.Join(parts, ",")
	}
	return signature
}

// splitInputs separates the inputs whose file is in fileIDs from the rest.
func splitInputs(inputs []fingerprintInput, fileIDs map[int]struct{}) (rest, selected []fingerprintInput) {
	for _, input := range inputs {
		if _, ok := fileIDs[input.Candidate.FileID]; ok {
			selected = append(selected, input)
		} else {
			rest = append(rest, input)
		}
	}
	return rest, selected
}

// fileChapterIntroAlgorithms are the intro results placed from a file's own
// chapters.
var fileChapterIntroAlgorithms = []string{ChapterAlgorithm, ChapterSilenceAlgorithm, legacyChapterSilenceAlgorithm}

// staleChapterIntro reports whether a file holds an intro local analysis
// placed from chapters that the chapters no longer produce. For its own
// chapter result, that is when its chapters (segment, ok) give no intro or one
// that starts elsewhere, as when an Intro chapter read as the intro before an
// OP chapter later in the file is now a cold open. An intro whose silence
// extension ran into the start of the chapter now read as the intro overlaps
// it but still marks the chapter before. For a copy from another version, it
// is when no version of sources it could be copied from gives an intro with
// its start. A chapter intro always starts at its chapter: silence refinement
// moves only the end, and edge snapping moves only Chromaprint results.
func staleChapterIntro(candidate Candidate, segment Segment, ok bool, sources []chapterSourceMarker) bool {
	stored := candidate.marker(kindIntro)
	if !stored.present() || stored.Algorithm == nil || candidate.effectiveSource(kindIntro) != models.MarkerSourceScanner {
		return false
	}
	switch {
	case *stored.Algorithm == ChromaprintRecapAlgorithm && ok:
		// A probe may have replaced the chapter list with one for this cut.
		r := recapChapter{chapter: segment, prefix: markers.LeadingRecapEnd(candidate.Chapters, segment.Start)}
		return r.prefix == 0 || !r.displacedBy(*stored.Start, *stored.End)
	case slices.Contains(fileChapterIntroAlgorithms, *stored.Algorithm):
		_, current := currentChapterIntro(candidate, segment, ok)
		return !current
	case *stored.Algorithm == EpisodeVersionCopyAlgorithm:
		for _, source := range sources {
			if source.candidate.FileID != candidate.FileID && compatibleEpisodeVersionDuration(source.candidate, candidate) &&
				stored.startsAt(source.segment) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// currentChapterIntro returns a file's stored intro when local analysis placed
// it from the file's own chapters and those chapters (segment, ok) still
// produce an intro that starts where it does.
func currentChapterIntro(candidate Candidate, segment Segment, ok bool) (Segment, bool) {
	stored := candidate.marker(kindIntro)
	if !ok || !stored.present() || stored.Algorithm == nil || candidate.effectiveSource(kindIntro) != models.MarkerSourceScanner ||
		!slices.Contains(fileChapterIntroAlgorithms, *stored.Algorithm) || !stored.startsAt(segment) {
		return Segment{}, false
	}
	return Segment{Start: *stored.Start, End: *stored.End, Algorithm: *stored.Algorithm}, true
}

// withdrawChapterIntro clears a file's chapter intro once staleChapterIntro
// holds, as after a change to the chapter title rules or a remux, and reports
// whether it did. Ordinary audio matches cannot replace a stale chapter.
//
// It first drops the stored intro analysis of the file's season group. The
// run that withdraws compares the group again (unsettledFileIDs), but when it
// stops before that comparison, as on a failed Chromaprint preflight, the
// next run no longer sees the withdrawn intro and would otherwise skip the
// season while its stored analysis stands, leaving the file without an intro.
func (a *Analyzer) withdrawChapterIntro(ctx context.Context, candidate Candidate, summary *RunSummary) bool {
	algorithm := *candidate.marker(kindIntro).Algorithm
	group := SeasonState{SeasonID: candidate.SeasonID, MediaFolderID: candidate.MediaFolderID, AnalysisGroupKey: candidate.AnalysisGroupKey()}
	if err := a.repo.UnsettleSeasonState(ctx, group, a.config.AnalysisConfigHash()); err != nil {
		summary.addFileError(candidate, err)
		a.logger.WarnContext(ctx, "intro season analysis reset failed; chapter intro kept", "file_id", candidate.FileID, "algorithm", algorithm, "error", err)
		return false
	}
	withdrawn, err := a.repo.WithdrawMarker(ctx, MarkerWithdrawal{
		Kind:         kindIntro,
		ExpectedFile: candidate.expectedFile(),
		FileID:       candidate.FileID,
		Algorithm:    algorithm,
	})
	if err != nil {
		summary.addFileError(candidate, err)
		a.logger.WarnContext(ctx, "intro chapter marker withdrawal failed", "file_id", candidate.FileID, "algorithm", algorithm, "error", err)
		return false
	}
	if withdrawn {
		summary.ChapterMarkersWithdrawn++
	}
	return withdrawn
}

func candidateFileIDs(candidates []Candidate) map[int]struct{} {
	fileIDs := make(map[int]struct{}, len(candidates))
	for _, candidate := range candidates {
		fileIDs[candidate.FileID] = struct{}{}
	}
	return fileIDs
}

func shouldPatchGroupFile(fileID int, allowed map[int]struct{}) bool {
	if allowed == nil {
		return true
	}
	_, ok := allowed[fileID]
	return ok
}

// fingerprintCounts tallies how a group's fingerprints were obtained.
type fingerprintCounts struct {
	hits     int
	computed int
	// failed counts extractions that failed in this analysis.
	failed int
	// deferred counts files skipped while an earlier failure backs off.
	deferred int
}

// ensureFingerprints loads cached intro fingerprints and extracts missing
// ones. It returns the inputs with how they were obtained; a database error
// or cancellation is returned as err. Credits inputs come from
// ensureCreditsInputs.
func (a *Analyzer) ensureFingerprints(ctx context.Context, candidates []Candidate) ([]fingerprintInput, fingerprintCounts, error) {
	return a.collectFingerprints(ctx, candidates, a.fingerprintLookupFunc())
}

// readMissingSilences reads the opening of every input cached before silences
// were stored, and replaces the input and its cached row. An input whose
// opening cannot be read stays as it is. The whole group is read, not only the
// file in question: a theme split off its logo is shorter than the unsplit
// matches of its partners, and would no longer count as season-consistent.
func (a *Analyzer) readMissingSilences(ctx context.Context, inputs []fingerprintInput) (fingerprintCounts, bool, error) {
	var old []Candidate
	index := map[int]int{}
	for i, input := range inputs {
		if !input.SilencesRead {
			old = append(old, input.Candidate)
			index[input.Candidate.FileID] = i
		}
	}
	fresh, counts, err := a.collectFingerprints(ctx, old, func(context.Context, Candidate) (*Fingerprint, fingerprintLookup, error) {
		return nil, fingerprintMissing, nil
	})
	// No audio is harmless on first collection. On a reread it leaves
	// an old fingerprint in the comparison, just like a failed extraction.
	missing := len(old)
	for _, input := range fresh {
		if !input.SilencesRead {
			continue
		}
		inputs[index[input.Candidate.FileID]] = input
		missing--
	}
	return counts, missing == 0, err
}

// collectFingerprints is ensureFingerprints with lookupFingerprint as the
// cache.
func (a *Analyzer) collectFingerprints(ctx context.Context, candidates []Candidate, lookupFingerprint func(context.Context, Candidate) (*Fingerprint, fingerprintLookup, error)) ([]fingerprintInput, fingerprintCounts, error) {
	var (
		mu       sync.Mutex
		inputs   []fingerprintInput
		counts   fingerprintCounts
		firstErr error
	)
	setErr := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
	}
	count := func(field *int, input *fingerprintInput) {
		mu.Lock()
		*field++
		if input != nil {
			inputs = append(inputs, *input)
		}
		mu.Unlock()
	}
	acquire := a.ffmpegAcquirer()
	var wg sync.WaitGroup
	for _, candidate := range candidates {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := ctx.Err(); err != nil {
				setErr(err)
				return
			}
			cached, lookup, err := lookupFingerprint(ctx, candidate)
			if err != nil {
				setErr(err)
				return
			}
			switch lookup {
			case fingerprintCached:
				count(&counts.hits, introInput(candidate, cached))
				return
			case fingerprintUnusable:
				return
			case fingerprintDeferred:
				count(&counts.deferred, nil)
				return
			}
			// A file with no audio has nothing to fingerprint. Counting it
			// as a failure would repeat the comparison every week (#5560).
			// The movie path gates its silence pass the same way.
			if !candidate.hasAudio() {
				return
			}

			release, err := acquire(ctx)
			if err != nil {
				setErr(err)
				return
			}
			fp, ok, err := a.extractor.Extract(ctx, candidate)
			release()
			if err != nil {
				if ctx.Err() != nil {
					setErr(ctx.Err())
					return
				}
				// Probe metadata can name audio the file doesn't have; ffmpeg
				// then has no stream to fingerprint, which is the same no-audio
				// case, as the credits path reads it (#5560).
				if mediasample.Classify(err) == mediasample.ReasonNoStream {
					a.logger.DebugContext(ctx, "marker fingerprint has no audio stream", "kind", kindIntro.String(), "file_id", candidate.FileID, "path", candidate.FilePath)
					return
				}
				a.logger.WarnContext(ctx, "marker fingerprint extraction failed", "kind", kindIntro.String(), "file_id", candidate.FileID, "path", candidate.FilePath, "error", err)
				count(&counts.failed, nil)
				return
			}
			// An empty sample from a file with an audio stream leaves a
			// partner missing. Retry with the usual partial group backoff.
			if !ok || len(fp.Points) == 0 {
				count(&counts.failed, nil)
				return
			}
			if err := a.repo.UpsertFingerprint(ctx, fp); err != nil {
				setErr(err)
				return
			}
			count(&counts.computed, introInput(candidate, &fp))
		}()
	}
	wg.Wait()
	sort.Slice(inputs, func(i, j int) bool {
		return inputs[i].Candidate.FileID < inputs[j].Candidate.FileID
	})
	return inputs, counts, firstErr
}

// settleSeasonState records a group's analysis status. A failed extraction
// (unlike a file with no audio to fingerprint) may succeed later, so the
// group stays partial and is retried even though its inputs have not
// changed. A failed status stands, since partial would settle it for a while.
func settleSeasonState(state *SeasonState, status string, counts fingerprintCounts) {
	state.Status = status
	if status == seasonStatusFailed {
		return
	}
	if failed := counts.failed + counts.deferred; failed > 0 {
		state.Status = seasonStatusPartial
		state.LastError = fmt.Sprintf("%d fingerprint extraction(s) failed", failed)
	}
}

func distinctEpisodeCount(candidates []Candidate) int {
	seen := make(map[string]struct{}, len(candidates))
	for i := range candidates {
		seen[candidates[i].EpisodeID] = struct{}{}
	}
	return len(seen)
}

func distinctFingerprintEpisodeCount(inputs []fingerprintInput) int {
	seen := map[string]struct{}{}
	for _, input := range inputs {
		seen[input.Candidate.EpisodeID] = struct{}{}
	}
	return len(seen)
}

// Merge adds src's counts to s, as when one task runs RunEpisodes and
// RunMovies. Both passes count the same libraries, so s keeps the larger
// library count rather than their sum.
func (s *RunSummary) Merge(src RunSummary) {
	libraries := max(s.LibrariesScanned, src.LibrariesScanned)
	mergeRunSummary(s, src)
	s.LibrariesScanned = libraries
}

func mergeRunSummary(dst *RunSummary, src RunSummary) {
	dst.LibrariesScanned += src.LibrariesScanned
	dst.FilesConsidered += src.FilesConsidered
	dst.SeasonGroupsConsidered += src.SeasonGroupsConsidered
	dst.FingerprintsComputed += src.FingerprintsComputed
	dst.FingerprintCacheHits += src.FingerprintCacheHits
	dst.ChapterMarkersWritten += src.ChapterMarkersWritten
	dst.ChromaprintMarkersWritten += src.ChromaprintMarkersWritten
	dst.AnchorMarkersWritten += src.AnchorMarkersWritten
	dst.ChromaprintMarkersWithdrawn += src.ChromaprintMarkersWithdrawn
	dst.ChapterMarkersWithdrawn += src.ChapterMarkersWithdrawn
	dst.DisplacedChapterIntrosWithdrawn += src.DisplacedChapterIntrosWithdrawn
	dst.GroupsNotFound += src.GroupsNotFound
	dst.GroupsSkipped += src.GroupsSkipped
	dst.FingerprintExtractionErrors += src.FingerprintExtractionErrors
	dst.Errors = append(dst.Errors, src.Errors...)
	if len(src.failedSeasons) > 0 && dst.failedSeasons == nil {
		dst.failedSeasons = map[string]struct{}{}
	}
	maps.Copy(dst.failedSeasons, src.failedSeasons)
	if src.ChromaprintSupported {
		dst.ChromaprintSupported = true
	}
	if src.ChromaprintSupportMessage != "" {
		dst.ChromaprintSupportMessage = src.ChromaprintSupportMessage
	}
	dst.SilenceRefinementsAttempted += src.SilenceRefinementsAttempted
	dst.SilenceRefinementsApplied += src.SilenceRefinementsApplied
	dst.SilenceRefinementErrors += src.SilenceRefinementErrors
	dst.EpisodeVersionMarkersCopied += src.EpisodeVersionMarkersCopied
	dst.SilenceBackfillConsidered += src.SilenceBackfillConsidered
	dst.CreditsSeasonGroupsConsidered += src.CreditsSeasonGroupsConsidered
	dst.CreditsGroupsNotFound += src.CreditsGroupsNotFound
	dst.CreditsGroupsSkipped += src.CreditsGroupsSkipped
	dst.CreditsChapterMarkersWritten += src.CreditsChapterMarkersWritten
	dst.CreditsVersionMarkersCopied += src.CreditsVersionMarkersCopied
	dst.CreditsChapterMarkersWithdrawn += src.CreditsChapterMarkersWithdrawn
	dst.CreditsFingerprintsComputed += src.CreditsFingerprintsComputed
	dst.CreditsFingerprintCacheHits += src.CreditsFingerprintCacheHits
	dst.CreditsFingerprintErrors += src.CreditsFingerprintErrors
	dst.CreditsAudioMarkersWritten += src.CreditsAudioMarkersWritten
	dst.CreditsRejected += src.CreditsRejected
	dst.CreditsTailScansComputed += src.CreditsTailScansComputed
	dst.CreditsTailCacheHits += src.CreditsTailCacheHits
	dst.CreditsTailScanErrors += src.CreditsTailScanErrors
	dst.CreditsTailUnusable += src.CreditsTailUnusable
	dst.CreditsAudioVideoMarkersWritten += src.CreditsAudioVideoMarkersWritten
	dst.CreditsVideoMarkersWritten += src.CreditsVideoMarkersWritten
	dst.MoviesConsidered += src.MoviesConsidered
	dst.MovieCreditsMarkersWritten += src.MovieCreditsMarkersWritten
	if src.MovieBudgetExhausted {
		dst.MovieBudgetExhausted = true
	}
	if src.EpisodeBudgetExhausted {
		dst.EpisodeBudgetExhausted = true
	}
}
