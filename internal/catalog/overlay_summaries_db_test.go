package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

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
// them depends on rows other tests leave behind.
func insertOverlayFillerSeries(t *testing.T, tx pgx.Tx, prefix string, folder, count int) {
	t.Helper()
	const fillerFiles = 12
	if _, err := tx.Exec(t.Context(), `INSERT INTO media_items (content_id, type, title, status, genres)
		SELECT $1 || n, 'series', 'Filler ' || n, 'matched', '{}' FROM generate_series(1, $2) n`,
		prefix, count); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `INSERT INTO media_files (content_id, media_folder_id, file_path, resolution)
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
func insertOverlaySharedSeries(t *testing.T, tx pgx.Tx, prefix string, main, copies int) []string {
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
		if _, err := tx.Exec(t.Context(), statement.sql, statement.args...); err != nil {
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
func seedOverlayRankIndex(t *testing.T, tx pgx.Tx, prefix string) overlayRankIndexSeed {
	t.Helper()
	var seed overlayRankIndexSeed
	for name, id := range map[string]*int{"big": &seed.big, "small": &seed.small, "long": &seed.long, "copies": &seed.copies} {
		if err := tx.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled)
			VALUES ('mixed', $1, TRUE) RETURNING id`, prefix+name).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	insertOverlayFillerSeries(t, tx, prefix+"-filler-", seed.big, 300)
	insertOverlayFillerSeries(t, tx, prefix+"-copy-filler-", seed.copies, 150)
	seed.shared = insertOverlaySharedSeries(t, tx, prefix+"-shared-", seed.big, seed.copies)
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
		if _, err := tx.Exec(t.Context(), statement.sql, statement.args...); err != nil {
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
	// EXPLAIN counts rows returned or rejected by the scan filter, but
	// omits entries skipped by an index condition. Roundoff in the
	// per-loop averages can account for half a row per loop.
	read, bound := (scan.Rows+scan.FilterRows)*scan.Loops, float64(tc.visible)
	if fromRankIndex {
		bound = float64(len(tc.cards) + tc.hidden)
	}
	if read > bound+scan.Loops/2 {
		t.Fatalf("%s plan, filter %+v: processed %v rows through %s %s, more than %v: %s", kind, tc.filter, read, scan.NodeType, scan.Index, bound, raw)
	}
	t.Logf("%s plan, filter %+v: %s %s (sorted: %t), processed %v rows", kind, tc.filter.AllowedLibraryIDs, scan.NodeType, scan.Index, !fromRankIndex, read)
}

// The lookup should use a Limit over idx_media_files_overlay_winner in
// custom and generic plans for an unrestricted profile, all libraries, a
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
	// Keep both plans on the transaction that seeded the files. Rolling it
	// back avoids cascading thousands of deletes through the catalog triggers.
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := tx.Rollback(context.Background()); err != nil {
			t.Error(err)
		}
	})
	seed := seedOverlayRankIndex(t, tx, fmt.Sprintf("overlay-rank-index-%d", time.Now().UnixNano()))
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
		if err := tx.QueryRow(t.Context(), "EXPLAIN (ANALYZE, FORMAT JSON) "+query, args...).Scan(&custom); err != nil {
			t.Fatal(err)
		}
		for kind, raw := range map[string][]byte{"custom": custom, "generic": explainPlayableTargetPlan(t, tx.Conn(), query, args)} {
			checkOverlayRankIndexPlan(t, kind, tc, raw)
		}
	}
}

// With versions limited to a library, a card must show the version its title
// page lists there, not a better one from another library. A title the library
// holds no file for keeps its best accessible file, as its page does.
func TestOverlaySummariesScopedToALibraryDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	prefix := fmt.Sprintf("overlay-scope-%d", time.Now().UnixNano())
	var movies, discs int
	t.Cleanup(func() {
		// The files go with their library.
		if _, err := pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = ANY($1)`, []int{movies, discs}); err != nil {
			t.Error(err)
		}
	})
	for name, id := range map[string]*int{"movies": &movies, "discs": &discs} {
		if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled)
			VALUES ('movies', $1, TRUE) RETURNING id`, prefix+name).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	both, elsewhere, unprobed := prefix+"-both", prefix+"-elsewhere", prefix+"-unprobed"
	for i, file := range []struct {
		card       string
		library    int
		resolution any
	}{
		{both, movies, "1080p"}, {both, discs, "480p"},
		{elsewhere, movies, "1080p"},
		// Scanned but not probed yet, so there is nothing to badge.
		{unprobed, movies, "1080p"}, {unprobed, discs, nil},
	} {
		if _, err := pool.Exec(t.Context(), `INSERT INTO media_files (content_id, media_folder_id, file_path, resolution)
			VALUES ($1, $2, $3, $4)`, file.card, file.library, fmt.Sprintf("/%s/%d", prefix, i), file.resolution); err != nil {
			t.Fatal(err)
		}
	}

	for name, tc := range map[string]struct {
		filter                    AccessFilter
		both, elsewhere, unprobed string
	}{
		"discs":                       {AccessFilter{PresentationLibraryID: &discs, ScopeFilesToLibrary: true}, "480p", "1080p", ""},
		"movies":                      {AccessFilter{PresentationLibraryID: &movies, ScopeFilesToLibrary: true}, "1080p", "1080p", "1080p"},
		"setting off":                 {AccessFilter{PresentationLibraryID: &discs}, "1080p", "1080p", "1080p"},
		"viewer limited to the discs": {AccessFilter{PresentationLibraryID: &discs, ScopeFilesToLibrary: true, AllowedLibraryIDs: []int{discs}}, "480p", "", ""},
		"library the viewer lacks":    {AccessFilter{PresentationLibraryID: &movies, ScopeFilesToLibrary: true, AllowedLibraryIDs: []int{discs}}, "480p", "", ""},
	} {
		badges, err := ListOverlaySummaries(t.Context(), pool, []string{both, elsewhere, unprobed}, tc.filter)
		if err != nil {
			t.Fatal(err)
		}
		for card, want := range map[string]string{both: tc.both, elsewhere: tc.elsewhere, unprobed: tc.unprobed} {
			got := ""
			if badge := badges[card]; badge != nil {
				got = badge.Resolution
			}
			if got != want {
				t.Errorf("%s: %s badge %q, want %q", name, card, got, want)
			}
		}
	}
}
