package handlers

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/epg"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// roundServer is one API server's guide part. Its refreshes record what they
// read as a refresh that worked does; while hold is set, each first says it
// has begun and waits.
type roundServer struct {
	t     *testing.T
	pool  *pgxpool.Pool
	task  *TVGuideRefreshTask
	begun chan string
	hold  chan struct{}

	mu   sync.Mutex
	read []string
}

func newRoundServer(t *testing.T, dsn string, now func() time.Time) *roundServer {
	t.Helper()
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	cipher, err := secret.New(bytes.Repeat([]byte{5}, secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	jobs := livetv.NewMemoryJobs(context.Background())
	t.Cleanup(func() { _ = jobs.Close(context.Background()) })
	s := &roundServer{t: t, pool: pool}
	s.task = &TVGuideRefreshTask{Guide: &TVLiveGuide{Store: epg.NewStore(pool, cipher), Refresher: s, Jobs: jobs},
		Enabled: func(context.Context) (bool, error) { return true, nil }, Now: now}
	return s
}

func (s *roundServer) Refresh(ctx context.Context, id string, _ bool) (livetv.PublishResult, error) {
	s.mu.Lock()
	s.read = append(s.read, id)
	s.mu.Unlock()
	if s.hold != nil {
		s.begun <- id
		select {
		case <-s.hold:
		case <-ctx.Done():
			return livetv.PublishResult{}, ctx.Err()
		}
	}
	_, err := s.pool.Exec(ctx, `UPDATE tv_epg_sources SET status = 'ok', last_refresh_at = $2, last_success_at = $2 WHERE id = $1`, id, s.task.Now())
	return livetv.PublishResult{}, err
}

// took answers the guides read since the last call.
func (s *roundServer) took() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	read := s.read
	s.read = nil
	return read
}

// round runs one firing of the scheduled refresh.
func (s *roundServer) round() {
	s.t.Helper()
	if err := s.task.Execute(s.t.Context(), &taskResult{}); err != nil {
		s.t.Fatal(err)
	}
}

// TestOneServerRunsTheGuideRoundDB fires the scheduled refresh on two servers
// while a round lasts longer than the minute between firings: the second reads
// nothing, a guide an administrator refreshed there meanwhile is not read
// again, and once the round ends, or the server running it loses its claim,
// the next firing runs on either.
func TestOneServerRunsTheGuideRoundDB(t *testing.T) {
	dsn := dbtest.Own(t)
	var clock sync.Mutex
	at := time.Now()
	now := func() time.Time { clock.Lock(); defer clock.Unlock(); return at }
	later := func() { clock.Lock(); defer clock.Unlock(); at = at.Add(livetv.DefaultGuideRefresh + time.Hour) }
	one, two := newRoundServer(t, dsn, now), newRoundServer(t, dsn, now)
	var guides []string
	for i := range 3 {
		source, err := one.task.Guide.CreateGuideSource(t.Context(), livetv.GuideSourceEdit{Name: new(fmt.Sprintf("guide %d", i)), Enabled: new(true),
			Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "guide.xml"}}})
		if err != nil {
			t.Fatal(err)
		}
		guides = append(guides, source.ID)
	}
	slices.Sort(guides) // the order a round reads them in
	// begin starts a round on one and answers once it reads its first guide.
	begin := func() (ended chan error) {
		one.begun, one.hold, ended = make(chan string, len(guides)), make(chan struct{}), make(chan error, 1)
		go func() { ended <- one.task.Execute(t.Context(), &taskResult{}) }()
		select {
		case <-one.begun:
		case err := <-ended:
			t.Fatalf("the round ended before it read a guide: %v", err)
		}
		return ended
	}

	ended := begin()
	two.round()
	if read := two.took(); len(read) != 0 {
		t.Errorf("a second server read %q while the first runs the round", read)
	}
	job, err := two.task.Guide.RefreshGuideSource(t.Context(), guides[1])
	if err == nil {
		_, err = waitForJob(t.Context(), two.task.Guide.Jobs, job.ID)
	}
	if err != nil {
		t.Fatal(err)
	}
	two.took()
	close(one.hold)
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	if read, want := one.took(), []string{guides[0], guides[2]}; !slices.Equal(read, want) {
		t.Errorf("the round read %q, want %q: the other was refreshed meanwhile", read, want)
	}

	later()
	two.round()
	if read := two.took(); !slices.Equal(read, guides) {
		t.Errorf("after the round the second server read %q, want %q", read, guides)
	}

	later()
	ended = begin()
	if tag, err := two.pool.Exec(t.Context(), `SELECT pg_terminate_backend(pid) FROM pg_locks
		WHERE locktype = 'advisory' AND granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("%d claims ended, %v; want the round's own", tag.RowsAffected(), err)
	}
	two.round()
	if read := two.took(); !slices.Equal(read, guides) {
		t.Errorf("after the first server lost its claim the second read %q, want %q", read, guides)
	}
	close(one.hold)
	if err := <-ended; err == nil {
		t.Error("a round that lost its claim says it finished")
	}
	if read := one.took(); !slices.Equal(read, guides[:1]) {
		t.Errorf("a server without the claim read %q, want no more than %q", read, guides[:1])
	}
}
