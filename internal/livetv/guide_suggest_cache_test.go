package livetv

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// guideShelf is the stored guide channels a cache reads, by guide source:
// it counts the whole reads, can hold them at a gate, and tracks how many
// run at once.
type guideShelf struct {
	mu       sync.Mutex
	listed   map[string][]GuideChannel
	gone     map[string]bool
	reads    atomic.Int64
	running  atomic.Int64
	most     atomic.Int64
	gate     chan struct{}
	entered  chan string
	byKeyFor atomic.Int64
	// onRead, when set, is told of each whole read as it starts.
	onRead func(id string)
}

func newGuideShelf() *guideShelf {
	return &guideShelf{listed: map[string][]GuideChannel{}, gone: map[string]bool{}}
}

func (g *guideShelf) AllGuideChannels(ctx context.Context, id string) ([]GuideChannel, error) {
	g.reads.Add(1)
	n := g.running.Add(1)
	defer g.running.Add(-1)
	for {
		top := g.most.Load()
		if n <= top || g.most.CompareAndSwap(top, n) {
			break
		}
	}
	if g.onRead != nil {
		g.onRead(id)
	}
	if g.entered != nil {
		g.entered <- id
	}
	if g.gate != nil {
		select {
		case <-g.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.gone[id] {
		return nil, ErrNotFound
	}
	return slices.Clone(g.listed[id]), nil
}

func (g *guideShelf) GuideChannelsByKey(_ context.Context, id, key string) ([]GuideChannel, error) {
	g.byKeyFor.Add(1)
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []GuideChannel
	for _, c := range g.listed[id] {
		if strings.EqualFold(c.Key, key) {
			out = append(out, c)
		}
	}
	return out, nil
}

// shelfGuide stores n made-up guide channels for id and answers the guide
// source as a refresh of generation leaves it.
func (g *guideShelf) shelfGuide(id string, n int, generation int64) GuideSource {
	g.mu.Lock()
	defer g.mu.Unlock()
	var list []GuideChannel
	for i := range n {
		list = append(list, GuideChannel{Key: fmt.Sprintf("%s-%04d.test", id, i), DisplayNames: []string{fmt.Sprintf("Station %s %d", id, i)}})
	}
	list = append(list, GuideChannel{Key: id + "-zed.test", DisplayNames: []string{"Zed Channel"}})
	g.listed[id] = list
	return GuideSource{ID: id, Enabled: true, ChannelsGeneration: generation, ChannelCount: len(list)}
}

func zed(id string) MappableChannel {
	return MappableChannel{ID: "c", Name: "Zed Channel", GuideID: strings.ToUpper(id) + "-ZED.TEST"}
}

// A guide source's names are read and parsed once for each channel list a
// refresh stored, and a request that read the guide source before a later
// refresh stored another keeps the later one: what is kept never goes back.
func TestGuideNamesAreReadOnceAChannelList(t *testing.T) {
	ctx := t.Context()
	shelf := newGuideShelf()
	first := shelf.shelfGuide("g1", 10, 1)
	cache := &GuideNamesCache{}
	for range 3 {
		if _, err := cache.Suggest(ctx, zed("g1"), []GuideSource{first}, 5, shelf); err != nil {
			t.Fatal(err)
		}
	}
	if n := shelf.reads.Load(); n != 1 {
		t.Fatalf("%d reads of one channel list, want 1", n)
	}
	second := shelf.shelfGuide("g1", 12, 2)
	if _, err := cache.Suggest(ctx, zed("g1"), []GuideSource{second}, 5, shelf); err != nil || shelf.reads.Load() != 2 {
		t.Fatalf("after a refresh: %d reads, %v; want the new list read", shelf.reads.Load(), err)
	}
	if _, err := cache.Suggest(ctx, zed("g1"), []GuideSource{first}, 5, shelf); err != nil || shelf.reads.Load() != 2 {
		t.Fatalf("a request that read the source before the refresh: %d reads, %v; want the later list kept", shelf.reads.Load(), err)
	}
}

// The cache holds at most MaxBytes of names, whatever is asked: a guide
// source whose names would not fit beside those a request is still using,
// or that would not fit alone, is not read whole; the request gets, from
// it, only the guide channel the channel's guide id names, and says so.
// Names nothing is using are let go, least recently used first.
func TestGuideNamesStayWithinTheirBound(t *testing.T) {
	ctx := t.Context()
	shelf := newGuideShelf()
	a, b := shelf.shelfGuide("a", 200, 1), shelf.shelfGuide("b", 200, 1)
	one := NewGuideNames("a", shelf.listed["a"]).Bytes()
	cache := &GuideNamesCache{MaxBytes: one * 3 / 2}

	got, err := cache.Suggest(ctx, zed("b"), []GuideSource{a, b}, 5, shelf)
	if err != nil || !got.Partial || shelf.reads.Load() != 1 {
		t.Fatalf("two guides that do not fit together: %+v, %d whole reads, %v; want one read and a partial answer", got, shelf.reads.Load(), err)
	}
	if keys := suggestKeys(got.Items); !slices.Contains(keys, "b/b-zed.test:guide_id") || !slices.Contains(keys, "a/a-zed.test:same_name") {
		t.Fatalf("partial answer %v: want a's by name and b's by its guide id", keys)
	}
	if used := cache.bytes(); used > cache.MaxBytes {
		t.Fatalf("%d bytes kept, bound %d", used, cache.MaxBytes)
	}
	if _, err := cache.Suggest(ctx, zed("b"), []GuideSource{b}, 5, shelf); err != nil || shelf.reads.Load() != 2 {
		t.Fatalf("b alone: %d whole reads, %v; want b read in a's room", shelf.reads.Load(), err)
	}
	if used := cache.bytes(); used > cache.MaxBytes || cache.kept("a") {
		t.Fatalf("%d bytes kept, a kept %v; want a let go for b", used, cache.kept("a"))
	}

	huge := shelf.shelfGuide("huge", 2000, 1)
	reads := shelf.reads.Load()
	got, err = cache.Suggest(ctx, zed("huge"), []GuideSource{huge}, 5, shelf)
	if err != nil || !got.Partial || shelf.reads.Load() != reads || !slices.Equal(suggestKeys(got.Items), []string{"huge/huge-zed.test:guide_id"}) {
		t.Fatalf("a guide larger than the bound: %v partial %v, %d whole reads, %v", suggestKeys(got.Items), got.Partial, shelf.reads.Load()-reads, err)
	}
}

// Each pair fits its pre-index budget. The numeric alias saves enough for
// the bucket offsets alone, so the final check must count the candidates too.
func TestGuideIndexPreservesNameSuggestionsAtTheCacheLimit(t *testing.T) {
	for _, tc := range []struct {
		format      string
		numberAlias bool
		budget      int64
	}{
		{"The Alpha TV Network %05d", false, 41 << 10},
		{"The %05d Alpha TV Network", false, 41 << 10},
		{"%05d Alpha", true, 48 << 10},
	} {
		shelf := newGuideShelf()
		guides := []GuideSource{shelf.shelfGuide("a", 31, 1), shelf.shelfGuide("b", 31, 1)}
		for _, channels := range shelf.listed {
			for i := range channels {
				channels[i].DisplayNames = []string{fmt.Sprintf(tc.format, i)}
				if tc.numberAlias {
					channels[i].DisplayNames = append(channels[i].DisplayNames, fmt.Sprintf("%05d", i))
				}
			}
		}
		beacon := strings.Replace(fmt.Sprintf(tc.format, 31), "Alpha", "Beacon", 1)
		shelf.listed["b"][31].DisplayNames[0] = beacon
		cache := &GuideNamesCache{MaxBytes: tc.budget}
		got, err := cache.Suggest(t.Context(), MappableChannel{Name: beacon + " HD"}, guides, 5, shelf)
		if err != nil || got.Partial || !slices.Equal(suggestKeys(got.Items), []string{"b/b-zed.test:similar"}) {
			t.Errorf("%q: got %+v, %v; want the second guide's similar name", beacon, got, err)
		}
	}
}

// One guide source's names are built at a time in the whole cache, however
// many requests ask for different ones at once.
func TestOneGuideIsBuiltAtATime(t *testing.T) {
	ctx := t.Context()
	shelf := newGuideShelf()
	shelf.gate, shelf.entered = make(chan struct{}), make(chan string, 4)
	cache := &GuideNamesCache{}
	var wg sync.WaitGroup
	for _, id := range []string{"a", "b", "c"} {
		source := shelf.shelfGuide(id, 20, 1)
		wg.Go(func() {
			if _, err := cache.Suggest(ctx, zed(id), []GuideSource{source}, 5, shelf); err != nil {
				t.Error(err)
			}
		})
	}
	for range 3 {
		<-shelf.entered
		shelf.gate <- struct{}{}
	}
	wg.Wait()
	if most := shelf.most.Load(); most != 1 {
		t.Fatalf("%d guides read at once, want 1", most)
	}
}

// A request that stops waiting for a guide's names is answered at once,
// and the build it started goes on: the next request finds the names
// without reading the guide again.
func TestAWaiterThatGivesUpLeavesTheBuildRunning(t *testing.T) {
	shelf := newGuideShelf()
	shelf.gate, shelf.entered = make(chan struct{}), make(chan string, 1)
	source := shelf.shelfGuide("g1", 20, 1)
	cache := &GuideNamesCache{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := cache.Suggest(ctx, zed("g1"), []GuideSource{source}, 5, shelf)
		done <- err
	}()
	<-shelf.entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("a request that gave up: %v, want it answered as canceled", err)
	}
	close(shelf.gate)
	got, err := cache.Suggest(t.Context(), zed("g1"), []GuideSource{source}, 5, shelf)
	if err != nil || len(got.Items) == 0 || shelf.reads.Load() != 1 {
		t.Fatalf("the next request: %v, %d reads, %v; want the build the first started", suggestKeys(got.Items), shelf.reads.Load(), err)
	}
}

// Names no request has used for Idle are let go, and so are those of a
// guide source that is deleted or turned off.
func TestGuideNamesNoOneUsesAreLetGo(t *testing.T) {
	ctx := t.Context()
	shelf := newGuideShelf()
	a, b := shelf.shelfGuide("a", 10, 1), shelf.shelfGuide("b", 10, 1)
	now := time.Unix(1_700_000_000, 0)
	cache := &GuideNamesCache{Idle: time.Minute, Now: func() time.Time { return now }}
	if _, err := cache.Suggest(ctx, zed("a"), []GuideSource{a}, 5, shelf); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := cache.Suggest(ctx, zed("b"), []GuideSource{b}, 5, shelf); err != nil {
		t.Fatal(err)
	}
	if cache.kept("a") || !cache.kept("b") {
		t.Fatalf("a kept %v, b kept %v; want a let go after its idle time", cache.kept("a"), cache.kept("b"))
	}
	cache.Forget("b")
	if cache.kept("b") || cache.bytes() != 0 {
		t.Fatalf("a forgotten guide source: kept %v, %d bytes", cache.kept("b"), cache.bytes())
	}
}

// A guide source deleted while a request reads it is passed over: the
// other guide sources still answer.
func TestAGuideSourceDeletedMidReadIsPassedOver(t *testing.T) {
	shelf := newGuideShelf()
	a, b := shelf.shelfGuide("a", 10, 1), shelf.shelfGuide("b", 10, 1)
	shelf.gone["a"] = true
	got, err := (&GuideNamesCache{}).Suggest(t.Context(), zed("b"), []GuideSource{a, b}, 5, shelf)
	if err != nil || !slices.Contains(suggestKeys(got.Items), "b/b-zed.test:guide_id") {
		t.Fatalf("%v, %v; want b's suggestions", suggestKeys(got.Items), err)
	}
}

// A guide source that is off, or that no refresh has stored a channel list
// for, offers nothing and is not read.
func TestGuideSourcesThatCannotPublishAreNotRead(t *testing.T) {
	shelf := newGuideShelf()
	off, never, on := shelf.shelfGuide("off", 5, 1), shelf.shelfGuide("never", 5, 0), shelf.shelfGuide("on", 5, 1)
	off.Enabled = false
	got, err := (&GuideNamesCache{}).Suggest(t.Context(), MappableChannel{Name: "Zed Channel"}, []GuideSource{off, never, on}, 10, shelf)
	if err != nil || !slices.Equal(suggestKeys(got.Items), []string{"on/on-zed.test:same_name"}) || shelf.reads.Load() != 1 {
		t.Fatalf("%v, %d reads, %v", suggestKeys(got.Items), shelf.reads.Load(), err)
	}
}

// A guide whose names take more than half the bound is read again for its
// next channel list: its older names, which no request uses, make room.
func TestALargeGuidesNextListReplacesItsNames(t *testing.T) {
	ctx := t.Context()
	shelf := newGuideShelf()
	first := shelf.shelfGuide("big", 200, 1)
	one := NewGuideNames("big", shelf.listed["big"]).Bytes()
	cache := &GuideNamesCache{MaxBytes: one * 3 / 2}
	if got, err := cache.Suggest(ctx, zed("big"), []GuideSource{first}, 5, shelf); err != nil || got.Partial {
		t.Fatalf("first list: partial %v, %v", got.Partial, err)
	}
	next := shelf.shelfGuide("big", 200, 2)
	got, err := cache.Suggest(ctx, zed("big"), []GuideSource{next}, 5, shelf)
	if err != nil || got.Partial || shelf.reads.Load() != 2 {
		t.Fatalf("the next list: partial %v, %d reads, %v; want it read in the older names' room", got.Partial, shelf.reads.Load(), err)
	}
	if used := cache.bytes(); used > cache.MaxBytes {
		t.Fatalf("%d bytes kept, bound %d", used, cache.MaxBytes)
	}
}

// A guide whose names turn out larger than counted before its build is not
// kept past the bound: the request gets the partial answer, and the cache
// holds no more than MaxBytes.
func TestAGuideLargerThanItsEstimateIsNotKeptPastTheBound(t *testing.T) {
	ctx := t.Context()
	shelf := newGuideShelf()
	source := shelf.shelfGuide("long", 50, 1)
	for i := range shelf.listed["long"] {
		shelf.listed["long"][i].DisplayNames = append(shelf.listed["long"][i].DisplayNames,
			strings.Repeat(fmt.Sprintf("Very Long Made Up Station Name %d ", i), 20))
	}
	cache := &GuideNamesCache{MaxBytes: guideNamesBytesPerChannel * int64(source.ChannelCount) * 2}
	if actual := NewGuideNames("long", shelf.listed["long"]).Bytes(); actual <= cache.MaxBytes {
		t.Fatalf("the made-up guide holds %d bytes, not more than the bound %d", actual, cache.MaxBytes)
	}
	got, err := cache.Suggest(ctx, zed("long"), []GuideSource{source}, 5, shelf)
	if err != nil || !got.Partial || !slices.Equal(suggestKeys(got.Items), []string{"long/long-zed.test:guide_id"}) {
		t.Fatalf("%v partial %v, %v; want the partial answer", suggestKeys(got.Items), got.Partial, err)
	}
	if used := cache.bytes(); used > cache.MaxBytes || cache.kept("long") {
		t.Fatalf("%d bytes kept (bound %d), kept %v", used, cache.MaxBytes, cache.kept("long"))
	}
}

// Names a request is still using stay counted after a newer channel list
// replaced them, until that request is done: the bound covers what is held.
func TestReplacedNamesInUseStayCounted(t *testing.T) {
	ctx := t.Context()
	shelf := newGuideShelf()
	first, other := shelf.shelfGuide("g", 200, 1), shelf.shelfGuide("h", 200, 1)
	one := NewGuideNames("g", shelf.listed["g"]).Bytes()
	cache := &GuideNamesCache{MaxBytes: one * 22 / 10}
	held, err := cache.names(ctx, first, shelf)
	if err != nil {
		t.Fatal(err)
	}
	second := shelf.shelfGuide("g", 200, 2)
	newer, err := cache.names(ctx, second, shelf)
	if err != nil {
		t.Fatalf("a newer list beside the older names in use: %v", err)
	}
	// Both lists are in use: a third guide's names do not fit beside them.
	if _, err := cache.names(ctx, other, shelf); !errors.Is(err, errGuideTooLarge) {
		t.Fatalf("a third guide while the replaced names are in use: %v, want it not to fit", err)
	}
	if used := cache.bytes(); used > cache.MaxBytes {
		t.Fatalf("%d bytes held, bound %d", used, cache.MaxBytes)
	}
	cache.release([]*guideNamesEntry{held, newer})
	if _, err := cache.names(ctx, other, shelf); err != nil {
		t.Fatalf("once the replaced names are released: %v", err)
	}
}

// Each guide source is counted, before its build, at what its own channels'
// names held when it was last read: a small guide of long names does not
// make a large guide of short names look too large to read.
func TestEachGuideIsEstimatedByItsOwnNames(t *testing.T) {
	ctx := t.Context()
	shelf := newGuideShelf()
	var verbose []GuideChannel
	for i := range 10 {
		verbose = append(verbose, GuideChannel{Key: fmt.Sprintf("v-%d.test", i), DisplayNames: []string{
			strings.Repeat(fmt.Sprintf("Verbose Station %d ", i), 15), strings.Repeat(fmt.Sprintf("Alt Verbose %d ", i), 15)}})
	}
	shelf.listed["small"] = verbose
	small := GuideSource{ID: "small", Enabled: true, ChannelsGeneration: 1, ChannelCount: len(verbose)}
	normal := shelf.shelfGuide("normal", 1000, 1)
	both := NewGuideNames("small", verbose).Bytes() + NewGuideNames("normal", shelf.listed["normal"]).Bytes()
	cache := &GuideNamesCache{MaxBytes: both * 2}
	got, err := cache.Suggest(ctx, zed("normal"), []GuideSource{small, normal}, 5, shelf)
	if err != nil || got.Partial || !cache.kept("normal") {
		t.Fatalf("partial %v, normal kept %v, %v; want both guides read", got.Partial, cache.kept("normal"), err)
	}
}

// A guide that turns out too large for the bound lets go of nothing to make
// room it will not use, and is not read again for the same channel list:
// what it held is what it is counted at next time.
func TestAGuideThatCannotFitLetsGoOfNothing(t *testing.T) {
	ctx := t.Context()
	shelf := newGuideShelf()
	a, b := shelf.shelfGuide("a", 100, 1), shelf.shelfGuide("b", 100, 1)
	var long []GuideChannel
	for i := range 50 {
		long = append(long, GuideChannel{Key: fmt.Sprintf("h-%d.test", i),
			DisplayNames: []string{strings.Repeat(fmt.Sprintf("Massive Name %d ", i), 200)}})
	}
	shelf.listed["huge"] = long
	huge := GuideSource{ID: "huge", Enabled: true, ChannelsGeneration: 1, ChannelCount: len(long)}
	cache := &GuideNamesCache{MaxBytes: NewGuideNames("a", shelf.listed["a"]).Bytes() + NewGuideNames("b", shelf.listed["b"]).Bytes() + 80_000}
	if _, err := cache.Suggest(ctx, zed("a"), []GuideSource{a, b}, 5, shelf); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		got, err := cache.Suggest(ctx, zed("huge"), []GuideSource{huge}, 5, shelf)
		if err != nil || !got.Partial {
			t.Fatalf("partial %v, %v; want the partial answer", got.Partial, err)
		}
	}
	if !cache.kept("a") || !cache.kept("b") || cache.kept("huge") || shelf.reads.Load() != 3 {
		t.Fatalf("a kept %v, b kept %v, huge kept %v, %d reads; want a and b kept and huge read once",
			cache.kept("a"), cache.kept("b"), cache.kept("huge"), shelf.reads.Load())
	}
}

