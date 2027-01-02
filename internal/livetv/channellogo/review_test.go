//go:build !silo_node

package channellogo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// waitFor polls cond, the observable state a test waits on, for up to 10 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // between polls of observable state
	}
}

func (h *harness) getCtx(ctx context.Context, rawURL string) error {
	r := httptest.NewRequest(http.MethodGet, rawURL, nil).WithContext(ctx)
	return h.svc.ServeLogo(httptest.NewRecorder(), r)
}

func (h *harness) advance(d time.Duration) {
	later := h.now.Load().Add(d)
	h.now.Store(&later)
}

// Requests for a logo already being fetched join that fetch without
// reading the database, and so do requests that find the queue full.
func TestABurstForOneLogoReadsTheDatabaseAtMostOnce(t *testing.T) {
	h := newHarness(t)
	release, tiny := make(chan struct{}), pngOf(t, 8, 8)
	host := newLogoHost(t, func(w http.ResponseWriter, _ *http.Request) {
		<-release
		_, _ = w.Write(tiny)
	})
	h.candidates.set("ch", playlistLogo(host.URL+"/slow.png"))
	u := h.urlOf("ch")
	// What URLs read is not believed any more: the requests must read
	// it again, once between them.
	h.advance(viewTTL + time.Second)
	before := h.candidates.calls.Load()
	var wg sync.WaitGroup
	for range 15 {
		wg.Go(func() { _, _ = h.get(u, "", nil) })
	}
	waitFor(t, "the fetch to start", func() bool { return host.requests.Load() == 1 })
	close(release)
	wg.Wait()
	if n := h.candidates.calls.Load() - before; n > 1 {
		t.Errorf("15 requests for one logo read the database %d times, want at most 1", n)
	}
	if n := host.requests.Load(); n != 1 {
		t.Errorf("%d requests to the logo host, want 1", n)
	}
}

// adminCandidates names administrators what it names viewers.
type adminCandidates struct{ *fakeCandidates }

func (c adminCandidates) AdminCandidates(ctx context.Context, ids []string) (map[string][]Candidate, error) {
	return c.Candidates(ctx, ids)
}

// An administrator's page of stored logos costs what a viewer's does: one read of
// a channel while what it names is believed.
func TestAStoredLogoCostsAnAdministratorNoReadOfItsOwn(t *testing.T) {
	h := newHarnessOf(t, func(h *harness, cfg *Config) { cfg.Candidates = adminCandidates{h.candidates} })
	host := tinyLogoHost(t)
	h.candidates.set("ch", playlistLogo(host.URL+"/a.png"))
	u := h.svc.AdminLogoURLs(context.Background(), []string{"ch"})["ch"]
	if rec, err := h.get(u, "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("the logo: %v", err)
	}
	before := h.candidates.calls.Load()
	for range 10 {
		if rec, err := h.get(u, "", nil); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("the stored logo: %v", err)
		}
	}
	if n := h.candidates.calls.Load() - before; n != 0 {
		t.Errorf("ten requests for a stored logo read the database %d times", n)
	}
}

// A library scan can take all of the server's image decoding. A logo that finds
// no room there is asked for again soon, and is not passed over as a broken one.
func TestALogoThatFindsNoRoomToBeDecodedIsNotBroken(t *testing.T) {
	host := tinyLogoHost(t)
	h := newHarness(t)
	c := playlistLogo(host.URL + "/a.png")
	h.candidates.set("ch", c)
	u := h.urlOf("ch")
	h.svc.fetcher.mu.Lock()
	render := h.svc.fetcher.render
	h.svc.fetcher.render = func(context.Context, []byte) (map[int][]byte, error) { return nil, transient(codeDecodeBusy) }
	h.svc.fetcher.mu.Unlock()
	if _, err := h.get(u, "", nil); !errors.Is(err, ErrNotReady) {
		t.Errorf("without room to decode it: %v, want to be asked again", err)
	}
	if h.svc.fetcher.failedNow(h.svc.signer.digest(c.Address.Reveal()), c) {
		t.Error("the logo is passed over as a broken one")
	}
	h.svc.fetcher.mu.Lock()
	h.svc.fetcher.render = render
	h.svc.fetcher.mu.Unlock()
	if rec, err := h.get(u, "", nil); err != nil || rec.Code != http.StatusOK {
		t.Errorf("once there is room: %v", err)
	}
}

