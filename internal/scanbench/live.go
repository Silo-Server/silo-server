package scanbench

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// LiveConfig configures a live-server scan/match/artwork benchmark against a
// running Silo instance (AIO container or sandbox).
type LiveConfig struct {
	BaseURL         string
	DatabaseURL     string        // direct Postgres DSN; optional if Container is set
	Container       string        // Docker container name for AIO psql + cgroup sampling
	MetricsURL      string        // optional Prometheus /metrics URL (e.g. http://127.0.0.1:9090/metrics)
	DebugURL        string        // optional pprof listener URL (e.g. http://127.0.0.1:6060)
	PprofDir        string        // directory to save CPU/heap pprof profiles when DebugURL is set
	Username        string        // default "bench"
	Password        string        // required for login or initial setup
	MoviesDir       string        // container-visible path to movies root
	TVDir           string        // container-visible path to TV root
	ManifestPath    string        // optional ground-truth titles.json for accuracy scoring
	SkipCreate      bool          // skip creating libraries; scan existing libraries instead
	WaitArtwork     bool          // wait for non-person metadata_image_cache_jobs to drain (default true)
	WaitPeople      bool          // drain full person refresh queue (default false: sample PeopleSample)
	PeopleSample    time.Duration // duration to observe person refresh throughput (default 30s)
	RunNoopRescan   bool          // run an unchanged rescan after scan+artwork completes (default true)
	Timeout         time.Duration // overall timeout (default 45m)
	PollInterval    time.Duration // queue poll cadence (default 2s)
	ArtworkConfigOn string        // optional host path to /config dir for disk growth measurement
}

// DefaultLiveConfig returns sensible defaults for a live Silo benchmark.
func DefaultLiveConfig() LiveConfig {
	return LiveConfig{
		Username:      "bench",
		WaitArtwork:   true,
		PeopleSample:  30 * time.Second,
		RunNoopRescan: true,
		Timeout:       45 * time.Minute,
		PollInterval:  500 * time.Millisecond,
	}
}

// LivePhaseMetrics captures wall time, CPU, memory, network, and DB/probe
// deltas over one clearly bounded stage of a live Silo run.
type LivePhaseMetrics struct {
	WallS             float64               `json:"wall_s"`
	CPUSec            float64               `json:"cpu_s,omitempty"`
	AvgCores          float64               `json:"avg_cores,omitempty"`
	PeakWorkingSetMiB float64               `json:"peak_working_set_mib,omitempty"`
	PeakUnreclaimMiB  float64               `json:"peak_unreclaimable_mib,omitempty"`
	PeakSiloRSSMiB    float64               `json:"peak_silo_rss_mib,omitempty"`
	PeakHeapLiveMiB   float64               `json:"peak_heap_live_mib,omitempty"`
	NetRXMiB          float64               `json:"net_rx_mib,omitempty"`
	ProbeExits        int64                 `json:"probe_exits,omitempty"`
	ProbeCPUSec       float64               `json:"probe_cpu_s,omitempty"`
	DBTuplesWritten   int64                 `json:"db_tuples_written,omitempty"`
	DBTableWrites     map[string]TupleDelta `json:"db_table_writes,omitempty"`
	GroupCPUSec       map[string]float64    `json:"group_cpu_s,omitempty"`
	Notes             []string              `json:"notes,omitempty"`
}

// LiveScanSummary summarizes scan_runs rows and catalog counts after Phase 1.
type LiveScanSummary struct {
	ScanRunsCompleted int      `json:"scan_runs_completed"`
	ScanRunsFailed    int      `json:"scan_runs_failed"`
	ScanErrors        []string `json:"scan_errors,omitempty"`
	MediaFiles        int      `json:"media_files"`
	MoviesMatched     int      `json:"movies_matched"`
	MoviesUnmatched   int      `json:"movies_unmatched"`
	SeriesMatched     int      `json:"series_matched"`
	SeriesUnmatched   int      `json:"series_unmatched"`
	EpisodesTotal     int      `json:"episodes_total"`
	EpisodesOwned     int      `json:"episodes_owned"`
	EpisodesUnowned   int      `json:"episodes_unowned"`
	EpFilesLinked     int      `json:"episode_files_linked"`
	EpFilesTotal      int      `json:"episode_files_total"`
}

// LiveArtworkSummary breaks down cached artwork jobs by target and image type.
type LiveArtworkSummary struct {
	NonPersonSucceeded int            `json:"non_person_succeeded"`
	NonPersonFailed    int            `json:"non_person_failed"`
	NonPersonRemaining int            `json:"non_person_remaining"`
	PersonSucceeded    int            `json:"person_succeeded"`
	PersonQueued       int            `json:"person_queued"`
	ByTargetImage      map[string]int `json:"by_target_image,omitempty"`
	ArtworkDiskMiB     float64        `json:"artwork_disk_mib,omitempty"`
}