// A guide source forgotten (turned off or deleted) while its names build
// is not kept, not read again, and offers its waiting requests nothing.
func TestAGuideForgottenWhileItBuildsIsNotKept(t *testing.T) {
	ctx := t.Context()
	shelf := newGuideShelf()
	shelf.gate, shelf.entered = make(chan struct{}), make(chan string, 4)
	g1, g2 := shelf.shelfGuide("g1", 20, 1), shelf.shelfGuide("g2", 20, 1)
	cache := &GuideNamesCache{}
	type answer struct {
		got GuideSuggestions
		err error
	}
	done := make(chan answer, 1)
	go func() {
		got, err := cache.Suggest(ctx, MappableChannel{Name: "Zed Channel"}, []GuideSource{g1, g2}, 5, shelf)
		done <- answer{got, err}
	}()
	<-shelf.entered
	cache.Forget("g1")
	close(shelf.gate)
	a := <-done
	if a.err != nil || !slices.Equal(suggestKeys(a.got.Items), []string{"g2/g2-zed.test:same_name"}) {
		t.Fatalf("%v, %v; want only g2's suggestions", suggestKeys(a.got.Items), a.err)
	}
	if shelf.reads.Load() != 2 || cache.kept("g1") {
		t.Fatalf("%d reads, g1 kept %v; want g1 read once and not kept", shelf.reads.Load(), cache.kept("g1"))
	}
}

