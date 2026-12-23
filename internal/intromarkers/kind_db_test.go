package intromarkers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/mediaartifact"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/migrations"
)

// TestSeasonStateIsKeyedByAnalysisHashPostgres stores two kinds' season state
// for one group side by side.
func TestSeasonStateIsKeyedByAnalysisHashPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := database.RunMigrations(ctx, pool, migrations.FS, "sql"); err != nil {
		t.Fatalf("migrate test database: %v", err)
	}
	fileID := seedSilenceBackfillFixture(t, pool)[0]
	state := SeasonState{AnalysisGroupKey: "default|default|und", InputSignature: "signature", Status: seasonStatusPartial, LastError: "1 fingerprint extraction(s) failed"}
	if err := pool.QueryRow(ctx, `
		SELECT e.season_id, mf.media_folder_id
		FROM media_files mf JOIN episodes e ON e.content_id = mf.episode_id
		WHERE mf.id = $1`, fileID).Scan(&state.SeasonID, &state.MediaFolderID); err != nil {
		t.Fatal(err)
	}

	repo := NewRepository(pool)
	introHash := DefaultConfig("ffmpeg").AnalysisConfigHash()
	otherHash := mediaartifact.ConfigHash("credits_test", "season")
	before := time.Now().Add(-time.Minute)
	if err := repo.UpsertSeasonState(ctx, state, introHash); err != nil {
		t.Fatal(err)
	}
	if other, err := repo.LoadSeasonState(ctx, state, otherHash); err != nil || other != nil {
		t.Fatalf("state under another kind's hash = %+v, %v; want none", other, err)
	}
	other := state
	other.Status = seasonStatusNotFound
	if err := repo.UpsertSeasonState(ctx, other, otherHash); err != nil {
		t.Fatal(err)
	}
	for hash, want := range map[string]string{introHash: seasonStatusPartial, otherHash: seasonStatusNotFound} {
		loaded, err := repo.LoadSeasonState(ctx, state, hash)
		if err != nil {
			t.Fatal(err)
		}
		if loaded == nil || loaded.Status != want {
			t.Fatalf("state under %s = %+v, want status %s", hash, loaded, want)
		}
		if hash == introHash {
			if loaded.LastError != state.LastError || loaded.AnalyzedAt.Before(before) {
				t.Fatalf("loaded state = %+v, want the saved error and a fresh analyzed_at", loaded)
			}
			now := time.Now()
			if !loaded.settled(now) || loaded.settled(now.Add(partialSeasonRetryInterval)) {
				t.Fatalf("partial state should hold for the retry interval and lapse after it: %+v", loaded)
			}
		}
	}

	// The nightly run reads a page's states with its files.
	page, err := repo.ListEligibleCandidatePage(ctx, &episodeCandidateCursor{seasonID: state.SeasonID[:len(state.SeasonID)-1]}, 100, seasonCheckRules{analysisHashes: []string{introHash, otherHash}})
	if err != nil {
		t.Fatal(err)
	}
	group := seasonGroupID{mediaFolderID: state.MediaFolderID, seasonID: state.SeasonID, analysisGroupKey: state.AnalysisGroupKey}
	for hash, want := range map[string]string{introHash: seasonStatusPartial, otherHash: seasonStatusNotFound} {
		loaded := page.states[seasonStateKey{group: group, analysisHash: hash}]
		if loaded.Status != want || loaded.InputSignature != state.InputSignature || loaded.AnalyzedAt.Before(before) {
			t.Fatalf("page state under %s = %+v, want status %s with its signature and time", hash, loaded, want)
		}
	}

	// Withdrawing a chapter intro unsettles the intro analysis alone.
	if err := repo.UnsettleSeasonState(ctx, state, introHash); err != nil {
		t.Fatal(err)
	}
	if loaded, err := repo.LoadSeasonState(ctx, state, introHash); err != nil || loaded != nil {
		t.Fatalf("intro state after unsettling = %+v, %v; want none", loaded, err)
	}
	if loaded, err := repo.LoadSeasonState(ctx, state, otherHash); err != nil || loaded == nil {
		t.Fatalf("other kind's state after unsettling the intro = %+v, %v; want it kept", loaded, err)
	}
}

