//go:build !silo_node

package channellogo

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// warmEvery is how often a test's warmer reads the stamps.
const testWarmEvery = 20 * time.Millisecond

// fakeWarm is the database as the warmer reads it: a stamp for each source
// and guide source that is turned on, and the channels each one's refresh
// warms.
type fakeWarm struct {
	mu       sync.Mutex
	stamps   map[string]string
	channels map[string][]string
	reads    map[string]int
}

func newFakeWarm() *fakeWarm {
	return &fakeWarm{stamps: map[string]string{}, channels: map[string][]string{}, reads: map[string]int{}}
}

func (f *fakeWarm) WarmStamps(context.Context) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.stamps), nil
}

func (f *fakeWarm) WarmChannels(_ context.Context, key string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads[key]++
	return slices.Clone(f.channels[key]), nil
}

func (f *fakeWarm) set(key, stamp string, ids []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stamps[key], f.channels[key] = stamp, ids
}

func (f *fakeWarm) drop(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.stamps, key)
	delete(f.channels, key)
}

func (f *fakeWarm) readsOf(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads[key]
}

// warmSetup is a source of n channels, ch-0 to ch-<n-1>, each naming its own
// logo at base/l/<i>.png, under the key "source:src" with stamp "1".
type warmSetup struct {
	*harness
	warm *fakeWarm
	ids  []string
	base string
}

func newWarmSetup(t *testing.T, base string, n int, configure func(*harness, *Config)) *warmSetup {
	t.Helper()
	return newWarmSetupOf(t, base, n, true, configure)
}

// newWarmSetupOf is newWarmSetup with the source's stamp left out when
// listed is false: nothing is warmed until the test sets it.
func newWarmSetupOf(t *testing.T, base string, n int, listed bool, configure func(*harness, *Config)) *warmSetup {
	t.Helper()
	w := &warmSetup{warm: newFakeWarm(), base: base}
	w.harness = newHarnessOf(t, func(h *harness, cfg *Config) {
		for i := range n {
			id := fmt.Sprintf("ch-%d", i)
			h.candidates.set(id, playlistLogo(fmt.Sprintf("%s/l/%d.png", base, i)))
			w.ids = append(w.ids, id)
		}
		if listed {
			w.warm.set("source:src", "1", slices.Clone(w.ids))
		}
		cfg.Warm, cfg.warmEvery = w.warm, testWarmEvery
		if configure != nil {
			configure(h, cfg)
		}
	})
	return w
}

// storedOf counts the channels among ids whose logo is stored.
func (w *warmSetup) storedOf(ids []string) int {
	n := 0
	for _, id := range ids {
		w.candidates.mu.Lock()
		list := w.candidates.byID[id]
		w.candidates.mu.Unlock()
		if len(list) > 0 && w.svc.stored(w.svc.signer.digest(list[0].Address.Reveal())) {
			n++
		}
	}
	return n
}

// settle lets the warmer read the stamps several times over.
func settle() {
	time.Sleep(15 * testWarmEvery) //nolint:forbidigo // several warmer passes, to show they add nothing
}

func tinyLogoHost(t *testing.T) *logoHost {
	t.Helper()
	tiny := pngOf(t, 8, 8)
	return newLogoHost(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tiny) })
}

// At start the server fetches the logo of every channel viewers can see,
// once each, and a viewer's first look is then served from disk. They are
// more than warming queues at a time (warmStep).
func TestWarmingFetchesASourcesLogosOnceAtStart(t *testing.T) {
	host := tinyLogoHost(t)
	w := newWarmSetup(t, host.URL, 20, nil)
	waitFor(t, "every logo stored", func() bool { return w.storedOf(w.ids) == 20 })
	settle()
	if n := host.requests.Load(); n != 20 {
		t.Errorf("%d requests to the logo host for 20 logos", n)
	}
	before := host.requests.Load()
	rec, err := w.get(w.urlOf("ch-7"), "", nil)
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("a warmed logo: %v, %d", err, rec.Code)
	}
	if n := host.requests.Load() - before; n != 0 {
		t.Errorf("a warmed logo cost %d requests", n)
	}
}