// Names a request had built are its own from the moment the build ends:
// the request holds them while it waits, so nothing can let them go
// between the build's end and the request reading them.
func TestNamesJustBuiltAreHeldForTheirRequest(t *testing.T) {
	shelf := newGuideShelf()
	shelf.gate, shelf.entered = make(chan struct{}), make(chan string, 1)
	source := shelf.shelfGuide("g", 20, 1)
	cache := &GuideNamesCache{}
	hold, done := make(chan struct{}), make(chan error, 1)
	go func() {
		entry, err := cache.names(t.Context(), source, shelf)
		<-hold
		if err == nil {
			cache.release([]*guideNamesEntry{entry})
		}
		done <- err
	}()
	<-shelf.entered
	cache.mu.Lock()
	entry := cache.entries["g"]
	waiting := entry.users
	cache.mu.Unlock()
	close(shelf.gate)
	<-entry.ready
	cache.mu.Lock()
	idle := cache.idleLocked(entry)
	cache.mu.Unlock()
	close(hold)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if waiting != 1 || idle {
		t.Fatalf("held by %d requests while it built, idle %v once built; want held by its request throughout", waiting, idle)
	}
}

// A guide id with spaces around it finds its guide channel in the partial
// answer as it does in the whole one.
func TestThePartialAnswerTrimsTheGuideID(t *testing.T) {
	shelf := newGuideShelf()
	big := shelf.shelfGuide("big", 200, 1)
	got, err := (&GuideNamesCache{MaxBytes: 1024}).Suggest(t.Context(),
		MappableChannel{ID: "c", Name: "Unrelated", GuideID: "  big-zed.test "}, []GuideSource{big}, 5, shelf)
	if err != nil || !got.Partial || !slices.Equal(suggestKeys(got.Items), []string{"big/big-zed.test:guide_id"}) {
		t.Fatalf("%v partial %v, %v", suggestKeys(got.Items), got.Partial, err)
	}
}

