package userdb

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// What a batch writes outside the file comes last: by then nothing but the commit can
// fail, and when that write itself fails, the file stays as it was.
func TestWatchedBatchWritesTheRestLast(t *testing.T) {
	store := NewSQLiteUserStore(newSchemaDB(t))
	mark := func(resolve userstore.ResolveUnwatched, also userstore.AlsoWrite) error {
		_, err := store.ApplyWatchedBatch(t.Context(), "p", []userstore.MarkWatchedTarget{{MediaItemID: "movie", DurationSeconds: 60}},
			[]userstore.WatchHistoryEntry{{ID: "play", ProfileID: "p", MediaItemID: "movie", WatchedAt: time.Now().UTC().Format(time.RFC3339), Completed: true, Source: userstore.WatchHistorySourceManual}},
			resolve, time.Now(), also)
		return err
	}
	wrote := 0
	write := func(err error) userstore.AlsoWrite {
		return func(_ context.Context, tx pgx.Tx) error {
			wrote++
			if tx != nil {
				t.Error("a SQLite store passed a PostgreSQL transaction")
			}
			return err
		}
	}
	refused := errors.New("refused")
	if err := mark(func(userstore.WatchedItemReader) ([]string, error) { return nil, refused }, write(nil)); !errors.Is(err, refused) || wrote != 0 {
		t.Errorf("a refused batch = %v after %d other writes, want none", err, wrote)
	}
	if err := mark(nil, write(refused)); !errors.Is(err, refused) {
		t.Errorf("a batch whose other write failed = %v", err)
	}
	if progress, err := store.GetProgress(t.Context(), "p", "movie"); err != nil || progress != nil {
		t.Errorf("after failed batches, the movie = %+v, %v; want it unmarked", progress, err)
	}
	if err := mark(nil, write(nil)); err != nil {
		t.Fatal(err)
	}
	if progress, err := store.GetProgress(t.Context(), "p", "movie"); err != nil || progress == nil || !progress.Completed {
		t.Errorf("the movie = %+v, %v; want it watched", progress, err)
	}
}