// A refresh warms the channels it added and nothing already stored.
func TestARefreshWarmsOnlyWhatIsNotStored(t *testing.T) {
	host := tinyLogoHost(t)
	w := newWarmSetup(t, host.URL, 8, nil)
	waitFor(t, "every logo stored", func() bool { return w.storedOf(w.ids) == 8 })
	ids := slices.Clone(w.ids)
	for i := 8; i < 12; i++ {
		id := fmt.Sprintf("ch-%d", i)
		w.candidates.set(id, playlistLogo(fmt.Sprintf("%s/l/%d.png", host.URL, i)))
		ids = append(ids, id)
	}
	w.warm.set("source:src", "2", ids)
	waitFor(t, "the new channels' logos stored", func() bool { return w.storedOf(ids) == 12 })
	settle()
	if n := host.requests.Load(); n != 12 {
		t.Errorf("%d requests to the logo host for 12 logos", n)
	}
}

// A source refreshed twice while its logos are being warmed is warmed once.
func TestASourceRefreshedTwiceWhileWarmingIsWarmedOnce(t *testing.T) {
	logo := pngOf(t, 8, 8)
	host := newLogoHost(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // a provider that takes a moment
		_, _ = w.Write(logo)
	})
	w := newWarmSetup(t, host.URL, 20, nil)
	waitFor(t, "warming under way", func() bool { return host.requests.Load() >= 5 })
	w.warm.set("source:src", "2", w.ids)
	time.Sleep(3 * testWarmEvery) //nolint:forbidigo // the warmer reads the first change
	w.warm.set("source:src", "3", w.ids)
	waitFor(t, "every logo stored", func() bool { return w.storedOf(w.ids) == 20 })
	settle()
	if n := host.requests.Load(); n != 20 {
		t.Errorf("%d requests to the logo host for 20 logos refreshed twice", n)
	}
}

// Nothing is warmed while live channels are off; turning them on warms.
func TestNothingWarmsWhileLiveIsOff(t *testing.T) {
	host := tinyLogoHost(t)
	w := newWarmSetup(t, host.URL, 10, func(h *harness, _ *Config) { h.live.Store(false) })
	settle()
	if n := host.requests.Load(); n != 0 {
		t.Fatalf("%d logo requests with live channels off", n)
	}
	w.live.Store(true)
	w.svc.SettingsWritten(context.Background())
	waitFor(t, "every logo stored once live is on", func() bool { return w.storedOf(w.ids) == 10 })
}

// Turning live channels off, or the source, stops a warming under way:
// what is queued is dropped, and only what had started ends.
func TestWarmingStopsWhenLiveOrTheSourceIsTurnedOff(t *testing.T) {
	for _, off := range []string{"live", "source"} {
		t.Run(off, func(t *testing.T) {
			logo := pngOf(t, 8, 8)
			host := newLogoHost(t, func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(30 * time.Millisecond) //nolint:forbidigo // a provider that takes a moment
				_, _ = w.Write(logo)
			})
			w := newWarmSetup(t, host.URL, 100, nil)
			waitFor(t, "warming under way", func() bool { return host.requests.Load() >= 3 })
			if off == "live" {
				w.live.Store(false)
				w.svc.SettingsWritten(context.Background())
			} else {
				w.warm.drop("source:src")
				time.Sleep(3 * testWarmEvery) //nolint:forbidigo // the warmer reads the change
			}
			stopped := host.requests.Load()
			settle()
			settle()
			if n := host.requests.Load() - stopped; n > maxPerHost {
				t.Errorf("%d more logo requests after %s was turned off", n, off)
			}
		})
	}
}

// A logo a viewer waits for goes ahead of warming: warming takes at most
// half of each limit, so a viewer's fetch starts at once even while every
// warming fetch to the host hangs.
func TestAViewerGoesAheadOfWarming(t *testing.T) {
	tiny, release := pngOf(t, 8, 8), make(chan struct{})
	host := newLogoHost(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/l/") {
			select {
			case <-release:
			case <-time.After(5 * time.Second):
			}
		}
		_, _ = w.Write(tiny)
	})
	defer close(release)
	w := newWarmSetup(t, host.URL, 20, nil)
	waitFor(t, "warming under way", func() bool { return host.inFlight.Load() >= 1 })
	time.Sleep(3 * hostSpacing) //nolint:forbidigo // past the host's spacing, so any free slot would be taken
	w.candidates.set("viewer", playlistLogo(host.URL+"/view.png"))
	start := time.Now()
	rec, err := w.get(w.urlOf("viewer"), "", nil)
	if err != nil || rec.Code != http.StatusOK {
		t.Fatalf("the viewer's logo while warming: %v", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("the viewer's logo took %v behind warming", took)
	}
}

