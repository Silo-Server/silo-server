package metadata

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

func TestParseAnchoredGroupIdentity(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		version        int
		key            string
		wantOK         bool
		wantTarget     string
		wantProvider   string
		wantProviderID string
	}{
		{
			name:           "series tvdb",
			version:        1,
			key:            "v1|series|anchor|tvdb-415239",
			wantOK:         true,
			wantTarget:     "series-tvdb-415239",
			wantProvider:   contentid.ProviderTVDB,
			wantProviderID: "415239",
		},
		{
			name:           "movie imdb normalizes case",
			version:        1,
			key:            "v1|movie|anchor|imdb-tt33763941",
			wantOK:         true,
			wantTarget:     "movie-imdb-tt33763941",
			wantProvider:   contentid.ProviderIMDB,
			wantProviderID: "tt33763941",
		},
		{name: "version mismatch", version: 2, key: "v1|series|anchor|tvdb-415239"},
		{name: "title group", version: 1, key: "v1|series|diplomat|2023"},
		{name: "unknown provider", version: 1, key: "v1|series|anchor|anidb-123"},
		{name: "invalid numeric id", version: 1, key: "v1|series|anchor|tvdb-nope"},
		{name: "wrong shape", version: 1, key: "v1|series|anchor"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := parseAnchoredGroupIdentity(tt.version, tt.key)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v (identity = %+v)", ok, tt.wantOK, got)
			}
			if !tt.wantOK {
				return
			}
			if got.TargetContent != tt.wantTarget ||
				got.Provider != tt.wantProvider ||
				got.ProviderID != tt.wantProviderID {
				t.Fatalf(
					"identity = %+v, want target=%q provider=%q id=%q",
					got,
					tt.wantTarget,
					tt.wantProvider,
					tt.wantProviderID,
				)
			}
		})
	}
}

func TestAnchoredRepairAlongsideRenumberDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f := newIdentifyLockFixture(pool)
	source, tvdb, _ := insertRenumberTestSeries(t, pool, 610_000_000, "Source")
	target, other, _ := insertRenumberTestSeries(t, pool, 720_000_000, "Target")
	seedEpisodeRows(t, f, source, tvdb)
	folder := insertTestFolder(t, pool, "series")
	files := scanner.NewFileRepository(pool)
	prefix := t.TempDir()
	add := func(id string) int {
		t.Helper()
		root := prefix + "/" + id
		file, err := files.Upsert(ctx, models.MediaFile{
			ContentID: source, MediaFolderID: folder, FilePath: root + "/S01E01.mkv",
			FileSize: 1024, SeasonNumber: 1, EpisodeNumber: 1, BaseType: "series",
			ObservedRootPath: root, CanonicalRootPath: root,
			GroupKeyVersion: 1, ContentGroupKey: "v1|series|anchor|tvdb-" + id,
		})
		if err != nil {
			t.Fatal(err)
		}
		return file.ID
	}
	move := add(other)
	keep := add(tvdb)

	// Pause renumber on the second file while repair queues on the first.
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	if _, err := holder.Exec(ctx, `SELECT 1 FROM media_files WHERE id=$1 FOR UPDATE`, keep); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	go func() { done <- runConcurrentRefresh(ctx, f.service, source, tvdb, "renumber") }()
	refresh := waitForRelinkWaiter(t, ctx, pool, int(holder.Conn().PgConn().PID()))
	go func() {
		_, err := f.service.repairAnchoredIdentityMismatchesByFolderAndPathPrefix(ctx, folder, prefix)
		done <- err
	}()
	waitForRelinkWaiter(t, ctx, pool, refresh)
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(<-done, <-done); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int]string{move: target, keep: source} {
		file, err := files.GetByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if file.ContentID != want {
			t.Fatalf("file %d belongs to %q, want %q", id, file.ContentID, want)
		}
	}
}