// LivePeopleSummary records cast/crew enrichment throughput and backlog.
type LivePeopleSummary struct {
	TotalPeople         int     `json:"total_people"`
	AttemptedBefore     int     `json:"attempted_before"`
	AttemptedAfter      int     `json:"attempted_after"`
	AnsweredAfter       int     `json:"answered_after"`
	DeferredNullOutcome int     `json:"deferred_null_outcome,omitempty"`
	Remaining           int     `json:"remaining"`
	ObservedPerMin      float64 `json:"observed_per_min"`
	EstimatedBacklogMin float64 `json:"estimated_backlog_min"`
}

// LiveAccuracyKind holds ground-truth match scores for movies or series.
type LiveAccuracyKind struct {
	Total             int            `json:"total"`
	Correct           int            `json:"correct"`
	Wrong             int            `json:"wrong"`
	Unmatched         int            `json:"unmatched"`
	CorrectPct        float64        `json:"correct_pct"`
	MissingFolders    int            `json:"missing_folders,omitempty"`
	MissingFiles      int            `json:"missing_files,omitempty"`
	UnexpectedFiles   int            `json:"unexpected_files,omitempty"`
	UnexpectedMatches int            `json:"unexpected_matches,omitempty"`
	FolderOnly        int            `json:"folder_only,omitempty"`
	WrongEpisodes     int            `json:"wrong_episodes,omitempty"`
	WrongExamples     []string       `json:"wrong_examples,omitempty"`
	UnmatchedReasons  map[string]int `json:"unmatched_reasons,omitempty"`
	TieExpectedFirst  int            `json:"tie_expected_first,omitempty"`
}

// LiveAccuracyReport summarizes ground-truth movie/series matching accuracy.
type LiveAccuracyReport struct {
	ManifestSHA256 string            `json:"manifest_sha256"`
	Movies         *LiveAccuracyKind `json:"movies,omitempty"`
	Series         *LiveAccuracyKind `json:"series,omitempty"`
}

// LiveReport is the structured result of a live Silo server benchmark.
type LiveReport struct {
	ServerVersion string              `json:"server_version,omitempty"`
	Plugins       []string            `json:"plugins,omitempty"`
	ScanAndMatch  LivePhaseMetrics    `json:"scan_and_match"`
	ScanSummary   LiveScanSummary     `json:"scan_summary"`
	ArtworkCache  *LivePhaseMetrics   `json:"artwork_cache,omitempty"`
	Artwork       *LiveArtworkSummary `json:"artwork_summary,omitempty"`
	PeoplePhase   *LivePhaseMetrics   `json:"people_enrichment,omitempty"`
	People        *LivePeopleSummary  `json:"people_summary,omitempty"`
	NoopRescan    *LivePhaseMetrics   `json:"noop_rescan,omitempty"`
	Accuracy      *LiveAccuracyReport `json:"accuracy,omitempty"`
	DiskMiB       map[string]float64  `json:"disk_mib,omitempty"`
	PprofFiles    []string            `json:"pprof_files,omitempty"`
}

// --- DB query abstraction (pgx OR docker exec psql for AIO containers) ---

