package downloads

import (
	"context"
	"errors"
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

// A monitor sync registers its episodes in a transaction of their own while it
// holds the quota lock. That has to work on a pool of one connection too.
func TestPreparedMonitorSyncFinishesOnAOneConnectionPoolDB(t *testing.T) {
	fx := seedMonitorFixture(t, 0, false)
	t.Cleanup(func() {
		_, _ = fx.pool.Exec(context.Background(), `DELETE FROM download_artifacts WHERE media_file_id = $1`, fx.fileID)
	})
	pool := serverPool(t, fx.managedFixture, 1, nil)
	svc := quotaTestService(pool, 10)
	svc.SetSubscriptions(NewSubscriptionRepository(pool))
	it := managedItem{file: fx.files.file(fx.episodes[0]), contentID: fx.seriesID, episodeID: fx.episodes[0]}
	plan := monitorPlan{items: []managedItem{it}, decisions: map[ManagedEntryKey]QualityDecision{managedItemKey(it): preparedDecision(Quality5Mbps, 5000)}, prepared: true}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	rows, err := svc.registerMonitorPlan(ctx, fx.monitor, plan, func(register func(*Subscription, pgx.Tx) error) error {
		return svc.subRepo.WithLocked(ctx, fx.userID, fx.profileA, fx.deviceA, fx.monitor.ID, register)
	})
	if err != nil || len(rows) != 1 {
		t.Fatalf("monitor sync registered %d episodes (%v), want 1", len(rows), err)
	}
}

// While one start holds the quota lock, the pool stays free for everything
// else. The starts that wait, for this server's limit, for the user's other
// start or for another server, hold no connection either, stop when their
// request is canceled, and leave the lock usable.
func TestQuotaLockHoldersAndWaitersLeaveThePoolFreeDB(t *testing.T) {
	f := seedManagedFixture(t)
	const otherUser, remoteUser = -1, -2 // the lock needs no account
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	// Another server holds remoteUser's lock.
	remote := NewRepository(serverPool(t, f, 2, nil))
	remoteHeld, releaseRemote := make(chan struct{}), make(chan struct{})
	remoteDone := make(chan error, 1)
	go func() {
		remoteDone <- remote.WithUserQuotaLock(ctx, remoteUser, func(context.Context) error {
			close(remoteHeld)
			<-releaseRemote
			return nil
		})
	}()
	defer func() {
		close(releaseRemote)
		if err := <-remoteDone; err != nil {
			t.Errorf("the other server's start: %v", err)
		}
	}()
	select {
	case <-remoteHeld:
	case <-ctx.Done():
		t.Fatal("the other server did not get the lock")
	}

	tried := make(chan struct{}, 1000)
	pool := serverPool(t, f, 1, func() { tried <- struct{}{} }) // one holder at a time
	repo := NewRepository(pool)
	poolIsFree := func(when string) {
		t.Helper()
		pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := pool.Ping(pingCtx); err != nil {
			t.Fatalf("%s: no connection left for others: %v", when, err)
		}
	}
	wait := func(userID int) (stop context.CancelFunc, result chan error) {
		waitCtx, stop := context.WithCancel(ctx)
		result = make(chan error, 1)
		go func() {
			result <- repo.WithUserQuotaLock(waitCtx, userID, func(context.Context) error {
				return errors.New("ran without the lock")
			})
		}()
		return stop, result
	}
	stopped := func(who string, stop context.CancelFunc, result chan error) {
		t.Helper()
		stop()
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("%s: canceled wait returned %v, want context.Canceled", who, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: still waiting after its request was canceled", who)
		}
	}

	// Waiting for another server: several tries, none of them keeping a
	// connection.
	stopRemote, remoteResult := wait(remoteUser)
	for range 3 {
		select {
		case <-tried:
		case <-ctx.Done():
			t.Fatal("the wait for another server's lock stopped trying")
		}
	}
	poolIsFree("waiting for another server")

	// That wait gives its place back between tries, so this start gets the only
	// one.
	err := repo.WithUserQuotaLock(ctx, f.userID, func(context.Context) error {
		poolIsFree("holding the lock")
		stopSame, sameResult := wait(f.userID)
		stopOther, otherResult := wait(otherUser)
		// Time for a start that wrongly got past the limit to run.
		select {
		case err := <-sameResult:
			t.Errorf("the same user's second start did not wait: %v", err)
		case err := <-otherResult:
			t.Errorf("another user's start did not wait for the limit: %v", err)
		case <-time.After(150 * time.Millisecond):
		}
		poolIsFree("holding the lock with starts waiting")
		stopped("the same user's second start", stopSame, sameResult)
		stopped("another user's start", stopOther, otherResult)
		return nil
	})
	if err != nil {
		t.Fatalf("holding the lock: %v", err)
	}
	stopped("the start waiting for another server", stopRemote, remoteResult)

	// Nothing the canceled starts held is left behind.
	for _, userID := range []int{f.userID, otherUser, f.userID} {
		if err := repo.WithUserQuotaLock(ctx, userID, func(ctx context.Context) error { return pool.Ping(ctx) }); err != nil {
			t.Fatalf("a start after the canceled ones: %v", err)
		}
	}
}
