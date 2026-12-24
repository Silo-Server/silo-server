package intromarkers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/markers"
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

// cancelingExtractor cancels the run that asks it for a fingerprint.
type cancelingExtractor struct {
	benchExtractor
	cancel context.CancelFunc
}

func (e cancelingExtractor) Extract(ctx context.Context, _ Candidate) (Fingerprint, bool, error) {
	e.cancel()
	return Fingerprint{}, false, ctx.Err()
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

// interruptedRepository cancels a run that starts more than limit analyses, as
// a server restart would, and notes the ones it started.
type interruptedRepository struct {
	*Repository
	introHash string
	// secondID is the library whose analyses are noted as "2nd".
	secondID int
	limit    int
	cancel   context.CancelFunc
	started  []string
	// loadErr, when set, fails every intro analysis.
	loadErr error
}

func (r *interruptedRepository) LoadSeasonState(ctx context.Context, state SeasonState, analysisHash string) (*SeasonState, error) {
	// A worker can still be handed a group after the run was canceled.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	analysis := state.SeasonID[len(state.SeasonID)-1:] + " credits"
	if analysisHash == r.introHash {
		analysis = state.SeasonID[len(state.SeasonID)-1:] + " intro"
	}
	if state.MediaFolderID == r.secondID {
		analysis += " 2nd"
	}
	// Credits look up a state for each configuration that settles them.
	if !slices.Contains(r.started, analysis) {
		if len(r.started) == r.limit {
			r.cancel()
			return nil, ctx.Err()
		}
		r.started = append(r.started, analysis)
	}
	return r.Repository.LoadSeasonState(ctx, state, analysisHash)
}

func (r *interruptedRepository) LoadFingerprint(ctx context.Context, candidate Candidate, cfg Config) (*Fingerprint, error) {
	if r.loadErr != nil {
		return nil, r.loadErr
	}
	return r.Repository.LoadFingerprint(ctx, candidate, cfg)
}

// silentExtractor finds no fingerprint in any file, which leaves its season
// partial.
type silentExtractor struct{ benchExtractor }

func (silentExtractor) Extract(context.Context, Candidate) (Fingerprint, bool, error) {
	return Fingerprint{}, false, nil
}

// Runs that a restart always cuts short still get to every season group, even
// when the first ones need another analysis every time or are cut off before
// they store one, and take a season's credits before the next season's intro.
// All seasons share one page.
func TestInterruptedRunsReachEverySeasonPostgres(t *testing.T) {
	f := newSeasonCheckFixture(t)
	introOnly := EpisodeMarkerKinds{Intro: true}
	for _, tc := range []struct {
		name      string
		kinds     EpisodeMarkerKinds
		limit     int
		loadErr   error
		extractor fingerprintExtractor
		// status is that of the stored intro analyses, empty for none.
		status string
		// idle is how long passes between two runs.
		idle time.Duration
		// twoLibraries gives every season a second group of each kind.
		twoLibraries bool
		want         []string
	}{
		{name: "every analysis fails", kinds: introOnly, limit: 1, loadErr: errors.New("database unavailable"), extractor: benchExtractor{},
			status: seasonStatusFailed, want: []string{"1 intro", "2 intro", "1 intro", "2 intro"}},
		{name: "every partial analysis comes due", kinds: introOnly, limit: 1, extractor: silentExtractor{},
			status: seasonStatusPartial, idle: partialSeasonRetryInterval, want: []string{"1 intro", "2 intro", "1 intro", "2 intro"}},
		{name: "every analysis is cut off", kinds: introOnly, limit: 1, extractor: cancelingExtractor{},
			want: []string{"1 intro", "2 intro", "1 intro", "2 intro"}},
		{name: "one group a run, every intro analysis fails", kinds: allMarkerKinds, limit: 1, loadErr: errors.New("database unavailable"), extractor: benchExtractor{},
			status: seasonStatusFailed, twoLibraries: true, want: []string{
				"1 intro", "2 intro", "1 intro 2nd", "2 intro 2nd",
				"1 credits", "2 credits", "1 credits 2nd", "2 credits 2nd", "1 intro",
			}},
		// Last, because it caches fingerprints the other cases must not find.
		{name: "intros and credits", kinds: allMarkerKinds, limit: 2, extractor: benchExtractor{},
			status: seasonStatusNotFound, want: []string{"1 intro,1 credits", "2 intro,2 credits", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			secondID := 0
			if tc.twoLibraries {
				if err := f.pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled, intro_detection_enabled) VALUES ('series', $1, true, true) RETURNING id`, f.prefix+"second").Scan(&secondID); err != nil {
					t.Fatal(err)
				}
				f.exec(t, addSeasonCheckFiles, f.prefix, secondID, " 2nd")
				defer f.exec(t, `DELETE FROM media_folders WHERE id = $1`, secondID)
			}
			repo := &interruptedRepository{Repository: f.repo.Repository, introHash: f.analyzer.config.AnalysisConfigHash(), secondID: secondID, limit: tc.limit, loadErr: tc.loadErr}
			f.analyzer.repo, f.analyzer.extractor, f.analyzer.workers = repo, tc.extractor, 1
			var got []string
			for range tc.want {
				ctx, cancel := context.WithCancel(t.Context())
				repo.cancel, repo.started = cancel, nil
				if _, ok := tc.extractor.(cancelingExtractor); ok {
					f.analyzer.extractor = cancelingExtractor{cancel: cancel}
				}
				if _, err := f.analyzer.RunEpisodes(ctx, tc.kinds, nil); err != nil && !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				cancel()
				got = append(got, strings.Join(repo.started, ","))
				if tc.idle > 0 {
					f.exec(t, `UPDATE intro_season_analysis_state SET analyzed_at = analyzed_at - $2::interval WHERE starts_with(season_id, $1)`, f.prefix, tc.idle)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("analyses started by each run = %q, want %q", got, tc.want)
			}
			var status string
			if err := f.pool.QueryRow(t.Context(), `SELECT COALESCE(string_agg(DISTINCT status, ','), '') FROM intro_season_analysis_state WHERE starts_with(season_id, $1) AND config_hash = $2`, f.prefix, repo.introHash).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if status != tc.status {
				t.Errorf("stored intro analyses are %q, want %q", status, tc.status)
			}
			f.exec(t, `DELETE FROM intro_season_analysis_state WHERE starts_with(season_id, $1)`, f.prefix)
		})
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
