package intromarkers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// loadedSeasons is a repository that notes the seasons whose files a run loads.
type loadedSeasons struct {
	*Repository
	seasons map[string]bool
	// patchErr, when set, fails the marker writes.
	patchErr error
}

func (r *loadedSeasons) ListEligibleCandidatePage(ctx context.Context, seasonIDs []string, rules seasonCheckRules) (episodeCandidatePage, error) {
	page, err := r.Repository.ListEligibleCandidatePage(ctx, seasonIDs, rules)
	for _, candidate := range page.candidates {
		r.seasons[candidate.SeasonID] = true
	}
	return page, err
}

func (r *loadedSeasons) PatchMarker(ctx context.Context, patch MarkerPatch) (bool, error) {
	if r.patchErr != nil {
		return false, r.patchErr
	}
	return r.Repository.PatchMarker(ctx, patch)
}

// seasonCheckFixture is a library of three seasons and an analyzer over it that
// needs no ffmpeg. Seasons 1 and 2 have two episodes. Season 3 has one, too few
// to compare, so only its chapters are read.
type seasonCheckFixture struct {
	pool     *pgxpool.Pool
	prefix   string
	folderID int
	repo     *loadedSeasons
	analyzer *Analyzer
}

const addSeasonCheckFiles = `INSERT INTO media_files (media_folder_id, file_path, file_hash, episode_id, season_number, episode_number, file_size, duration, codec_video, codec_audio)
	SELECT $2, '/' || content_id || $3 || '.mkv', content_id || $3, content_id, season_number, episode_number, 1000, 1500, 'h264', 'aac'
	FROM episodes WHERE starts_with(content_id, $1)`

