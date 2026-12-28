package downloads

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// serverPool returns a pool of size connections to f's database, as another
// server would have, with the first one open so that a test's deadline does not
// cover connecting. onLockTry, when set, is called after each statement that
// tries an advisory lock.
func serverPool(t *testing.T, f managedFixture, size int32, onLockTry func()) *pgxpool.Pool {
	t.Helper()
	cfg := f.pool.Config()
	cfg.MaxConns = size
	if onLockTry != nil {
		cfg.ConnConfig.Tracer = lockTryTracer(onLockTry)
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
	return pool
}

type lockTryTracer func()

type lockTryKey struct{}

func (lockTryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, lockTryKey{}, strings.Contains(data.SQL, "pg_try_advisory"))
}

func (tried lockTryTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if isTry, _ := ctx.Value(lockTryKey{}).(bool); isTry {
		tried()
	}
}

// quotaTestService returns a server's download service on pool, with a limit
// of maxConcurrent active downloads per user, 0 for none.
func quotaTestService(pool *pgxpool.Pool, maxConcurrent int) *Service {
	repo := NewRepository(pool)
	svc := NewService(repo, nil, NewQuantityLimiter(repo, maxConcurrent, 0, 0), nil, nil, nil, nil, nil, nil, &config.DownloadConfig{Enabled: true})
	svc.SetArtifactManager(NewArtifactManager(
		NewArtifactRepository(pool), repo, nil, stubQuotaPreparer{}, "quota-lock-test",
		func() *config.Config { return nil }, nil,
	))
	return svc
}

func preparedDecision(quality string, kbps int) QualityDecision {
	return QualityDecision{
		RequestedQuality: quality, EffectiveQuality: quality, DeliveryFormat: FormatTranscode,
		TargetBitrateKbps: kbps, RequiresArtifact: true,
		PrepareTarget: playback.PrepareTarget{Container: "mp4", CodecVideo: "h264", CodecAudio: "aac", TargetBitrateKbps: kbps},
	}
}

// Downloads that more users start at once than the pool has connections all
// finish. A start that held a pooled connection for its lock while its reads
// and writes asked the pool for another would wait forever once every
// connection was such a lock.
func TestDownloadStartsFinishOnASmallPoolDB(t *testing.T) {
	const users = 12
	for _, size := range []int32{1, 8} { // one start at a time, and two
		t.Run(strconv.Itoa(int(size)), func(t *testing.T) {
			f := seedManagedFixture(t)
			t.Cleanup(func() {
				_, _ = f.pool.Exec(context.Background(), `DELETE FROM download_artifacts WHERE media_file_id = $1`, f.fileID)
			})
			file := &models.MediaFile{ID: f.fileID, ContentID: f.contentID, FileSize: 1024}
			userIDs := make([]int, users)
			for i := range userIDs {
				if err := f.pool.QueryRow(t.Context(), `INSERT INTO users (username, role, download_allowed) VALUES ($1, 'user', true) RETURNING id`,
					fmt.Sprintf("dl-pool-%d-%s", i, f.contentID)).Scan(&userIDs[i]); err != nil {
					t.Fatal(err)
				}
				if _, err := f.pool.Exec(t.Context(), `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'A')`,
					fmt.Sprintf("dl-pool-%d", userIDs[i]), userIDs[i]); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() {
				_, _ = f.pool.Exec(context.Background(), `DELETE FROM users WHERE id = ANY($1)`, userIDs)
			})

			svc := quotaTestService(serverPool(t, f, size, nil), 10)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			start := make(chan struct{})
			var starts sync.WaitGroup
			for _, userID := range userIDs {
				starts.Go(func() {
					<-start
					web := CreateRequest{Quality: Quality5Mbps}
					device := CreateRequest{Quality: Quality5Mbps, ProfileID: fmt.Sprintf("dl-pool-%d", userID), DeviceID: "phone"}
					for _, step := range []struct {
						name     string
						req      CreateRequest
						decision QualityDecision
					}{
						{"web download", web, preparedDecision(Quality5Mbps, 5000)},
						{"device download", device, preparedDecision(Quality5Mbps, 5000)},
						{"device replacement", device, preparedDecision(Quality2Mbps, 2000)},
					} {
						if _, err := svc.createArtifactDownload(ctx, userID, step.req, file, step.decision); err != nil {
							t.Errorf("%s: %v", step.name, err)
							return
						}
					}
				})
			}
			close(start)
			starts.Wait()
			var preparing int
			if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM downloads WHERE user_id = ANY($1) AND status = 'preparing'`, userIDs).Scan(&preparing); err != nil || preparing != 2*users {
				t.Errorf("%d downloads preparing (%v), want %d", preparing, err, 2*users)
			}
		})
	}
}
