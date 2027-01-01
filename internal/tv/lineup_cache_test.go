package tv

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	evt "github.com/Silo-Server/silo-server/internal/events"
)

// lineupOfSize is a view that sees n channels of a base it does not count.
func lineupOfSize(n int, revision string) lineup {
	return lineup{revision: revision, seen: make([]int32, n)}
}

// budgetOf is a cache budget of n bytes.
func budgetOf(n int) func() int { return func() int { return n } }

// TestLineupCacheBuildsOnceAndForgets pins the cache's rules: requests that
// ask for one lineup while it is built share the build; a lineup is served
// until it is invalidated or its time is up; one built while the cache was
// invalidated is answered and not kept; and the channels all lineups hold
// stay under the bound, the least recently read going first.
func TestLineupCacheBuildsOnceAndForgets(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	// a and b of 10 channels and c of 40 fit; a fourth lineup does not.
	budget := lineupOfSize(10, "").cost()*2 + lineupOfSize(40, "").cost() + 50
	c := newLineupCache(time.Minute, budgetOf(budget))
	c.now = func() time.Time { return now }

	var builds atomic.Int32
	release := make(chan struct{})
	load := func() (lineup, error) {
		builds.Add(1)
		<-release
		return lineupOfSize(10, "r1"), nil
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if l, err := c.get(t.Context(), "a", load); err != nil || l.revision != "r1" {
				t.Errorf("shared build answered %q, %v", l.revision, err)
			}
		})
	}
	// Let the eight queue on the one build before it ends.
	for {
		c.mu.Lock()
		_, building := c.loading["a"]
		c.mu.Unlock()
		if building {
			break
		}
	}
	close(release)
	wg.Wait()
	// Those that came while it was built waited for it, and those after it
	// found it stored, in the same step that ended the build.
	if n := builds.Load(); n != 1 {
		t.Fatalf("%d builds for eight requests", n)
	}
	builds.Store(0)
	fresh := func(revision string) func() (lineup, error) {
		return func() (lineup, error) { builds.Add(1); return lineupOfSize(10, revision), nil }
	}
	if l, _ := c.get(t.Context(), "a", fresh("r2")); l.revision != "r1" || builds.Load() != 0 {
		t.Fatalf("a cached lineup was built again: %q", l.revision)
	}
	c.invalidate()
	if l, _ := c.get(t.Context(), "a", fresh("r2")); l.revision != "r2" {
		t.Fatalf("after invalidation answered %q, want a new build", l.revision)
	}
	now = now.Add(2 * time.Minute)
	if l, _ := c.get(t.Context(), "a", fresh("r3")); l.revision != "r3" {
		t.Fatalf("past its time answered %q, want a new build", l.revision)
	}

	// A build the cache is told of a change during is answered, not kept.
	if l, _ := c.get(t.Context(), "b", func() (lineup, error) { c.invalidate(); return lineupOfSize(10, "stale"), nil }); l.revision != "stale" {
		t.Fatalf("answered %q", l.revision)
	}
	if l, _ := c.get(t.Context(), "b", fresh("b2")); l.revision != "b2" {
		t.Fatalf("a lineup built across an invalidation was kept: %q", l.revision)
	}

	// The bound leaves room for two lineups of 40 channels once a and b
	// are gone, the least recently read going first.
	for _, key := range []string{"c", "d"} {
		_, _ = c.get(t.Context(), key, func() (lineup, error) { return lineupOfSize(40, key), nil })
	}
	_, _ = c.get(t.Context(), "c", fresh("c-again")) // c is now the most recently read
	_, _ = c.get(t.Context(), "e", func() (lineup, error) { return lineupOfSize(40, "e"), nil })
	c.mu.Lock()
	_, hasC := c.entries["c"]
	_, hasD := c.entries["d"]
	held := c.bytes
	c.mu.Unlock()
	if held > budget || !hasC || hasD {
		t.Errorf("held %d bytes, c kept %t, d kept %t; want under the bound with the least recently read gone", held, hasC, hasD)
	}
	if _, err := c.get(t.Context(), "huge", func() (lineup, error) { return lineupOfSize(budget, "huge"), nil }); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	_, hasHuge := c.entries["huge"]
	c.mu.Unlock()
	if hasHuge {
		t.Error("a lineup larger than the bound was kept")
	}
}