// One build turn covers a guide's read, its parse and the check of its fit:
// the next guide is not read while the last one's channels are still being
// parsed.
func TestTheNextGuideIsReadOnceTheLastIsBuilt(t *testing.T) {
	ctx := t.Context()
	shelf := newGuideShelf()
	shelf.gate, shelf.entered = make(chan struct{}), make(chan string, 2)
	a, b := shelf.shelfGuide("a", 20000, 1), shelf.shelfGuide("b", 10, 1)
	cache := &GuideNamesCache{}
	var aEntry *guideNamesEntry
	var builtFirst atomic.Bool
	shelf.onRead = func(id string) {
		if id == "b" && aEntry != nil {
			select {
			case <-aEntry.ready:
				builtFirst.Store(true)
			default:
			}
		}
	}
	done := make(chan error, 2)
	go func() { _, err := cache.Suggest(ctx, zed("a"), []GuideSource{a}, 5, shelf); done <- err }()
	<-shelf.entered
	cache.mu.Lock()
	aEntry = cache.entries["a"]
	cache.mu.Unlock()
	go func() { _, err := cache.Suggest(ctx, zed("b"), []GuideSource{b}, 5, shelf); done <- err }()
	queued := func() bool {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		return cache.entries["b"] != nil
	}
	for !queued() {
		time.Sleep(time.Millisecond) //nolint:forbidigo // until the second request has queued its build
	}
	close(shelf.gate)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if !builtFirst.Load() {
		t.Fatal("the next guide was read while the last one was still being built")
	}
}

