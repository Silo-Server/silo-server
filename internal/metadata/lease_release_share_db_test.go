package metadata

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/models"
)

// releaseNeedsConnection gives leases back over pool, as the real queues do.
type releaseNeedsConnection struct {
	pool *pgxpool.Pool
	err  error
}

func (q *releaseNeedsConnection) ReleaseLease(ctx context.Context, _ string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	conn, err := q.pool.Acquire(ctx)
	if err == nil {
		conn.Release()
	}
	q.err = err
	return 0, err
}

type releaseMovies struct {
	MovieFileClaimer
	*releaseNeedsConnection
}

type releaseSeries struct {
	SeriesRootClaimer
	*releaseNeedsConnection
}

func (q releaseMovies) ReleaseLease(ctx context.Context, token string) (int, error) {
	return q.releaseNeedsConnection.ReleaseLease(ctx, token)
}

func (q releaseSeries) ReleaseLease(ctx context.Context, token string) (int, error) {
	return q.releaseNeedsConnection.ReleaseLease(ctx, token)
}

// A canceled scan gives its titles back within the share of connections scans
// may use. The others are for the people browsing.
func TestCanceledScanReleasesLeasesWithinItsShareDB(t *testing.T) {
	cfg := chainBuiltinTestPool(t).Config()
	pool, err := database.NewPool(t.Context(), config.DatabaseConfig{URL: cfg.ConnString(), MaxConnections: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	scan, cancel := context.WithCancel(database.WithBackgroundShare(t.Context()))
	for range 3 {
		conn, err := pool.Acquire(scan)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Release)
	}
	cancel()
	queue := &releaseNeedsConnection{pool: pool}
	worker := &MatchWorker{movieClaimer: releaseMovies{releaseNeedsConnection: queue}, seriesClaimer: releaseSeries{releaseNeedsConnection: queue}}
	for name, release := range map[string]func(){
		"movies": func() { worker.releaseMovieLeases(scan, []models.MovieMatchJob{{LeaseToken: "lease"}}) },
		"series": func() { worker.releaseSeriesLeases(scan, []models.SeriesRootMatchJob{{LeaseToken: "lease"}}) },
	} {
		queue.err = nil
		if release(); !errors.Is(queue.err, context.DeadlineExceeded) {
			t.Errorf("%s: a canceled scan took a connection beyond its share: %v", name, queue.err)
		}
	}
}