// TestEligibleCandidatePagesHoldWholeSeasonsPostgres pages the library-wide
// episode candidates one season at a time: a season's files in two libraries
// share a page, and a season with no eligible file still advances the cursor.
func TestEligibleCandidatePagesHoldWholeSeasonsPostgres(t *testing.T) {
	pool := movieTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("episode-page-%d-", time.Now().UnixNano())
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	seriesID := prefix + "series"
	var folderIDs []int
	t.Cleanup(func() {
		cleanup := context.Background()
		for _, folderID := range folderIDs {
			for _, stmt := range []string{
				`DELETE FROM media_files WHERE media_folder_id = $1`,
				`DELETE FROM media_folders WHERE id = $1`,
			} {
				if _, err := pool.Exec(cleanup, stmt, folderID); err != nil {
					t.Errorf("clean episode page fixture: %v", err)
				}
			}
		}
		if _, err := pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = $1`, seriesID); err != nil {
			t.Errorf("clean episode page fixture: %v", err)
		}
	})
	folder := func(name string, detection bool) int {
		t.Helper()
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled, intro_detection_enabled) VALUES ('series', $1, true, $2) RETURNING id`, prefix+name, detection).Scan(&id); err != nil {
			t.Fatal(err)
		}
		folderIDs = append(folderIDs, id)
		return id
	}
	first, second, off := folder("first", true), folder("second", true), folder("off", false)

	exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Episode pages')`, seriesID)
	file := func(folderID int, season, episode int) int {
		t.Helper()
		seasonID := fmt.Sprintf("%ss%d", prefix, season)
		episodeID := fmt.Sprintf("%ss%de%d", prefix, season, episode)
		exec(`INSERT INTO seasons (content_id, series_id, season_number) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, seasonID, seriesID, season)
		exec(`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number) VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`, episodeID, seriesID, seasonID, season, episode)
		var id int
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_files (media_folder_id, file_path, episode_id, season_number, episode_number, file_size, duration)
			VALUES ($1, $2, $3, $4, $5, 1000000, 1500)
			RETURNING id`,
			folderID, fmt.Sprintf("/%s/%d/%s.mkv", prefix, folderID, episodeID), episodeID, season, episode,
		).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// Season 1 has an episode in both libraries; season 2 only in a library
	// without marker detection.
	seasonOne := []int{file(first, 1, 1), file(second, 1, 1), file(first, 1, 2)}
	file(off, 2, 1)
	seasonThree := []int{file(first, 3, 1)}

	repo := NewRepository(pool)
	after := &episodeCandidateCursor{seasonID: prefix}
	for i, want := range [][]int{seasonOne, nil, seasonThree} {
		page, err := repo.ListEligibleCandidatePage(ctx, after, 1, seasonCheckRules{})
		if err != nil {
			t.Fatalf("page %d: %v", i+1, err)
		}
		got := candidateIDs(page.candidates)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("page %d files = %v, want %v", i+1, got, want)
		}
		if page.next == nil {
			t.Fatalf("page %d: cursor ended with seasons left", i+1)
		}
		after = page.next
	}
}

// loadedSeasons is a repository that notes the seasons whose files a run loads.
type loadedSeasons struct {
	*Repository
	seasons map[string]bool
	// patchErr, when set, fails the marker writes.
	patchErr error
}

func (r *loadedSeasons) ListEligibleCandidatePage(ctx context.Context, after *episodeCandidateCursor, seasons int, rules seasonCheckRules) (episodeCandidatePage, error) {
	page, err := r.Repository.ListEligibleCandidatePage(ctx, after, seasons, rules)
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

// beforeStatement runs do once, just before a statement containing match.
type beforeStatement struct {
	match string
	do    func()
}

func (h *beforeStatement) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if do := h.do; do != nil && strings.Contains(data.SQL, h.match) {
		h.do = nil
		do()
	}
	return ctx
}

