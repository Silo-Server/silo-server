package metadata

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// seasonPickFixture is a series with an available episode in season 1 and
// further seasons without episodes, and a hand-picked collection beside a
// synced one in the series' library.
type seasonPickFixture struct {
	pool           *pgxpool.Pool
	series, tvdb   string // the series and its episode's TVDB ID
	manual, synced string
}

func newSeasonPickFixture(t *testing.T, seasons int) seasonPickFixture {
	t.Helper()
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	series, _, nonce := insertRenumberTestSeries(t, pool, 680_000_000, "Picked show")
	folder := insertTestFolder(t, pool, "series")
	f := seasonPickFixture{pool: pool, series: series, tvdb: strconv.FormatInt(nonce, 10)}
	repo := catalog.NewLibraryCollectionRepository(pool)
	for kind, id := range map[string]*string{"manual": &f.manual, "mdblist": &f.synced} {
		c, err := repo.Create(ctx, catalog.CreateLibraryCollectionInput{LibraryID: folder, LibraryIDs: []int{folder},
			Slug: fmt.Sprintf("season-pick-%s-%d", kind, nonce), Title: kind, CollectionType: kind, Visibility: "visible"})
		if err != nil {
			t.Fatal(err)
		}
		*id = c.ID
		t.Cleanup(func() { _ = repo.Delete(context.Background(), c.ID) })
	}
	for n := 1; n <= seasons; n++ {
		if _, err := pool.Exec(ctx, `INSERT INTO seasons (content_id, series_id, season_number, air_date) VALUES ($1, $2, $3, '2020-01-01')`,
			f.season(n), series, n); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title, tvdb_id)
		VALUES ($1, $2, $3, 1, 1, 'One', $4)`, series+"-e1", series, f.season(1), f.tvdb); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, series+"-e1", folder); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f seasonPickFixture) episode() string { return f.series + "-e1" }

func (f seasonPickFixture) season(n int) string { return fmt.Sprintf("%s-s%d", f.series, n) }

// reorder applies an episode order that has only season 1.
func (f seasonPickFixture) reorder(ctx context.Context) error {
	svc := &MetadataService{dbPool: f.pool, folderRepo: catalog.NewFolderRepository(f.pool)}
	return svc.renumberSeriesEpisodes(withEpisodeStructure(ctx, episodeStructure{provider: "tvdb"}), f.series,
		[]SeasonResult{{SeasonNumber: 1}}, []EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 1, Title: "One",
			ProviderIDs: map[string]string{"tvdb": f.tvdb}}}, "tvdb")
}

func (f seasonPickFixture) seasonsLeft(t *testing.T) []int {
	t.Helper()
	rows, err := f.pool.Query(t.Context(), `SELECT season_number FROM seasons WHERE series_id = $1 ORDER BY season_number`, f.series)
	if err != nil {
		t.Fatal(err)
	}
	left, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		t.Fatal(err)
	}
	return left
}

// expectPicks checks the members the hand-picked collection holds.
func (f seasonPickFixture) expectPicks(t *testing.T, want ...string) {
	t.Helper()
	rows, err := f.pool.Query(t.Context(), `SELECT member_id FROM library_collection_items
		WHERE collection_id = $1 ORDER BY position`, f.manual)
	if err != nil {
		t.Fatal(err)
	}
	picks, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(picks, want) {
		t.Fatalf("hand-picked members = %v, want %v", picks, want)
	}
}

// waitForBlockedBy returns once a statement waits for a lock that pid holds.
// It fails when done answers first: what should have waited went through.
func waitForBlockedBy(ctx context.Context, pool *pgxpool.Pool, pid uint32, done <-chan error) error {
	for {
		select {
		case err := <-done:
			return errors.Join(errors.New("finished instead of waiting"), err)
		default:
		}
		var waiting bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND $1 = ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting); err != nil {
			return err
		}
		if waiting {
			return nil
		}
		runtime.Gosched()
	}
}

// A season an admin picked by hand outlives an episode order that empties it,
// since nothing would put the pick back when the order is switched back. A
// synced list's season goes: its next sync adds it again. The kept season must
// not read as one whose episodes failed to load, which would hide the series'
// availability badge.
func TestReorderKeepsHandPickedSeasonDB(t *testing.T) {
	f := newSeasonPickFixture(t, 3)
	ctx := t.Context()
	if _, err := f.pool.Exec(ctx, `INSERT INTO library_collection_items (collection_id, season_id, position) VALUES ($1, $2, 0), ($3, $4, 0)`,
		f.manual, f.season(2), f.synced, f.season(3)); err != nil {
		t.Fatal(err)
	}

	if err := f.reorder(ctx); err != nil {
		t.Fatal(err)
	}
	if left := f.seasonsLeft(t); !slices.Equal(left, []int{1, 2}) {
		t.Fatalf("seasons left = %v, want the empty season 2 kept for its pick and season 3 pruned", left)
	}
	f.expectPicks(t, f.season(2))
	incomplete, err := catalog.NewItemRepository(f.pool).EpisodeMetadataIncomplete(ctx, []string{f.series})
	if err != nil || incomplete[f.series] {
		t.Fatalf("series incomplete = %v (%v), want the kept season left out", incomplete[f.series], err)
	}

	// Switching back finds the same season and dates it again.
	date := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := catalog.NewSeasonRepository(f.pool).Upsert(ctx, &models.Season{
		ContentID: f.season(2) + "-new", SeriesID: f.series, SeasonNumber: 2, AirDate: &date,
	}); err != nil {
		t.Fatal(err)
	}
	var dated bool
	if err := f.pool.QueryRow(ctx, `SELECT air_date IS NOT NULL FROM seasons WHERE content_id = $1`, f.season(2)).Scan(&dated); err != nil || !dated {
		t.Fatalf("season 2 dated again = %v (%v)", dated, err)
	}

	// A correction to a different show still removes it.
	if err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error { return clearPreviousShowChildren(ctx, tx, f.series) }); err != nil {
		t.Fatal(err)
	}
	if left := f.seasonsLeft(t); slices.Contains(left, 2) {
		t.Fatalf("seasons left after a correction = %v, want season 2 gone", left)
	}
}

// A pick saved while an order change prunes its season is kept too: the prune
// waits for it and then sees it.
func TestReorderKeepsSeasonPickedMeanwhileDB(t *testing.T) {
	f := newSeasonPickFixture(t, 2)
	f.pickDuring(t, "season_id", f.season(2), func(ctx context.Context) error { return f.reorder(ctx) })
	f.expectPicks(t, f.season(2))
}

// pickDuring picks a season or episode by hand (column says which), starts
// change before the pick commits, and commits it once change waits for it.
func (f seasonPickFixture) pickDuring(t *testing.T, column, id string, change func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	add, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = add.Rollback(context.Background()) }()
	if _, err := add.Exec(ctx, `INSERT INTO library_collection_items (collection_id, `+column+`, position) VALUES ($1, $2, 1)`,
		f.manual, id); err != nil {
		t.Fatal(err)
	}
	changed := make(chan error, 1)
	go func() { changed <- change(ctx) }()
	if err := waitForBlockedBy(ctx, f.pool, add.Conn().PgConn().PID(), changed); err != nil {
		t.Fatal(err)
	}
	if err := add.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-changed; err != nil {
		t.Fatal(err)
	}
}
