package metadata

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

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