// A cache that cannot be written is said once in the log and
// remembered, so the logo is not fetched again on every request.
func TestACacheThatCannotBeWrittenIsNotARefetchLoop(t *testing.T) {
	h := newHarness(t)
	tiny := pngOf(t, 8, 8)
	host := newLogoHost(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tiny) })
	h.candidates.set("ch", playlistLogo(host.URL+"/a.png"))
	u := h.urlOf("ch")
	dir := h.svc.cfg.Dir
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	for range 3 {
		if err := h.getCtx(context.Background(), u); err == nil {
			t.Fatal("served a logo it could not store")
		}
	}
	if n := host.requests.Load(); n != 1 {
		t.Errorf("%d requests to the logo host, want 1", n)
	}
	if n := strings.Count(h.logs.String(), "could not be stored"); n != 1 {
		t.Errorf("the log says %d times that a logo could not be stored, want once: %s", n, h.logs.String())
	}
}

// A write cut short leaves nothing behind: no variant on disk that the
// index does not count.
func TestACutShortPutLeavesNoVariantBehind(t *testing.T) {
	cache, err := openDiskCacheFor(t.TempDir()+"/logos", 1<<20, time.Now, Sizes)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cache.close() }()
	d := strings.Repeat("a", digestHexLen)
	// The 128 variant's name is taken by a directory, so its rename fails
	// after the 64 one's could have succeeded.
	if err := cache.root.MkdirAll(variantName(d, 128), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cache.putAt(d, map[int][]byte{64: {1}, 128: {2}, 256: {3}}, time.Time{}, nil); err == nil {
		t.Fatal("put succeeded")
	}
	for _, size := range []int{64, 256} {
		if _, err := cache.root.Stat(variantName(d, size)); err == nil {
			t.Errorf("variant %d left on disk", size)
		}
	}
	entries, _ := os.ReadDir(cache.root.Name() + "/" + d[:2])
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Errorf("temporary file %s left", e.Name())
		}
	}
	if logos, bytes := cache.stats(); logos != 0 || bytes != 0 {
		t.Errorf("index has %d logos, %d bytes", logos, bytes)
	}
}

// A stored logo is served only while the channel still names it, as
// seen at most viewTTL ago, and hits do not read the database each time.
func TestStoredLogoStopsWhenTheChannelNoLongerNamesIt(t *testing.T) {
	h := newHarness(t)
	tiny := pngOf(t, 8, 8)
	host := newLogoHost(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tiny) })
	h.candidates.set("ch", playlistLogo(host.URL+"/a.png"))
	u := h.urlOf("ch")
	if rec, err := h.get(u, "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("first: %v", err)
	}
	before := h.candidates.calls.Load()
	for range 20 {
		rec, err := h.get(u, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "private, max-age=3600" {
			t.Fatalf("Cache-Control %q", cc)
		}
	}
	if n := h.candidates.calls.Load() - before; n != 0 {
		t.Errorf("20 hits read the database %d times", n)
	}
	h.candidates.set("ch") // the channel is turned off, deleted, or its logo replaced
	h.advance(viewTTL + time.Second)
	if _, err := h.get(u, "", nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("a logo the channel no longer names: %v, want not found", err)
	}
}

// The live switch is read in the background and on a settings write,
// never on the request path, and nothing is served before the first read.
func TestTheLiveSwitchIsNotReadPerRequest(t *testing.T) {
	h := newHarness(t)
	tiny := pngOf(t, 8, 8)
	host := newLogoHost(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tiny) })
	h.candidates.set("ch", playlistLogo(host.URL+"/a.png"))
	u := h.urlOf("ch")
	before := h.liveCalls.Load()
	for range 10 {
		h.advance(liveCheckAge)
		if _, err := h.get(u, "", nil); err != nil {
			t.Fatal(err)
		}
	}
	if n := h.liveCalls.Load() - before; n != 0 {
		t.Errorf("10 requests read the live switch %d times", n)
	}
	h.live.Store(false)
	h.svc.SettingsWritten(context.Background())
	if _, err := h.get(u, "", nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("after live channels were turned off: %v", err)
	}
}

