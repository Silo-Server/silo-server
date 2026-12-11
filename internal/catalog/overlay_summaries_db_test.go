package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/overlays"
)

// Run against the complete migrated schema, including file ownership triggers.
// Catalog lists and sections break rank ties the same way: episode, then file
// ID, so one rank order serves both. Catalog lists used to break ties by file
// ID alone; the switch changed a visible badge on 1.3% of the cards of a
// 1.5M-file library, all of them series whose tied files were equally valid.
func TestCatalogOverlaySummariesBreakTiesLikeSections(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	trace := &playableTargetQueryTrace{}
	cfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	prefix := fmt.Sprintf("overlay-catalog-%d", time.Now().UnixNano())
	series, movie, unicodeMovie := prefix+"-series", prefix+"-movie", prefix+"-unicode-movie"
	dvMovie, only4KMovie := prefix+"-dv-movie", prefix+"-only-4k-movie"
	epZ, epA := prefix+"-z", prefix+"-a"
	var folder, deniedFolder int
	for name, id := range map[string]*int{"allowed": &folder, "denied": &deniedFolder} {
		if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled)
			VALUES ('mixed', $1, TRUE) RETURNING id`, prefix+name).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{series, movie, unicodeMovie, dvMovie, only4KMovie})
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{folder, deniedFolder})
	})
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_items (content_id, type, title, status, genres)
		VALUES ($1, 'series', 'Overlay Series', 'matched', '{}'), ($2, 'movie', 'Overlay Movie', 'matched', '{}'),
		($3, 'movie', 'Unicode HDR Movie', 'matched', '{}'), ($4, 'movie', 'Dolby Vision Movie', 'matched', '{}'),
		($5, 'movie', '4K Only Movie', 'matched', '{}')`, series, movie, unicodeMovie, dvMovie, only4KMovie); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		VALUES ($1, $3, 1, 1, 'First'), ($2, $3, 1, 2, 'Second')`, epZ, epA, series); err != nil {
		t.Fatal(err)
	}
	// The series file with no episode has the lowest ID, yet loses a tie
	// with an episode file. The multi-episode file also badges epA, the
	// second episode of its range.
	files := []*models.MediaFile{
		{ContentID: series, MediaFolderID: folder, Resolution: "1080p", CodecAudio: "opus"},
		{ContentID: series, EpisodeID: epZ, MediaFolderID: folder, Resolution: "1080p", CodecAudio: "aac"},
		{ContentID: series, EpisodeID: epA, MediaFolderID: folder, Resolution: "1080p", CodecAudio: "flac"},
		{ContentID: series, EpisodeID: epZ, MediaFolderID: deniedFolder, Resolution: "2160p", CodecAudio: "ac3"},
		{ContentID: movie, MediaFolderID: folder, Resolution: "\u00a02160p\u00a0", CodecAudio: "aac"},
		{ContentID: movie, MediaFolderID: folder, Resolution: "1080p", CodecAudio: "ac3"},
		{ContentID: unicodeMovie, MediaFolderID: folder, Resolution: "1080p", CodecAudio: "aac", VideoTracks: []models.VideoTrack{{VideoRangeType: "\u00a0HDR10\u00a0"}}},
		{ContentID: unicodeMovie, MediaFolderID: folder, Resolution: "1080p", CodecAudio: "flac", HDR: true},
		{ContentID: series, EpisodeID: epZ, MediaFolderID: folder, Resolution: "2160p", CodecAudio: "eac3", MultiEpisodeStart: 1, MultiEpisodeEnd: 2},
		{ContentID: dvMovie, MediaFolderID: folder, Resolution: "2160p", CodecAudio: "aac", VideoTracks: []models.VideoTrack{{VideoRangeType: "HDR10"}}},
		{ContentID: dvMovie, MediaFolderID: folder, Resolution: "2160p", CodecAudio: "flac", VideoTracks: []models.VideoTrack{{DVProfile: 5}}},
		{ContentID: dvMovie, MediaFolderID: folder, Resolution: "1080p", CodecAudio: "ac3"},
		{ContentID: dvMovie, MediaFolderID: deniedFolder, Resolution: "4320p", CodecAudio: "dts"},
		{ContentID: only4KMovie, MediaFolderID: folder, Resolution: "2160p", CodecAudio: "aac"},
	}
	insertOverlayTestFiles(t, pool, prefix, files)
	// Wide metadata on losing files must stay inside the database.
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_files
		(content_id, episode_id, media_folder_id, file_path, resolution, audio_tracks)
		SELECT $1, $2, $3, $4 || '-loser-' || n || '.mkv', '720p', jsonb_build_array(jsonb_build_object('codec', 'aac', 'title', repeat('track ', 200)))
		FROM generate_series(1, 1500) n`, series, epZ, folder, prefix); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_files
		(content_id, media_folder_id, file_path, resolution, missing_since)
		VALUES ($1, $2, $3, '4320p', now())`, movie, folder, prefix+"-missing.mkv"); err != nil {
		t.Fatal(err)
	}
	ids := []string{series, movie, unicodeMovie, dvMovie, only4KMovie, epZ, epA, prefix + "-absent", series}
	for _, filter := range []AccessFilter{{}, {AllowedLibraryIDs: []int{}}, {AllowedLibraryIDs: []int{folder}},
		{DisabledLibraryIDs: []int{deniedFolder}}, {AllowedLibraryIDs: []int{folder, deniedFolder}, DisabledLibraryIDs: []int{folder}},
		{MaxPlaybackQuality: "1080p"}, {MaxPlaybackQuality: "4k"}} {
		trace.rows.Store(0)
		got, err := NewItemRepository(pool).ListOverlaySummaries(t.Context(), ids, filter)
		if err != nil {
			t.Fatal(err)
		}
		if rows := trace.rows.Load(); rows > 7 {
			t.Fatalf("returned %d rows for seven existing cards", rows)
		}
		for _, id := range ids {
			want := overlayTestWinner(files, id, epA, filter)
			if !reflect.DeepEqual(got[id], want) {
				t.Fatalf("catalog filter %+v, %s: got %+v, want %+v", filter, id, got[id], want)
			}
			sections, err := ListOverlaySummaries(t.Context(), pool, []string{id}, filter)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(sections[id], want) {
				t.Fatalf("sections filter %+v, %s: got %+v, want %+v", filter, id, sections[id], want)
			}
		}
	}
}

// A card list longer than overlaySummaryBatch is looked up in bounded
// statements, each card once, with the summaries the whole list gets in one
// statement and the sum of its batches. A cancellation between batches stops
// the lookup with the context's error.
func TestOverlaySummariesQueryBoundedBatchesDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	trace := &overlayBatchTrace{}
	cfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	prefix := fmt.Sprintf("overlay-batch-%d", time.Now().UnixNano())
	var folder int
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled)
		VALUES ('mixed', $1, TRUE) RETURNING id`, prefix).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	movies := make([]string, 5)
	var files []*models.MediaFile
	for i := range movies {
		movies[i] = fmt.Sprintf("%s-movie-%d", prefix, i)
		files = append(files,
			&models.MediaFile{ContentID: movies[i], MediaFolderID: folder, Resolution: []string{"720p", "1080p", "2160p"}[i%3], CodecAudio: "aac"},
			&models.MediaFile{ContentID: movies[i], MediaFolderID: folder, Resolution: "480p", CodecAudio: "ac3"})
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, movies)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folder)
	})
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_items (content_id, type, title, status, genres)
		SELECT id, 'movie', id, 'matched', '{}' FROM unnest($1::text[]) AS id`, movies); err != nil {
		t.Fatal(err)
	}
	insertOverlayTestFiles(t, pool, prefix, files)
	// Six distinct cards, one without files, after repeats and an empty ID.
	ids := []string{movies[0], movies[1], movies[0], "", movies[2], movies[3], prefix + "-absent", movies[4], movies[1]}

	trace.queries.Store(0)
	whole, err := ListOverlaySummaries(t.Context(), pool, ids, AccessFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if n := trace.queries.Load(); n != 1 {
		t.Fatalf("whole list ran %d statements, want 1", n)
	}
	if len(whole) != len(movies) {
		t.Fatalf("whole list summaries = %d, want %d", len(whole), len(movies))
	}

	previous := overlaySummaryBatch
	overlaySummaryBatch = 2
	t.Cleanup(func() { overlaySummaryBatch = previous })
	sum := make(map[string]*models.OverlaySummary)
	for _, batch := range [][]string{{movies[0], movies[1]}, {movies[2], movies[3]}, {prefix + "-absent", movies[4]}} {
		part, err := ListOverlaySummaries(t.Context(), pool, batch, AccessFilter{})
		if err != nil {
			t.Fatal(err)
		}
		maps.Copy(sum, part)
	}
	trace.queries.Store(0)
	batched, err := ListOverlaySummaries(t.Context(), pool, ids, AccessFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if n := trace.queries.Load(); n != 3 {
		t.Fatalf("batched list ran %d statements, want 3 of at most 2 cards", n)
	}
	if !reflect.DeepEqual(batched, whole) || !reflect.DeepEqual(batched, sum) {
		t.Fatalf("batched summaries = %+v, want the whole list's %+v and the batches' %+v", batched, whole, sum)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	trace.queries.Store(0)
	trace.cancelAfterFirst.Store(&cancel)
	_, err = ListOverlaySummaries(ctx, pool, ids, AccessFilter{})
	trace.cancelAfterFirst.Store(nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled lookup error = %v, want context.Canceled", err)
	}
	if n := trace.queries.Load(); n != 1 {
		t.Fatalf("canceled lookup ran %d statements, want 1", n)
	}
}

// overlayBatchTrace counts finished statements and, when armed, cancels the
// caller's context as the first one ends.
type overlayBatchTrace struct {
	queries          atomic.Int64
	cancelAfterFirst atomic.Pointer[context.CancelFunc]
}

func (q *overlayBatchTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (q *overlayBatchTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
	if q.queries.Add(1) == 1 {
		if cancel := q.cancelAfterFirst.Load(); cancel != nil {
			(*cancel)()
		}
	}
}

// insertOverlayTestFiles inserts files in slice order, so their IDs ascend,
// and records each file's ID and path.
func insertOverlayTestFiles(t *testing.T, pool *pgxpool.Pool, prefix string, files []*models.MediaFile) {
	t.Helper()
	for i, file := range files {
		file.FilePath = fmt.Sprintf("%s-file-%d.mkv", prefix, i)
		tracks := []byte("[]")
		if len(file.VideoTracks) > 0 {
			var err error
			if tracks, err = json.Marshal(file.VideoTracks); err != nil {
				t.Fatal(err)
			}
		}
		var hdr any // Nullable probe values must behave like Go's zero value.
		if file.HDR {
			hdr = true
		}
		if err := pool.QueryRow(t.Context(), `INSERT INTO media_files
			(content_id, episode_id, media_folder_id, file_path, resolution, codec_audio, hdr, video_tracks,
			multi_episode_start, multi_episode_end)
			VALUES ($1, NULLIF($2, ''), $3, $4, $5, $6, $7, $8, NULLIF($9, 0), NULLIF($10, 0)) RETURNING id`,
			file.ContentID, file.EpisodeID, file.MediaFolderID, file.FilePath, file.Resolution, file.CodecAudio, hdr, tracks,
			file.MultiEpisodeStart, file.MultiEpisodeEnd).Scan(&file.ID); err != nil {
			t.Fatal(err)
		}
	}
}

// overlayTestWinner is the summary of id's best accessible file, ties broken
// as CompareOverlayTieOrder does. A file is a candidate for its content and
// episode cards, and the multi-episode file also for spanned, its range's
// later episode.
func overlayTestWinner(files []*models.MediaFile, id, spanned string, filter AccessFilter) *models.OverlaySummary {
	var candidates []*models.MediaFile
	for _, file := range files {
		if (file.ContentID == id || file.EpisodeID == id || (file.MultiEpisodeEnd > 0 && id == spanned)) && FileAllowedByAccess(file, filter) {
			candidates = append(candidates, file)
		}
	}
	slices.SortFunc(candidates, CompareOverlayTieOrder)
	return overlays.BuildSummary(candidates)
}

type overlayPlanNode struct {
	NodeType   string            `json:"Node Type"`
	Index      string            `json:"Index Name"`
	IndexCond  string            `json:"Index Cond"`
	Rows       float64           `json:"Actual Rows"`
	Loops      float64           `json:"Actual Loops"`
	FilterRows float64           `json:"Rows Removed by Filter"`
	Children   []overlayPlanNode `json:"Plans"`
}

// decodeOverlayPlan reads the plan of one EXPLAIN (FORMAT JSON) result.
func decodeOverlayPlan(t *testing.T, raw []byte) overlayPlanNode {
	t.Helper()
	var documents []struct {
		Plan overlayPlanNode `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &documents); err != nil {
		t.Fatal(err)
	}
	if len(documents) != 1 {
		t.Fatalf("expected one plan, got %d", len(documents))
	}
	return documents[0].Plan
}

