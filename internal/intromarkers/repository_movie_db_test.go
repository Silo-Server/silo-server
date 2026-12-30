package intromarkers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/mediaartifact"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/migrations"
)

func movieTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := database.RunMigrations(t.Context(), pool, migrations.FS, "sql"); err != nil {
		t.Fatalf("migrate test database: %v", err)
	}
	return pool
}

// movieFixture seeds libraries, items, and files for the movie candidate
// queries and returns the file IDs by name.
type movieFixture struct {
	prefix  string
	folders map[string]int
	files   map[string]int
}

func seedMovieFixture(t *testing.T, pool *pgxpool.Pool) *movieFixture {
	t.Helper()
	ctx := t.Context()
	f := &movieFixture{prefix: fmt.Sprintf("movie-credits-%d-", time.Now().UnixNano()), folders: map[string]int{}, files: map[string]int{}}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	var items []string
	t.Cleanup(func() {
		cleanup := context.Background()
		for _, folderID := range f.folders {
			if _, err := pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, folderID); err != nil {
				t.Errorf("clean movie fixture: %v", err)
			}
		}
		if _, err := pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = ANY($1)`, items); err != nil {
			t.Errorf("clean movie fixture: %v", err)
		}
	})
	for name, spec := range map[string]struct {
		kind    string
		enabled bool
	}{
		"movies": {"movies", true}, "mixed": {"mixed", true}, "series": {"series", true}, "off": {"movies", false},
	} {
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled, intro_detection_enabled) VALUES ($1, $2, true, $3) RETURNING id`,
			spec.kind, f.prefix+name, spec.enabled).Scan(&id); err != nil {
			t.Fatal(err)
		}
		f.folders[name] = id
	}
	item := func(name, kind string) string {
		id := f.prefix + name
		exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, $2, $3)`, id, kind, name)
		items = append(items, id)
		return id
	}
	movie, series := item("movie", "movie"), item("show", "series")
	extra := f.prefix + "trailer"
	exec(`INSERT INTO media_extras (content_id, parent_id, kind) VALUES ($1, $2, 'trailer')`, extra, movie)

	type file struct {
		folder, content string
		duration        int
		extra           any
		parts           any
		missing         bool
		creditsSource   any
		age             time.Duration
	}
	for name, spec := range map[string]file{
		"older":          {folder: "movies", content: movie, duration: 7200, age: 2 * time.Hour},
		"newer":          {folder: "movies", content: movie, duration: 7200, age: time.Hour},
		"mixed":          {folder: "mixed", content: movie, duration: 6000, age: 3 * time.Hour},
		"scannerCredits": {folder: "movies", content: movie, duration: 7200, creditsSource: "scanner", age: 4 * time.Hour},
		"onlineCredits":  {folder: "movies", content: movie, duration: 7200, creditsSource: "online"},
		"extra":          {folder: "movies", content: movie, duration: 7200, extra: extra},
		"multiPart":      {folder: "movies", content: movie, duration: 7200, parts: 2},
		"short":          {folder: "movies", content: movie, duration: 1199},
		"flagOff":        {folder: "off", content: movie, duration: 7200},
		"seriesLibrary":  {folder: "series", content: movie, duration: 7200},
		"notAMovie":      {folder: "movies", content: series, duration: 7200},
		"missing":        {folder: "movies", content: movie, duration: 7200, missing: true},
	} {
		var missingSince any
		if spec.missing {
			missingSince = time.Now().UTC()
		}
		var creditsStart, creditsEnd any
		if spec.creditsSource != nil {
			creditsStart, creditsEnd = 6600.0, 7200.0
		}
		var id int
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_files (
			    media_folder_id, file_path, content_id, extra_id, file_hash, file_size, duration,
			    presentation_part_total, missing_since, credits_start, credits_end, credits_markers_source, created_at
			) VALUES ($1, $2, $3, $4, $5, 1000, $6, $7, $8, $9, $10, $11, $12)
			RETURNING id`,
			f.folders[spec.folder], "/"+f.prefix+name+".mkv", spec.content, spec.extra, f.prefix+"hash-"+name, spec.duration,
			spec.parts, missingSince, creditsStart, creditsEnd, spec.creditsSource, time.Now().Add(-spec.age),
		).Scan(&id); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
		f.files[name] = id
	}
	return f
}

