package tv

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// indexOf is an index of n made-up channels, as a build would read it.
func indexOf(n int) *adminIndex {
	channels := make([]Channel, n)
	for i := range channels {
		channels[i] = Channel{ID: fmt.Sprintf("ch-%04d", i), SourceID: "src", Number: strconv.Itoa(i + 1), Name: fmt.Sprintf("Channel %d", i), Enabled: i%2 == 0}
	}
	x := &adminIndex{base: newLineupBaseOf(channels, nil, nil, false, false), collected: make([]uint64, (n+63)/64)}
	x.bytes = n * (adminIndexEntryBytes + 8)
	x.layOut()
	return x
}

// slowBuilds makes list build from a function the test holds: each build
// waits for release, and builds counts those begun.
func slowBuilds(list *AdminChannels) (release chan struct{}, contexts chan context.Context) {
	release, contexts = make(chan struct{}), make(chan context.Context, 16)
	list.read = func(ctx context.Context) (*adminIndex, error) {
		contexts <- ctx
		select {
		case <-release:
			return indexOf(8), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return release, contexts
}

// TestAdminIndexIsBuiltOnceForThoseWhoAskTogether pins the build: readers
// that ask while one is in progress share it; one whose request ends stops
// waiting at once; and the build is nobody's request, so the first reader
// leaving does not end it for the others.
func TestAdminIndexIsBuiltOnceForThoseWhoAskTogether(t *testing.T) {
	list := NewAdminChannels(nil)
	list.Keep()
	t.Cleanup(list.Close)
	release, contexts := slowBuilds(list)

	first, cancelFirst := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() {
		_, err := list.index(first)
		firstDone <- err
	}()
	buildCtx := <-contexts // the build has begun, for the first reader

	var wg sync.WaitGroup
	var got atomic.Int32
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if x, err := list.index(context.Background()); err == nil && x != nil {
				got.Add(1)
			}
		}()
	}
	// The first reader's request ends: it is answered at once, and the
	// build goes on.
	cancelFirst()
	select {
	case err := <-firstDone:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the reader whose request ended got %v; want its context's error", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a reader whose request ended went on waiting for the build")
	}
	if buildCtx.Err() != nil {
		t.Error("the build ended with the first reader's request")
	}
	if _, bounded := buildCtx.Deadline(); !bounded {
		t.Error("the build has no time limit of its own")
	}
	close(release)
	wg.Wait()
	if got.Load() != 20 {
		t.Errorf("%d of 20 readers were answered", got.Load())
	}
	if n := list.builds.Load(); n != 1 {
		t.Errorf("%d builds for readers who asked together; want 1", n)
	}
	// And it is kept: the next read builds nothing.
	if _, err := list.index(context.Background()); err != nil || list.builds.Load() != 1 {
		t.Errorf("a read of a kept index: %v, %d builds", err, list.builds.Load())
	}
}

// TestAdminIndexDropMeansTheNextReadIsNewer pins what a cue does: what is
// kept is let go; and a build that was in progress when the cue came is not
// handed to a reader who asks after it, since it may predate the write.
func TestAdminIndexDropMeansTheNextReadIsNewer(t *testing.T) {
	list := NewAdminChannels(nil)
	list.Keep()
	t.Cleanup(list.Close)
	list.rebuildDelay = time.Hour // no background build in this test
	var generation atomic.Int32
	started, release := make(chan int32, 8), make(chan struct{}, 8)
	list.read = func(context.Context) (*adminIndex, error) {
		g := generation.Add(1)
		started <- g
		<-release
		return indexOf(int(g)), nil
	}
	read := func() chan *adminIndex {
		out := make(chan *adminIndex, 1)
		go func() {
			x, _ := list.index(context.Background())
			out <- x
		}()
		return out
	}
	early := read()
	<-started
	// A write lands while the first build is reading.
	list.Drop()
	late := read()
	<-started // a second build, for the reader who asked after the write
	release <- struct{}{}
	release <- struct{}{}
	// The reader who asked before the write is answered by a build no older
	// than its own asking; the one who asked after it only by the newer.
	if x := <-late; x == nil || len(x.base.channels) != 2 {
		t.Errorf("the reader who asked after the write got the build of %d channels; want the second build's 2", len(x.base.channels))
	}
	<-early
	if n := list.builds.Load(); n != 2 {
		t.Errorf("%d builds; want 2", n)
	}
	// Kept is the newer one, and a drop lets it go.
	if x, _ := list.index(context.Background()); len(x.base.channels) != 2 || list.builds.Load() != 2 {
		t.Errorf("kept: the build of %d channels, %d builds", len(x.base.channels), list.builds.Load())
	}
	list.Drop()
	go func() { release <- struct{}{} }()
	if x, _ := list.index(context.Background()); len(x.base.channels) != 3 {
		t.Errorf("after a drop the read got the build of %d channels; want a new one", len(x.base.channels))
	}
}

