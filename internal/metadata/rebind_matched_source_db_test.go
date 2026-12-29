package metadata

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// queryHook is called with each statement before a connection sends it.
type queryHook func(sql string, args []any)

func (h queryHook) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	h(data.SQL, data.Args)
	return ctx
}

func (queryHook) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// Two passes over one new show overlap, as when a scan matches two of its
// folders at once. The second read the show as pending and finds that another
// item owns its TMDB ID; the first commits its match before the second merges.
// The merge must still delete the show it emptied. Left behind, its episodes
// keep provider IDs that the surviving show's episodes then can't store (#4613).
func TestRebindDeletesSourceMatchedMeanwhileDB(t *testing.T) {
	f := newIdentifyLockFixture(chainBuiltinTestPool(t))
	ctx := t.Context()
	suffix := strconv.FormatInt(time.Now().UnixNano()%1_000_000_000, 10)
	source, target := "rebind-matched-source-"+suffix, "rebind-matched-target-"+suffix
	tvdbID, tmdbID, episodeID := "71"+suffix, "72"+suffix, "73"+suffix
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{source, target})
	})
	for _, item := range []*models.MediaItem{
		{ContentID: source, Type: "series", Title: "Show", Status: "pending"},
		{ContentID: target, Type: "series", Title: "Show", Status: "matched", TmdbID: tmdbID},
	} {
		if err := f.items.Upsert(ctx, item); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.providerIDs.ReplaceByContentID(ctx, target, map[string]string{"tmdb": tmdbID}); err != nil {
		t.Fatal(err)
	}
	match := func(service *MetadataService, providerIDs map[string]string) (*ProcessResult, error) {
		return service.mergeAndPersist(ctx, ProcessRequest{ContentID: source, Mode: ModeInitialMatch, Language: "en"},
			&MetadataResult{HasMetadata: true, Title: "Show", ProviderIDs: providerIDs}, nil,
			[]SeasonResult{{SeasonNumber: 1, Title: "Season 1"}},
			[]EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 1, Title: "Pilot", ProviderIDs: map[string]string{"tmdb": episodeID}}},
			"series")
	}

	// The second pass reads the source's status, then its provider IDs. The
	// first pass runs between the two reads.
	var once sync.Once
	second := newIdentifyLockFixture(smallPool(t, 4, queryHook(func(sql string, args []any) {
		if strings.Contains(sql, "FROM media_item_provider_ids") && len(args) > 0 && args[0] == source {
			once.Do(func() {
				if _, err := match(f.service, map[string]string{"tvdb": tvdbID}); err != nil {
					t.Errorf("first pass: %v", err)
				}
			})
		}
	})))
	result, err := match(second.service, map[string]string{"tvdb": tvdbID, "tmdb": tmdbID})
	if err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if result.ContentID != target {
		t.Fatalf("second pass wrote %s, want it merged onto %s", result.ContentID, target)
	}

	var sources int
	var owner string
	if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM media_items WHERE content_id = $1),
		COALESCE((SELECT series_id FROM episodes WHERE tmdb_id = $2), '')`, source, episodeID).Scan(&sources, &owner); err != nil {
		t.Fatal(err)
	}
	if sources != 0 || owner != target {
		t.Errorf("emptied source rows = %d, episode ID held by %q; want the source deleted and the ID on %s", sources, owner, target)
	}
}

// A pass writing the source's episodes locks them and then the source, while
// the rebind locks the source and then, to delete it, the episodes. When
// Postgres aborts the rebind for that deadlock, it must try again: otherwise
// both shows stay matched and later passes refuse to merge them. The test takes
// over a second because Postgres waits that long before it looks for a deadlock.
func TestRebindRetriesDeadlockWithEpisodeWriteDB(t *testing.T) {
	f := newIdentifyLockFixture(chainBuiltinTestPool(t))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	suffix := strconv.FormatInt(time.Now().UnixNano()%1_000_000_000, 10)
	source, target := "rebind-deadlock-source-"+suffix, "rebind-deadlock-target-"+suffix
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{source, target})
	})
	for _, id := range []string{source, target} {
		if err := f.items.Upsert(ctx, &models.MediaItem{ContentID: id, Type: "series", Title: "Show", Status: "matched"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 1, 1, 'Episode 1')`,
		source+"-e1", source); err != nil {
		t.Fatal(err)
	}

	// The episode writer never detects the deadlock itself, so the rebind is
	// the one Postgres aborts.
	writer, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var writing sync.WaitGroup
	defer func() {
		cancel()
		writing.Wait()
		_ = writer.Rollback(context.Background())
	}()
	if _, err := writer.Exec(ctx, `SET LOCAL deadlock_timeout = '1min'`); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec(ctx, `UPDATE episodes SET title = 'Pilot' WHERE series_id = $1`, source); err != nil {
		t.Fatal(err)
	}
	writerPID := writer.Conn().PgConn().PID()
	written := make(chan error, 1)

	locks := 0
	rebinder := newIdentifyLockFixture(smallPool(t, 2, queryHook(func(sql string, _ []any) {
		if !strings.Contains(sql, "FROM episodes WHERE series_id = $1 ORDER BY content_id FOR UPDATE") {
			return
		}
		if locks++; locks > 1 {
			return
		}
		writing.Go(func() {
			_, err := writer.Exec(ctx, `SELECT 1 FROM media_items WHERE content_id = $1 FOR KEY SHARE`, source)
			if err == nil {
				err = writer.Commit(ctx)
			}
			written <- err
		})
		for waiting := false; !waiting; {
			if err := f.pool.QueryRow(ctx, `SELECT cardinality(pg_blocking_pids($1)) > 0`, writerPID).Scan(&waiting); err != nil {
				t.Errorf("waiting for the episode writer to block: %v", err)
				return
			}
		}
	})))
	if err := rebinder.service.rebindItemOnto(ctx, source, target, false); err != nil {
		t.Fatalf("rebind: %v", err)
	}
	if locks != 2 {
		t.Fatalf("rebind locked the episodes %d times, want 2: one aborted by the deadlock and one retry", locks)
	}
	if err := <-written; err != nil {
		t.Fatalf("episode writer: %v", err)
	}
	if _, err := f.items.GetByID(ctx, source); !errors.Is(err, catalog.ErrItemNotFound) {
		t.Errorf("reading the source after the rebind: %v, want it deleted", err)
	}
}