func (*beforeStatement) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// What a run records about a season and the files it loads for it have to be
// of one moment. Here an admin turns detection off between the two and on
// again after the run. No file changed, so a season recorded without its files
// having been loaded would be skipped from then on.
func TestSeasonRecordMatchesTheFilesLoadedPostgres(t *testing.T) {
	f := newSeasonCheckFixture(t)
	detection := func(on bool) {
		f.exec(t, `UPDATE media_folders SET intro_detection_enabled = $2 WHERE id = $1`, f.folderID, on)
	}
	cfg := f.pool.Config()
	hook := &beforeStatement{match: "mf.file_path", do: func() { detection(false) }}
	cfg.ConnConfig.Tracer = hook
	hooked, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer hooked.Close()
	plain := f.repo.Repository
	f.repo.Repository = NewRepository(hooked)
	first, _ := f.run(t, allMarkerKinds)
	if hook.do != nil {
		t.Fatal("the run read no files")
	}
	f.repo.Repository = plain
	detection(true)
	second, _ := f.run(t, allMarkerKinds)
	for _, season := range []string{"1", "2", "3"} {
		if !strings.Contains(first+second, season) {
			t.Fatalf("detection was off for a moment: runs loaded seasons %q and %q, so season %s was never checked", first, second, season)
		}
	}
}

// Deleting a series locks its seasons one by one and then deletes their
// records. A run recording those seasons must not wait for one of them while
// it holds another: it leaves the locked season to the next run, and the
// deletion goes on to take the one it recorded.
func TestRecordingSeasonChecksDoesNotWaitForADeletedSeasonPostgres(t *testing.T) {
	f := newSeasonCheckFixture(t)
	f.settle(t, "a new library")
	deletion, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = deletion.Rollback(context.Background()) }()
	if _, err := deletion.Exec(t.Context(), `DELETE FROM seasons WHERE content_id = $1 || '2'`, f.prefix); err != nil {
		t.Fatal(err)
	}
	// Only a run that waits for the deletion reaches this deadline.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for _, scope := range []string{"new records", f.analyzer.seasonCheckRules(allMarkerKinds, false, true).scope} {
		checks := []seasonCheck{{seasonID: f.prefix + "1", inputs: []byte("x")}, {seasonID: f.prefix + "2", inputs: []byte("x")}}
		if err := f.repo.RecordSeasonChecks(ctx, seasonCheckRules{scope: scope, digest: "other"}, checks); err != nil {
			t.Fatalf("recording %s while a season is being deleted: %v", scope, err)
		}
		var recorded int
		if err := f.pool.QueryRow(t.Context(), `SELECT COUNT(*) FROM marker_season_checks WHERE starts_with(season_id, $1) AND scope = $2 AND rules = 'other'`, f.prefix, scope).Scan(&recorded); err != nil {
			t.Fatal(err)
		}
		if recorded != 1 {
			t.Fatalf("%s: %d seasons recorded, want the one not being deleted", scope, recorded)
		}
	}
	if _, err := deletion.Exec(ctx, `DELETE FROM seasons WHERE content_id = $1 || '1'`, f.prefix); err != nil {
		t.Fatalf("deleting a season just recorded: %v", err)
	}
	if err := deletion.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// A server whose ffmpeg cannot fingerprint has nothing to do in a season once
// its chapters are read, whatever comparison the season waits for, and leaves
// that comparison to a server that can.
func TestChapterOnlyRunLeavesComparisonsToOthersPostgres(t *testing.T) {
	f := newSeasonCheckFixture(t)
	f.analyzer.extractor = &preflightFailingExtractor{}
	if loaded, _ := f.run(t, allMarkerKinds); loaded != "123" {
		t.Fatalf("first chapter-only run loaded seasons %q, want all", loaded)
	}
	loaded, summary := f.run(t, allMarkerKinds)
	if loaded != "" || summary.SeasonGroupsConsidered < 2 || summary.GroupsSkipped != 0 || summary.ChromaprintSupported {
		t.Fatalf("second chapter-only run loaded seasons %q with summary %+v, want none loaded and no group counted as skipped", loaded, summary)
	}
	f.analyzer.extractor = benchExtractor{}
	if _, summary := f.run(t, allMarkerKinds); summary.FingerprintsComputed == 0 {
		t.Fatalf("summary of a capable server after it = %+v, want the seasons compared", summary)
	}
}

