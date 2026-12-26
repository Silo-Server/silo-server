package tv

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// probes is a store that keeps the channels each read of what is on air
// asked for, and whose every read fails, or with answers finds nothing.
type probes struct {
	mu      sync.Mutex
	asked   [][]string
	answers bool
}

func (q *probes) Query(_ context.Context, _ string, args ...any) (pgx.Rows, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if ids, ok := args[0].([]string); ok {
		q.asked = append(q.asked, slices.Clone(ids))
	}
	if q.answers {
		return noRows{}, nil
	}
	return failedRows{}, errProbe
}

// wholeReads is how many reads asked for n channels.
func (q *probes) wholeReads(n int) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	whole := 0
	for _, ids := range q.asked {
		if len(ids) == n {
			whole++
		}
	}
	return whole
}
func (q *probes) QueryRow(context.Context, string, ...any) pgx.Row { return nil }
func (q *probes) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errProbe
}
func (q *probes) Begin(context.Context) (pgx.Tx, error) { return nil, errProbe }

var errProbe = errors.New("the store is down")

// failedRows is the rows of a read that failed.
type failedRows struct{ pgx.Rows }

func (failedRows) Close()     {}
func (failedRows) Next() bool { return false }
func (failedRows) Err() error { return errProbe }

// noRows is the rows of a read that found nothing.
type noRows struct{ pgx.Rows }

func (noRows) Close()     {}
func (noRows) Next() bool { return false }
func (noRows) Err() error { return nil }

// readOnce asks base for what is on air at at, and waits for the read that
// asked starts, if any.
func readOnce(t *testing.T, p *Projector, base *lineupBase, at time.Time) {
	t.Helper()
	if _, err := p.onAirAt(t.Context(), base, at, nowWait); err != nil {
		t.Fatal(err)
	}
	base.now.mu.Lock()
	building := base.now.building
	base.now.mu.Unlock()
	if building != nil {
		<-building
	}
}

// TestANewBaseReadsWhatIsOnAirWholeWhenItIsDue pins the whole reads of a
// base that serves one search: the last snapshot a new base starts from
// has its whole read due as a base's own has, ten minutes on or two after
// a cue, so searches spaced past the cache's life still see a program
// renamed in place.
func TestANewBaseReadsWhatIsOnAirWholeWhenItIsDue(t *testing.T) {
	at := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	on := nowEntry{title: "On", origin: ProgramOriginXMLTV, end: at.Add(time.Hour).UnixMicro(), change: at.Add(time.Hour).Unix()}
	ids := []string{"a", "b"}
	for _, tc := range []struct {
		name  string
		since time.Duration
		cue   bool
		whole bool
	}{
		{"within ten minutes", 5 * time.Minute, false, false},
		{"ten minutes on", nowFullEvery, false, true},
		{"two minutes after a cue", nowFullAfterCue, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &probes{}
			p := &Projector{repo: &Repository{db: store}}
			p.lastNow.Store(newNowSnapshot(&lineupBase{}, at, at, ids, []nowEntry{on, on}))
			if tc.cue {
				p.Drop(DropAnswers)
			}
			base := &lineupBase{channels: []Channel{{ID: "a"}, {ID: "b"}}}
			readOnce(t, p, base, at.Add(tc.since))
			if whole := slices.ContainsFunc(store.asked, func(ids []string) bool { return len(ids) == 2 }); whole != tc.whole {
				t.Errorf("a new base %v on: read whole %v (reads %v), want %v", tc.since, whole, store.asked, tc.whole)
			}
		})
	}
}

// TestACueOutlivesAWholeReadThatFailed pins the cue a whole read answers:
// a read that fails leaves it to the next search, which reads whole again.
func TestACueOutlivesAWholeReadThatFailed(t *testing.T) {
	at := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	on := nowEntry{title: "On", origin: ProgramOriginXMLTV, end: at.Add(time.Hour).UnixMicro(), change: at.Add(time.Hour).Unix()}
	store := &probes{}
	p := &Projector{repo: &Repository{db: store}}
	base := &lineupBase{channels: []Channel{{ID: "a"}}}
	base.now.snap = newNowSnapshot(base, at, at, []string{"a"}, []nowEntry{on})
	p.Drop(DropAnswers)
	readOnce(t, p, base, at.Add(nowFullAfterCue))
	readOnce(t, p, base, at.Add(nowFullAfterCue+time.Second))
	if got := store.wholeReads(1); got != 2 {
		t.Errorf("a whole read after the cue failed, then the next search: %d whole reads, want 2", got)
	}
}