// cardLookup finds the per-card top-1, the plan's only Limit, and the scan
// that feeds it, below the Sort when the planner sorts the card's files.
func (p overlayPlanNode) cardLookup() (limit, scan overlayPlanNode, ok bool) {
	if p.NodeType == "Limit" && len(p.Children) == 1 {
		scan = p.Children[0]
		if scan.NodeType == "Sort" && len(scan.Children) == 1 {
			scan = scan.Children[0]
		}
		return p, scan, true
	}
	for _, child := range p.Children {
		if limit, scan, ok = child.cardLookup(); ok {
			return limit, scan, true
		}
	}
	return limit, scan, false
}

// insertOverlayFillerSeries adds count series of 12 files each to the folder,
// none of them requested. Like most cards on a real server they have several
// files, so the planner, which estimates every card from the table average
// outside its most common values, does not take each card to own one; with
// one file per card every plan costs about the same and the choice between
// them depends on rows other tests leave behind. The test's media_items
// cleanup removes them.
func insertOverlayFillerSeries(t *testing.T, pool *pgxpool.Pool, prefix string, folder, count int) {
	t.Helper()
	const fillerFiles = 12
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_items (content_id, type, title, status, genres)
		SELECT $1 || n, 'series', 'Filler ' || n, 'matched', '{}' FROM generate_series(1, $2) n`,
		prefix, count); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_files (content_id, media_folder_id, file_path, resolution)
		SELECT $1 || n, $2, $1 || n || '-' || f || '.mkv', '1080p'
		FROM generate_series(1, $3) n, generate_series(1, $4) f`, prefix, folder, count, fillerFiles); err != nil {
		t.Fatal(err)
	}
}