// cueHub delivers what a test sends it, as the hub of the server source.
type cueHub struct {
	envelopes chan evt.Envelope
	dropped   chan struct{}
	source    string
}

func (h *cueHub) SourceID() string { return h.source }

func (h *cueHub) SubscribeNotifyDrops(...evt.EventChannel) (<-chan evt.Envelope, <-chan struct{}, func()) {
	return h.envelopes, h.dropped, func() {}
}

// recordingHub keeps what Events publishes.
type recordingHub struct{ published int }

func (h *recordingHub) PublishJSON(context.Context, evt.EventChannel, string, any, evt.PublishOptions) error {
	h.published++
	return nil
}

// TestLineupCacheIsToldOfEveryCue pins where the cache learns of changes:
// every cue this server publishes drops it before it is published, TV on
// or off, and every cue the hub delivers, and any it dropped, does too.
func TestLineupCacheIsToldOfEveryCue(t *testing.T) {
	p := NewProjector(nil)
	hub := &cueHub{envelopes: make(chan evt.Envelope, 1), dropped: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	WatchLineupCues(ctx, hub, p)
	if p.cache == nil {
		t.Fatal("the cache is off after the watch started")
	}
	cached := func() bool {
		_, _ = p.cache.get(t.Context(), "k", func() (lineup, error) { return lineupOfSize(1, "r"), nil })
		return true
	}
	held := func() bool {
		p.cache.mu.Lock()
		defer p.cache.mu.Unlock()
		_, ok := p.cache.entries["k"]
		return ok
	}
	waitEmpty := func(what string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for held() {
			if time.Now().After(deadline) {
				t.Fatalf("%s did not drop the cache", what)
			}
			runtime.Gosched()
		}
	}
	cached()
	hub.envelopes <- evt.Envelope{Channel: evt.ChannelTV, Event: EventGuideChanged}
	waitEmpty("a cue from the hub")
	cached()
	hub.dropped <- struct{}{}
	waitEmpty("a dropped cue")

	events := &Events{hub: &recordingHub{}, enabled: func(context.Context) (bool, error) { return false, nil }}
	events.OnPublish(p.Drop)
	cached()
	events.ChannelsChanged(t.Context(), "a")
	if held() {
		t.Error("a cue published while TV is off left the cache")
	}
}

// TestLineupCacheSharesOnlyWhatIsCurrent pins three cases: a request after
// an invalidation never joins a build begun before it; a waiter stops when
// its own request ends; and a lineup is counted by the room its channels
// hold, not only by what it lists.
func TestLineupCacheSharesOnlyWhatIsCurrent(t *testing.T) {
	budget := 2 * lineupOfSize(1, "").cost()
	c := newLineupCache(time.Minute, budgetOf(budget))
	release := make(chan struct{})
	started := make(chan struct{})
	done := make(chan lineup)
	go func() {
		l, _ := c.get(context.Background(), "a", func() (lineup, error) {
			close(started)
			<-release
			return lineupOfSize(1, "before"), nil
		})
		done <- l
	}()
	<-started
	c.invalidate()
	if l, _ := c.get(t.Context(), "a", func() (lineup, error) { return lineupOfSize(1, "after"), nil }); l.revision != "after" {
		t.Errorf("a request after an invalidation answered %q, a build begun before it", l.revision)
	}
	// The same build is still in flight for a request in its epoch: one
	// whose request ends stops waiting.
	c2 := newLineupCache(time.Minute, budgetOf(budget))
	release2, started2 := make(chan struct{}), make(chan struct{})
	go func() {
		_, _ = c2.get(context.Background(), "b", func() (lineup, error) { close(started2); <-release2; return lineupOfSize(1, "slow"), nil })
	}()
	<-started2
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c2.get(ended, "b", func() (lineup, error) { return lineupOfSize(1, "never"), nil }); err == nil {
		t.Error("a waiter whose request ended kept waiting")
	}
	close(release2)
	close(release)
	if l := <-done; l.revision != "before" {
		t.Errorf("the first build answered its own request %q", l.revision)
	}

	// Larger than the whole budget.
	roomy := lineupOfSize(budget, "roomy")
	_, _ = c.get(t.Context(), "roomy", func() (lineup, error) { return roomy, nil })
	c.mu.Lock()
	_, kept := c.entries["roomy"]
	c.mu.Unlock()
	if kept {
		t.Error("a lineup larger than the budget was kept")
	}
}

// TestTheSharedBaseIsReadOnceAndKeptByProfileCues pins the shared base's
// cache: requests of many profiles at once read it once; a cue about one
// profile's own state drops the views and keeps the base; any other cue
// that may change a lineup drops both; a base read across a cue is answered
// and not kept; and a base over the budget is not kept, nor any view of it.
func TestTheSharedBaseIsReadOnceAndKeptByProfileCues(t *testing.T) {
	base := newLineupBase([]Channel{{ID: "a"}, {ID: "b"}}, nil, nil, true)
	c := newLineupCache(time.Minute, budgetOf(DefaultLineupCacheBytes))
	var reads atomic.Int32
	release := make(chan struct{})
	load := func(*lineupBase) (*lineupBase, error) { reads.Add(1); <-release; return base, nil }
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if got, err := c.base(t.Context(), true, load); err != nil || got != base {
				t.Errorf("answered %p, %v", got, err)
			}
		})
	}
	for {
		c.mu.Lock()
		_, reading := c.baseLoading[true]
		c.mu.Unlock()
		if reading {
			break
		}
	}
	close(release)
	wg.Wait()
	if n := reads.Load(); n != 1 {
		t.Fatalf("%d reads of the base for 50 requests", n)
	}
	again := func(*lineupBase) (*lineupBase, error) { reads.Add(1); return newLineupBase(nil, nil, nil, true), nil }
	_, _ = c.get(t.Context(), "view", func() (lineup, error) { return buildView(viewer{}, base, nil), nil })
	c.invalidateViews()
	if got, _ := c.base(t.Context(), true, again); got != base || reads.Load() != 1 {
		t.Error("a cue about a profile dropped the base")
	}
	if _, kept := c.entries["view"]; kept {
		t.Error("a cue about a profile kept a view")
	}
	c.invalidate()
	if got, _ := c.base(t.Context(), true, again); got == base {
		t.Error("a cue about the lineup kept the base")
	}
	// A base read while the cache is told of a change is not kept.
	stale := newLineupBase(nil, nil, nil, true)
	c.invalidate()
	_, _ = c.base(t.Context(), false, func(*lineupBase) (*lineupBase, error) { c.invalidate(); return stale, nil })
	if got, _ := c.base(t.Context(), false, again); got == stale {
		t.Error("a base read across a cue was kept")
	}

	// Over the budget: neither the base nor a view of it, and it is said.
	small := newLineupCache(time.Minute, budgetOf(base.cost()-1))
	warned := 0
	small.warn = func(string, ...any) { warned++ }
	for range 3 {
		_, _ = small.base(t.Context(), true, func(*lineupBase) (*lineupBase, error) { return base, nil })
	}
	if warned != 1 {
		t.Errorf("%d warnings for 3 reads of a base the budget has no room for, want 1", warned)
	}
	_, _ = small.get(t.Context(), "view", func() (lineup, error) { return buildView(viewer{}, base, nil), nil })
	if small.shared != nil || len(small.entries) != 0 {
		t.Errorf("kept the base %v and %d views over the budget", small.shared != nil, len(small.entries))
	}
}