func TestNothingIsServedBeforeTheLiveSwitchIsKnown(t *testing.T) {
	svc := New(Config{Dir: t.TempDir() + "/logos", Secret: "s", Candidates: &fakeCandidates{byID: map[string][]Candidate{}},
		LiveEnabled: func(context.Context) (bool, error) { return false, errors.New("database down") }})
	if err := svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = svc.Close() }()
	if svc.live() {
		t.Error("live with the switch unread")
	}
}

// A failure that depends on the source's settings (a refused address, a
// refusal) holds for that source as it was: an edit or a refresh of it tries
// again, and another source naming the same address is not held back.
func TestAFailureHoldsForItsSourceAsItWas(t *testing.T) {
	h := newHarness(t)
	blocked := "http://10.20.30.40/logo.png"
	a := Candidate{Address: playlistLogo(blocked).Address, Origin: OriginPlaylist, SourceID: "a", Stamp: "1"}
	b := Candidate{Address: a.Address, Origin: OriginPlaylist, SourceID: "b", Stamp: "1"}
	h.candidates.set("on-a", a)
	h.candidates.set("on-b", b)
	if err := h.getCtx(context.Background(), h.urlOf("on-a")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("blocked: %v", err)
	}
	urls := h.svc.URLs(context.Background(), []string{"on-a", "on-b"})
	if urls["on-a"] != "" {
		t.Error("the failed logo is offered again on its own source")
	}
	if urls["on-b"] == "" {
		t.Error("another source's channel naming the same address is held back")
	}
	a.Stamp = "2" // the source was edited, or refreshed
	h.candidates.set("on-a", a)
	h.advance(viewTTL + time.Second)
	if h.svc.URLs(context.Background(), []string{"on-a"})["on-a"] == "" {
		t.Error("after an edit of the source the logo is still held back")
	}
}

// Put, open and eviction racing over a few logos leave the index and
// the disk agreeing: every logo the index names has all its variants, and
// no variant is on disk that it does not name. Pairs of them are the same
// picture, whose files they share and which counts once.
func TestCacheIndexAndDiskAgreeUnderChurn(t *testing.T) {
	cache, err := openDiskCacheFor(t.TempDir()+"/logos", 2000, time.Now, Sizes)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cache.close() }()
	digests := make([]string, 8)
	for i := range digests {
		digests[i] = fmt.Sprintf("%02x", i) + strings.Repeat("c", digestHexLen-2)
	}
	variants := func(digest int) map[int][]byte {
		picture := []byte{byte(digest / 2)}
		return map[int][]byte{64: bytes.Repeat(picture, 100), 128: bytes.Repeat(picture, 200), 256: bytes.Repeat(picture, 300)}
	}
	var wg sync.WaitGroup
	for w := range 6 {
		wg.Go(func() {
			for i := range 300 {
				n := (i*7 + w) % len(digests)
				d := digests[n]
				if w%2 == 0 {
					_ = cache.putAt(d, variants(n), time.Time{}, nil)
				} else if f, _, ok := cache.open(d, 64); ok {
					_ = f.Close()
				}
			}
		})
	}
	wg.Wait()
	var sum int64
	counted := map[*cacheFiles]bool{}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for _, d := range digests {
		_, indexed := cache.entries[d]
		for _, size := range Sizes {
			_, statErr := cache.root.Stat(variantName(d, size))
			if indexed && statErr != nil {
				t.Errorf("%s is indexed and its %d variant is missing", d[:4], size)
			}
			if !indexed && statErr == nil {
				t.Errorf("%s is not indexed and its %d variant is on disk", d[:4], size)
			}
		}
		if indexed && !counted[cache.entries[d].files] {
			counted[cache.entries[d].files] = true
			sum += cache.entries[d].files.bytes
		}
	}
	if sum != cache.total {
		t.Errorf("index total %d, entries sum to %d", cache.total, sum)
	}
}

// A queued fetch nobody waits for any more is dropped, so the logos on
// screen are not stuck behind rows a fast scroll has passed.
func TestAFetchNobodyWaitsForIsDropped(t *testing.T) {
	h := newHarness(t)
	release, tiny := make(chan struct{}), pngOf(t, 8, 8)
	host := newLogoHost(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/passed/") {
			<-release
		}
		_, _ = w.Write(tiny)
	})
	var urls []string
	for i := range 20 {
		id := fmt.Sprintf("passed-%d", i)
		h.candidates.set(id, playlistLogo(fmt.Sprintf("%s/passed/%d.png", host.URL, i)))
		urls = append(urls, h.urlOf(id))
	}
	var wg sync.WaitGroup
	for _, u := range urls {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			_ = h.getCtx(ctx, u)
		})
	}
	wg.Wait()
	close(release)
	h.candidates.set("visible", playlistLogo(host.URL+"/visible.png"))
	if err := h.getCtx(context.Background(), h.urlOf("visible")); err != nil {
		t.Fatalf("the logo on screen: %v", err)
	}
	if n := host.requests.Load(); n > maxPerHost+1 {
		t.Errorf("%d requests to the logo host; the rows scrolled past should cost at most the %d already running", n, maxPerHost)
	}
}