// TestASnapshotKeepsNoBaseAlive pins what the last snapshot holds on to:
// once the cache lets a base go, the snapshot a new base starts from does
// not keep it, nor its channels and indexes, alive.
func TestASnapshotKeepsNoBaseAlive(t *testing.T) {
	at := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	snap, gone := func() (*nowSnapshot, weak.Pointer[lineupBase]) {
		base := &lineupBase{channels: make([]Channel, 1000)}
		return newNowSnapshot(base, at, at, []string{"a"}, []nowEntry{{}}), weak.Make(base)
	}()
	runtime.GC()
	if gone.Value() != nil {
		t.Error("the snapshot keeps the base it was read for alive")
	}
	runtime.KeepAlive(snap)
}

// TestKeptProgramRankingsCountInTheBudget pins the rankings a search by
// program keeps: they count in the base's cost as its name rankings do, so
// the cache holds them within its budget, and lets them go before the base.
func TestKeptProgramRankingsCountInTheBudget(t *testing.T) {
	at := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	base := searchableBase(5000)
	base.searchIndex()
	base.groupIndex()
	ids := make([]string, len(base.channels))
	entries := make([]nowEntry, len(base.channels))
	for i := range base.channels {
		ids[i] = base.channels[i].ID
		entries[i] = nowEntry{title: "Morning News " + ids[i], origin: ProgramOriginXMLTV, end: at.Add(time.Hour).UnixMicro(), change: at.Add(time.Hour).Unix()}
	}
	base.now.mu.Lock()
	base.now.keep(newNowSnapshot(base, at, at, ids, entries))
	base.now.mu.Unlock()
	view := buildView(viewer{profileID: "v"}, base, nil).cost()
	budget := base.cost() + 20*view + 10_000 // room for no ranking (each about 20 kB)
	c := newLineupCache(time.Minute, budgetOf(budget))
	if got, _ := c.base(t.Context(), false, func(*lineupBase) (*lineupBase, error) { return base, nil }); got != base {
		t.Fatal("the base was not answered")
	}
	var l lineup
	for i := range 20 {
		key := strconv.Itoa(i)
		l, _ = c.get(t.Context(), key, func() (lineup, error) { return buildView(viewer{profileID: key}, base, nil), nil })
	}
	p := &Projector{repo: &Repository{db: &probes{}}}
	before := base.cost()
	for _, search := range []string{"morning", "news", "mor", "new", "ws", "rn", "morning news"} {
		if _, err := p.withNow(t.Context(), l, ChannelQuery{Search: search}, at); err != nil {
			t.Fatal(err)
		}
	}
	held := base.now.snap.index.recentBytes.Load()
	if base.cost() < before+int(held) {
		t.Errorf("program rankings hold %d bytes the base's cost leaves out", held)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.recountLocked()
	if len(c.entries) != 20 || c.bytes+c.baseBytes > budget {
		t.Errorf("after searches by program: %d of 20 views, %d bytes of %d", len(c.entries), c.bytes+c.baseBytes, budget)
	}
}

// TestAProfilesOwnBaseLeavesTheSharedSnapshotItsCue pins a cue against
// every snapshot it makes stale: a profile's own base read whole after it
// does not spare the shared base its whole read.
func TestAProfilesOwnBaseLeavesTheSharedSnapshotItsCue(t *testing.T) {
	at := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	on := nowEntry{title: "On", origin: ProgramOriginXMLTV, end: at.Add(time.Hour).UnixMicro(), change: at.Add(time.Hour).Unix()}
	ids := []string{"a", "b"}
	store := &probes{answers: true}
	p := &Projector{repo: &Repository{db: store}}
	shared := &lineupBase{channels: []Channel{{ID: "a"}, {ID: "b"}}, shared: true}
	own := &lineupBase{channels: []Channel{{ID: "a"}, {ID: "b"}}}
	for _, base := range []*lineupBase{shared, own} {
		base.now.mu.Lock()
		base.now.keep(newNowSnapshot(base, at, at, ids, []nowEntry{on, on}))
		base.now.mu.Unlock()
	}
	p.Drop(DropAnswers)
	later := at.Add(nowFullAfterCue)
	readOnce(t, p, own, later)
	readOnce(t, p, shared, later)
	if got := store.wholeReads(len(ids)); got != 2 {
		t.Errorf("after a cue, the profile's own base then the shared one: %d whole reads, want 2", got)
	}
}