// The first release lost its logo and recap but retained their chapter
// times. A second file has both online timings. A third really includes
// the recap. A repeat scan must keep the correct theme on each copy.
func TestReconcileRecapOffsetIntrosPostgres(t *testing.T) {
	pool := movieTestPool(t)
	ctx := t.Context()
	ids := seedSilenceBackfillFixture(t, pool)
	// This fixture uses one bigint beyond the fingerprint table's integer key.
	if err := pool.QueryRow(ctx, `UPDATE media_files SET id = DEFAULT WHERE id = $1 RETURNING id`, ids[2]).Scan(&ids[2]); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE media_files SET codec_audio='aac',
	    chapters='[{"title":"Studio Logo","start_seconds":0,"end_seconds":12},
	               {"title":"Recap","start_seconds":12,"end_seconds":90},
	               {"title":"Scene","start_seconds":90,"end_seconds":102},
	               {"title":"Intro","start_seconds":102,"end_seconds":152}]',
	    intro_start=102,intro_end=156,intro_markers_algorithm='chapter:silence:v2',
	    intro_markers_confidence=0.98 WHERE id=ANY($1)`, ids)
	exec(`UPDATE media_files SET chapters='[]',intro_markers_source='plugin',intro_markers_algorithm='introdb:v4',
	    intro_start=30,intro_end=80,marker_segments='[{"kind":"intro","start_seconds":30,"end_seconds":80},
	    {"kind":"intro","start_seconds":120,"end_seconds":170}]' WHERE id=$1`, ids[1])

	// A second copy has no named chapters and only the displaced online
	// timing. Its audio must independently confirm the correction.
	var copyID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_files (media_folder_id,file_path,episode_id,season_number,episode_number,
	    file_size,file_hash,duration,codec_audio,intro_start,intro_end,intro_markers_source,intro_markers_algorithm,intro_markers_confidence)
	    SELECT media_folder_id,file_path||'.copy',episode_id,season_number,episode_number,
	    file_size,'copy',duration,codec_audio,102,152,'plugin','introdb:v4',1 FROM media_files WHERE id=$1 RETURNING id`, ids[0]).Scan(&copyID); err != nil {
		t.Fatal(err)
	}
	ids = append(ids, copyID)

	// Refresh the copy that includes the recap. Its silence extension
	// matches the later timing, but only the audio can decide between cuts.
	pair := scanner.MarkerUpdate{MarkersSource: models.MarkerSourcePlugin, MarkersConfidence: new(0.6),
		Segments: []models.MarkerSegment{
			{Kind: "intro", StartSeconds: 12, EndSeconds: 62},
			{Kind: "intro", StartSeconds: 102, EndSeconds: 152},
		}}
	if wrote, err := scanner.NewFileRepository(pool).UpsertMarkers(ctx, ids[2], pair); err != nil || !wrote {
		t.Fatalf("provider refresh blocked by a chapter after a recap: wrote=%t, err=%v", wrote, err)
	}

	cfg := DefaultConfig("ffmpeg")
	cfg.SilenceRefinementEnabled = false
	repo := NewRepository(pool)
	theme := randomPoints(400, 5600, 1)
	// The synthetic points are independent. Align the shared theme on the
	// same coarse sampling step so comparison can find the intact cut too.
	positions := []int{92, 236, 820, 100}
	for i, id := range ids {
		c := Candidate{FileID: id}
		if err := pool.QueryRow(ctx, `SELECT file_hash, file_size, duration FROM media_files WHERE id=$1`, id).
			Scan(&c.FileHash, &c.FileSize, &c.DurationSeconds); err != nil {
			t.Fatal(err)
		}
		fp := cachedFingerprint(c, cfg, pointsSharing(1400, uint64(i+1), theme, positions[i]))
		if err := repo.UpsertFingerprint(ctx, *fp); err != nil {
			t.Fatal(err)
		}
	}
	a := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, config: cfg, logger: slog.New(slog.DiscardHandler)}
	var snapshot []Candidate
	for pass := range 2 {
		snapshot = scanIntroFiles(t, pool, a, ids)
		if pass == 0 {
			// The scan read a provider marker on the extra copy. Another
			// comparison has now corrected it before this scan can write.
			checkConcurrentIntroPatch(t, repo, snapshot, copyID)
		}
		for i, id := range ids {
			var start, end float64
			var ranges int
			if err := pool.QueryRow(ctx, `SELECT intro_start,intro_end,jsonb_array_length(marker_segments) FROM media_files WHERE id=$1`, id).Scan(&start, &end, &ranges); err != nil {
				t.Fatal(err)
			}
			want := []float64{12, 30, 102, 13}[i]
			if math.Abs(start-want) > 2 || math.Abs(end-want-50) > 5 || ranges > 1 {
				t.Errorf("file %d has %.3f–%.3f (%d segments), want one intro near %.0f–%.0f", id, start, end, ranges, want, want+50)
			}
		}
	}
	// A named recap keeps its chapters out of audio alignment. The write
	// still needs those same chapters to verify an unmatched withdrawal.
	checkRecapWithdrawal(t, a, repo, snapshot, ids[2])

	// A scheduled comparison can finish after an episode refresh wrote a
	// different result with the same detector on the same file.
	before := snapshot[0]
	if !before.holdsRecapCorrection() {
		t.Fatal("expected a stored recap correction")
	}
	if wrote, err := repo.PatchMarker(ctx, MarkerPatch{Kind: kindIntro, FileID: before.FileID, ExpectedFile: before.expectedFile(),
		Source: models.MarkerSourceScanner, Algorithm: ChromaprintRecapAlgorithm, Start: 14, End: 64, Confidence: 0.9}); err != nil || !wrote {
		t.Fatalf("refresh correction: wrote=%t, err=%v", wrote, err)
	}
	if cleared, err := repo.WithdrawMarker(ctx, MarkerWithdrawal{Kind: kindIntro, FileID: before.FileID,
		Algorithm: ChromaprintRecapAlgorithm, ExpectedFile: before.expectedFile()}); err != nil || cleared {
		t.Fatalf("stale withdrawal of refreshed correction: cleared=%t, err=%v", cleared, err)
	}

	// A later probe supplies corrected chapter metadata. It should regain
	// precedence once the chapter no longer matches the displaced cut.
	exec(`UPDATE media_files SET chapters='[{"title":"Intro","start_seconds":11,"end_seconds":62}]' WHERE id=$1`, ids[0])
	scanIntroFiles(t, pool, a, ids)
	var start float64
	if err := pool.QueryRow(ctx, `SELECT intro_start FROM media_files WHERE id=$1`, ids[0]).Scan(&start); err != nil || start != 11 {
		t.Fatalf("updated chapter: start=%v, err=%v", start, err)
	}
}

func checkRecapWithdrawal(t *testing.T, a *Analyzer, repo *Repository, files []Candidate, id int) {
	t.Helper()
	ctx := t.Context()
	group := newCandidateGroup(files, kindIntro)
	i := slices.IndexFunc(group.Candidates, func(c Candidate) bool { return c.FileID == id })
	if i < 0 || group.Candidates[i].recap.prefix == 0 {
		t.Fatal("missing recap candidate")
	}
	if err := repo.UpsertFingerprint(ctx, *cachedFingerprint(group.Candidates[i], a.config, randomPoints(1400, 822, 0))); err != nil {
		t.Fatal(err)
	}
	got, err := a.analyzeGroup(ctx, group, analyzeGroupOptions{force: true, patchFileIDs: map[int]struct{}{id: {}}})
	if err != nil || len(got.Errors) != 0 || got.ChromaprintMarkersWithdrawn != 1 {
		t.Fatalf("withdrawal with unchanged recap chapters: withdrawn=%d, err=%v, errors=%v", got.ChromaprintMarkersWithdrawn, err, got.Errors)
	}
}

func checkConcurrentIntroPatch(t *testing.T, repo *Repository, snapshot []Candidate, copyID int) {
	t.Helper()
	i := slices.IndexFunc(snapshot, func(c Candidate) bool { return c.FileID == copyID })
	if i < 0 || !snapshot[i].providerIntro() {
		t.Fatal("expected to start with a provider intro")
	}
	patch := MarkerPatch{Kind: kindIntro, FileID: copyID, ExpectedFile: snapshot[i].expectedFile(),
		Source: models.MarkerSourceScanner, Algorithm: ChromaprintAlgorithm, Start: 102, End: 152, Confidence: 0.65}
	if wrote, err := repo.PatchMarker(t.Context(), patch); err != nil || wrote {
		t.Fatalf("stale comparison overwrote the newer correction: wrote=%t, err=%v", wrote, err)
	}
}

func scanIntroFiles(t *testing.T, pool *pgxpool.Pool, a *Analyzer, ids []int) []Candidate {
	t.Helper()
	ctx := t.Context()
	// Restrict the scheduled scan to this fixture's page.
	rows, err := pool.Query(ctx, baseCandidateSelect+" AND mf.id = ANY($1) ORDER BY mf.id", ids)
	if err != nil {
		t.Fatal(err)
	}
	files, err := scanCandidates(rows)
	if err != nil {
		t.Fatal(err)
	}
	page, jobs := a.checkEpisodePage(ctx, EpisodeMarkerKinds{Intro: true}, false, files)
	if len(page.Errors) > 0 {
		t.Fatal(page.Errors)
	}
	for _, job := range jobs {
		summary, err := a.analyzeJob(ctx, job, analyzeGroupOptions{persistState: true, unsettledFileIDs: job.unsettledFileIDs})
		if err != nil || len(summary.Errors) > 0 {
			t.Fatalf("analyze group: %v, %v", err, summary.Errors)
		}
	}
	return files
}

// The source sorts after an existing copy and before a new one. A third
// copy in another edition has no comparison partners.
func TestCorrectDisplacedIntroOnEachComparedVersion(t *testing.T) {
	pool := movieTestPool(t)
	ctx := t.Context()
	ids := seedSilenceBackfillFixture(t, pool)
	if err := pool.QueryRow(ctx, `UPDATE media_files SET id=DEFAULT WHERE id=$1 RETURNING id`, ids[2]).Scan(&ids[2]); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE media_files SET codec_audio = 'aac', chapters = '[]',
			intro_markers_algorithm = NULL, intro_markers_source = NULL,
			intro_markers_confidence = NULL, intro_start = NULL, intro_end = NULL
		WHERE id = ANY($1)`, ids); err != nil {
		t.Fatal(err)
	}
	add := func(edition, chapters string) int {
		t.Helper()
		var id int
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_files (
				media_folder_id, file_path, episode_id, season_number, episode_number,
				file_size, file_hash, duration, codec_audio, edition_key, chapters)
			SELECT media_folder_id, file_path || $2, episode_id, season_number, episode_number,
				file_size, file_hash || $2, duration, codec_audio, $3, $4
			FROM media_files WHERE id = $1 RETURNING id`, ids[0], fmt.Sprintf("-version-%d", len(ids)), edition, chapters).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		return id
	}
	source := add("", `[{"title":"Intro","start_seconds":102,"end_seconds":152}]`)
	fresh := add("", "[]")
	other := add("other", "[]")
	// Episode 2 has an orphaned copy. Its chapter pass clears it before
	// the comparison places the theme using the same page of candidates.
	if _, err := pool.Exec(ctx, `
		UPDATE media_files SET intro_start = 102, intro_end = 152, intro_markers_source = 'scanner',
			intro_markers_confidence = 0.85, intro_markers_algorithm = 'episode-version-copy:v1'
		WHERE id = ANY($1)`, []int{ids[0], ids[1], other}); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig("ffmpeg")
	cfg.SilenceRefinementEnabled = false
	repo := NewRepository(pool)
	theme := randomPoints(400, 5600, 1)
	for i, id := range ids {
		c := Candidate{FileID: id}
		if err := pool.QueryRow(ctx, `SELECT file_hash,file_size,duration FROM media_files WHERE id=$1`, id).Scan(&c.FileHash, &c.FileSize, &c.DurationSeconds); err != nil {
			t.Fatal(err)
		}
		pos := []int{92, 236, 820, 92, 92, 92}[i]
		if err := repo.UpsertFingerprint(ctx, *cachedFingerprint(c, cfg, pointsSharing(1400, uint64(i+1), theme, pos))); err != nil {
			t.Fatal(err)
		}
	}
	a := &Analyzer{repo: repo, extractor: &fakeFingerprintExtractor{}, config: cfg, logger: slog.New(slog.DiscardHandler)}
	// The first file is the earlier copy of the source episode.
	initial := scanIntroFiles(t, pool, a, ids)
	first, partner := initial[0], initial[1]
	check := func() {
		t.Helper()
		for _, id := range []int{ids[0], ids[1], source, fresh, other} {
			var start, end float64
			if err := pool.QueryRow(ctx, `SELECT coalesce(intro_start,-1),coalesce(intro_end,-1) FROM media_files WHERE id=$1`, id).Scan(&start, &end); err != nil {
				t.Fatal(err)
			}
			want := 12.0
			switch id {
			case ids[1]:
				want = 30
			case other:
				want = 102
			}
			if math.Abs(start-want) > 2 || math.Abs(end-want-50) > 3 {
				t.Errorf("file %d got %.2f–%.2f, want %.0f–%.0f", id, start, end, want, want+50)
			}
		}
	}

	check()
	// A forced refresh on an older server can put the displaced chapter
	// back without changing the episode, its chapters or the season state.
	wrote, err := scanner.NewFileRepository(pool).UpsertMarkers(ctx, source, scanner.MarkerUpdate{
		MarkersSource: models.MarkerSourceScanner, MarkersAlgorithm: ChapterAlgorithm,
		MarkersConfidence: new(0.95), IntroStart: new(102.0), IntroEnd: new(152.0),
	})
	if err != nil || !wrote {
		t.Fatalf("restoring old chapter: wrote=%t, err=%v", wrote, err)
	}
	scanIntroFiles(t, pool, a, ids)
	check()
	refresh, err := a.AnalyzeEpisodeKinds(ctx, first.EpisodeID, EpisodeMarkerKinds{Intro: true})
	if err != nil || len(refresh.Errors) != 0 || refresh.ChromaprintMarkersWritten != 0 {
		t.Fatalf("refresh rewrote unchanged corrections: writes=%d, err=%v, errors=%v", refresh.ChromaprintMarkersWritten, err, refresh.Errors)
	}
	check()

	checkRevisionAfterProbe(t, pool, a, first, source)
	var start float64
	scanIntroFiles(t, pool, a, ids)
	if err := pool.QueryRow(ctx, "SELECT intro_start FROM media_files WHERE id=$1", source).Scan(&start); err != nil || start != 730 {
		t.Fatalf("new chapter outside the sample: start=%v, err=%v", start, err)
	}

	checkCopyAfterPartnerLoss(t, pool, a, first, partner, other)
}

func checkCopyAfterPartnerLoss(t *testing.T, pool *pgxpool.Pool, a *Analyzer, first, partner Candidate, other int) {
	t.Helper()
	ctx := t.Context()
	// Only a different edition still supplies the original chapter.
	// The corrected copy loses its theme partner, then runs a chapter
	// pass that could copy those same bounds back.
	if _, err := pool.Exec(ctx, `UPDATE media_files SET chapters='[{"title":"Intro","start_seconds":102,"end_seconds":152}]',
		intro_markers_algorithm=$2 WHERE id=$1`, other, ChapterAlgorithm); err != nil {
		t.Fatal(err)
	}
	if err := a.repo.UpsertFingerprint(ctx, *cachedFingerprint(partner, a.config, randomPoints(1400, 722, 0))); err != nil {
		t.Fatal(err)
	}
	remaining := []int{first.FileID, partner.FileID, other}
	scanIntroFiles(t, pool, a, remaining)
	files := scanIntroFiles(t, pool, a, remaining)
	var start float64
	if err := pool.QueryRow(ctx, "SELECT coalesce(intro_start,-1) FROM media_files WHERE id=$1", first.FileID).Scan(&start); err != nil || math.Abs(start-12) > 2 {
		t.Fatalf("corrected version after partner loss: before second pass=%v, start=%v, err=%v", files[0].marker(kindIntro).present(), start, err)
	}
}

func checkRevisionAfterProbe(t *testing.T, pool *pgxpool.Pool, a *Analyzer, first Candidate, source int) {
	t.Helper()
	ctx := t.Context()
	// A new comparison would move an existing correction from 18 seconds
	// back to 12. It reads the original chapter before a concurrent probe.
	if wrote, err := a.repo.PatchMarker(ctx, MarkerPatch{
		Kind: kindIntro, FileID: source, Source: models.MarkerSourceScanner,
		Algorithm: markers.ChromaprintDisplacedAlgorithm, Start: 18, End: 67, Confidence: 0.90,
	}); err != nil || !wrote {
		t.Fatalf("seeding earlier correction: wrote=%t, err=%v", wrote, err)
	}
	beforeProbe, err := a.repo.ListCandidatesForGroup(ctx, first.MediaFolderID, first.SeasonID, first.AnalysisGroupKey())
	if err != nil {
		t.Fatal(err)
	}
	// A later probe can supply a chapter the comparison never sampled.
	if _, err := pool.Exec(ctx, `UPDATE media_files SET chapters='[{"title":"Intro","start_seconds":730,"end_seconds":779}]' WHERE id=$1`, source); err != nil {
		t.Fatal(err)
	}
	summary, err := a.analyzeGroup(ctx, newCandidateGroup(beforeProbe, kindIntro), analyzeGroupOptions{
		force: true, patchFileIDs: map[int]struct{}{source: {}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var start float64
	if err := pool.QueryRow(ctx, "SELECT intro_start FROM media_files WHERE id=$1", source).Scan(&start); err != nil || start != 18 || len(summary.Errors) == 0 {
		t.Fatalf("revision used obsolete chapters: start=%v, err=%v, errors=%v", start, err, summary.Errors)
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

// A forced pass may lose its source write to another scan. A scheduled
// pass may already have selected that same chapter for copying.
func TestChapterCopyAfterSourceCorrectionPostgres(t *testing.T) {
	pool := movieTestPool(t)
	ctx := t.Context()
	source := seedSilenceBackfillFixture(t, pool)[0]
	var ep string
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, episode_id, season_number,
			episode_number, file_size, file_hash, duration, edition_key)
		SELECT media_folder_id, file_path || '.copy', episode_id, season_number,
			episode_number, file_size, file_hash || '.copy', duration, 'other'
		FROM media_files WHERE id = $1 RETURNING episode_id`, source).Scan(&ep); err != nil {
		t.Fatal(err)
	}
	repo := NewRepository(pool)
	a := &Analyzer{repo: repo, config: DefaultConfig("ffmpeg"), logger: slog.New(slog.DiscardHandler)}
	files, err := repo.ListCandidatesForEpisode(ctx, ep)
	if err != nil || len(files) != 2 || files[0].FileID != source {
		t.Fatalf("reading versions: count=%d, err=%v", len(files), err)
	}
	correction := introPatch(files[0], Segment{Start: 12, End: 72, Confidence: 0.9, Algorithm: markers.ChromaprintDisplacedAlgorithm})
	correction.ReplaceScannerIntro = true
	if wrote, err := repo.PatchMarker(ctx, correction); err != nil || !wrote {
		t.Fatalf("correcting source: wrote=%t, err=%v", wrote, err)
	}
	for _, force := range []bool{true, false} {
		a.processChapterCandidates(ctx, files, chapterProcessingOptions{forceExistingScanner: force, allowEpisodeCopy: true})
		var start *float64
		if err := pool.QueryRow(ctx, "SELECT intro_start FROM media_files WHERE id=$1", files[1].FileID).Scan(&start); err != nil {
			t.Fatal(err)
		}
		if start != nil {
			t.Fatalf("force=%t: copied a rejected chapter at %.3f", force, *start)
		}
	}

	// A fresh pass can still copy a new chapter it just wrote.
	if _, err := pool.Exec(ctx, `UPDATE media_files SET chapters='[{"title":"Opening","start_seconds":11,"end_seconds":71}]' WHERE id=$1`, source); err != nil {
		t.Fatal(err)
	}
	files, err = repo.ListCandidatesForEpisode(ctx, ep)
	if err != nil {
		t.Fatal(err)
	}
	summary, _, _ := a.processChapterCandidates(ctx, files, chapterProcessingOptions{allowEpisodeCopy: true})
	var start float64
	if err := pool.QueryRow(ctx, "SELECT intro_start FROM media_files WHERE id=$1", files[1].FileID).Scan(&start); err != nil || start != 11 {
		t.Fatalf("copy of new chapter: start=%v, err=%v, errors=%v", start, err, summary.Errors)
	}
}