// TestAdminIndexIsRebuiltBehindAWarmList pins the background build: when
// the list was read lately, a cue is followed by one build without a
// reader, however many cues came together, so the next read does not wait;
// when nobody has read the list, a cue builds nothing.
func TestAdminIndexIsRebuiltBehindAWarmList(t *testing.T) {
	list := NewAdminChannels(nil)
	list.Keep()
	t.Cleanup(list.Close)
	list.rebuildDelay = 20 * time.Millisecond
	list.read = func(context.Context) (*adminIndex, error) { return indexOf(4), nil }

	list.Drop()
	time.Sleep(100 * time.Millisecond) //nolint:forbidigo // the absence of a build has nothing to wait on but time
	if n := list.builds.Load(); n != 0 {
		t.Fatalf("a cue with no reader built %d times", n)
	}
	if _, err := list.index(context.Background()); err != nil {
		t.Fatal(err)
	}
	// A refresh of a large source: many cues, close together.
	for range 50 {
		list.Drop()
	}
	deadline := time.Now().Add(2 * time.Second)
	for list.builds.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond) //nolint:forbidigo // polls the count of builds, the observable state
	}
	time.Sleep(100 * time.Millisecond) //nolint:forbidigo // a third build, were there one, would come within the rebuild delay
	if n := list.builds.Load(); n != 2 {
		t.Fatalf("%d builds after one read and fifty cues together; want 2", n)
	}
	// The next read is served by what was built behind it.
	if _, err := list.index(context.Background()); err != nil || list.builds.Load() != 2 {
		t.Errorf("the read after the background build: %v, %d builds", err, list.builds.Load())
	}
}