// RunLiveBenchmark drives a live Silo server through scan+match, artwork cache,
// person enrichment sampling, no-op rescan, and optional accuracy + pprof capture.
func RunLiveBenchmark(ctx context.Context, cfg LiveConfig) (*LiveReport, error) {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, errors.New("-url is required for live benchmark")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 45 * time.Minute
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 2 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	db, err := openLiveSQL(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer db.close(context.WithoutCancel(ctx))

	client := newLiveAPIClient(cfg.BaseURL)
	if err := waitLiveReady(ctx, client); err != nil {
		return nil, err
	}
	if err := ensureLiveAuth(ctx, client, cfg.Username, cfg.Password); err != nil {
		return nil, err
	}
	plugins, err := waitLivePlugins(ctx, client)
	if err != nil {
		return nil, err
	}

	report := &LiveReport{Plugins: plugins}
	var sysInfo struct {
		ServerVersion string `json:"server_version"`
	}
	if err := client.getJSON(ctx, "/api/v2/system/info", &sysInfo); err == nil {
		report.ServerVersion = sysInfo.ServerVersion
	}

	sampler := startLiveSampler(cfg.Container, client)
	defer sampler.stop()

	profileCtx, cancelProfiles := context.WithCancel(ctx)
	profiles := newLiveProfiler(cfg.DebugURL, cfg.PprofDir)
	defer func() {
		cancelProfiles()
		profiles.wait()
	}()
	scheduleProfile := func(phaseCtx context.Context, label string, delay time.Duration) {
		profiles.schedule(profileCtx, phaseCtx, label, delay)
	}

	libIDs, err := runLiveScanPhase(ctx, cfg, client, db, sampler, scheduleProfile, report)
	if err != nil {
		return nil, err
	}
	if cfg.WaitArtwork {
		if err := runLiveArtworkPhase(ctx, cfg, client, db, sampler, scheduleProfile, report); err != nil {
			return nil, err
		}
	}
	if cfg.WaitPeople || cfg.PeopleSample > 0 {
		if err := runLivePeoplePhase(ctx, cfg, db, sampler, report); err != nil {
			return nil, err
		}
	}
	if cfg.RunNoopRescan && len(libIDs) > 0 {
		if err := runLiveNoopPhase(ctx, cfg, client, db, sampler, libIDs, report); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(cfg.ManifestPath) != "" {
		acc, err := scoreLiveAccuracy(ctx, db, cfg.ManifestPath, libIDs)
		if err != nil {
			return nil, fmt.Errorf("score live accuracy: %w", err)
		}
		report.Accuracy = acc
	}
	if cfg.ArtworkConfigOn != "" {
		report.DiskMiB = measureConfigDisk(cfg.ArtworkConfigOn)
	}
	report.PprofFiles = profiles.wait()
	return report, nil
}

func setupLiveLibraries(ctx context.Context, cfg LiveConfig, client *liveAPIClient) ([]string, error) {
	if cfg.SkipCreate {
		var libs struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		}
		if err := client.getJSON(ctx, "/api/v2/libraries", &libs); err != nil {
			return nil, fmt.Errorf("list libraries: %w", err)
		}
		var libIDs []string
		for _, lib := range libs.Items {
			if err := client.postJSON(ctx, "/api/v2/scan", map[string]any{"library_id": lib.ID}, nil); err != nil {
				return nil, fmt.Errorf("trigger scan for library %s: %w", lib.ID, err)
			}
			libIDs = append(libIDs, lib.ID)
		}
		return libIDs, nil
	}
	var libIDs []string
	if cfg.MoviesDir != "" {
		var out struct {
			ID string `json:"id"`
		}
		if err := client.postJSON(ctx, "/api/v2/libraries", map[string]any{
			"name": "Bench Movies", "type": kindMovies, "paths": []string{cfg.MoviesDir},
		}, &out); err != nil {
			return nil, fmt.Errorf("create movies library: %w", err)
		}
		if out.ID != "" {
			libIDs = append(libIDs, out.ID)
		}
	}
	if cfg.TVDir != "" {
		var out struct {
			ID string `json:"id"`
		}
		if err := client.postJSON(ctx, "/api/v2/libraries", map[string]any{
			"name": "Bench TV", "type": kindSeries, "paths": []string{cfg.TVDir},
		}, &out); err != nil {
			return nil, fmt.Errorf("create tv library: %w", err)
		}
		if out.ID != "" {
			libIDs = append(libIDs, out.ID)
		}
	}
	return libIDs, nil
}

func runLiveScanPhase(
	ctx context.Context,
	cfg LiveConfig,
	client *liveAPIClient,
	db liveSQL,
	sampler *liveSampler,
	scheduleProfile func(context.Context, string, time.Duration),
	report *LiveReport,
) ([]string, error) {
	phaseCtx, cancelPhase := context.WithCancel(ctx)
	defer cancelPhase()
	beforeTuples, _ := queryTableTuplesLive(ctx, db)
	beforeProm := scrapePromSnapshot(ctx, cfg.MetricsURL)
	priorDone, _ := querySingleInt(ctx, db, `SELECT count(*) FROM scan_runs WHERE status IN ('completed','failed','cancelled')`)
	startSample := sampler.take()
	tStart := time.Now()
	libIDs, err := setupLiveLibraries(ctx, cfg, client)
	if err != nil {
		return nil, err
	}
	scheduleProfile(phaseCtx, "scan", 4*time.Second)
	if err := waitScanAndMatchDrained(ctx, db, cfg.PollInterval, priorDone+max(1, len(libIDs))); err != nil {
		return nil, fmt.Errorf("wait scan+match: %w", err)
	}
	tEnd := time.Now()
	endSample := sampler.take()
	afterTuples, _ := queryTableTuplesLive(ctx, db)
	afterProm := scrapePromSnapshot(ctx, cfg.MetricsURL)
	report.ScanAndMatch = buildLivePhase(sampler, tStart, tEnd, startSample, endSample, beforeProm, afterProm, beforeTuples, afterTuples)
	report.ScanSummary, _ = collectLiveScanSummary(ctx, db)
	return libIDs, nil
}

func runLiveArtworkPhase(
	ctx context.Context,
	cfg LiveConfig,
	client *liveAPIClient,
	db liveSQL,
	sampler *liveSampler,
	scheduleProfile func(context.Context, string, time.Duration),
	report *LiveReport,
) error {
	phaseCtx, cancelPhase := context.WithCancel(ctx)
	defer cancelPhase()
	beforeTuples, _ := queryTableTuplesLive(ctx, db)
	beforeProm := scrapePromSnapshot(ctx, cfg.MetricsURL)
	startSample := sampler.take()
	tStart := time.Now()
	_ = client.postJSON(ctx, "/api/v2/admin/tasks/cache_metadata_images/run", nil, nil)
	scheduleProfile(phaseCtx, "artwork", 3*time.Second)
	if err := waitNonPersonArtworkDrained(ctx, db, cfg.PollInterval); err != nil {
		return fmt.Errorf("wait artwork cache: %w", err)
	}
	tEnd := time.Now()
	endSample := sampler.take()
	afterTuples, _ := queryTableTuplesLive(ctx, db)
	afterProm := scrapePromSnapshot(ctx, cfg.MetricsURL)
	artPhase := buildLivePhase(sampler, tStart, tEnd, startSample, endSample, beforeProm, afterProm, beforeTuples, afterTuples)
	report.ArtworkCache = &artPhase
	artSummary, _ := collectLiveArtworkSummary(ctx, db, cfg.ArtworkConfigOn)
	report.Artwork = &artSummary
	return nil
}

func runLivePeoplePhase(
	ctx context.Context,
	cfg LiveConfig,
	db liveSQL,
	sampler *liveSampler,
	report *LiveReport,
) error {
	beforeProm := scrapePromSnapshot(ctx, cfg.MetricsURL)
	beforePeople, _ := queryPeopleCounts(ctx, db)
	startSample := sampler.take()
	tStart := time.Now()
	if err := waitOrSamplePeople(ctx, db, cfg); err != nil {
		return err
	}
	tEnd := time.Now()
	endSample := sampler.take()
	afterProm := scrapePromSnapshot(ctx, cfg.MetricsURL)
	afterPeople, _ := queryPeopleCounts(ctx, db)
	pPhase := buildLivePhase(sampler, tStart, tEnd, startSample, endSample, beforeProm, afterProm, nil, nil)
	report.PeoplePhase = &pPhase
	durMin := tEnd.Sub(tStart).Minutes()
	deltaAttempted := afterPeople.attempted - beforePeople.attempted
	ratePerMin := 0.0
	if durMin > 0 && deltaAttempted > 0 {
		ratePerMin = float64(deltaAttempted) / durMin
	}
	remaining := max(0, afterPeople.total-afterPeople.attempted)
	etaMin := 0.0
	if ratePerMin > 0 && remaining > 0 {
		etaMin = float64(remaining) / ratePerMin
	}
	report.People = &LivePeopleSummary{
		TotalPeople:         afterPeople.total,
		AttemptedBefore:     beforePeople.attempted,
		AttemptedAfter:      afterPeople.attempted,
		AnsweredAfter:       afterPeople.answered,
		DeferredNullOutcome: afterPeople.deferredNullOutcome,
		Remaining:           remaining,
		ObservedPerMin:      round2(ratePerMin),
		EstimatedBacklogMin: round2(etaMin),
	}
	return nil
}

func waitOrSamplePeople(ctx context.Context, db liveSQL, cfg LiveConfig) error {
	if cfg.WaitPeople {
		if err := waitPeopleDrained(ctx, db, cfg.PollInterval); err != nil {
			return fmt.Errorf("wait people: %w", err)
		}
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(cfg.PeopleSample):
		return nil
	}
}

func runLiveNoopPhase(
	ctx context.Context,
	cfg LiveConfig,
	client *liveAPIClient,
	db liveSQL,
	sampler *liveSampler,
	libIDs []string,
	report *LiveReport,
) error {
	beforeTuples, _ := queryTableTuplesLive(ctx, db)
	beforeProm := scrapePromSnapshot(ctx, cfg.MetricsURL)
	priorDone, _ := querySingleInt(ctx, db, `SELECT count(*) FROM scan_runs WHERE status IN ('completed','failed','cancelled')`)
	startSample := sampler.take()
	tStart := time.Now()
	for _, id := range libIDs {
		if err := client.postJSON(ctx, "/api/v2/scan", map[string]any{"library_id": id}, nil); err != nil {
			return fmt.Errorf("trigger noop rescan library %s: %w", id, err)
		}
	}
	if err := waitNewScanRunsComplete(ctx, db, min(cfg.PollInterval, 250*time.Millisecond), priorDone+len(libIDs)); err != nil {
		return fmt.Errorf("wait noop rescan: %w", err)
	}
	tEnd := time.Now()
	endSample := sampler.take()
	afterTuples, _ := queryTableTuplesLive(ctx, db)
	afterProm := scrapePromSnapshot(ctx, cfg.MetricsURL)
	noopPhase := buildLivePhase(sampler, tStart, tEnd, startSample, endSample, beforeProm, afterProm, beforeTuples, afterTuples)
	report.NoopRescan = &noopPhase
	return nil
}

func waitLiveReady(ctx context.Context, client *liveAPIClient) error {
	deadline := time.Now().Add(3 * time.Minute)
	for {
		var tmp map[string]any
		if err := client.getJSON(ctx, "/api/v2/system/setup", &tmp); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("server at %s did not become ready", client.baseURL)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func ensureLiveAuth(ctx context.Context, client *liveAPIClient, user, pass string) error {
	if pass == "" {
		return errors.New("admin password is required (use -pass or SILO_BENCH_PASSWORD)")
	}
	var setupState struct {
		NeedsSetup bool `json:"needs_setup"`
	}
	if err := client.getJSON(ctx, "/api/v2/system/setup", &setupState); err != nil {
		return fmt.Errorf("check setup state: %w", err)
	}
	var authResp struct {
		AccessToken string `json:"access_token"`
	}
	if setupState.NeedsSetup {
		err := client.postJSON(ctx, "/api/v2/auth/setup", map[string]any{
			"username":               user,
			"email":                  "bench@example.com",
			"password":               pass,
			"create_default_profile": true,
		}, &authResp)
		if err != nil {
			return fmt.Errorf("initial setup: %w", err)
		}
	} else {
		err := client.postJSON(ctx, "/api/v2/auth/login", map[string]any{
			"username": user,
			"password": pass,
		}, &authResp)
		if err != nil {
			return fmt.Errorf("login: %w", err)
		}
	}
	client.token = authResp.AccessToken
	return nil
}

func waitLivePlugins(ctx context.Context, client *liveAPIClient) ([]string, error) {
	deadline := time.Now().Add(5 * time.Minute)
	for {
		var resp struct {
			Items []struct {
				PluginID string `json:"plugin_id"`
				Version  string `json:"version"`
			} `json:"items"`
		}
		if err := client.getJSON(ctx, "/api/v2/admin/plugins/installations", &resp); err == nil {
			var found []string
			hasTMDB, hasTVDB := false, false
			for _, it := range resp.Items {
				found = append(found, it.PluginID+"@"+it.Version)
				low := strings.ToLower(it.PluginID)
				if strings.Contains(low, "tmdb") {
					hasTMDB = true
				}
				if strings.Contains(low, "tvdb") {
					hasTVDB = true
				}
			}
			if hasTMDB && hasTVDB {
				slices.Sort(found)
				return found, nil
			}
		}
		if time.Now().After(deadline) {
			return nil, errors.New("timed out waiting for default TMDB/TVDB plugins")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

func waitScanAndMatchDrained(ctx context.Context, db liveSQL, poll time.Duration, wantCompleted int) error {
	const statusSQL = `SELECT
		(SELECT count(*) FROM scan_runs WHERE status IN ('completed','failed','cancelled')),
		(SELECT count(*) FROM scan_runs WHERE status IN ('accepted','running')),
		(SELECT count(*) FROM movie_match_queue WHERE state = 'pending' AND (COALESCE(lease_token, '') <> '' OR attempt_count = 0)),
		(SELECT count(*) FROM series_root_match_queue WHERE state = 'pending' AND (COALESCE(lease_token, '') <> '' OR attempt_count = 0))`
	for {
		lines, err := db.queryLines(ctx, statusSQL)
		if err != nil {
			return err
		}
		if len(lines) > 0 {
			parts := strings.Split(lines[0], "\t")
			if len(parts) == 4 {
				done, _ := strconv.Atoi(strings.TrimSpace(parts[0]))
				active, _ := strconv.Atoi(strings.TrimSpace(parts[1]))
				moviePending, _ := strconv.Atoi(strings.TrimSpace(parts[2]))
				seriesPending, _ := strconv.Atoi(strings.TrimSpace(parts[3]))
				if done >= wantCompleted && active == 0 && moviePending == 0 && seriesPending == 0 {
					return nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

func waitNonPersonArtworkDrained(ctx context.Context, db liveSQL, poll time.Duration) error {
	for {
		remaining, err := querySingleInt(ctx, db, `
			SELECT count(*) FROM metadata_image_cache_jobs
			WHERE target_type <> 'person' AND status IN ('queued','running')
		`)
		if err != nil {
			return err
		}
		if remaining == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

const peopleHasExternalIDSQL = `(COALESCE(tmdb_id, '') <> '' OR COALESCE(imdb_id, '') <> '' OR COALESCE(tvdb_id, '') <> '')`

// peopleActiveOrEligibleSQL counts people with an external ID who are either
// actively claimed/in-flight or immediately eligible for
// catalog.PersonRepository.ClaimRefreshCandidates. Legacy rows with an attempt
// timestamp, no outcome, and no due time are deferred for
// catalog.PersonRefreshRetryAfter and reported separately.
func peopleActiveOrEligibleSQL() string {
	leaseWindowSec := int(catalog.PersonRefreshAttemptLease.Seconds()) + 60
	staleSec := int(catalog.PersonMetadataStaleAfter.Seconds())
	retrySec := int(catalog.PersonRefreshRetryAfter.Seconds())
	return fmt.Sprintf(`
		SELECT count(*) FROM people
		WHERE `+peopleHasExternalIDSQL+`
		  AND (
		    (metadata_refresh_outcome IS NULL AND metadata_refresh_due_at IS NOT NULL)
		    OR (metadata_refresh_due_at IS NOT NULL
		        AND metadata_refresh_attempted_at IS NOT NULL
		        AND metadata_refresh_due_at > NOW()
		        AND (
		          (metadata_refresh_due_at <= metadata_refresh_attempted_at + make_interval(secs => %d)
		           AND (metadata_refresh_outcome IN ('answered', 'not_found')
		                OR (metadata_refresh_outcome = 'failed' AND metadata_refresh_failures >= 2)))
		          OR (metadata_refresh_outcome = 'answered'
		              AND metadata_refresh_attempted_at <= NOW() - make_interval(secs => %d))
		          OR (metadata_refresh_outcome = 'not_found'
		              AND metadata_refresh_attempted_at <= NOW() - make_interval(secs => %d))
		        ))
		    OR (metadata_refresh_attempted_at IS NULL
		        AND metadata_refresh_due_at IS NULL
		        AND (COALESCE(bio, '') = ''
		             OR COALESCE(photo_path, '') = ''
		             OR birth_date IS NULL
		             OR updated_at < NOW() - make_interval(secs => %d)))
		    OR (metadata_refresh_due_at IS NOT NULL AND metadata_refresh_due_at <= NOW())
		    OR (metadata_refresh_attempted_at IS NOT NULL
		        AND metadata_refresh_outcome IS NULL
		        AND metadata_refresh_due_at IS NULL
		        AND metadata_refresh_attempted_at <= NOW() - make_interval(secs => %d))
		  )
	`, leaseWindowSec, staleSec, retrySec, staleSec, retrySec)
}

func peopleDueRetriesSQL() string {
	return `
		SELECT id, COALESCE(metadata_refresh_outcome, ''), COALESCE(metadata_refresh_failures, 0)
		FROM people
		WHERE ` + peopleHasExternalIDSQL + `
		  AND metadata_refresh_outcome IS NOT NULL
		  AND metadata_refresh_due_at IS NOT NULL
		  AND metadata_refresh_due_at <= NOW()
	`
}

func peopleDeferredNullOutcomeSQL() string {
	return fmt.Sprintf(`
		SELECT count(*) FROM people
		WHERE `+peopleHasExternalIDSQL+`
		  AND metadata_refresh_attempted_at IS NOT NULL
		  AND metadata_refresh_outcome IS NULL
		  AND metadata_refresh_due_at IS NULL
		  AND metadata_refresh_attempted_at > NOW() - make_interval(secs => %d)
	`, int(catalog.PersonRefreshRetryAfter.Seconds()))
}

type personRetryBaseline struct {
	outcome  string
	failures int
}

func waitPeopleDrained(ctx context.Context, db liveSQL, poll time.Duration) error {
	query := peopleActiveOrEligibleSQL()
	dueRetriesQuery := peopleDueRetriesSQL()
	watchedRetries := make(map[int64]personRetryBaseline)
	leaseWindowSec := int64(catalog.PersonRefreshAttemptLease.Seconds()) + 60
	for {
		if err := recordDuePeopleRetries(ctx, db, dueRetriesQuery, watchedRetries); err != nil {
			return err
		}
		if err := pruneSettledPeopleRetries(ctx, db, watchedRetries, leaseWindowSec); err != nil {
			return err
		}
		remaining, err := querySingleInt(ctx, db, query)
		if err != nil {
			return err
		}
		if remaining == 0 && len(watchedRetries) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

func recordDuePeopleRetries(ctx context.Context, db liveSQL, query string, watched map[int64]personRetryBaseline) error {
	lines, err := db.queryLines(ctx, query)
	if err != nil {
		return err
	}
	for _, line := range lines {
		parts := strings.Split(line, "\t")
		if len(parts) != 3 {
			continue
		}
		id, err := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
		if err != nil || id <= 0 {
			continue
		}
		if _, exists := watched[id]; exists {
			continue
		}
		failures, _ := strconv.Atoi(strings.TrimSpace(parts[2]))
		watched[id] = personRetryBaseline{
			outcome:  strings.TrimSpace(parts[1]),
			failures: failures,
		}
	}
	return nil
}

const peopleRetryBatchSize = 500

func pruneSettledPeopleRetries(ctx context.Context, db liveSQL, watched map[int64]personRetryBaseline, leaseWindowSec int64) error {
	if len(watched) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(watched))
	for id := range watched {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	seen := make(map[int64]bool, len(ids))
	for start := 0; start < len(ids); start += peopleRetryBatchSize {
		chunk := ids[start:min(start+peopleRetryBatchSize, len(ids))]
		if err := inspectPeopleRetryBatch(ctx, db, chunk, watched, seen, leaseWindowSec); err != nil {
			return err
		}
	}
	for id := range watched {
		if !seen[id] {
			delete(watched, id)
		}
	}
	return nil
}

func inspectPeopleRetryBatch(
	ctx context.Context,
	db liveSQL,
	chunk []int64,
	watched map[int64]personRetryBaseline,
	seen map[int64]bool,
	leaseWindowSec int64,
) error {
	idList := make([]string, len(chunk))
	for i, id := range chunk {
		idList[i] = strconv.FormatInt(id, 10)
	}
	lines, err := db.queryLines(ctx, fmt.Sprintf(`
		SELECT id, COALESCE(metadata_refresh_outcome, ''), COALESCE(metadata_refresh_failures, 0),
			COALESCE(extract(epoch FROM metadata_refresh_due_at)::bigint, 0),
			extract(epoch FROM NOW())::bigint
		FROM people
		WHERE id IN (%s)
	`, strings.Join(idList, ",")))
	if err != nil {
		return err
	}
	for _, line := range lines {
		parts := strings.Split(line, "\t")
		if len(parts) != 5 {
			continue
		}
		id, err := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
		if err != nil {
			continue
		}
		seen[id] = true
		base, ok := watched[id]
		if !ok {
			continue
		}
		outcome := strings.TrimSpace(parts[1])
		failures, _ := strconv.Atoi(strings.TrimSpace(parts[2]))
		dueEpoch, _ := strconv.ParseInt(strings.TrimSpace(parts[3]), 10, 64)
		nowEpoch, _ := strconv.ParseInt(strings.TrimSpace(parts[4]), 10, 64)
		settled := dueEpoch == 0 ||
			dueEpoch > nowEpoch+leaseWindowSec ||
			outcome != base.outcome ||
			failures != base.failures
		if settled {
			delete(watched, id)
		}
	}
	return nil
}

func waitNewScanRunsComplete(ctx context.Context, db liveSQL, poll time.Duration, wantCompleted int) error {
	const statusSQL = `SELECT
		(SELECT count(*) FROM scan_runs WHERE status IN ('completed','failed','cancelled')),
		(SELECT count(*) FROM scan_runs WHERE status IN ('accepted','running'))`
	for {
		lines, err := db.queryLines(ctx, statusSQL)
		if err != nil {
			return err
		}
		if len(lines) > 0 {
			parts := strings.Split(lines[0], "\t")
			if len(parts) == 2 {
				done, _ := strconv.Atoi(strings.TrimSpace(parts[0]))
				active, _ := strconv.Atoi(strings.TrimSpace(parts[1]))
				if done >= wantCompleted && active == 0 {
					return nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

func buildLivePhase(
	sampler *liveSampler,
	from, to time.Time,
	startSample, endSample liveSample,
	promBefore, promAfter promMetricsSnapshot,
	tuplesBefore, tuplesAfter map[string]TupleDelta,
) LivePhaseMetrics {
	wallS := to.Sub(from).Seconds()
	cpuS, peakWS, peakUnrec, peakRSS, peakHeap, netRX, groupCPU := sampler.summarize(startSample, endSample)
	avgCores := 0.0
	if wallS > 0 && cpuS > 0 {
		avgCores = cpuS / wallS
	}
	m := LivePhaseMetrics{
		WallS:             round2(wallS),
		CPUSec:            round2(cpuS),
		AvgCores:          round3(avgCores),
		PeakWorkingSetMiB: round1(peakWS),
		PeakUnreclaimMiB:  round1(peakUnrec),
		PeakSiloRSSMiB:    round1(peakRSS),
		PeakHeapLiveMiB:   round1(peakHeap),
		NetRXMiB:          round2(netRX),
		ProbeExits:        max(0, promAfter.probeExits-promBefore.probeExits),
		ProbeCPUSec:       round2(max(0.0, promAfter.probeCPUSec-promBefore.probeCPUSec)),
		GroupCPUSec:       groupCPU,
	}
	if len(tuplesAfter) > 0 && len(tuplesBefore) > 0 {
		m.DBTableWrites = make(map[string]TupleDelta)
		for table, after := range tuplesAfter {
			before := tuplesBefore[table]
			d := TupleDelta{
				Ins: after.Ins - before.Ins,
				Upd: after.Upd - before.Upd,
				Del: after.Del - before.Del,
			}
			if d.Total() > 0 {
				m.DBTableWrites[table] = d
				m.DBTuplesWritten += d.Total()
			}
		}
	}
	return m
}

func collectLiveScanSummary(ctx context.Context, db liveSQL) (LiveScanSummary, error) {
	var s LiveScanSummary
	s.ScanRunsCompleted, _ = querySingleInt(ctx, db, `SELECT count(*) FROM scan_runs WHERE status = 'completed'`)
	s.ScanRunsFailed, _ = querySingleInt(ctx, db, `SELECT count(*) FROM scan_runs WHERE status = 'failed'`)
	if errs, err := db.queryLines(ctx, `SELECT left(error_message, 300) FROM scan_runs WHERE status = 'failed'`); err == nil && len(errs) > 0 {
		s.ScanErrors = errs
	}
	s.MediaFiles, _ = querySingleInt(ctx, db, `SELECT count(*) FROM media_files WHERE missing_since IS NULL`)
	s.MoviesMatched, _ = querySingleInt(ctx, db, `SELECT count(*) FROM media_items WHERE type = 'movie' AND status = 'matched'`)
	s.MoviesUnmatched, _ = querySingleInt(ctx, db, `SELECT count(*) FROM media_items WHERE type = 'movie' AND status <> 'matched'`)
	s.SeriesMatched, _ = querySingleInt(ctx, db, `SELECT count(*) FROM media_items WHERE type = 'series' AND status = 'matched'`)
	s.SeriesUnmatched, _ = querySingleInt(ctx, db, `SELECT count(*) FROM media_items WHERE type = 'series' AND status <> 'matched'`)
	s.EpisodesTotal, _ = querySingleInt(ctx, db, `SELECT count(*) FROM episodes`)
	s.EpisodesOwned, _ = querySingleInt(ctx, db, `SELECT count(DISTINCT episode_id) FROM episode_libraries`)
	s.EpisodesUnowned = max(0, s.EpisodesTotal-s.EpisodesOwned)
	s.EpFilesTotal, _ = querySingleInt(ctx, db, `SELECT count(*) FROM media_files WHERE missing_since IS NULL AND base_type = 'series'`)
	s.EpFilesLinked, _ = querySingleInt(ctx, db, `SELECT count(*) FROM media_files WHERE missing_since IS NULL AND base_type = 'series' AND episode_id IS NOT NULL`)
	return s, nil
}

func collectLiveArtworkSummary(ctx context.Context, db liveSQL, configDir string) (LiveArtworkSummary, error) {
	var a LiveArtworkSummary
	a.NonPersonSucceeded, _ = querySingleInt(ctx, db, `SELECT count(*) FROM metadata_image_cache_jobs WHERE target_type <> 'person' AND status = 'succeeded'`)
	a.NonPersonFailed, _ = querySingleInt(ctx, db, `SELECT count(*) FROM metadata_image_cache_jobs WHERE target_type <> 'person' AND status = 'failed'`)
	a.NonPersonRemaining, _ = querySingleInt(ctx, db, `SELECT count(*) FROM metadata_image_cache_jobs WHERE target_type <> 'person' AND status IN ('queued','running')`)
	a.PersonSucceeded, _ = querySingleInt(ctx, db, `SELECT count(*) FROM metadata_image_cache_jobs WHERE target_type = 'person' AND status = 'succeeded'`)
	a.PersonQueued, _ = querySingleInt(ctx, db, `SELECT count(*) FROM metadata_image_cache_jobs WHERE target_type = 'person' AND status IN ('queued','running')`)
	if lines, err := db.queryLines(ctx, `SELECT target_type || ':' || image_type, count(*) FROM metadata_image_cache_jobs WHERE status = 'succeeded' GROUP BY 1 ORDER BY 2 DESC`); err == nil && len(lines) > 0 {
		a.ByTargetImage = make(map[string]int, len(lines))
		for _, line := range lines {
			k, v, ok := strings.Cut(line, "\t")
			if ok {
				n, _ := strconv.Atoi(v)
				a.ByTargetImage[k] = n
			}
		}
	}
	if configDir != "" {
		a.ArtworkDiskMiB = round1(dirSizeMiB(filepath.Join(configDir, "silo", "artwork")))
	}
	return a, nil
}

type peopleCounts struct {
	total               int
	attempted           int
	answered            int
	deferredNullOutcome int
}

func queryPeopleCounts(ctx context.Context, db liveSQL) (peopleCounts, error) {
	var c peopleCounts
	c.total, _ = querySingleInt(ctx, db, `SELECT count(*) FROM people`)
	c.attempted, _ = querySingleInt(ctx, db, `SELECT count(*) FROM people WHERE metadata_refresh_attempted_at IS NOT NULL`)
	c.answered, _ = querySingleInt(ctx, db, `SELECT count(*) FROM people WHERE metadata_refresh_outcome = 'answered'`)
	c.deferredNullOutcome, _ = querySingleInt(ctx, db, peopleDeferredNullOutcomeSQL())
	return c, nil
}