func newSeasonCheckFixture(t *testing.T) *seasonCheckFixture {
	t.Helper()
	f := &seasonCheckFixture{pool: movieTestPool(t), prefix: fmt.Sprintf("season-check-%d-", time.Now().UnixNano())}
	if err := f.pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled, intro_detection_enabled) VALUES ('series', $1, true, true) RETURNING id`, f.prefix+"library").Scan(&f.folderID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, stmt := range []string{`DELETE FROM media_folders WHERE name = $1 || 'library'`, `DELETE FROM media_items WHERE content_id = $1 || 'series'`} {
			if _, err := f.pool.Exec(context.Background(), stmt, f.prefix); err != nil {
				t.Errorf("clean season check fixture: %v", err)
			}
		}
	})
	f.exec(t, `INSERT INTO media_items (content_id, type, title) VALUES ($1 || 'series', 'series', 'Season checks')`, f.prefix)
	f.exec(t, `INSERT INTO seasons (content_id, series_id, season_number) SELECT $1 || s, $1 || 'series', s FROM generate_series(1, 3) s`, f.prefix)
	f.exec(t, `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number)
		SELECT $1 || s || 'e' || e, $1 || 'series', $1 || s, s, e FROM generate_series(1, 3) s, generate_series(1, 2) e WHERE s < 3 OR e = 1`, f.prefix)
	f.exec(t, addSeasonCheckFiles, f.prefix, f.folderID, "")
	f.repo = &loadedSeasons{Repository: NewRepository(f.pool)}
	f.analyzer = &Analyzer{repo: f.repo, extractor: benchExtractor{}, config: DefaultConfig("ffmpeg"), logger: slog.New(slog.DiscardHandler), build: "one"}
	return f
}

// exec runs a statement that must change a row.
func (f *seasonCheckFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	tag, err := f.pool.Exec(t.Context(), sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	if tag.RowsAffected() == 0 {
		t.Fatalf("%s changed no row", sql)
	}
}

// run runs the episode pass and returns the numbers of the seasons it loaded.
func (f *seasonCheckFixture) run(t *testing.T, kinds EpisodeMarkerKinds) (string, RunSummary) {
	t.Helper()
	f.repo.seasons = map[string]bool{}
	summary, err := f.analyzer.RunEpisodes(t.Context(), kinds, nil)
	if err != nil {
		t.Fatal(err)
	}
	var loaded []byte
	for _, season := range []byte("123") {
		if f.repo.seasons[f.prefix+string(season)] {
			loaded = append(loaded, season)
		}
	}
	return string(loaded), summary
}

// settle runs until no season is loaded: a run that analyzes a season changes
// its state, so the next one records it.
func (f *seasonCheckFixture) settle(t *testing.T, after string) {
	t.Helper()
	for range 3 {
		if loaded, _ := f.run(t, allMarkerKinds); loaded == "" {
			return
		}
	}
	t.Fatalf("%s: seasons still load on every run", after)
}

// The scheduled run loads no season it found nothing to do in, and loads it
// again, and only it, once anything the check read changes: a file's row, the
// season's files, its stored analysis, or the build. Records written back by a
// restore hold for none.
func TestScheduledRunLoadsOnlyChangedSeasonsPostgres(t *testing.T) {
	f := newSeasonCheckFixture(t)
	if loaded, _ := f.run(t, allMarkerKinds); loaded != "123" {
		t.Fatalf("first run loaded seasons %q, want all", loaded)
	}
	_, checked := f.run(t, allMarkerKinds)
	loaded, skipped := f.run(t, allMarkerKinds)
	if loaded != "" {
		t.Fatalf("run over an unchanged library loaded seasons %q", loaded)
	}
	if skipped.FilesConsidered != checked.FilesConsidered || skipped.SeasonGroupsConsidered != checked.SeasonGroupsConsidered ||
		skipped.GroupsSkipped != checked.GroupsSkipped || skipped.CreditsSeasonGroupsConsidered != checked.CreditsSeasonGroupsConsidered ||
		skipped.CreditsGroupsSkipped != checked.CreditsGroupsSkipped || skipped.ChromaprintSupported != checked.ChromaprintSupported {
		t.Fatalf("summary of a run that loaded nothing = %+v, want the counts of the one before %+v", skipped, checked)
	}

	for _, change := range []struct {
		name string
		make func()
		want string
	}{
		{"new chapters", func() {
			f.exec(t, `UPDATE media_files SET chapters = '[{"title":"Part A","start_seconds":0,"end_seconds":900}]' WHERE episode_id = $1 || '1e1'`, f.prefix)
		}, "1"},
		{"a second version", func() {
			f.exec(t, addSeasonCheckFiles+` AND content_id = $1 || '2e1'`, f.prefix, f.folderID, " v2")
		}, "2"},
		{"a missing file", func() {
			f.exec(t, `UPDATE media_files SET missing_since = now() WHERE file_path = '/' || $1 || '2e1 v2.mkv'`, f.prefix)
		}, "2"},
		{"a dropped analysis", func() {
			f.exec(t, `DELETE FROM intro_season_analysis_state WHERE season_id = $1 || '1' AND config_hash = $2`, f.prefix, f.analyzer.config.AnalysisConfigHash())
		}, "1"},
		{"another build", func() { f.analyzer.build = "two" }, "123"},
		{"restored records", func() {
			f.exec(t, `UPDATE marker_season_checks SET inputs = inputs WHERE starts_with(season_id, $1)`, f.prefix)
		}, "123"},
	} {
		change.make()
		if loaded, _ := f.run(t, allMarkerKinds); loaded != change.want {
			t.Fatalf("%s: loaded seasons %q, want %q", change.name, loaded, change.want)
		}
		f.settle(t, change.name)
	}

	// Each selection of kinds keeps its own record.
	if loaded, _ := f.run(t, EpisodeMarkerKinds{Intro: true}); loaded != "123" {
		t.Fatalf("first intro run loaded seasons %q, want all", loaded)
	}
	if loaded, _ := f.run(t, allMarkerKinds); loaded != "" {
		t.Fatalf("an intro run made the next full run load seasons %q", loaded)
	}
}

// A whole episode with a part in its file name is compared with its season. One
// part of a real split episode stays out: season 2 is left with one episode, too
// few to compare.
func TestPartNamedEpisodeIsComparedWithItsSeasonPostgres(t *testing.T) {
	f := newSeasonCheckFixture(t)
	for episode, partTotal := range map[string]any{"1e2": nil, "2e2": 2} {
		f.exec(t, `UPDATE media_files SET presentation_kind = 'split_episode', presentation_group_key = 'The Story,', presentation_part_index = 1, presentation_part_total = $3
			WHERE episode_id = $1 || $2`, f.prefix, episode, partTotal)
	}
	if _, summary := f.run(t, EpisodeMarkerKinds{Intro: true}); summary.SeasonGroupsConsidered != 1 {
		t.Fatalf("compared %d seasons, want only the one with the part-named episode", summary.SeasonGroupsConsidered)
	}
}

// An episode whose audio has no language is compared with its season, in the
// scheduled run and on playback. In season 1 two episodes are Japanese and one
// of them also English, so the untagged file joins the Japanese ones and the
// English file stays alone.
func TestUntaggedAudioIsComparedWithItsSeasonPostgres(t *testing.T) {
	f := newSeasonCheckFixture(t)
	f.exec(t, addSeasonCheckFiles+` AND season_number = 1`, f.prefix, f.folderID, " jpn")
	f.exec(t, `UPDATE media_files SET audio_tracks = jsonb_build_array(jsonb_build_object('language',
			CASE WHEN file_path LIKE '% jpn.mkv' THEN 'jpn' WHEN episode_number = 1 THEN 'eng' ELSE '' END))
		WHERE starts_with(episode_id, $1)`, f.prefix)
	if _, summary := f.run(t, EpisodeMarkerKinds{Intro: true}); summary.SeasonGroupsConsidered != 2 {
		t.Fatalf("scheduled run compared %d season groups, want the Japanese one and season 2", summary.SeasonGroupsConsidered)
	}
	summary, err := f.analyzer.AnalyzeEpisodeForPlayback(t.Context(), f.prefix+"2e2", EpisodeMarkerKinds{Intro: true})
	if err != nil || summary.SeasonGroupsConsidered != 1 {
		t.Fatalf("playing the untagged episode compared %d season groups (err %v), want its season", summary.SeasonGroupsConsidered, err)
	}
}

// cancelingExtractor cancels the run that asks it for a fingerprint.
type cancelingExtractor struct {
	benchExtractor
	cancel context.CancelFunc
}

func (e cancelingExtractor) Extract(ctx context.Context, _ Candidate) (Fingerprint, bool, error) {
	e.cancel()
	return Fingerprint{}, false, ctx.Err()
}

func (e cancelingExtractor) ExtractCredits(ctx context.Context, candidate Candidate) (Fingerprint, bool, error) {
	return e.Extract(ctx, candidate)
}

// Skipping unchanged seasons keeps every retry: a comparison that never ran, a
// partial analysis that comes due, and a chapter marker that failed to write
// all bring their season back.
func TestScheduledRunKeepsSeasonRetriesPostgres(t *testing.T) {
	f := newSeasonCheckFixture(t)
	f.settle(t, "a new library")

	f.exec(t, `UPDATE media_files SET file_hash = 'remuxed' WHERE episode_id = $1 || '1e2'`, f.prefix)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.analyzer.extractor = cancelingExtractor{cancel: cancel}
	if _, err := f.analyzer.RunEpisodes(ctx, allMarkerKinds, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("run canceled at its first extraction: %v", err)
	}
	f.analyzer.extractor = benchExtractor{}
	if loaded, _ := f.run(t, allMarkerKinds); loaded != "1" {
		t.Fatalf("after a run canceled before its comparison: loaded seasons %q, want the changed one", loaded)
	}
	f.settle(t, "a comparison put off")

	f.exec(t, `UPDATE intro_season_analysis_state SET status = $3, analyzed_at = now() - $4::interval + interval '1 hour' WHERE season_id = $1 || '2' AND config_hash = $2`,
		f.prefix, f.analyzer.config.AnalysisConfigHash(), seasonStatusPartial, partialSeasonRetryInterval)
	f.settle(t, "a partial analysis")
	f.exec(t, `UPDATE marker_season_checks SET recheck_at = recheck_at - interval '61 minutes', written_by = pg_current_xact_id()::xid
		WHERE season_id = $1 || '2' AND recheck_at BETWEEN now() AND now() + interval '1 hour'`, f.prefix)
	if loaded, _ := f.run(t, allMarkerKinds); loaded != "2" {
		t.Fatalf("a partial analysis came due: loaded seasons %q, want its own", loaded)
	}
	f.settle(t, "a partial analysis that came due")

	// The failed write keeps its own season loading, not the others of its page.
	f.exec(t, `UPDATE media_files SET chapters = '[{"title":"Intro","start_seconds":30,"end_seconds":120},{"title":"Part A","start_seconds":120,"end_seconds":1500}]' WHERE episode_id = $1 || '3e1'`, f.prefix)
	f.exec(t, `UPDATE media_files SET updated_at = now() WHERE starts_with(episode_id, $1)`, f.prefix)
	f.repo.patchErr = errors.New("database unavailable")
	if loaded, _ := f.run(t, allMarkerKinds); loaded != "123" {
		t.Fatalf("rewritten rows: loaded seasons %q, want all", loaded)
	}
	for range 2 {
		if loaded, summary := f.run(t, allMarkerKinds); loaded != "3" || len(summary.Errors) != 1 {
			t.Fatalf("failed chapter write: loaded seasons %q with errors %v, want season 3 tried again", loaded, summary.Errors)
		}
	}
	f.repo.patchErr = nil
	if _, summary := f.run(t, allMarkerKinds); summary.ChapterMarkersWritten != 1 {
		t.Fatalf("summary after writes recovered = %+v, want the chapter intro written", summary)
	}
	f.settle(t, "a recovered chapter write")
}

// Runs that a restart always cuts off in their first analysis still get to
// every season group: the intros and the credits of both seasons.
func TestInterruptedRunsReachEverySeasonPostgres(t *testing.T) {
	f := newSeasonCheckFixture(t)
	f.analyzer.repo, f.analyzer.workers = f.repo.Repository, 1
	const groups = 4
	for range groups {
		ctx, cancel := context.WithCancel(t.Context())
		f.analyzer.extractor = cancelingExtractor{cancel: cancel}
		_, err := f.analyzer.RunEpisodes(ctx, allMarkerKinds, nil)
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("run canceled at its first extraction: %v", err)
		}
	}
	var tried int
	// An attempt must not replace the group's analysis, which can still count on
	// a server with other capabilities.
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM intro_season_analysis_state WHERE starts_with(season_id, $1) AND starts_with(config_hash, 'attempt:')`, f.prefix).Scan(&tried); err != nil {
		t.Fatal(err)
	}
	if tried != groups {
		t.Errorf("%d interrupted runs got to %d season groups, want each to start another", groups, tried)
	}
}