// Warming a source larger than the fetch queue feeds it in steps: the
// queue never holds more than a step of warming, and a viewer's request is
// never refused for room.
func TestWarmingFeedsTheQueueInSteps(t *testing.T) {
	tiny, release := pngOf(t, 8, 8), make(chan struct{})
	host := newLogoHost(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/l/") {
			select {
			case <-release:
			case <-time.After(5 * time.Second):
			}
		}
		_, _ = w.Write(tiny)
	})
	defer close(release)
	w := newWarmSetup(t, host.URL, maxQueued+500, nil)
	waitFor(t, "warming under way", func() bool { return host.inFlight.Load() >= 1 })
	for range 10 {
		w.svc.fetcher.mu.Lock()
		queued := len(w.svc.fetcher.queue)
		w.svc.fetcher.mu.Unlock()
		if queued > warmStep {
			t.Fatalf("%d fetches queued; warming feeds at most %d at a time", queued, warmStep)
		}
		time.Sleep(testWarmEvery) //nolint:forbidigo // look again after a warmer pass
	}
	w.candidates.set("viewer", playlistLogo(host.URL+"/view.png"))
	if rec, err := w.get(w.urlOf("viewer"), "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("the viewer's logo while warming: %v", err)
	}
}

// Warming has room of its own in the fetch queue: with warming queued,
// viewers still get all of theirs, and warming goes on while theirs is full.
func TestWarmingTakesNoRoomFromViewers(t *testing.T) {
	tiny, warmGo, viewersGo := pngOf(t, 8, 8), make(chan struct{}), make(chan struct{})
	warmHost := newLogoHost(t, func(w http.ResponseWriter, _ *http.Request) {
		<-warmGo
		_, _ = w.Write(tiny)
	})
	viewerHost := newLogoHost(t, func(w http.ResponseWriter, _ *http.Request) {
		<-viewersGo
		_, _ = w.Write(tiny)
	})
	defer close(viewersGo)
	w := newWarmSetup(t, warmHost.URL, 30, nil)
	waitFor(t, "warming queued", func() bool {
		w.svc.fetcher.mu.Lock()
		defer w.svc.fetcher.mu.Unlock()
		return len(w.svc.fetcher.queue) >= warmStep/2
	})
	// Viewers of another source, behind a host that hangs, fill the queue.
	accepted := 0
	for i := 0; ; i++ {
		c := Candidate{Address: livetv.NewSecret(fmt.Sprintf("%s/v/%d.png", viewerHost.URL, i)), Origin: OriginPlaylist, SourceID: "viewers"}
		if _, err := w.svc.fetcher.enqueue(w.svc.signer.digest(c.Address.Reveal()), c, false); err != nil {
			break
		}
		accepted++
	}
	if accepted < maxQueued {
		t.Errorf("viewers got %d places in the queue; warming took some of their %d", accepted, maxQueued)
	}
	close(warmGo)
	waitFor(t, "warming done with the viewers' queue full", func() bool { return w.storedOf(w.ids) == 30 })
}

// Warming passes over a logo whose fetch failed, within its horizon, when a
// guide refresh asks for its channel again.
func TestWarmingPassesOverAFailedLogo(t *testing.T) {
	tiny := pngOf(t, 8, 8)
	host := newLogoHost(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/l/0.png" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(tiny)
	})
	w := newWarmSetup(t, host.URL, 2, nil)
	waitFor(t, "the good logo stored", func() bool { return w.storedOf(w.ids[1:]) == 1 })
	waitFor(t, "both fetched", func() bool { return host.requests.Load() == 2 })
	w.warm.set("guide:g", "1", w.ids)
	waitFor(t, "the guide's channels read", func() bool { return w.warm.readsOf("guide:g") > 0 })
	settle()
	if n := host.requests.Load(); n != 2 {
		t.Errorf("%d requests; the failed logo was asked for again within its horizon", n)
	}
}

// A channel whose playlist logo is gone is shown its guide's icon, so that is
// what warming fetches for it.
func TestWarmingFetchesTheIconBehindADeadLogo(t *testing.T) {
	tiny := pngOf(t, 8, 8)
	host := newLogoHost(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/l/") {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(tiny)
	})
	w := newWarmSetupOf(t, host.URL, 3, false, nil)
	var icons []Candidate
	for _, id := range w.ids {
		icon := Candidate{Address: livetv.NewSecret(host.URL + "/icon/" + id + ".png"), Origin: OriginGuide, SourceID: "guide"}
		w.candidates.set(id, playlistLogo(host.URL+"/l/"+id+".png"), icon)
		icons = append(icons, icon)
	}
	w.warm.set("source:src", "1", w.ids)
	waitFor(t, "every icon stored", func() bool {
		return !slices.ContainsFunc(icons, func(c Candidate) bool { return !w.svc.stored(w.svc.signer.digest(c.Address.Reveal())) })
	})
	settle()
	if n := host.requests.Load(); n != 6 {
		t.Errorf("%d requests for three dead logos and three icons", n)
	}
}

