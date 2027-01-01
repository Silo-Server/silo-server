package tv

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	evt "github.com/Silo-Server/silo-server/internal/events"
)

// TestLineupCacheBoundsEmptyLineups pins that a lineup of no channels is
// not free: lineups of profiles that see nothing cannot pile up without
// bound.
func TestLineupCacheBoundsEmptyLineups(t *testing.T) {
	budget := 10*viewEntryBytes + 1
	c := newLineupCache(time.Minute, budgetOf(budget))
	for i := range 10_000 {
		key := string(rune('a'+i%26)) + string(rune(i))
		if _, err := c.get(t.Context(), key, func() (lineup, error) { return lineup{revision: key}, nil }); err != nil {
			t.Fatal(err)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if n := len(c.entries); n > budget/viewEntryBytes || n != c.order.Len() {
		t.Errorf("%d empty lineups kept (%d in order); want at most %d", n, c.order.Len(), budget/viewEntryBytes)
	}
}

// TestLineupCacheSurvivesABuildThatPanics pins that a build that panics
// passes its panic to its own request and leaves nothing behind: those that
// waited for it are answered, and the next request builds again.
func TestLineupCacheSurvivesABuildThatPanics(t *testing.T) {
	c := newLineupCache(time.Minute, budgetOf(100*viewEntryBytes))
	started, release := make(chan struct{}), make(chan struct{})
	panicked := make(chan any, 1)
	go func() {
		defer func() { panicked <- recover() }()
		_, _ = c.get(context.Background(), "k", func() (lineup, error) {
			close(started)
			<-release
			panic("broken build")
		})
	}()
	<-started
	waited := make(chan error, 1)
	go func() {
		_, err := c.get(context.Background(), "k", func() (lineup, error) { return lineupOfSize(1, "waiter"), nil })
		waited <- err
	}()
	for {
		c.mu.Lock()
		n := len(c.loading)
		c.mu.Unlock()
		if n == 1 {
			break
		}
	}
	close(release)
	if p := <-panicked; p == nil {
		t.Error("the panic did not reach the build's own request")
	}
	select {
	case err := <-waited:
		if err != nil {
			t.Errorf("a waiter got %v; want it answered by a build of its own", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a request that waited for the build that panicked never returned")
	}
	if l, err := c.get(t.Context(), "k", func() (lineup, error) { return lineupOfSize(1, "after"), nil }); err != nil || l.revision == "" {
		t.Errorf("after the panic: %q, %v", l.revision, err)
	}
}

// TestLineupCacheElectsANewBuilder pins what follows a build whose own
// request ended: one of those that waited builds again, and the others wait
// for it, rather than each building for itself.
func TestLineupCacheElectsANewBuilder(t *testing.T) {
	c := newLineupCache(time.Minute, budgetOf(100*viewEntryBytes))
	leader, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	go func() {
		_, _ = c.get(leader, "k", func() (lineup, error) {
			close(started)
			<-leader.Done()
			return lineup{}, leader.Err()
		})
	}()
	<-started
	var builds atomic.Int32
	release := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			l, err := c.get(t.Context(), "k", func() (lineup, error) {
				builds.Add(1)
				<-release
				return lineupOfSize(1, "again"), nil
			})
			if err != nil || l.revision != "again" {
				t.Errorf("a waiter got %q, %v", l.revision, err)
			}
		})
	}
	for {
		c.mu.Lock()
		waiting := len(c.loading)
		c.mu.Unlock()
		if waiting == 1 {
			break
		}
	}
	cancel()
	// Let the waiters see the failed build and elect one of them.
	for {
		c.mu.Lock()
		load := c.loading["k"]
		c.mu.Unlock()
		if load != nil && builds.Load() > 0 {
			break
		}
	}
	close(release)
	wg.Wait()
	if n := builds.Load(); n != 1 {
		t.Errorf("%d builds after the first one's request ended; want one, shared", n)
	}
}

// TestLineupCacheKeepsLineupsThroughScheduleCues pins which cues drop
// cached lineups: a cue that names only schedules, and a session's end,
// change no lineup and keep them; every other cue drops them, as does one
// that cannot be read. The hub's echo of this server's own cues is passed
// over, schedule cues aside: Events dropped the lineups before publishing them.
func TestLineupCacheKeepsLineupsThroughScheduleCues(t *testing.T) {
	p := NewProjector(nil)
	hub := &cueHub{envelopes: make(chan evt.Envelope), dropped: make(chan struct{}), source: "this-server"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	WatchLineupCues(ctx, hub, p)
	cache := func() {
		_, _ = p.cache.get(t.Context(), "k", func() (lineup, error) { return lineupOfSize(1, "r"), nil })
	}
	held := func() bool {
		p.cache.mu.Lock()
		defer p.cache.mu.Unlock()
		_, ok := p.cache.entries["k"]
		return ok
	}
	data := func(c Cue) json.RawMessage {
		raw, _ := json.Marshal(c)
		return raw
	}
	for _, tc := range []struct {
		name  string
		env   evt.Envelope
		drops bool
	}{
		{"schedules", evt.Envelope{Event: EventGuideChanged, Data: data(Cue{ChannelIDs: []string{"c"}})}, false},
		{"a source's schedules", evt.Envelope{Event: EventGuideChanged, Data: data(Cue{ScheduleSources: []string{"s"}})}, false},
		{"a session's end", evt.Envelope{Event: EventSessionEnded, Data: json.RawMessage(`{"session_id":"x","reason":"ended"}`)}, false},
		{"this server's own channel edit", evt.Envelope{Event: EventGuideChanged, SourceID: "this-server", Data: data(Cue{Channels: []string{"c"}})}, false},
		{"channels", evt.Envelope{Event: EventGuideChanged, Data: data(Cue{Channels: []string{"c"}})}, true},
		{"a source", evt.Envelope{Event: EventGuideChanged, Data: data(Cue{Sources: []string{"s"}})}, true},
		{"collections", evt.Envelope{Event: EventCollectionsChanged, Data: data(Cue{Collections: []string{"k"}})}, true},
		{"a profile", evt.Envelope{Event: EventCollectionsChanged, Data: data(Cue{})}, true},
		{"everyone", evt.Envelope{Event: EventGuideChanged, Data: data(Cue{Everyone: true})}, true},
		{"one that cannot be read", evt.Envelope{Event: EventGuideChanged, Data: json.RawMessage(`[`)}, true},
	} {
		cache()
		tc.env.Channel = evt.ChannelTV
		hub.envelopes <- tc.env
		// A second envelope that drops nothing: once it is taken, the
		// first has been handled.
		hub.envelopes <- evt.Envelope{Channel: evt.ChannelTV, Event: EventSessionEnded}
		if held() == tc.drops {
			t.Errorf("%s: cache kept %t, want %t", tc.name, held(), !tc.drops)
		}
	}

	// The scheduled channels' task tells no projector of the cues it
	// publishes: the hub's echo does, or search would offer the programs
	// from before it.
	told := p.guideCues.Load()
	hub.envelopes <- evt.Envelope{Channel: evt.ChannelTV, Event: EventGuideChanged, SourceID: "this-server", Data: data(Cue{ChannelIDs: []string{"c"}})}
	hub.envelopes <- evt.Envelope{Channel: evt.ChannelTV, Event: EventSessionEnded}
	if p.guideCues.Load() == told {
		t.Error("this server's own schedule cue did not reach the programs a search reads")
	}

	events := &Events{hub: &recordingHub{}, enabled: func(context.Context) (bool, error) { return true, nil }}
	events.OnPublish(p.Drop)
	cache()
	events.ScheduleChanged(t.Context(), []string{"c"})
	events.SessionEnded(t.Context(), 1, "p", "s", "ended")
	if !held() {
		t.Error("this server's schedule cue or session end dropped the cached lineups")
	}
	events.ChannelsChanged(t.Context(), "c")
	if held() {
		t.Error("this server's channel cue left the cached lineups")
	}
}

// TestALineupListsWithoutCopying pins that a page of a lineup copies its
// own channels and nothing more of the lineup, and that finding one channel
// copies nothing.
func TestALineupListsWithoutCopying(t *testing.T) {
	v := viewer{}
	channels := make([]Channel, 1_000)
	for i := range channels {
		channels[i] = Channel{ID: "c" + string(rune(0x100+i)), Enabled: true, Present: true}
	}
	l := buildLineup(v, channels, nil, nil)
	if allocs := testing.AllocsPerRun(10, func() {
		if _, _, _, err := l.listedWindow(ChannelQuery{}, ListPosition{Offset: 400}, 25); err != nil {
			t.Fatal(err)
		}
		_, _ = l.channel(channels[500].ID)
	}); allocs > 1 {
		t.Errorf("%v allocations for a page and a channel; want the page's own", allocs)
	}
	picked := l.pick([]string{channels[3].ID, "missing", channels[3].ID, channels[1].ID})
	if len(picked) != 2 || picked[0].ID != channels[3].ID || picked[1].ID != channels[1].ID {
		t.Errorf("picked %v", picked)
	}
}

// TestLiveAnswersGoWithEveryCue pins that a cue drops the recent live access
// answers, a schedule cue too (what is on air decides some profiles'
// access), and that an answer read across a cue is not kept.
func TestLiveAnswersGoWithEveryCue(t *testing.T) {
	key := liveAccessKey{userID: 1, profileID: "cue-test", channelID: "c"}
	now := time.Now()
	answer := LiveAccess{Until: now.Add(time.Hour)}
	_, _, generation := liveAnswers.get(key, now, now)
	liveAnswers.put(key, answer, nil, now, now, generation)
	NewProjector(nil).Drop(DropAnswers)
	if _, ok, _ := liveAnswers.get(key, now, now); ok {
		t.Error("an answer outlived a schedule cue")
	}
	_, _, generation = liveAnswers.get(key, now, now)
	liveAnswers.invalidate()
	liveAnswers.put(key, answer, nil, now, now, generation)
	if _, ok, _ := liveAnswers.get(key, now, now); ok {
		t.Error("an answer read across a cue was kept")
	}
}

// TestALostGrantDropsLiveAnswers: a profile's own change may be a grant taken
// back, so it drops the answers too, though it keeps other profiles' lineups.
// A personal channel's own edit decides nothing about live access.
func TestALostGrantDropsLiveAnswers(t *testing.T) {
	key := liveAccessKey{userID: 1, profileID: "grant-test", channelID: "c"}
	now := time.Now()
	events := NewEvents(&fakeEventHub{}, NewSettingsReader(storedSettings{SettingEnabled: "true"}))
	events.OnPersonalChange(NewProjector(nil))
	for name, change := range map[string]struct {
		tell func()
		kept bool
	}{
		"grant":            {func() { events.ProfileChanged(t.Context(), 1, "grant-test") }, false},
		"personal channel": {func() { events.PersonalChanged(t.Context(), 1, "grant-test", "pc_x") }, true},
	} {
		_, _, generation := liveAnswers.get(key, now, now)
		liveAnswers.put(key, LiveAccess{Until: now.Add(time.Hour)}, nil, now, now, generation)
		change.tell()
		if _, ok, _ := liveAnswers.get(key, now, now); ok != change.kept {
			t.Errorf("%s: answer kept = %t, want %t", name, ok, change.kept)
		}
	}
}

// TestTheCacheKeepsHundredsOfViewsOfOneBase: only the budget bounds how many
// profiles' views the cache keeps. How large a base the default budget holds
// with them is TestTheDefaultBudgetHoldsALargeBaseWithItsIndexes.
func TestTheCacheKeepsHundredsOfViewsOfOneBase(t *testing.T) {
	channels := make([]Channel, 2_000)
	for i := range channels {
		channels[i] = Channel{ID: strconv.Itoa(i), SourceID: "list", Number: strconv.Itoa(i + 1)}
	}
	base := newLineupBase(channels, nil, nil, true)
	c := newLineupCache(time.Minute, budgetOf(DefaultLineupCacheBytes))
	// The clock stands still, for a view outlives no base.
	now := time.Now()
	c.now = func() time.Time { return now }
	if got, _ := c.base(t.Context(), true, func(*lineupBase) (*lineupBase, error) { return base, nil }); got != base {
		t.Fatal("the base was not answered")
	}
	for i := range 300 {
		key := strconv.Itoa(i)
		_, _ = c.get(t.Context(), key, func() (lineup, error) { return buildView(viewer{profileID: key}, base, nil), nil })
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.shared == nil || len(c.entries) != 300 {
		t.Errorf("kept the base %v and %d of 300 views", c.shared != nil, len(c.entries))
	}
}

// TestAViewOfEveryChannelCostsTheSameForAnyBase pins that the view of a
// profile that sees every channel (no ceiling, not a child) is built
// without a pass over the base's channels: the bytes a build allocates do
// not grow with the base. A pass kept 4 bytes a channel, 400 kB for
// 100,000 channels; the tolerance is far under that. Bytes are counted,
// not allocations, whose number the race detector moves.
func TestAViewOfEveryChannelCostsTheSameForAnyBase(t *testing.T) {
	const builds = 10
	allocated := func(n int) uint64 {
		channels := make([]Channel, n)
		for i := range channels {
			channels[i] = Channel{ID: strconv.Itoa(i), SourceID: "list", ContentRating: "TV-MA"}
		}
		base := newLineupBase(channels, nil, nil, true)
		_ = buildView(viewer{profileID: "p"}, base, nil)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range builds {
			_ = buildView(viewer{profileID: "p"}, base, nil)
		}
		runtime.ReadMemStats(&after)
		return (after.TotalAlloc - before.TotalAlloc) / builds
	}
	if small, large := allocated(1_000), allocated(100_000); large > small+16<<10 {
		t.Errorf("a view of 100,000 channels allocates %d bytes, one of 1,000 %d", large, small)
	}
}

// TestTheDefaultBudgetHoldsALargeBaseWithItsIndexes pins the default budget
// against the largest base it is said to hold: 200,000 live channels whose
// names and call signs fill all the search index keeps of them, accented,
// in 2,000 groups, with the search and group indexes built, a program on
// air on each and the search rankings kept to their bound, beside the views
// of 100 profiles with a rating ceiling and 300 without, and all that the
// programs coming up may hold then.
func TestTheDefaultBudgetHoldsALargeBaseWithItsIndexes(t *testing.T) {
	channels := make([]Channel, 200_000)
	for i := range channels {
		channels[i] = Channel{ID: strconv.Itoa(i), SourceID: "list", Number: fmt.Sprintf("%d.%d", i, i%10),
			Name:     fmt.Sprintf("Chaîne régionale numéro %06d édition spéciale du soir", i),
			Callsign: strings.Repeat("É", 30) + strconv.Itoa(i), Group: "Groupe " + strconv.Itoa(i%2000)}
		if i%10 == 0 {
			channels[i].ContentRating = "TV-MA"
		}
	}
	base := newLineupBase(channels, nil, nil, true)
	base.searchIndex()
	base.groupIndex()
	at := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	ids, onAir := make([]string, len(channels)), make([]nowEntry, len(channels))
	for i := range channels {
		ids[i] = base.channels[i].ID
		onAir[i] = nowEntry{id: newProgramID(), title: "Journal régional du soir " + ids[i], origin: ProgramOriginXMLTV, end: at.Add(time.Hour).UnixMicro()}
	}
	base.now.keep(newNowSnapshot(base, at, at, ids, onAir))
	limited := buildView(viewer{profileID: "l", limits: access.MaturityLimits{MaxContentRating: "PG-13"}}, base, nil).cost()
	open := buildView(viewer{profileID: "o"}, base, nil).cost()
	c := newLineupCache(time.Minute, budgetOf(DefaultLineupCacheBytes))
	c.shared = &baseEntry{base: base}
	upcoming := c.upcomingRoom()
	needed := base.cost() + 4*recentPlaces + 100*limited + 300*open + int(upcoming)
	t.Logf("base %.1f MiB with its indexes and what is on air, views %.2f and %.3f MiB, programs coming up %.1f MiB: %.1f MiB of %d",
		float64(base.cost())/(1<<20), float64(limited)/(1<<20), float64(open)/(1<<20), float64(upcoming)/(1<<20), float64(needed)/(1<<20), DefaultLineupCacheMiB)
	if needed > DefaultLineupCacheBytes {
		t.Errorf("the default budget of %d MiB does not hold %.1f MiB", DefaultLineupCacheMiB, float64(needed)/(1<<20))
	}
}

// TestAViewCountsItsProfilesSets pins that a view counts the sets of its
// profile it holds, favorites first: a profile's favorites that it does not
// see, behind a ceiling or gone, are held all the same.
func TestAViewCountsItsProfilesSets(t *testing.T) {
	channels := make([]Channel, 100)
	for i := range channels {
		channels[i] = Channel{ID: strconv.Itoa(i), SourceID: "list", ContentRating: "TV-MA"}
	}
	base := newLineupBase(channels, nil, nil, true)
	v := viewer{profileID: "p", limits: access.MaturityLimits{MaxContentRating: "PG-13"}, favorites: map[string]struct{}{}}
	held := 0
	for i := range 10_000 {
		id := fmt.Sprintf("favorite-%06d", i)
		v.favorites[id] = struct{}{}
		held += len(id)
	}
	if got := buildView(v, base, nil).cost(); got < held {
		t.Errorf("a view whose profile holds %d bytes of favorites costs %d", held, got)
	}
}

// TestAViewHoldsNoMoreThanItCounts pins that the places a view keeps of
// what its profile sees take no more memory than it counts: a profile that
// sees one channel of many does not keep room for them all.
func TestAViewHoldsNoMoreThanItCounts(t *testing.T) {
	channels := make([]Channel, 200_000)
	for i := range channels {
		channels[i] = Channel{ID: strconv.Itoa(i), SourceID: "list", ContentRating: "TV-MA"}
	}
	channels[0].ContentRating = "PG"
	base := newLineupBase(channels, nil, nil, true)
	heap := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	before := heap()
	// A restricted viewer can bring hundreds of long group labels to the
	// projection. Any that outlive it must count against the cache budget.
	r := &reach{sources: map[string]struct{}{"list": {}}, groups: map[sourceGroup]struct{}{}}
	for i := range 600 {
		r.groups[sourceGroup{"other", strings.Repeat("x", 990) + strconv.Itoa(i)}] = struct{}{}
	}
	l := buildView(viewer{profileID: "p", limits: access.MaturityLimits{MaxContentRating: "PG-13"}, reach: r}, base, nil)
	kept := int(heap() - before)
	if len(l.seen) != 1 || kept > 2*l.cost() {
		t.Errorf("a view that sees %d channel and counts %d bytes keeps %d", len(l.seen), l.cost(), kept)
	}
	runtime.KeepAlive(base)
}

// TestABaseCountsItsChannelsText pins that a base counts the text its
// channels hold: long names and groups cost what they hold, not a fixed
// share of a channel.
func TestABaseCountsItsChannelsText(t *testing.T) {
	channels := make([]Channel, 1_000)
	held := 0
	for i := range channels {
		channels[i] = Channel{ID: strconv.Itoa(i), SourceID: "list", Name: strings.Repeat("é", 400) + strconv.Itoa(i),
			Group: strings.Repeat("ü", 400) + strconv.Itoa(i)}
		held += len(channels[i].Name) + len(channels[i].Group)
	}
	if got := newLineupBase(channels, nil, nil, true).coreCost(); got < held {
		t.Errorf("a base whose channels hold %d bytes of names and groups costs %d", held, got)
	}
}