// A build a newer channel list replaced while it read is held to the bound
// as any other: names larger than counted that would not fit are not handed
// to the request that asked before the newer list, which gets the partial
// answer, and the cache holds no more than MaxBytes.
func TestABuildReplacedMidReadIsHeldToTheBound(t *testing.T) {
	ctx := t.Context()
	shelf := newGuideShelf()
	shelf.gate, shelf.entered = make(chan struct{}), make(chan string, 2)
	lengthen := func() {
		shelf.mu.Lock()
		defer shelf.mu.Unlock()
		for i := range shelf.listed["long"] {
			shelf.listed["long"][i].DisplayNames = append(shelf.listed["long"][i].DisplayNames,
				strings.Repeat(fmt.Sprintf("Very Long Made Up Station Name %d ", i), 20))
		}
	}
	first := shelf.shelfGuide("long", 50, 1)
	lengthen()
	cache := &GuideNamesCache{MaxBytes: guideNamesBytesPerChannel * int64(first.ChannelCount) * 2}
	if actual := NewGuideNames("long", shelf.listed["long"]).Bytes(); actual <= cache.MaxBytes {
		t.Fatalf("the made-up guide holds %d bytes, not more than the bound %d", actual, cache.MaxBytes)
	}
	type answer struct {
		entry *guideNamesEntry
		err   error
	}
	older := make(chan answer, 1)
	go func() {
		entry, err := cache.names(ctx, first, shelf)
		older <- answer{entry, err}
	}()
	<-shelf.entered
	// The newer list replaces the older build while it reads; its request
	// stops waiting at once and leaves its build queued for the turn.
	second := shelf.shelfGuide("long", 50, 2)
	lengthen()
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := cache.names(gone, second, shelf); !errors.Is(err, context.Canceled) {
		t.Fatalf("the newer list's request: %v, want it to stop waiting", err)
	}
	shelf.gate <- struct{}{}
	got := <-older
	used := cache.bytes()
	if got.entry != nil {
		cache.release([]*guideNamesEntry{got.entry})
	}
	close(shelf.gate)
	if !errors.Is(got.err, errGuideTooLarge) || used > cache.MaxBytes {
		t.Fatalf("the replaced build: %v, %d bytes held (bound %d); want it not to fit and the bound kept", got.err, used, cache.MaxBytes)
	}
}
