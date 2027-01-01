package metadata

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	scannerrepo "github.com/Silo-Server/silo-server/internal/scanner"
)

// cancelDuringClaim ends a scan's context as its claim asks for a connection, or
// as the claim's statement is sent.
type cancelDuringClaim struct{ onAcquire, onQuery context.CancelFunc }

func (c *cancelDuringClaim) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	if c.onAcquire != nil {
		c.onAcquire()
	}
	return ctx
}

func (*cancelDuringClaim) TraceAcquireEnd(context.Context, *pgxpool.Pool, pgxpool.TraceAcquireEndData) {
}

func (c *cancelDuringClaim) TraceQueryStart(ctx context.Context, _ *pgx.Conn, query pgx.TraceQueryStartData) context.Context {
	if c.onQuery != nil && strings.Contains(query.SQL, "SKIP LOCKED") {
		c.onQuery()
	}
	return ctx
}

func (*cancelDuringClaim) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A scan is canceled when the server stops or an admin ends it. A claim under
// way at that moment must still report the rows it leased: the worker gives
// back only what it knows of, and the rest waits two hours. A claim that still
// waits for a connection must take nothing: the titles would count as tried, and
// the scan that follows would skip them.
func TestCanceledScanLearnsWhatItClaimedDB(t *testing.T) {
	during := &cancelDuringClaim{}
	pool := smallPool(t, 1, during) // A claim must not hold one while it asks for another.
	movies := NewMovieMatchQueueRepository(pool, scannerrepo.NewFileRepository(pool))
	series := NewSeriesRootMatchQueueRepository(pool)

	for _, queue := range []struct {
		folderType, baseType, enqueue string
		claim                         func(ctx context.Context, folderID int, path string) (tokens []string, err error)
		release                       func(ctx context.Context, token string) (int, error)
	}{
		{"movies", "movie",
			`INSERT INTO movie_match_queue (media_file_id, media_folder_id) SELECT id, media_folder_id FROM file`,
			func(ctx context.Context, folderID int, path string) (tokens []string, err error) {
				jobs, err := movies.ClaimByFolderAndPathPrefix(ctx, folderID, path, 4, time.Now().Add(time.Minute))
				for _, job := range jobs {
					tokens = append(tokens, job.LeaseToken)
				}
				return tokens, err
			}, movies.ReleaseLease},
		{"series", "series",
			`INSERT INTO series_root_match_queue (media_folder_id, observed_root_path) SELECT media_folder_id, observed_root_path FROM file`,
			func(ctx context.Context, folderID int, path string) (tokens []string, err error) {
				jobs, err := series.ClaimByFolderAndPathPrefix(ctx, folderID, path, 4, time.Now().Add(time.Minute))
				for _, job := range jobs {
					tokens = append(tokens, job.LeaseToken)
				}
				return tokens, err
			}, series.ReleaseLease},
	} {
		t.Run(queue.folderType, func(t *testing.T) {
			folderID := insertTestFolder(t, pool, queue.folderType)
			root := fmt.Sprintf("/test/canceled-claim-%d", folderID)
			if _, err := pool.Exec(t.Context(), `WITH file AS (
					INSERT INTO media_files (media_folder_id, file_path, observed_root_path, canonical_root_path, base_type, file_size)
					VALUES ($1, $2 || '/Title/Title.mkv', $2 || '/Title', $2 || '/Title', $3, 1)
					RETURNING id, media_folder_id, observed_root_path
				) `+queue.enqueue, folderID, root, queue.baseType); err != nil {
				t.Fatalf("seed queue: %v", err)
			}
			waiting, cancelWaiting := context.WithCancel(t.Context())
			defer cancelWaiting()
			during.onAcquire = cancelWaiting
			tokens, err := queue.claim(waiting, folderID, root)
			during.onAcquire = nil
			if err == nil || waiting.Err() == nil {
				t.Fatalf("a scan canceled while it waited for a connection still claimed %d jobs", len(tokens))
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			during.onQuery = cancel
			defer func() { during.onQuery = nil }()
			tokens, err = queue.claim(ctx, folderID, root)
			if err != nil || len(tokens) != 1 || ctx.Err() == nil {
				t.Fatalf("claimed %d jobs while the scan was canceled (%v), want the one it leased: %v", len(tokens), ctx.Err(), err)
			}
			if tokens, err := queue.claim(ctx, folderID, root); err == nil {
				t.Fatalf("a scan canceled before still claimed: %d jobs", len(tokens))
			}
			if n, err := queue.release(t.Context(), tokens[0]); err != nil || n != 1 {
				t.Fatalf("gave back %d jobs, want the one claimed: %v", n, err)
			}
			if tokens, err := queue.claim(t.Context(), folderID, root); err != nil || len(tokens) != 1 {
				t.Fatalf("claimed %d jobs after one was given back, want it: %v", len(tokens), err)
			}
		})
	}
}
