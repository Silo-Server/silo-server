package tv

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
)

// ratingReads is a pgx tracer that counts the reads of the ratings ahead. It
// holds each on its connection until wait is closed, as a slow database
// does, and fails each while fail is set.
type ratingReads struct {
	n    atomic.Int32
	wait atomic.Pointer[chan struct{}]
	fail atomic.Bool
}

func (r *ratingReads) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(data.SQL, "GROUP BY channel_id, rating") {
		return ctx
	}
	r.n.Add(1)
	if wait := r.wait.Load(); wait != nil {
		select {
		case <-*wait:
		case <-ctx.Done():
		}
	}
	if r.fail.Load() {
		failed, cancel := context.WithCancel(ctx)
		cancel()
		return failed
	}
	return ctx
}

func (r *ratingReads) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// ratedLineups is a lineup with one channel its guide rates PG and one it
// does not rate, read over few connections by profiles limited to PG.
type ratedLineups struct {
	*liveFixture
	reads          *ratingReads
	repo           *Repository
	projector      *Projector
	adult          access.Scope
	limited        []access.Scope
	rated, unrated string
}

func newRatedLineups(t *testing.T, limited int) *ratedLineups {
	t.Helper()
	f := &ratedLineups{liveFixture: newLiveFixture(t, true), reads: &ratingReads{}}
	f.adult = f.addProfile(t, "adult", false)
	for i := range limited {
		f.limited = append(f.limited, restricted(f.addProfile(t, fmt.Sprint("limited", i), false), "PG", false))
	}
	f.rated, f.unrated = f.addLive(t, "Rated", ""), f.addLive(t, "Unrated", "")
	f.onAir(t, f.rated, ProgramOriginXMLTV, "PG")
	config, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	config.MaxConns, config.ConnConfig.Tracer = 4, f.reads
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	f.repo = NewRepository(pool)
	f.projector = NewProjector(f.repo)
	f.projector.EnableLineupCache()
	return f
}

// lists are those of the two channels scope's lineup lists, read within limit.
func (f *ratedLineups) lists(t *testing.T, scope access.Scope, limit time.Duration) ([]string, error) {
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	channels, _, err := f.projector.VisibleChannels(ctx, scope, ChannelQuery{})
	return f.own(channels, f.rated, f.unrated), err
}

// age makes the ratings held old, and drops the lineups made of them.
func (f *ratedLineups) age(t *testing.T, old time.Duration) {
	t.Helper()
	held := f.repo.rated.held.Load()
	if held == nil {
		t.Fatal("no ratings are held")
	}
	f.repo.rated.held.Store(&ratedAhead{at: time.Now().Add(-old), rating: held.rating})
	f.projector.InvalidateLineups()
}

// TestLimitedProfilesShareOneReadOfTheRatingsDB: however many profiles with
// a limit ask at once while the ratings ahead are read, one read serves
// them all. Those who wait for it hold no connection, so a viewer without a
// limit is answered meanwhile; and with ratings a little old at hand nobody
// waits for a slow read.
func TestLimitedProfilesShareOneReadOfTheRatingsDB(t *testing.T) {
	f := newRatedLineups(t, 12)
	all := func() *sync.WaitGroup {
		asked, answered := &sync.WaitGroup{}, &sync.WaitGroup{}
		asked.Add(len(f.limited))
		for _, scope := range f.limited {
			answered.Go(func() {
				asked.Done()
				if got, err := f.lists(t, scope, 10*time.Second); err != nil || !slices.Equal(got, []string{f.rated}) {
					t.Errorf("a limited profile lists %v, %v; want the channel its guide rates", got, err)
				}
			})
		}
		asked.Wait()
		return answered
	}

	slow := make(chan struct{})
	f.reads.wait.Store(&slow)
	answered := all()
	if got, err := f.lists(t, f.adult, 5*time.Second); err != nil || len(got) != 2 {
		t.Errorf("while the ratings are read a viewer without a limit lists %v, %v; want both", got, err)
	}
	close(slow)
	answered.Wait()
	if n := f.reads.n.Swap(0); n != 1 {
		t.Errorf("with no ratings held %d reads for %d profiles; want one", n, len(f.limited))
	}

	slow = make(chan struct{})
	f.reads.wait.Store(&slow)
	f.age(t, 2*ratedAheadFresh)
	all().Wait()
	if n := f.reads.n.Load(); n != 1 {
		t.Errorf("with old ratings held %d reads for %d profiles; want one", n, len(f.limited))
	}
	close(slow)
}

// TestRatingsThatCannotBeReadDB: while the ratings ahead cannot be read, the
// last ones serve for a limited time. After it, and with none, a profile
// with a limit is told of the error and never shown a guess; one without
// is not affected, and the next read that succeeds ends it.
func TestRatingsThatCannotBeReadDB(t *testing.T) {
	f := newRatedLineups(t, 1)
	limited := f.limited[0]
	check := func(when string, want []string) {
		t.Helper()
		got, err := f.lists(t, limited, 10*time.Second)
		if !slices.Equal(got, want) || (err != nil) != (want == nil) {
			t.Errorf("%s: a limited profile lists %v, %v; want %v", when, got, err, want)
		}
		if got, err := f.lists(t, f.adult, 5*time.Second); err != nil || len(got) != 2 {
			t.Errorf("%s: a viewer without a limit lists %v, %v; want both", when, got, err)
		}
	}
	f.reads.fail.Store(true)
	check("none held", nil)
	f.reads.fail.Store(false)
	check("read", []string{f.rated})
	f.reads.fail.Store(true)
	f.age(t, 4*time.Minute)
	check("held for four minutes", []string{f.rated})
	f.age(t, 6*time.Minute)
	check("held for six minutes", nil)
	f.reads.fail.Store(false)
	check("read again", []string{f.rated})
}
