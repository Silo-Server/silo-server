package tv

import (
	"context"
	"errors"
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
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
)

// TestCachedLineupsAreEachProfilesOwnDB pins the lineup cache against the
// projection: a profile is only ever served a lineup built for it (a child
// granted nothing next to an adult, one profile under two rating ceilings),
// a cached lineup is served until the cache is told of a change, and the
// reads that decide access or what a connection is told read the database
// whatever the cache holds.
func TestCachedLineupsAreEachProfilesOwnDB(t *testing.T) {
	f := newProjectionFixture(t)
	f.projector.EnableLineupCache()
	ctx := context.Background()
	adult, child := f.addProfile(t, "cache-adult", false), f.addProfile(t, "cache-child", true)
	channel := f.addChannel(t, "Cached", true, "")
	f.exec(t, `UPDATE tv_channels SET content_rating = 'TV-MA' WHERE id = $1`, channel)
	lists := func(scope access.Scope) []string {
		t.Helper()
		channels, _, err := f.projector.VisibleChannels(ctx, scope, ChannelQuery{})
		if err != nil {
			t.Fatal(err)
		}
		return f.own(channels, channel)
	}
	if got := lists(adult); !slices.Equal(got, []string{channel}) {
		t.Fatalf("adult lists %v", got)
	}
	if got := lists(child); len(got) != 0 {
		t.Fatalf("a child granted nothing lists %v after an adult's read was cached", got)
	}
	limited := adult
	limited.MaxContentRating = "TV-14"
	if got := lists(limited); len(got) != 0 {
		t.Fatalf("the adult under a ceiling lists %v; its unlimited lineup was served", got)
	}

	if mark, err := f.projector.LineupMark(ctx, limited); err != nil || mark.Sees(channel) {
		t.Fatalf("a socket under the rating ceiling saw the adult's channel: %v", err)
	}

	// A second writer can commit to another channel while the first holds
	// its edit. The older transaction's later commit must still invalidate
	// the intermediate projection, even though its transaction id is lower.
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE tv_channels SET enabled = false WHERE id = $1`, channel); err != nil {
		t.Fatal(err)
	}
	editCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := f.pool.Exec(editCtx, `UPDATE tv_channels SET enabled = false WHERE id = $1`, f.channelID); err != nil {
		t.Fatal(err)
	}
	before, err := f.projector.LineupMark(ctx, adult)
	if err != nil || before.Sees(f.channelID) || !before.Sees(channel) {
		t.Fatalf("the first edit was uncommitted and the second committed: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := lists(adult); !slices.Equal(got, []string{channel}) {
		t.Fatalf("before the cache is told: %v; want the cached lineup", got)
	}
	mark, err := f.projector.LineupMark(ctx, adult)
	if err != nil || mark.Sees(channel) {
		t.Errorf("a connection's mark sees the channel turned off (%v): it must read the database", err)
	}
	if _, err := f.projector.CanTune(ctx, adult, channel, f.start); err == nil {
		t.Error("a tune of the channel turned off was allowed: it must read the database")
	}
	if !before.Sees(channel) {
		t.Error("the newer mark changed the old mark's visible channels")
	}
	f.projector.InvalidateLineups()
	if got := lists(adult); len(got) != 0 {
		t.Errorf("after the cache was told: %v; want the channel gone", got)
	}
}

// TestAnUnchangedLineupIsReadOnceDB pins what a lineup nobody edits costs
// once its time in the cache is up: a look at its generation. The base stays,
// and with it the index every events connection holds. A change whose cue was
// lost is still seen by then.
func TestAnUnchangedLineupIsReadOnceDB(t *testing.T) {
	// No other package's writes: any change of a channel is one of the lineup.
	t.Setenv("SILO_TEST_DATABASE_URL", dbtest.Own(t))
	f := newProjectionFixture(t)
	f.projector.EnableLineupCache()
	now := time.Now()
	f.projector.cache.now = func() time.Time { return now }
	base := func() *lineupBase {
		t.Helper()
		got, err := f.projector.sharedBase(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	first := base()
	now = now.Add(LineupCacheTTL)
	if base() != first {
		t.Fatal("an unchanged lineup was read again")
	}
	channel := f.addChannel(t, "Added without a cue", true, "")
	if base() != first {
		t.Error("the base was not kept for another period")
	}
	now = now.Add(LineupCacheTTL)
	changed := base()
	if _, there := changed.index[channel]; !there || changed == first {
		t.Error("a channel added without a cue is not seen once the lineup's time is up")
	}
}

// statementsWith counts the statements that hold text.
type statementsWith struct {
	text string
	n    atomic.Int32
}

func (s *statementsWith) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, s.text) {
		s.n.Add(1)
	}
	return ctx
}

func (s *statementsWith) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// tracedProjector is a projector with its cache on, over a pool of its own
// that counts the statements holding text.
func tracedProjector(t *testing.T, text string) (*Projector, *statementsWith) {
	t.Helper()
	config, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	counted := &statementsWith{text: text}
	config.ConnConfig.Tracer = counted
	pool, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	projector := NewProjector(NewRepository(pool))
	projector.EnableLineupCache()
	return projector, counted
}

// TestAMarkReadsNoChannelListDB pins what a favorite or a hidden collection
// costs once the profile's lineup is cached: it is decided on that lineup,
// not on every channel of the server read again. What changed since without a
// cue is still seen.
func TestAMarkReadsNoChannelListDB(t *testing.T) {
	// No other package's writes: any change of a channel is one of the lineup.
	t.Setenv("SILO_TEST_DATABASE_URL", dbtest.Own(t))
	f := newProjectionFixture(t)
	channel, gone := f.addChannel(t, "Marked", true, ""), f.addChannel(t, "Gone", true, "")
	collection := f.addCollection(t, "marked", channel)
	adult := f.addProfile(t, "marks", false)
	projector, channelLists := tracedProjector(t, "FROM tv_channels")
	ctx := t.Context()
	if _, err := projector.cachedLineup(ctx, adult); err != nil {
		t.Fatal(err)
	}
	warm := channelLists.n.Load()
	for _, on := range []bool{true, false} {
		if err := projector.SetFavorite(ctx, adult, channel, on); err != nil {
			t.Fatal(err)
		}
		projector.Drop(DropViews) // the write's own cue
		if err := projector.SetCollectionHidden(ctx, adult, collection, on); err != nil {
			t.Fatal(err)
		}
		projector.Drop(DropViews)
	}
	if n := channelLists.n.Load() - warm; warm == 0 || n != 0 {
		t.Errorf("four marks read the channel list %d times, after %d for the lineup; want none", n, warm)
	}
	f.exec(t, `UPDATE tv_channels SET enabled = false WHERE id = $1`, gone)
	if err := projector.SetFavorite(ctx, adult, gone, true); !errors.Is(err, ErrNotFound) {
		t.Errorf("marking a channel turned off without a cue: %v; want ErrNotFound", err)
	}
}

// TestPagesOfAColdLineupShareOneBuildDB pins that the guide, On Now, the
// guide window and a program, asked for at once with the cache cold, build
// the profile's lineup once between them: each takes it from the cache
// before opening its own snapshot.
func TestPagesOfAColdLineupShareOneBuildDB(t *testing.T) {
	f := newProjectionFixture(t)
	f.addChannel(t, "Shared", true, "")
	adult := f.addProfile(t, "cold", false)
	// The read of a profile a lineup build starts with.
	projector, reads := tracedProjector(t, "tv_profile_favorites")
	ctx := context.Background()
	start := make(chan struct{})
	var wg sync.WaitGroup
	window := GuideQuery{Limit: 10, From: f.start, To: f.start.Add(time.Hour)}
	for i := range 8 {
		wg.Go(func() {
			<-start
			var err error
			switch i % 4 {
			case 0:
				_, err = projector.GuidePage(ctx, adult, window)
			case 1:
				_, err = projector.OnNow(ctx, adult, OnNowQuery{Limit: 10, At: f.start})
			case 2:
				_, err = projector.GuideWindow(ctx, adult, nil, window.From, window.To)
			case 3:
				if _, err = projector.VisibleProgram(ctx, adult, "no-such-program"); errors.Is(err, ErrNotFound) {
					err = nil
				}
			}
			if err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	wg.Wait()
	if n := reads.n.Load(); n != 1 {
		t.Errorf("%d lineup builds for eight cold pages; want one", n)
	}
}