// A refresh fetches again a stored logo older than RefreshAfter.
func TestWarmingRefreshesAStaleLogo(t *testing.T) {
	host := tinyLogoHost(t)
	w := newWarmSetup(t, host.URL, 3, nil)
	waitFor(t, "every logo stored", func() bool { return w.storedOf(w.ids) == 3 })
	w.advance(RefreshAfter + time.Hour)
	w.warm.set("source:src", "2", w.ids)
	waitFor(t, "every logo fetched again", func() bool { return host.requests.Load() == 6 })
}

// Warming stops short of the cache's bound, so it never evicts the logos
// viewers have looked at.
func TestWarmingNeverEvictsWhatViewersSee(t *testing.T) {
	var logos [][]byte
	for i := range 50 {
		logos = append(logos, pngOf(t, 40+i, 40+i))
	}
	host := newLogoHost(t, func(w http.ResponseWriter, r *http.Request) {
		var i int
		_, _ = fmt.Sscanf(r.URL.Path, "/l/%d.png", &i)
		_, _ = w.Write(logos[i%len(logos)])
	})
	w := newWarmSetupOf(t, host.URL, 200, false, nil)
	w.candidates.set("viewed", playlistLogo(host.URL+"/v.png"))
	if rec, err := w.get(w.urlOf("viewed"), "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("the viewer's logo: %v", err)
	}
	// The cache is bounded to about thirty logos like the one viewed.
	cache := w.svc.cache.Load()
	_, one := cache.stats()
	cache.mu.Lock()
	cache.max = 30 * one
	cache.mu.Unlock()
	w.warm.set("source:src", "1", w.ids)
	waitFor(t, "warming under way", func() bool { return host.requests.Load() > 5 })
	settle()
	settle()
	if !w.svc.stored(w.svc.signer.digest(host.URL + "/v.png")) {
		t.Error("warming evicted the logo a viewer looked at")
	}
	if n := host.requests.Load(); n >= 200 {
		t.Errorf("warming fetched %d logos into a cache bounded to about 30", n)
	}
}

// Saving ahead fills its share of the limit with one day's programs. The next
// day's take the place of those no guide names any more, and not of one a
// viewer saw since.
func TestSavingAheadMakesRoomForTheNextDay(t *testing.T) {
	var mu sync.Mutex
	served := 0
	up := newLogoHost(t, func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		served++
		picture := pngOf(t, 40+served%50, 40+served/50)
		mu.Unlock()
		_, _ = w.Write(picture)
	})
	day := func(name string) (ids []string, named map[string][]Candidate) {
		named = map[string][]Candidate{}
		for i := range 60 {
			id := fmt.Sprintf("%s-%d", name, i)
			ids = append(ids, id)
			named[id] = []Candidate{playlistLogo(up.URL + "/" + id + ".png")}
		}
		return ids, named
	}
	first, firstNamed := day("first")
	second, secondNamed := day("second")
	warm := newFakeWarm()
	warm.set("guide:g", "1", first)
	h := newHarnessOf(t, func(h *harness, cfg *Config) {
		cfg.Kind, cfg.Warm, cfg.warmEvery = ProgramImageKind, warm, testWarmEvery
		cfg.MaxBytes = 20_000
		maps.Copy(h.candidates.byID, firstNamed)
		maps.Copy(h.candidates.byID, secondNamed)
	})
	saved := func(ids []string) (n int) {
		for _, id := range ids {
			if h.svc.stored(h.svc.signer.digest(h.candidates.byID[id][0].identity())) {
				n++
			}
		}
		return n
	}
	waitFor(t, "the first day to fill warming's share", func() bool { return strings.Contains(h.logText(), "not warmed further") })
	before := saved(first)
	if before == 0 || before == len(first) {
		t.Fatalf("%d of the first day's saved; the test needs some and not all", before)
	}
	h.advance(25 * time.Hour)
	if _, err := h.get(h.urlOf(first[0]), "", nil); err != nil {
		t.Fatal(err)
	}
	warm.set("guide:g", "2", second)
	waitFor(t, "the next day's programs to be saved", func() bool { return saved(second) >= before/2 })
	if saved(first[:1]) != 1 {
		t.Error("what a viewer just saw made room")
	}
}