// A cache entry that is not a regular file is not a logo, and the cache did not
// write it: it stays until a logo takes its name.
func TestLoadPassesOverWhatIsNotARegularFile(t *testing.T) {
	dir := t.TempDir() + "/logos"
	cache, err := openDiskCacheFor(dir, 1<<20, time.Now, Sizes)
	if err != nil {
		t.Fatal(err)
	}
	d := strings.Repeat("e", digestHexLen)
	_ = cache.root.MkdirAll(d[:2], 0o700)
	_ = cache.root.WriteFile("target", []byte("x"), 0o600)
	for _, size := range Sizes {
		if err := os.Symlink("../target", dir+"/"+variantName(d, size)); err != nil {
			t.Fatal(err)
		}
	}
	_ = cache.close()
	reopened, err := openDiskCacheFor(dir, 1<<20, time.Now, Sizes)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.close() }()
	if logos, _ := reopened.stats(); logos != 0 {
		t.Errorf("%d logos made of links", logos)
	}
	if _, err := os.Lstat(dir + "/" + variantName(d, 64)); err != nil {
		t.Errorf("the link, which is not the cache's: %v", err)
	}
	variants := map[int][]byte{}
	for _, size := range Sizes {
		variants[size] = []byte("a logo")
	}
	if err := reopened.putAt(d, variants, time.Time{}, nil); err != nil || !reopened.holds(d, variants) {
		t.Errorf("a logo stored under the link's name: %v", err)
	}
	if data, err := reopened.root.ReadFile("target"); err != nil || string(data) != "x" {
		t.Errorf("what the link named: %q, %v; want it untouched", data, err)
	}
}

// The new guide can name the same URL with different permissions. A
// background job from the old guide must not decide the new request.
func TestReplacementGuideFetchesSameIconWhileOldJobIsPending(t *testing.T) {
	host := tinyLogoHost(t)
	old := Candidate{Origin: OriginGuide, SourceID: "guide", Stamp: "1/0", Address: playlistLogo(host.URL + "/logo.png").Address}
	current := old
	current.Stamp = "2/0"
	f := newFetcher()
	release := make(chan struct{})
	f.requests = func(ctx context.Context, c Candidate) (Request, error) {
		if c.Stamp == old.Stamp {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return Request{}, errSourceOff
		}
		return Request{}, nil
	}
	f.render = func(context.Context, []byte) (map[int][]byte, error) { return nil, nil }
	f.store = func(*job, map[int][]byte) error { return nil }
	stale, err := f.enqueueWarm("logo", old)
	if err != nil {
		t.Fatal(err)
	}
	f.dispatch(t.Context())
	next, err := f.enqueue("logo", current, false)
	if err != nil {
		t.Fatal(err)
	}
	if next == stale {
		t.Fatal("current guide joined a stale fetch")
	}
	again, err := f.enqueueWarm("logo", current)
	if err != nil || again != next {
		t.Fatal("the current guide should still share its own fetch")
	}

	// Let the host admit a second request while the first is still active.
	// The same cache entry must have only one writer.
	f.mu.Lock()
	f.perHost[stale.host].next = time.Time{}
	f.mu.Unlock()
	f.dispatch(t.Context())
	if next.started {
		t.Error("two generations were allowed to write the same cache entry concurrently")
	}
	close(release)
	select {
	case <-stale.done:
	case <-time.After(5 * time.Second):
		t.Fatal("stale fetch did not finish")
	}
	f.dispatch(t.Context())
	select {
	case <-next.done:
	case <-time.After(5 * time.Second):
		t.Fatal("replacement fetch did not finish")
	}
	if !errors.Is(stale.err, errSourceOff) || next.err != nil {
		t.Fatalf("old job %v, current job %v", stale.err, next.err)
	}
}