const overlaySharedSeries, overlaySharedEpisodes = 20, 12

// insertOverlaySharedSeries adds series whose episodes each have a 4K file in
// the main folder and a 1080p copy in the copies folder, and returns their
// content IDs. A profile limited to the copies sees only the lower-ranked
// half of each card's files.
func insertOverlaySharedSeries(t *testing.T, pool *pgxpool.Pool, prefix string, main, copies int) []string {
	t.Helper()
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title, status, genres)
			SELECT $1 || n, 'series', 'Shared Series ' || n, 'matched', '{}' FROM generate_series(1, $2) n`,
			[]any{prefix, overlaySharedSeries}},
		{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
			SELECT $1 || n || '-e' || e, $1 || n, 1, e, 'Episode' FROM generate_series(1, $2) n, generate_series(1, $3) e`,
			[]any{prefix, overlaySharedSeries, overlaySharedEpisodes}},
		{`INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, resolution)
			SELECT $1 || n, $1 || n || '-e' || e, l.folder, $1 || n || '-' || e || '-' || l.resolution || '.mkv', l.resolution
			FROM generate_series(1, $2) n, generate_series(1, $3) e,
			(VALUES ($4::integer, '2160p'), ($5::integer, '1080p')) l (folder, resolution)`,
			[]any{prefix, overlaySharedSeries, overlaySharedEpisodes, main, copies}},
	} {
		if _, err := pool.Exec(t.Context(), statement.sql, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	shared := make([]string, overlaySharedSeries)
	for n := range shared {
		shared[n] = fmt.Sprintf("%s%d", prefix, n+1)
	}
	return shared
}

const overlayBigEpisodes, overlaySmallEpisodes, overlayLongEpisodes, overlayMovieCards = 3000, 30, 600, 3

// overlayRankIndexSeed holds the plan test's libraries and requested cards.
type overlayRankIndexSeed struct {
	big, small, long, copies int
	cards                    []string // a series in each of big, small and long, and three movies in big
	shared                   []string // series with files in both big and copies
}

// seedOverlayRankIndex fills four libraries. Big holds a long series, 300
// movies and filler series; small and long each hold one series; copies
// holds filler series and 1080p copies of the shared series, whose 4K files
// are in big. The filler makes copies a fifth of the table, like a library
// of second copies on a real server.
func seedOverlayRankIndex(t *testing.T, pool *pgxpool.Pool, prefix string) overlayRankIndexSeed {
	t.Helper()
	var seed overlayRankIndexSeed
	for name, id := range map[string]*int{"big": &seed.big, "small": &seed.small, "long": &seed.long, "copies": &seed.copies} {
		if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled)
			VALUES ('mixed', $1, TRUE) RETURNING id`, prefix+name).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1 || '-%'`, prefix)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{seed.big, seed.small, seed.long, seed.copies})
	})
	insertOverlayFillerSeries(t, pool, prefix+"-filler-", seed.big, 300)
	insertOverlayFillerSeries(t, pool, prefix+"-copy-filler-", seed.copies, 150)
	seed.shared = insertOverlaySharedSeries(t, pool, prefix+"-shared-", seed.big, seed.copies)
	bigSeries, smallSeries, longSeries := prefix+"-big-series", prefix+"-small-series", prefix+"-long-series"
	const movies = 300
	series := []any{bigSeries, overlayBigEpisodes, seed.big, smallSeries, overlaySmallEpisodes, seed.small, longSeries, overlayLongEpisodes, seed.long}
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title, status, genres)
			SELECT $1 || '-movie-' || n, 'movie', 'Movie ' || n, 'matched', '{}' FROM generate_series(1, $2) n`,
			[]any{prefix, movies}},
		{`INSERT INTO media_items (content_id, type, title, status, genres)
			VALUES ($1, 'series', 'Big Series', 'matched', '{}'), ($2, 'series', 'Small Series', 'matched', '{}'),
			($3, 'series', 'Long Series', 'matched', '{}')`, []any{bigSeries, smallSeries, longSeries}},
		{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
			SELECT s.series || '-e' || n, s.series, 1, n, 'Episode'
			FROM (VALUES ($1, $2::integer, $3::integer), ($4, $5::integer, $6::integer), ($7, $8::integer, $9::integer)) s (series, episodes, folder),
			generate_series(1, s.episodes) n`, series},
		// One 4K file in the big series; every other file is 1080p.
		{`INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, resolution)
			SELECT s.series, s.series || '-e' || n, s.folder, s.series || '-' || n || '.mkv',
				CASE WHEN n = 7 AND s.series = $1 THEN '2160p' ELSE '1080p' END
			FROM (VALUES ($1, $2::integer, $3::integer), ($4, $5::integer, $6::integer), ($7, $8::integer, $9::integer)) s (series, episodes, folder),
			generate_series(1, s.episodes) n`, series},
		{`INSERT INTO media_files (content_id, media_folder_id, file_path, resolution)
			SELECT $1 || '-movie-' || n, $2, $1 || '-movie-' || n || '.mkv', '1080p' FROM generate_series(1, $3) n`,
			[]any{prefix, seed.big, movies}},
		{`ANALYZE media_files`, nil},
	} {
		if _, err := pool.Exec(t.Context(), statement.sql, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	seed.cards = []string{bigSeries, smallSeries, longSeries}
	for n := 1; n <= overlayMovieCards; n++ {
		seed.cards = append(seed.cards, fmt.Sprintf("%s-movie-%d", prefix, n))
	}
	return seed
}

// overlayRankIndexCase is one access filter of the plan test.
type overlayRankIndexCase struct {
	cards           []string
	filter          AccessFilter
	visible, hidden int  // the cards' files the filter keeps and rejects
	rankIndex       bool // the lookup must read the rank index
}

// checkOverlayRankIndexPlan applies the plan test's assertions to one plan.
func checkOverlayRankIndexPlan(t *testing.T, kind string, tc overlayRankIndexCase, raw []byte) {
	t.Helper()
	limit, scan, ok := decodeOverlayPlan(t, raw).cardLookup()
	if !ok || scan.Loops != float64(len(tc.cards)) {
		t.Fatalf("%s plan, filter %+v: no lookup per card: %s", kind, tc.filter, raw)
	}
	fromRankIndex := limit.Children[0].Index == "idx_media_files_overlay_winner"
	if tc.rankIndex && !fromRankIndex {
		t.Fatalf("%s plan, filter %+v: card files not read by a Limit over idx_media_files_overlay_winner: %s", kind, tc.filter, raw)
	}
	if fromRankIndex && tc.filter.AllowedLibraryIDs != nil && !strings.Contains(scan.IndexCond, "media_folder_id") {
		t.Fatalf("%s plan, filter %+v: library limit not an index condition of the rank index: %s", kind, tc.filter, raw)
	}
	// The rank index reads each card's winner plus the hidden files ranked
	// above it that the index condition does not reject; any other path
	// reads the card's visible files. EXPLAIN rounds per-loop filter counts,
	// hence the half row per loop.
	read, bound := (scan.Rows+scan.FilterRows)*scan.Loops, float64(tc.visible)
	if fromRankIndex {
		bound = float64(len(tc.cards) + tc.hidden)
	}
	if read > bound+scan.Loops/2 {
		t.Fatalf("%s plan, filter %+v: read %v entries through %s %s, more than %v: %s", kind, tc.filter, read, scan.NodeType, scan.Index, bound, raw)
	}
	t.Logf("%s plan, filter %+v: %s %s (sorted: %t), read %v entries", kind, tc.filter.AllowedLibraryIDs, scan.NodeType, scan.Index, !fromRankIndex, read)
}

// Each card's own files must be read from idx_media_files_overlay_winner,
// one entry per card plus the hidden files it walks past, under custom and
// generic plans, for an unrestricted profile, one listing every library, a
// quality ceiling, and a profile limited to a library of copies whose cards
// have better files in another library. The index holds the query's rank
// expressions, so this also fails when they drift from the migration. A
// library limit must be an index condition: a file in another library is
// rejected on its index entry without a fetch of its table row. Without
// that, the planner read and sorted the copies instead. For a profile
// limited to the one library that holds a card's files the planner may
// instead read those files through the library index and sort them; it must
// never read more than those. Seeding a library large enough for the planner
// to choose by cost takes a few seconds.
func TestOverlaySummariesReadWinnersFromRankIndexDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	seed := seedOverlayRankIndex(t, pool, fmt.Sprintf("overlay-rank-index-%d", time.Now().UnixNano()))
	const files = overlayBigEpisodes + overlaySmallEpisodes + overlayLongEpisodes + overlayMovieCards
	const sharedFiles = overlaySharedSeries * overlaySharedEpisodes // in each of big and copies
	for _, tc := range []overlayRankIndexCase{
		{seed.cards, AccessFilter{}, files, 0, true},
		{seed.cards, AccessFilter{AllowedLibraryIDs: []int{seed.big, seed.small, seed.long, seed.copies}}, files, 0, true},
		{seed.cards, AccessFilter{MaxPlaybackQuality: "1080p"}, files - 1, 1, true},
		{seed.cards, AccessFilter{AllowedLibraryIDs: []int{seed.small}}, overlaySmallEpisodes, files - overlaySmallEpisodes, false},
		{seed.cards, AccessFilter{AllowedLibraryIDs: []int{seed.long}}, overlayLongEpisodes, files - overlayLongEpisodes, false},
		{seed.shared, AccessFilter{AllowedLibraryIDs: []int{seed.copies}}, sharedFiles, sharedFiles, true},
	} {
		query, args := overlaySummariesQuery(tc.cards, tc.filter)
		var custom []byte
		if err := pool.QueryRow(t.Context(), "EXPLAIN (ANALYZE, FORMAT JSON) "+query, args...).Scan(&custom); err != nil {
			t.Fatal(err)
		}
		for kind, raw := range map[string][]byte{"custom": custom, "generic": explainPlayableTargetPlan(t, pool, query, args)} {
			checkOverlayRankIndexPlan(t, kind, tc, raw)
		}
	}
}