// A probe can change chapter evidence without invalidating the audio marker.
// Only a scan that saw the new chapter may restore it when the match is lost.
func TestChapterFallbackAfterProbePostgres(t *testing.T) {
	pool := movieTestPool(t)
	ctx := t.Context()
	id := seedSilenceBackfillFixture(t, pool)[0]
	var ep string
	if err := pool.QueryRow(ctx, `
		UPDATE media_files SET intro_start = 12, intro_end = 62, intro_markers_algorithm = $2
		WHERE id = $1 RETURNING episode_id`, id, markers.ChromaprintDisplacedAlgorithm).Scan(&ep); err != nil {
		t.Fatal(err)
	}
	repo := NewRepository(pool)
	a := &Analyzer{repo: repo, config: DefaultConfig("ffmpeg"), logger: slog.New(slog.DiscardHandler)}
	read := func() Candidate {
		t.Helper()
		files, err := repo.ListCandidatesForEpisode(ctx, ep)
		if err != nil || len(files) != 1 {
			t.Fatalf("loading candidate: count=%d, err=%v", len(files), err)
		}
		return files[0]
	}
	before := read()
	// A corrected copy can have no chapters of its own when a scan
	// decides to withdraw the audio marker.
	if _, err := pool.Exec(ctx, "UPDATE media_files SET chapters = '[]' WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
	withoutChapter := read()
	if _, err := pool.Exec(ctx, `
		UPDATE media_files SET chapters = '[{"title":"Opening","start_seconds":730,"end_seconds":779}]'
		WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := a.reconcileUnmatchedIntro(ctx, withoutChapter, false, &RunSummary{}); !errors.Is(err, scanner.ErrStaleMarkerUpdate) {
		t.Fatalf("withdrawal ignored the new chapter: err=%v, marker present=%t", err, read().marker(kindIntro).present())
	}
	err := a.reconcileUnmatchedIntro(ctx, before, false, &RunSummary{})
	after := read()
	if !after.marker(kindIntro).present() {
		t.Fatal("obsolete fallback cleared the audio marker")
	}
	if !errors.Is(err, scanner.ErrStaleMarkerUpdate) || *after.IntroStart != 12 || *after.IntroEnd != 62 {
		t.Fatalf("obsolete fallback: intro=%.3f–%.3f, err=%v", *after.IntroStart, *after.IntroEnd, err)
	}
	// A scheduled chapter pass can also replace a correction when the
	// chapter duration has changed since the original match.
	summary, _, _ := a.processChapterCandidates(ctx, []Candidate{before}, chapterProcessingOptions{})
	if len(summary.Errors) == 0 || summary.ChapterMarkersWritten != 0 {
		t.Fatalf("scheduled scan accepted a stale chapter: wrote=%d, errors=%v", summary.ChapterMarkersWritten, summary.Errors)
	}
	// Thumbnail generation updates the same column without changing timing.
	if _, err := pool.Exec(ctx, `
		UPDATE media_files SET chapters = jsonb_set(chapters, '{0,thumbnail_path}', '"frame.jpg"')
		WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := a.reconcileUnmatchedIntro(ctx, after, false, &RunSummary{}); err != nil {
		t.Fatal(err)
	}
	got := read()
	if !got.marker(kindIntro).present() || *got.IntroStart != 730 || *got.IntroEnd != 779 {
		t.Fatal("retry did not restore the new 730–779 second chapter")
	}
}

// While a peer had an Opening chapter, a file's Opening Credits were its intro
// and an old fingerprint displaced them. Once the peer's chapters are gone its
// Intro chapter is, and the stored timing is displaced from that one too.
// Reading the openings again must not restore a chapter nothing had rejected.
func TestCorrectionThatFitsTwoChaptersStaysPostgres(t *testing.T) {
	pool := movieTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("ambiguous-displaced-%d-", time.Now().UnixNano())
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled, intro_detection_enabled) VALUES ('series', $1, true, true) RETURNING id`, prefix+"library").Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	seriesID, seasonID := prefix+"series", prefix+"season"
	t.Cleanup(func() {
		cleanup := context.Background()
		for _, stmt := range []string{
			`DELETE FROM media_files WHERE media_folder_id = $1`,
			`DELETE FROM media_folders WHERE id = $1`,
		} {
			if _, err := pool.Exec(cleanup, stmt, folderID); err != nil {
				t.Errorf("clean ambiguous displaced fixture: %v", err)
			}
		}
		if _, err := pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = $1`, seriesID); err != nil {
			t.Errorf("clean ambiguous displaced fixture: %v", err)
		}
	})
	exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Ambiguous displaced')`, seriesID)
	exec(`INSERT INTO seasons (content_id, series_id, season_number) VALUES ($1, $2, 1)`, seasonID, seriesID)

	targetChapters := `[
		{"index":0,"title":"Intro","start_seconds":7,"end_seconds":67.3},
		{"index":1,"title":"Part A","start_seconds":67.3,"end_seconds":80},
		{"index":2,"title":"Opening Credits","start_seconds":80,"end_seconds":139},
		{"index":3,"title":"Part B","start_seconds":139,"end_seconds":1422}
	]`
	cfg := DefaultConfig("ffmpeg")
	repo := NewRepository(pool)
	opening := randomPoints(476, 7076, 1)
	extractor := &openingExtractor{fingerprints: map[int]Fingerprint{}}
	var target int
	for episode := 1; episode <= 4; episode++ {
		episodeID := fmt.Sprintf("%sep-%d", prefix, episode)
		exec(`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number) VALUES ($1, $2, $3, 1, $4)`,
			episodeID, seriesID, seasonID, episode)
		chapters := "[]"
		if episode == 2 {
			chapters = targetChapters
		}
		var fileID int
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_files (
				media_folder_id, file_path, episode_id, season_number, episode_number,
				file_hash, file_size, duration, codec_video, codec_audio, chapters
			) VALUES ($1, $2, $3, 1, $4, $5, $6, 1422, 'h264', 'aac', $7::jsonb)
			RETURNING id`,
			folderID, fmt.Sprintf("/%s/e%d.mkv", prefix, episode), episodeID, episode,
			fmt.Sprintf("%shash-%d", prefix, episode), int64(1000+episode), chapters,
		).Scan(&fileID); err != nil {
			t.Fatal(err)
		}
		if episode == 2 {
			target = fileID
		}

		c := Candidate{
			FileID:          fileID,
			FileHash:        fmt.Sprintf("%shash-%d", prefix, episode),
			FileSize:        int64(1000 + episode),
			DurationSeconds: 1422,
		}
		cached := cachedFingerprint(c, cfg, pointsSharing(1300, uint64(episode), opening, 0))
		if err := repo.UpsertFingerprint(ctx, *cached); err != nil {
			t.Fatal(err)
		}
		read := *cached
		read.FingerprintFormat = chromaprintSilenceFormat
		read.Silences = []mediasample.Interval{{Start: 0, End: 1.28}, {Start: 4.39, End: 6.05}}
		extractor.fingerprints[fileID] = read
	}
	// The timing an old fingerprint gave the 80–139 second Opening Credits.
	exec(`
		UPDATE media_files
		SET intro_start = 0, intro_end = 58.733,
			intro_markers_source = 'scanner',
			intro_markers_confidence = 0.90,
			intro_markers_algorithm = $2,
			intro_markers_detected_at = now()
		WHERE id = $1`, target, markers.ChromaprintDisplacedAlgorithm)

	analyzer := &Analyzer{repo: repo, extractor: extractor, config: cfg, logger: slog.New(slog.DiscardHandler)}
	if _, err := analyzer.RunEpisodes(ctx, EpisodeMarkerKinds{Intro: true}, nil); err != nil {
		t.Fatal(err)
	}
	if reads := extractor.reads.Load(); reads != 4 {
		t.Fatalf("reread %d openings, want all 4", reads)
	}
	var start, end float64
	var algorithm string
	if err := pool.QueryRow(ctx, `
		SELECT intro_start, intro_end, intro_markers_algorithm
		FROM media_files WHERE id = $1`, target).Scan(&start, &end, &algorithm); err != nil {
		t.Fatal(err)
	}
	if algorithm != markers.ChromaprintDisplacedAlgorithm || start != 0 || math.Abs(end-58.733) > 0.001 {
		t.Fatalf("intro = %.3f–%.3f (%s), want the stored correction 0–58.733 kept", start, end, algorithm)
	}
}

// benchExtractor fingerprints every file with audio no other file shares.
type benchExtractor struct{}

func (benchExtractor) Preflight(context.Context) error { return nil }

func (benchExtractor) Extract(_ context.Context, c Candidate) (Fingerprint, bool, error) {
	cfg := DefaultConfig("ffmpeg")
	return *cachedFingerprint(c, cfg, randomPoints(64, uint64(c.FileID), 0)), true, nil
}

func (benchExtractor) ExtractCredits(context.Context, Candidate) (Fingerprint, bool, error) {
	return Fingerprint{}, false, nil
}