// TestAdminIndexMemoryIsBoundedAndItsOwn pins the bound: an index that
// holds more than the limit answers its read and is not kept, and nothing
// is kept at all until the server says cues reach it. The index is counted
// apart from the viewers' lineup cache and takes nothing from its budget.
func TestAdminIndexMemoryIsBoundedAndItsOwn(t *testing.T) {
	list := NewAdminChannels(nil)
	t.Cleanup(list.Close)
	list.read = func(context.Context) (*adminIndex, error) { return indexOf(100), nil }
	for range 2 {
		if _, err := list.index(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if list.kept != nil || list.builds.Load() != 2 {
		t.Errorf("before Keep: kept %v, %d builds; want nothing kept and a build a read", list.kept != nil, list.builds.Load())
	}
	list.Keep()
	x, err := list.index(context.Background())
	if err != nil || list.kept != x {
		t.Fatalf("an index within the bound was not kept: %v", err)
	}
	// What one entry costs: its Channel with its strings, and the index's
	// own part.
	perChannel := x.cost() / 100
	if perChannel < 200 || perChannel > 700 {
		t.Errorf("an index of 100 channels counts %d bytes a channel; want a few hundred", perChannel)
	}

	// The bound is the index's own, under its lock like the rest.
	list.mu.Lock()
	list.maxBytes = x.cost() - 1
	list.mu.Unlock()
	list.Drop()
	before := list.builds.Load()
	for range 3 {
		if got, err := list.index(context.Background()); err != nil || got == nil {
			t.Fatal(err)
		}
	}
	if list.kept != nil || list.builds.Load() != before+3 {
		t.Errorf("an index over the bound: kept %v, %d builds for 3 reads; want it never kept", list.kept != nil, list.builds.Load()-before)
	}
}

// TestAdminIndexCountsWhatItBuildsLater pins the bound against what an index
// builds after it is kept: its search index and the rankings searches keep
// are counted, and an index they carry past the bound is let go, not held.
func TestAdminIndexCountsWhatItBuildsLater(t *testing.T) {
	list := NewAdminChannels(nil)
	list.Keep()
	t.Cleanup(list.Close)
	x := indexOf(500)
	list.read = func(context.Context) (*adminIndex, error) { return x, nil }
	list.maxBytes = x.cost() + 1
	got, err := list.index(context.Background())
	if err != nil || list.kept != got {
		t.Fatalf("an index within the bound was not kept: %v", err)
	}
	search, ok, err := readSearch("channel")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	got.base.searchIndex().ranked(search, string(search.phrase))
	list.mu.Lock()
	kept, over := list.kept != nil, got.cost() > list.maxBytes
	list.mu.Unlock()
	if !over {
		t.Fatalf("the search index did not carry the index past the bound: %d of %d", got.cost(), list.maxBytes)
	}
	if kept {
		t.Errorf("an index grown to %d bytes is still kept under a bound of %d", got.cost(), list.maxBytes)
	}
	// And a cue builds nothing behind an index that cannot be kept.
	list.rebuildDelay = 10 * time.Millisecond
	before := list.builds.Load()
	list.Drop()
	time.Sleep(80 * time.Millisecond) //nolint:forbidigo // the absence of a build has nothing to wait on but time
	if n := list.builds.Load() - before; n != 0 {
		t.Errorf("a cue built %d times behind an index too large to keep", n)
	}
}

// TestAdminIndexIsNotKeptBehindAnIdleList pins the idle limit against a
// background build: one that finishes after the list went unread for
// AdminIndexIdle is not kept, and one kept always has its idle timer.
func TestAdminIndexIsNotKeptBehindAnIdleList(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	list := NewAdminChannels(nil)
	list.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	list.Keep()
	t.Cleanup(list.Close)
	list.rebuildDelay = 10 * time.Millisecond
	release, began := make(chan struct{}), make(chan struct{}, 4)
	var builds atomic.Int32
	list.read = func(context.Context) (*adminIndex, error) {
		if builds.Add(1) > 1 {
			began <- struct{}{}
			<-release
		}
		return indexOf(4), nil
	}
	if _, err := list.index(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Just inside the idle limit a cue comes; its background build is still
	// reading when the limit passes.
	mu.Lock()
	now = now.Add(AdminIndexIdle - 10*time.Millisecond)
	mu.Unlock()
	list.Drop()
	<-began
	mu.Lock()
	now = now.Add(time.Second)
	mu.Unlock()
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		list.mu.Lock()
		done := list.building == nil
		list.mu.Unlock()
		if done {
			break
		}
		time.Sleep(2 * time.Millisecond) //nolint:forbidigo // polls the build's end, the observable state
	}
	list.mu.Lock()
	defer list.mu.Unlock()
	if list.kept != nil {
		t.Error("a build that finished behind a list nobody reads any more was kept")
	}
}

// TestAdminIndexCancelsWhatIsSupersededAndEndsWithClose pins who owns a
// build: a drop cancels the build in progress, so builds do not pile up
// under a run of cues; and Close cancels every build and stops the timers,
// so nothing of the index outlives the server.
func TestAdminIndexCancelsWhatIsSupersededAndEndsWithClose(t *testing.T) {
	list := NewAdminChannels(nil)
	list.Keep()
	list.rebuildDelay = 10 * time.Millisecond
	contexts := make(chan context.Context, 8)
	var calls atomic.Int32
	list.read = func(ctx context.Context) (*adminIndex, error) {
		// The third build is the reader's own, after Close: it answers.
		if calls.Add(1) > 2 {
			return indexOf(1), nil
		}
		contexts <- ctx
		<-ctx.Done()
		return nil, ctx.Err()
	}
	read := make(chan error, 1)
	go func() {
		_, err := list.index(context.Background())
		read <- err
	}()
	first := <-contexts
	list.Drop()
	select {
	case <-first.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("a drop left the build it superseded running")
	}
	// The reader is given a new build, which Close ends.
	second := <-contexts
	list.Close()
	select {
	case <-second.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Close left a build running")
	}
	// A read still answers after Close, from a build of its own, kept by nobody.
	select {
	case err := <-read:
		if err != nil {
			t.Errorf("the read after Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the reader never returned after Close")
	}
	list.mu.Lock()
	kept := list.kept != nil
	list.mu.Unlock()
	if kept {
		t.Error("an index was kept after Close")
	}
	// Nothing is scheduled after Close.
	before := list.builds.Load()
	list.Drop()
	time.Sleep(60 * time.Millisecond) //nolint:forbidigo // the absence of a build has nothing to wait on but time
	if list.builds.Load() != before {
		t.Error("a cue after Close started a build")
	}
}

// TestAdminIndexHoldsABuildForAReaderWhoLostTwo pins the third try of a
// reader whose first two builds were lost to cues: it is held against the
// next one, a build another reader began included.
func TestAdminIndexHoldsABuildForAReaderWhoLostTwo(t *testing.T) {
	list := NewAdminChannels(nil)
	list.Keep()
	t.Cleanup(list.Close)
	list.rebuildDelay = time.Hour
	release, contexts := slowBuilds(list)
	unlucky := make(chan error, 1)
	go func() {
		_, err := list.index(context.Background())
		unlucky <- err
	}()
	<-contexts
	list.Drop()
	<-contexts
	// The cue that ends the second build and another reader's request for
	// the third come as one, so the unlucky reader finds it begun.
	list.mu.Lock()
	list.dropLocked()
	third := list.startLocked(context.Background(), false)
	list.mu.Unlock()
	ended := <-contexts
	waitUntilHeld := func() bool {
		list.mu.Lock()
		defer list.mu.Unlock()
		return third.held
	}
	for deadline := time.Now().Add(5 * time.Second); !waitUntilHeld(); time.Sleep(time.Millisecond) { //nolint:forbidigo // a wait on observable state, with a deadline
		if time.Now().After(deadline) {
			t.Fatal("the third build is not held for the reader who lost two")
		}
	}
	list.Drop()
	if ended.Err() != nil {
		t.Fatal("a cue canceled the build held for a reader")
	}
	close(release)
	if err := <-unlucky; err != nil {
		t.Errorf("the reader who lost two builds: %v", err)
	}
}

// TestAdminIndexCountsTheRankingsItKeeps pins the bound against what a
// search leaves behind: the rankings an index keeps get the room the bound
// has left once its search index is built, never the room it had before, so
// an index that is kept is within the bound after every search.
func TestAdminIndexCountsTheRankingsItKeeps(t *testing.T) {
	// What the search index of such a lineup holds, from a twin.
	twin := indexOf(1000)
	twin.base.searchIndex()
	searchBytes := int(twin.base.search.indexBytes.Load())

	list := NewAdminChannels(nil)
	list.Keep()
	t.Cleanup(list.Close)
	x := indexOf(1000)
	list.read = func(context.Context) (*adminIndex, error) { return x, nil }
	// Room for the search index and 1,000 bytes more: less than one
	// ranking of every channel (4 bytes a place).
	list.maxBytes = x.cost() + searchBytes + 1000
	got, err := list.index(context.Background())
	if err != nil || list.kept != got {
		t.Fatalf("an index within the bound was not kept: %v", err)
	}
	for _, q := range []string{"channel", "channel 1", "channel 2", "c", "channel 3", "channel"} {
		match, err := list.match(context.Background(), got, AdminChannelFilter{Search: q})
		if err != nil {
			t.Fatal(q, err)
		}
		if q == "channel" && match.count() != 1000 {
			t.Fatalf("%q keeps %d of 1000", q, match.count())
		}
		list.mu.Lock()
		kept, cost := list.kept == got, got.cost()
		list.mu.Unlock()
		if kept && cost > list.maxBytes {
			t.Fatalf("after %q the index kept holds %d bytes under a bound of %d (search index %d, rankings %d, room %d)",
				q, cost, list.maxBytes, got.base.search.indexBytes.Load(), got.base.search.recentBytes.Load(), got.base.search.room.Load())
		}
		if !kept {
			t.Fatalf("after %q an index whose rankings alone passed the bound was let go; the rankings are what goes", q)
		}
	}
}

// TestAdminIndexBuildsNothingForAReaderWhoLeft pins who a build is for: a
// read whose context has ended starts none, and once the index is closed a
// build belongs to the one read that asked and ends with it.
func TestAdminIndexBuildsNothingForAReaderWhoLeft(t *testing.T) {
	list := NewAdminChannels(nil)
	list.Keep()
	began := make(chan context.Context, 4)
	list.read = func(ctx context.Context) (*adminIndex, error) {
		began <- ctx
		<-ctx.Done()
		return nil, ctx.Err()
	}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := list.index(gone); !errors.Is(err, context.Canceled) {
		t.Fatalf("a read that had left answered %v", err)
	}
	list.Close()
	if _, err := list.index(gone); !errors.Is(err, context.Canceled) {
		t.Fatalf("a read that had left a closed index answered %v", err)
	}
	if n := list.builds.Load(); n != 0 {
		t.Fatalf("%d builds were started for a reader who had left", n)
	}
	// Closed, a read's build is its own: it ends when the read does.
	reading, leave := context.WithCancel(context.Background())
	answered := make(chan error, 1)
	go func() { _, err := list.index(reading); answered <- err }()
	build := <-began
	leave()
	select {
	case <-build.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a closed index's build went on after the read that asked for it left")
	}
	if err := <-answered; !errors.Is(err, context.Canceled) {
		t.Fatalf("the read that left answered %v", err)
	}
}

// TestAdminChannelsRefuseAFilterBeforeAnyBuild pins the order of a read's
// two costs: a filter that cannot be read is refused before the index is
// asked for, so a request that will answer 422 never starts a build of the
// whole lineup.
func TestAdminChannelsRefuseAFilterBeforeAnyBuild(t *testing.T) {
	list := NewAdminChannels(nil)
	list.Keep()
	t.Cleanup(list.Close)
	list.read = func(context.Context) (*adminIndex, error) {
		return nil, errors.New("the index was asked for")
	}
	ctx := context.Background()
	bad := []AdminChannelFilter{
		{CollectionID: "col-1", Uncollected: true},
		{IDs: []string{""}},
		{IDs: make([]string, MaxAdminChannelIDs+1)},
		{Search: strings.Repeat("w", MaxSearchRunes+1)},
	}
	for i, filter := range bad {
		var field *FieldError
		if _, err := list.List(ctx, AdminChannelQuery{AdminChannelFilter: filter, Limit: 5}); !errors.As(err, &field) {
			t.Errorf("filter %d, the list: %v; want the filter refused", i, err)
		}
		if _, _, err := list.ListIDs(ctx, filter, 10); !errors.As(err, &field) {
			t.Errorf("filter %d, the ids: %v; want the filter refused", i, err)
		}
		if _, _, err := list.SwitchTargets(ctx, filter, true); !errors.As(err, &field) {
			t.Errorf("filter %d, a switch: %v; want the filter refused", i, err)
		}
	}
	if n := list.builds.Load(); n != 0 {
		t.Errorf("%d builds were started for filters that are refused", n)
	}
}