// listed returns the fixture files ListMovieCandidates returns, by name, in
// order.
func (f *movieFixture) listed(t *testing.T, repo *Repository, node string) []string {
	t.Helper()
	page, err := repo.ListMovieCandidates(t.Context(), node, nil, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return f.names(candidateIDs(page.candidates))
}

// names returns the names of the fixture files among ids, in order.
func (f *movieFixture) names(ids []int) []string {
	names := map[int]string{}
	for name, id := range f.files {
		names[id] = name
	}
	var got []string
	for _, id := range ids {
		if name, ok := names[id]; ok {
			got = append(got, name)
		}
	}
	return got
}

func candidateIDs(candidates []Candidate) []int {
	ids := make([]int, 0, len(candidates))
	for _, candidate := range candidates {
		ids = append(ids, candidate.FileID)
	}
	return ids
}

func TestScheduledMovieChapterCreditsWithStoredTailPostgres(t *testing.T) {
	pool := movieTestPool(t)
	f := seedMovieFixture(t, pool)
	ctx := t.Context()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE media_files SET codec_video = 'h264', codec_audio = 'aac' WHERE file_path LIKE $1`, "/"+f.prefix+"%")
	exec(`UPDATE media_files SET duration = 7200 WHERE id = $1`, f.files["mixed"])
	sampler := &fakeMovieSampler{}
	repo := NewRepository(pool)
	analyzer := &Analyzer{
		repo: repo, extractor: &fakeFingerprintExtractor{}, movieSampler: sampler, config: DefaultConfig("ffmpeg"),
		node: "node-a", logger: slog.New(slog.DiscardHandler), moviePageSize: 1, workers: 1,
	}
	run := func() RunSummary {
		t.Helper()
		summary, err := analyzer.RunMovies(ctx, allMarkerKinds, nil)
		if err != nil || len(summary.Errors) != 0 {
			t.Fatalf("RunMovies: %v, errors %v", err, summary.Errors)
		}
		return summary
	}
	run()
	tails, silences := sampler.tailCount(), len(sampler.windows)
	if tails != 4 {
		t.Fatalf("seed run sampled %d tails, want 4", tails)
	}
	// Put a rejected title hint on the first page. It must neither block
	// later pages nor run through the cached tail's video or silence pass.
	exec(`UPDATE media_files SET chapters = '[{"title":"Post-Credits Scene","start_seconds":6900,"end_seconds":7200}]',
	          created_at = NOW() WHERE id = $1`, f.files["scannerCredits"])
	if analyzer.moviesPending(ctx) {
		t.Error("a rejected hint reserved time for the movie pass")
	}

	// Restore the post-analysis state from an older detector: the chapters
	// were ignored, so one file kept tail credits and one found no credits.
	const chapters = `[
		{"title":"Credits","start_seconds":6600,"end_seconds":6900},
		{"title":"Credits","start_seconds":6900,"end_seconds":7200}
	]`
	for _, name := range []string{"older", "mixed"} {
		exec(`UPDATE media_files SET chapters = $2 WHERE id = $1`, f.files[name], chapters)
	}
	exec(`UPDATE media_files SET chapters = '[
		{"title":"ED—Closing Song","start_seconds":6600,"end_seconds":6900},
		{"title":"ED–Encore","start_seconds":6900,"end_seconds":7200}
	]' WHERE id = $1`, f.files["newer"])
	exec(`UPDATE media_files SET credits_start = 6900,
	          marker_segments = '[{"kind":"credits","start_seconds":6900,"end_seconds":7200}]'
	          WHERE id = $1`, f.files["older"])
	exec(`UPDATE media_files SET credits_start = NULL, credits_end = NULL,
	          credits_markers_source = NULL, credits_markers_algorithm = NULL,
	          intro_start = 10, intro_end = 70, intro_markers_source = 'manual', markers_source = 'manual',
	          marker_segments = '[{"kind":"intro","start_seconds":10,"end_seconds":70}]'
	          WHERE id = $1`, f.files["newer"])
	exec(`UPDATE media_files SET credits_start = 6950, credits_end = 7200, credits_markers_source = 'manual',
	          credits_markers_algorithm = NULL,
	          marker_segments = '[{"kind":"credits","start_seconds":6950,"end_seconds":7200}]'
	          WHERE id = $1`, f.files["mixed"])
	if !analyzer.moviesPending(ctx) {
		t.Error("a rejected hint hid pending chapter credits on later pages")
	}
	// Each run gets time for the same number of clock reads. The first can
	// finish the rejected page but cannot start work on the next page. A
	// fresh analyzer must resume in front of each unprocessed movie, then
	// clear the cursor once the sweep finishes.
	baseAnalyzer := analyzer
	for i, wantWrites := range []int{0, 1, 1, 0} {
		started := time.Now()
		reads := 0
		analyzer = &Analyzer{
			repo: NewRepository(pool), extractor: baseAnalyzer.extractor, movieSampler: sampler,
			config: baseAnalyzer.config, node: baseAnalyzer.node, logger: baseAnalyzer.logger,
			moviePageSize: 1, workers: 1, movieBudget: time.Second,
			now: func() time.Time {
				reads++
				if reads <= 2 {
					return started
				}
				return started.Add(2 * time.Second)
			},
		}
		limited := run()
		wantExhausted := i < 3
		if limited.MovieBudgetExhausted != wantExhausted || limited.MovieCreditsMarkersWritten != wantWrites {
			t.Errorf("limited run %d: exhausted=%v, wrote %d markers, want exhausted=%v and %d writes",
				i+1, limited.MovieBudgetExhausted, limited.MovieCreditsMarkersWritten, wantExhausted, wantWrites)
		}
	}
	analyzer = baseAnalyzer

	check := func(name string, wantStart, wantEnd float64, wantAlgorithm string) {
		t.Helper()
		var start, end float64
		var algorithm string
		if err := pool.QueryRow(ctx, `SELECT COALESCE(credits_start, -1), COALESCE(credits_end, -1),
		           COALESCE(credits_markers_algorithm, '') FROM media_files WHERE id = $1`, f.files[name]).Scan(&start, &end, &algorithm); err != nil {
			t.Fatal(err)
		}
		if start != wantStart || end != wantEnd || algorithm != wantAlgorithm {
			t.Errorf("%s credits = %.3f–%.3f (%q), want %.3f–%.3f (%q)", name, start, end, algorithm, wantStart, wantEnd, wantAlgorithm)
		}
	}
	checkChapterRun := func(wantWrites int) {
		t.Helper()
		summary := run()
		check("older", 6600, 7200, CreditsChapterAlgorithm)
		check("newer", 6600, 7200, CreditsChapterAlgorithm)
		if summary.MoviesConsidered != 2 || summary.MovieCreditsMarkersWritten != wantWrites {
			t.Errorf("run considered %d movies and wrote %d markers, want 2 and %d",
				summary.MoviesConsidered, summary.MovieCreditsMarkersWritten, wantWrites)
		}
		if sampler.tailCount() != tails || len(sampler.windows) != silences || summary.CreditsTailCacheHits != 0 {
			t.Fatalf("chapter run used the tail path: tails %d, silences %d, cache hits %d",
				sampler.tailCount()-tails, len(sampler.windows)-silences, summary.CreditsTailCacheHits)
		}
	}
	checkChapterRun(0)
	check("mixed", 6950, 7200, "")
	exec(`UPDATE media_files SET credits_start = NULL, credits_end = NULL, marker_segments = '[]' WHERE id = $1`, f.files["mixed"])
	checkChapterRun(0)
	check("mixed", -1, -1, "")

	// Fail the replacement after a rescan removes the chapters and the
	// detector withdraws the old credits. The next run must still be able
	// to place credits from the same cache.
	exec(`UPDATE media_files SET chapters = NULL WHERE id = $1`, f.files["older"])
	fault := &movieFallbackWriteFault{Repository: repo, fileID: f.files["older"]}
	analyzer.repo = fault
	failed, err := analyzer.RunMovies(ctx, allMarkerKinds, nil)
	if err != nil || fault.writes != 1 || len(failed.Errors) != 1 || failed.CreditsTailCacheHits != 1 {
		t.Fatalf("faulted fallback: writes=%d, cache hits=%d, errors=%v, run error=%v",
			fault.writes, failed.CreditsTailCacheHits, failed.Errors, err)
	}
	check("older", -1, -1, "")
	analyzer.repo = NewRepository(pool)
	summary := run()
	if summary.CreditsTailCacheHits != 1 || sampler.tailCount() != tails {
		t.Fatalf("rescan cache hits = %d, new samples = %d, want 1 and 0",
			summary.CreditsTailCacheHits, sampler.tailCount()-tails)
	}
	var algorithm string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(credits_markers_algorithm, '') FROM media_files WHERE id = $1`,
		f.files["older"]).Scan(&algorithm); err != nil {
		t.Fatal(err)
	}
	if algorithm != CreditsVideoAlgorithm {
		t.Errorf("algorithm after rescan = %q, want %q", algorithm, CreditsVideoAlgorithm)
	}
	if summary := run(); summary.CreditsTailCacheHits != 0 || sampler.tailCount() != tails {
		t.Errorf("settled fallback repeated tail work: cache hits=%d, new samples=%d",
			summary.CreditsTailCacheHits, sampler.tailCount()-tails)
	}
}

type movieFallbackWriteFault struct {
	*Repository
	fileID int
	writes int
}

func (r *movieFallbackWriteFault) PatchMarker(ctx context.Context, patch MarkerPatch) (bool, error) {
	if patch.FileID == r.fileID && patch.Kind == kindCredits && patch.Algorithm == CreditsVideoAlgorithm {
		r.writes++
		return false, errors.New("injected movie fallback write failure")
	}
	return r.Repository.PatchMarker(ctx, patch)
}

type moviePageCancellation struct {
	*Repository
	cancel       context.CancelFunc
	attempts     int
	cancelOnSave bool
}

func (r *moviePageCancellation) PatchMarker(ctx context.Context, patch MarkerPatch) (bool, error) {
	r.attempts++
	if r.attempts == 2 {
		r.cancel()
		return false, ctx.Err()
	}
	return r.Repository.PatchMarker(ctx, patch)
}

func (r *moviePageCancellation) SaveMovieCandidateCursor(ctx context.Context, cursor *movieCandidateCursor) error {
	if r.cancelOnSave {
		r.cancel()
	}
	return r.Repository.SaveMovieCandidateCursor(ctx, cursor)
}

func TestMovieCandidateCursorSupportsBigintPostgres(t *testing.T) {
	repo := NewRepository(movieTestPool(t))
	ctx := t.Context()
	t.Cleanup(func() {
		if err := repo.SaveMovieCandidateCursor(context.Background(), nil); err != nil {
			t.Error(err)
		}
	})
	want := movieCandidateCursor{retried: true, createdAt: time.Unix(123, 0), fileID: 2147483648}
	if err := repo.SaveMovieCandidateCursor(ctx, &want); err != nil {
		t.Fatal(err)
	}
	got, err := repo.LoadMovieCandidateCursor(ctx)
	if err != nil || got == nil || got.fileID != want.fileID || got.retried != want.retried || !got.createdAt.Equal(want.createdAt) {
		t.Fatalf("loaded cursor %+v, error %v, want %+v", got, err, want)
	}
}

func TestMovieCreditsChapterMutationRechecksChaptersPostgres(t *testing.T) {
	pool := movieTestPool(t)
	f := seedMovieFixture(t, pool)
	repo := NewRepository(pool)
	const chapters = `[{"title":"Credits","start_seconds":6600,"end_seconds":7200}]`
	place := func(ctx context.Context, candidate Candidate) (bool, error) {
		segment, ok := DetectChapterCredits(candidate.Chapters, candidate.DurationSeconds, true)
		if !ok {
			return false, errors.New("test fixture has no chapter credits")
		}
		return repo.PatchMarker(ctx, MarkerPatch{
			Kind: kindCredits, FileID: candidate.FileID, ExpectedFile: candidate.expectedFile(),
			Start: segment.Start, End: segment.End, Confidence: segment.Confidence,
			Algorithm: segment.Algorithm, Source: models.MarkerSourceScanner,
		})
	}
	for _, tc := range []struct {
		name, file, initialAlgorithm string
		before, after                any
		mutate                       func(context.Context, Candidate) (bool, error)
	}{
		{
			name: "placement", file: "newer", before: chapters, mutate: place,
		},
		{
			name: "placement with revised bounds", file: "older", before: chapters, mutate: place,
			after: `[{"title":"Credits","start_seconds":6650,"end_seconds":7200}]`,
		},
		{
			name: "withdrawal", file: "scannerCredits", initialAlgorithm: CreditsChapterAlgorithm, after: chapters,
			before: `[{"title":"Finale","start_seconds":6600,"end_seconds":7200}]`,
			mutate: func(ctx context.Context, candidate Candidate) (bool, error) {
				return repo.WithdrawMarker(ctx, MarkerWithdrawal{
					Kind: kindCredits, FileID: candidate.FileID, Algorithm: CreditsChapterAlgorithm, ExpectedFile: candidate.expectedFile(),
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			id := f.files[tc.file]
			if _, err := pool.Exec(ctx, `UPDATE media_files SET chapters = $2,
				credits_markers_algorithm = NULLIF($3, '') WHERE id = $1`, id, tc.before, tc.initialAlgorithm); err != nil {
				t.Fatal(err)
			}
			files, err := repo.ListMovieCandidatesForFile(ctx, id)
			if err != nil || len(files) != 1 {
				t.Fatalf("candidate count = %d, error = %v", len(files), err)
			}
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := tx.Exec(ctx, `UPDATE media_files SET chapters = $2 WHERE id = $1`, id, tc.after); err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			go func() {
				applied, err := tc.mutate(ctx, files[0])
				if applied && err == nil {
					err = errors.New("stale chapter mutation applied")
				}
				result <- err
			}()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				var waiting bool
				if err := pool.QueryRow(ctx, `SELECT EXISTS (
					SELECT FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))
				)`, tx.Conn().PgConn().PID()).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting {
					break
				}
				select {
				case err := <-result:
					t.Fatalf("mutation finished before releasing the rescan lock: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-ticker.C:
				}
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-result:
				if !errors.Is(err, scanner.ErrStaleMarkerUpdate) {
					t.Errorf("mutation after rescan: %v, want stale update", err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var algorithm string
			if err := pool.QueryRow(ctx, `SELECT COALESCE(credits_markers_algorithm, '') FROM media_files WHERE id = $1`,
				id).Scan(&algorithm); err != nil {
				t.Fatal(err)
			}
			if algorithm != tc.initialAlgorithm {
				t.Errorf("stored algorithm = %q, want %q", algorithm, tc.initialAlgorithm)
			}
		})
	}
}

func TestMovieChapterWithdrawalSupportsBigintPostgres(t *testing.T) {
	pool := movieTestPool(t)
	f := seedMovieFixture(t, pool)
	ctx := t.Context()
	const id = 2147483648
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (id, media_folder_id, content_id, file_path, duration,
		    credits_start, credits_end, credits_markers_source, credits_markers_algorithm)
		SELECT $2::bigint, media_folder_id, content_id, file_path || '-bigint', duration,
		    6600, 7200, 'scanner', $3
		FROM media_files WHERE id = $1
	`, f.files["older"], id, CreditsChapterAlgorithm); err != nil {
		t.Fatal(err)
	}
	repo := NewRepository(pool)
	analyzer := &Analyzer{repo: repo, config: DefaultConfig("ffmpeg"), logger: slog.New(slog.DiscardHandler), workers: 1}
	summary, err := analyzer.AnalyzeMovieFile(ctx, id)
	if err != nil || len(summary.Errors) != 0 || summary.CreditsChapterMarkersWithdrawn != 1 {
		t.Fatalf("wide-ID withdrawal: withdrew %d, errors %v, run error %v", summary.CreditsChapterMarkersWithdrawn, summary.Errors, err)
	}
}