// TestCuesDropWhatTheyChange pins which cues drop what (CueDropOf).
func TestCuesDropWhatTheyChange(t *testing.T) {
	encode := func(c Cue) json.RawMessage { data, _ := json.Marshal(c); return data }
	for name, c := range map[string]struct {
		event string
		data  json.RawMessage
		want  CueDrop
	}{
		"a session's end":           {EventSessionEnded, nil, DropAnswers},
		"schedules":                 {EventGuideChanged, encode(Cue{ChannelIDs: []string{"a"}}), DropAnswers},
		"a source's schedules":      {EventGuideChanged, encode(Cue{ScheduleSources: []string{"s"}}), DropAnswers},
		"a profile's own state":     {EventCollectionsChanged, encode(Cue{}), DropViews},
		"a profile's access":        {EventGuideChanged, encode(Cue{}), DropViews},
		"channels":                  {EventGuideChanged, encode(Cue{Channels: []string{"a"}}), DropAll},
		"collections":               {EventCollectionsChanged, encode(Cue{Collections: []string{"c"}}), DropAll},
		"a source":                  {EventGuideChanged, encode(Cue{Sources: []string{"s"}}), DropAll},
		"channels turned on or off": {EventGuideChanged, encode(Cue{Everyone: true}), DropAll},
		"channels and schedules":    {EventGuideChanged, encode(Cue{Channels: []string{"a"}, ChannelIDs: []string{"b"}}), DropAll},
		"a cue that cannot be read": {EventGuideChanged, json.RawMessage(`{`), DropAll},
	} {
		if got := CueDropOf(c.event, c.data); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// TestAViewGoesWithItsBase pins that a view of the shared base lives no
// longer than the base: a view built just before its base's time was up is
// not served past it, and a base the cache lets go is held by no view it
// keeps, so the budget counts every base the cache holds.
func TestAViewGoesWithItsBase(t *testing.T) {
	now := time.Unix(0, 0)
	c := newLineupCache(30*time.Second, budgetOf(DefaultLineupCacheBytes))
	c.now = func() time.Time { return now }
	first := newLineupBase([]Channel{{ID: "a"}}, nil, nil, true)
	second := newLineupBase([]Channel{{ID: "a"}, {ID: "b"}}, nil, nil, true)
	read := func(key string, base *lineupBase) *lineupBase {
		t.Helper()
		l, err := c.get(t.Context(), key, func() (lineup, error) {
			b, err := c.base(t.Context(), true, func(*lineupBase) (*lineupBase, error) { return base, nil })
			if err != nil {
				return lineup{}, err
			}
			return buildView(viewer{}, b, nil), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return l.base
	}
	held := func(base *lineupBase) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, elem := range c.entries {
			if entry, _ := elem.Value.(*lineupEntry); entry.l.base == base {
				return true
			}
		}
		return false
	}

	read("one", first)
	now = now.Add(29 * time.Second)
	c.invalidateViews() // a cue about a profile: its view is built again on the base kept
	if read("one", second) != first || read("two", second) != first {
		t.Fatal("a view was not built on the base kept")
	}
	now = now.Add(2 * time.Second) // the base is 31 s old, the views 2 s
	if read("two", second) != second {
		t.Error("a view of a base past its time was served")
	}
	if held(first) {
		t.Error("a view kept a base the cache let go")
	}
	if read("one", second) != second {
		t.Error("a view of a base past its time was served")
	}
}

// TestABaseCountsItsCollectionsChannels pins that a base's cost grows with
// the channels its collections hold, not only with how many there are.
func TestABaseCountsItsCollectionsChannels(t *testing.T) {
	channels := make([]Channel, 1000)
	for i := range channels {
		channels[i].ID = "ch-" + strconv.Itoa(i)
	}
	collections := []Collection{{ID: "c1"}, {ID: "c2"}, {ID: "c3"}}
	var members []CollectionChannel
	for _, collection := range collections {
		for i := range channels {
			members = append(members, CollectionChannel{CollectionID: collection.ID, ChannelID: channels[i].ID, Position: i})
		}
	}
	empty := newLineupBase(channels, collections, nil, true).cost()
	full := newLineupBase(channels, collections, members, true).cost()
	if full-empty < 4*len(members) {
		t.Errorf("3,000 memberships cost %d bytes, want at least %d", full-empty, 4*len(members))
	}
}

// TestTheCacheKeepsOneBase pins the shared base's bound: the cache keeps
// one base at a time, of the mode the last read asked for (whether live
// channels are offered), counted once in its budget and taking its views
// with it when it goes; one whose time is up is read again, and kept with
// its views when it still holds; and a smaller budget lets go a base it no
// longer holds.
func TestTheCacheKeepsOneBase(t *testing.T) {
	channels := func(n int) []Channel {
		out := make([]Channel, n)
		for i := range out {
			out[i].ID = strconv.Itoa(i)
		}
		return out
	}
	now := time.Unix(0, 0)
	off := newLineupBase(channels(100), nil, nil, true)
	on := newLineupBase(channels(300), nil, nil, true)
	var budget atomic.Int64
	budget.Store(int64(off.cost() + on.cost() - 1)) // never both
	c := newLineupCache(30*time.Second, func() int { return int(budget.Load()) })
	c.now = func() time.Time { return now }
	view := func(key string, offered bool, base *lineupBase) {
		t.Helper()
		_, err := c.get(t.Context(), key, func() (lineup, error) {
			b, err := c.base(t.Context(), offered, func(*lineupBase) (*lineupBase, error) { return base, nil })
			return buildView(viewer{}, b, nil), err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string, base *lineupBase, views ...string) {
		t.Helper()
		c.mu.Lock()
		defer c.mu.Unlock()
		want := 0
		if base != nil {
			want = base.cost()
		}
		var kept []string
		for key, elem := range c.entries {
			kept = append(kept, key)
			if entry, _ := elem.Value.(*lineupEntry); entry.l.base != nil && entry.l.base.shared && entry.l.base != base {
				t.Errorf("%s: view %s holds a base the cache let go", when, key)
			}
		}
		slices.Sort(kept)
		if c.baseBytes != want || c.bytes+c.baseBytes > c.budget() || !slices.Equal(kept, views) {
			t.Errorf("%s: base bytes %d (want %d), %d in all of %d, views %v (want %v)", when, c.baseBytes, want,
				c.bytes+c.baseBytes, c.budget(), kept, views)
		}
	}

	view("off", false, off)
	view("on", true, on)
	check("live channels offered", on, "on")
	view("off", false, off)
	check("and not again", off, "off")

	now = now.Add(29 * time.Second)
	view("young", false, off)
	now = now.Add(2 * time.Second) // the base is 31 s old, the view 2 s
	if got, err := c.base(t.Context(), false, func(kept *lineupBase) (*lineupBase, error) { return kept, nil }); got != off || err != nil {
		t.Fatalf("past its time the base was read as %p, %v; want to be asked about the one kept", got, err)
	}
	check("past the base's time, unchanged", off, "off", "young")
	built := false
	_, _ = c.get(t.Context(), "young", func() (lineup, error) { built = true; return lineup{}, nil })
	if built {
		t.Error("a view of a base that still holds was built again within its own time")
	}

	view("on", true, on)
	_, _ = c.get(t.Context(), "own", func() (lineup, error) { return buildView(viewer{}, newLineupBase(nil, nil, nil, false), nil), nil })
	budget.Store(int64(on.cost() - 1))
	c.trim()
	check("a smaller budget", nil, "own")
}

// searchableBase is a shared base of n channels that a search of any vowel
// finds most of.
func searchableBase(n int) *lineupBase {
	channels := make([]Channel, n)
	for i := range channels {
		channels[i] = Channel{ID: strconv.Itoa(i), SourceID: "list", Number: strconv.Itoa(i + 1),
			Name: fmt.Sprintf("Station %d aurora", i), Callsign: "KUIE" + strconv.Itoa(i%97), Group: "g" + strconv.Itoa(i%40)}
	}
	return newLineupBase(channels, nil, nil, true)
}

// TestKeptRankingsGoBeforeTheBase pins that a search's kept ranking, which
// is only there to make the next page cheap, is the first thing a cache
// over its budget lets go, and one that does not fit is not kept: a few
// broad searches never cost the shared base or the views.
func TestKeptRankingsGoBeforeTheBase(t *testing.T) {
	base := searchableBase(5000)
	base.searchIndex()
	base.groupIndex()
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
	for _, search := range []string{"a", "e", "i", "o", "u", "st", "kuie"} {
		if _, _, _, err := l.listedWindow(ChannelQuery{Search: search}, ListPosition{}, 10); err != nil {
			t.Fatal(err)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.shared == nil || c.shared.base != base || len(c.entries) != 20 || c.bytes+c.baseBytes > budget {
		t.Errorf("after broad searches: base kept %t, %d of 20 views, %d bytes of %d", c.shared != nil && c.shared.base == base,
			len(c.entries), c.bytes+c.baseBytes, budget)
	}
}

// TestTheBaseIsKeptOverItsIndex pins that a base whose channels fit the
// budget but not with the search index a search builds is kept, not read
// again for every search, and that the cache warns, once for a while, that
// the budget is too small.
func TestTheBaseIsKeptOverItsIndex(t *testing.T) {
	base := searchableBase(5000)
	budget := base.cost() + 10_000
	c := newLineupCache(time.Minute, budgetOf(budget))
	var warned int
	c.warn = func(string, ...any) { warned++ }
	reads := 0
	read := func() *lineupBase {
		got, err := c.base(t.Context(), false, func(*lineupBase) (*lineupBase, error) { reads++; return base, nil })
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	for _, search := range []string{"a", "e", "i", "o"} {
		l := buildView(viewer{profileID: "v"}, read(), nil)
		if _, _, _, err := l.listedWindow(ChannelQuery{Search: search}, ListPosition{}, 10); err != nil {
			t.Fatal(err)
		}
	}
	if reads != 1 || warned != 1 {
		t.Errorf("%d reads of the base for 4 searches, %d warnings; want 1 and 1", reads, warned)
	}
}

// TestReleasedBasesTellNoCache pins that a base the cache let go, shared or
// a profile's own, no longer has the cache count it when it grows.
func TestReleasedBasesTellNoCache(t *testing.T) {
	c := newLineupCache(time.Minute, budgetOf(DefaultLineupCacheBytes))
	shared := searchableBase(10)
	own := newLineupBase(shared.channels, nil, nil, false)
	_, _ = c.base(t.Context(), false, func(*lineupBase) (*lineupBase, error) { return shared, nil })
	_, _ = c.get(t.Context(), "own", func() (lineup, error) { return buildView(viewer{profileID: "own"}, own, nil), nil })
	if shared.grew.Load() == nil || own.grew.Load() == nil {
		t.Fatal("a base the cache keeps does not tell it when it grows")
	}
	c.invalidate()
	if shared.grew.Load() != nil || own.grew.Load() != nil {
		t.Error("a base the cache let go still tells it when it grows")
	}
}

func TestLineupCacheLetsGoWhenIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newLineupCache(2*lineupCacheIdle, budgetOf(DefaultLineupCacheBytes))
		base := searchableBase(10)
		read := func() {
			t.Helper()
			if _, err := c.base(t.Context(), false, func(*lineupBase) (*lineupBase, error) { return base, nil }); err != nil {
				t.Fatal(err)
			}
			if _, err := c.get(t.Context(), "v1", func() (lineup, error) { return buildView(viewer{profileID: "v1"}, base, nil), nil }); err != nil {
				t.Fatal(err)
			}
		}
		held := func() (bool, int) {
			synctest.Wait()
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.shared != nil, len(c.entries)
		}

		read()
		time.Sleep(lineupCacheIdle / 2) //nolint:forbidigo // synctest fake clock.
		read()
		time.Sleep(lineupCacheIdle - time.Second) //nolint:forbidigo // synctest fake clock.
		if base, views := held(); !base || views != 1 {
			t.Fatalf("base kept %v with %d views before the cache was idle for its time", base, views)
		}
		time.Sleep(time.Second) //nolint:forbidigo // synctest fake clock.
		if base, views := held(); base || views != 0 {
			t.Fatalf("base kept %v with %d views after the cache was idle", base, views)
		}

		// The next read fills the cache and its timer runs again.
		read()
		if base, views := held(); !base || views != 1 {
			t.Fatalf("base kept %v with %d views after a new read", base, views)
		}
		time.Sleep(lineupCacheIdle) //nolint:forbidigo // synctest fake clock.
		if base, views := held(); base || views != 0 {
			t.Fatalf("base kept %v with %d views after the cache was idle again", base, views)
		}

		// A base still being read when the cache goes idle is answered, not kept.
		if _, err := c.base(t.Context(), false, func(*lineupBase) (*lineupBase, error) {
			time.Sleep(lineupCacheIdle + time.Second) //nolint:forbidigo // synctest fake clock.
			return base, nil
		}); err != nil {
			t.Fatal(err)
		}
		if base, _ := held(); base {
			t.Fatal("kept a base with no timer left to let it go")
		}
	})
}