func TestMovieCandidatePagesKeepRetryOrderPostgres(t *testing.T) {
	pool := movieTestPool(t)
	f := seedMovieFixture(t, pool)
	ctx := t.Context()
	repo := NewRepository(pool)
	for name, delay := range map[string]time.Duration{"newer": -48 * time.Hour, "older": -48 * time.Hour, "scannerCredits": 0} {
		files, err := repo.ListMovieCandidatesForFile(ctx, f.files[name])
		if err != nil || len(files) != 1 {
			t.Fatalf("%s candidate count = %d, error = %v", name, len(files), err)
		}
		candidate := files[0]
		spec := movieTailSpec(candidate)
		if err := repo.RecordArtifactFailure(ctx, mediaartifact.Failure{
			MediaFileID: candidate.FileID, Key: spec.key, Identity: spec.window.identity(candidate),
			RecordedBy: "node-a", Error: "fixture tail failure", At: time.Now().Add(delay),
		}); err != nil {
			t.Fatal(err)
		}
	}
	first, err := repo.ListMovieCandidates(ctx, "node-a", nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.names(candidateIDs(first.candidates)); !first.more || !slices.Equal(got, []string{"mixed", "newer"}) {
		t.Fatalf("first page = %v, more = %v, want [mixed newer] with more", got, first.more)
	}
	second, err := repo.ListMovieCandidates(ctx, "node-a", first.last, 2)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.names(candidateIDs(second.candidates)); second.more || !slices.Equal(got, []string{"older"}) {
		t.Errorf("second page = %v, more = %v, want [older] as the final page", got, second.more)
	}
}

func TestScheduledMovieCursorResumesCanceledPagePostgres(t *testing.T) {
	pool := movieTestPool(t)
	f := seedMovieFixture(t, pool)
	ctx := t.Context()
	if _, err := pool.Exec(ctx, `UPDATE media_files SET duration = 7200,
		chapters = '[{"title":"Credits","start_seconds":6600,"end_seconds":7200}]'
		WHERE id = ANY($1)`, []int{f.files["newer"], f.files["older"], f.files["mixed"], f.files["scannerCredits"]}); err != nil {
		t.Fatal(err)
	}
	newAnalyzer := func() *Analyzer {
		return &Analyzer{
			repo: NewRepository(pool), config: DefaultConfig("ffmpeg"),
			node: "node-a", logger: slog.New(slog.DiscardHandler), moviePageSize: 5, workers: 1,
		}
	}
	for i := range 4 {
		runContext, cancel := context.WithCancel(ctx)
		repo := &moviePageCancellation{Repository: NewRepository(pool), cancel: cancel, cancelOnSave: i == 3}
		analyzer := newAnalyzer()
		analyzer.repo = repo
		summary, err := analyzer.RunMovies(runContext, allMarkerKinds, nil)
		cancel()
		wantAttempts := 2
		if i == 3 {
			wantAttempts = 1
		}
		if !errors.Is(err, context.Canceled) || summary.MovieCreditsMarkersWritten != 1 || repo.attempts != wantAttempts {
			t.Errorf("canceled run %d: wrote %d markers in %d attempts, error %v, want one write in %d attempts and cancellation",
				i+1, summary.MovieCreditsMarkersWritten, repo.attempts, err, wantAttempts)
		}
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM media_files WHERE credits_markers_algorithm = $1 AND id = ANY($2)`,
		CreditsChapterAlgorithm, []int{f.files["newer"], f.files["older"], f.files["mixed"], f.files["scannerCredits"]}).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 4 {
		t.Errorf("canceled runs placed %d of 4 chapter markers", count)
	}
	finished := newAnalyzer()
	if _, err := finished.RunMovies(ctx, allMarkerKinds, nil); err != nil {
		t.Fatal(err)
	}
	if cursor, err := finished.repo.LoadMovieCandidateCursor(ctx); err != nil || cursor != nil {
		t.Errorf("completed sweep cursor = %+v, error %v, want no saved position", cursor, err)
	}
}

// A changed identity clears a movie's local credits while its stored tail
// still matches the file, so the movie is listed again until a run places its
// credits from that tail, without sampling it again.
func TestMovieWithInvalidatedMarkersIsAnalyzedAgainPostgres(t *testing.T) {
	pool := movieTestPool(t)
	f := seedMovieFixture(t, pool)
	repo := NewRepository(pool)
	ctx := t.Context()
	if _, err := pool.Exec(ctx, `UPDATE media_files SET codec_video = 'h264' WHERE file_path LIKE $1`, "/"+f.prefix+"%"); err != nil {
		t.Fatal(err)
	}
	sampler := &fakeMovieSampler{}
	analyzer := &Analyzer{
		repo: repo, extractor: &fakeFingerprintExtractor{}, movieSampler: sampler, config: DefaultConfig("ffmpeg"),
		node: "node-a", logger: slog.New(slog.DiscardHandler), moviePageSize: 10, workers: 1,
	}
	if _, err := analyzer.RunMovies(ctx, allMarkerKinds, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.listed(t, repo, "node-a"); len(got) != 0 {
		t.Fatalf("candidates after the first run %v, want every movie settled", got)
	}
	tails := sampler.tailCount()

	// A rescan that sees a new modification time is an identity change.
	if _, err := pool.Exec(ctx, `UPDATE media_files SET file_modified_at = NOW() WHERE id = $1`, f.files["newer"]); err != nil {
		t.Fatal(err)
	}
	var creditsStart *float64
	if err := pool.QueryRow(ctx, `SELECT credits_start FROM media_files WHERE id = $1`, f.files["newer"]).Scan(&creditsStart); err != nil {
		t.Fatal(err)
	}
	if creditsStart != nil {
		t.Fatalf("credits_start = %v after the identity change, want the trigger to clear it", *creditsStart)
	}
	if got := f.listed(t, repo, "node-a"); len(got) != 1 || got[0] != "newer" {
		t.Fatalf("candidates %v, want the invalidated movie listed again", got)
	}

	if _, err := analyzer.RunMovies(ctx, allMarkerKinds, nil); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT credits_start FROM media_files WHERE id = $1`, f.files["newer"]).Scan(&creditsStart); err != nil {
		t.Fatal(err)
	}
	if creditsStart == nil {
		t.Fatal("credits were not placed again from the stored tail")
	}
	if got := sampler.tailCount(); got != tails {
		t.Fatalf("%d tail passes, want %d: the stored tail is reused", got, tails)
	}
	if got := f.listed(t, repo, "node-a"); len(got) != 0 {
		t.Fatalf("candidates %v after the second run, want the movie settled again", got)
	}
}
