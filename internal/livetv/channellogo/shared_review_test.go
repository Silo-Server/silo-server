//go:build !silo_node

package channellogo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

// storeOne fetches the logo of channel "ch" at address through h's route and
// waits until it is recorded as stored.
func storeOne(t *testing.T, d *deployment, h *harness, address string) (digest, key string) {
	t.Helper()
	h.candidates.set("ch", playlistLogo(address))
	if rec, err := h.get(h.urlOf("ch"), "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("the route: %v", err)
	}
	digest = h.svc.signer.digest(address)
	waitFor(t, "stored", func() bool { _, ok := d.index.object(h.svc.cfg.Kind.Domain, digest); return ok })
	o, _ := d.index.object(h.svc.cfg.Kind.Domain, digest)
	return digest, o.Key
}

// An upload postpones the queued deletion of its content's prefix
// before it writes there.
func TestAnUploadPostponesItsPrefixFirst(t *testing.T) {
	host := tinyLogoHost(t)
	d := newDeployment()
	var written atomic.Int64
	d.index.onPostpone = func(prefix string) {
		for _, k := range d.keys() {
			if strings.HasPrefix(k, prefix) {
				written.Add(1)
			}
		}
	}
	h := d.server(t, nil)
	_, key := storeOne(t, d, h, host.URL+"/l/a.png")
	prefix := contentPrefix.FindString(key)
	d.index.mu.Lock()
	postponed := append([]string(nil), d.index.postponed...)
	d.index.mu.Unlock()
	if len(postponed) != 1 || postponed[0] != prefix {
		t.Fatalf("postponed %v; want %q", postponed, prefix)
	}
	if written.Load() != 0 {
		t.Error("objects were written before the prefix was postponed")
	}
}

// A read that finds a stored image's object missing drops its row, so
// list reads stop handing out a URL that answers 404.
func TestAMissingObjectStopsBeingHandedOut(t *testing.T) {
	var gone atomic.Bool
	tiny := pngOf(t, 8, 8)
	host := newLogoHost(t, func(w http.ResponseWriter, r *http.Request) {
		if gone.Load() {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(tiny)
	})
	d := newDeployment()
	a, b := d.server(t, nil), d.server(t, nil)
	address := host.URL + "/l/a.png"
	b.candidates.set("ch", playlistLogo(address))
	routeOnB := b.urlOf("ch")
	_, key := storeOne(t, d, a, address)
	// The bucket loses the image, and the provider no longer has it.
	if _, err := d.store.DeletePrefix(context.Background(), contentPrefix.FindString(key)); err != nil {
		t.Fatal(err)
	}
	gone.Store(true)
	if _, err := b.get(routeOnB, "", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("server b's route: %v", err)
	}
	if u := b.svc.URLs(context.Background(), []string{"ch"})["ch"]; strings.HasPrefix(u, assetBase) {
		t.Errorf("a list read still hands out the missing object: %q", u)
	}
}

// A monitoring tool may reach only this server: a stored image's URL is the
// route's for it, where a viewer's is the store's, and any server of the
// deployment serves the image there.
func TestServerLogosNeverNameTheSharedStore(t *testing.T) {
	host := tinyLogoHost(t)
	d := newDeployment()
	a, b := d.server(t, nil), d.server(t, nil)
	address := host.URL + "/l/a.png"
	b.candidates.set("ch", playlistLogo(address))
	storeOne(t, d, a, address)
	if u := b.svc.URLs(context.Background(), []string{"ch"})["ch"]; !strings.HasPrefix(u, assetBase) {
		t.Fatalf("a viewer's URL is not the store's: %q", u)
	}
	urls, _ := b.svc.ServerLogos(context.Background(), []string{"ch"})
	if u := urls["ch"]; !strings.HasPrefix(u, "/") {
		t.Fatalf("a monitoring tool's URL %q, want a path on this server", u)
	}
	if rec, err := b.get(urls["ch"], "", nil); err != nil || rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Errorf("the route for it: %v", err)
	}
	if n := host.requests.Load(); n != 1 {
		t.Errorf("the source was asked %d times, want once: the image is in the store", n)
	}
}

// countingResolver gives each key a URL that expires after life, and counts
// the keys it was asked for.
type countingResolver struct {
	now   func() time.Time
	life  time.Duration
	asked atomic.Int64
}

func (r *countingResolver) ResolveURLs(_ context.Context, keys []string) map[string]catalog.ResolvedImageURL {
	out := map[string]catalog.ResolvedImageURL{}
	for _, k := range keys {
		r.asked.Add(1)
		exp := r.now().Add(r.life)
		out[k] = catalog.ResolvedImageURL{URL: assetBase + k + "?exp=" + exp.Format(time.RFC3339), ExpiresAt: &exp}
	}
	return out
}

// A stored image's URL is kept as the poster path keeps one, at most five
// minutes, and never handed out with less than five minutes left.
func TestAKeptURLKeepsThePosterPathsValidity(t *testing.T) {
	for _, tc := range []struct {
		life   time.Duration
		after  time.Duration
		reused bool
	}{
		{life: 24 * time.Hour, after: 4 * time.Minute, reused: true},
		{life: 24 * time.Hour, after: 6 * time.Minute, reused: false},
		{life: 6 * time.Minute, after: 30 * time.Second, reused: true},
		{life: 6 * time.Minute, after: 2 * time.Minute, reused: false},
		{life: 4 * time.Minute, after: 0, reused: false},
	} {
		synctest.Test(t, func(t *testing.T) {
			resolver := &countingResolver{now: time.Now, life: tc.life}
			sh := newSharedState(&Shared{Store: blobstoreMemory(), Resolver: resolver}, LogoKind)
			defer sh.urls.Close()
			sh.resolve(t.Context(), []string{"k"})
			time.Sleep(tc.after) //nolint:forbidigo // in a made-up clock
			sh.resolve(t.Context(), []string{"k"})
			if reused := resolver.asked.Load() == 1; reused != tc.reused {
				t.Errorf("a URL good for %v asked again %v later: reused %v, want %v", tc.life, tc.after, reused, tc.reused)
			}
		})
	}
}

// A fetch that ends after Close starts no upload.
func TestNothingIsUploadedOnceClosed(t *testing.T) {
	d := newDeployment()
	h := d.server(t, nil)
	_ = h.svc.Close()
	h.svc.upload(randomHex32(), map[int][]byte{256: pngOf(t, 8, 8)}, nil)
	time.Sleep(100 * time.Millisecond) //nolint:forbidigo // what an upload started would have written
	if keys := d.keys(); len(keys) != 0 {
		t.Errorf("uploaded after Close: %v", keys)
	}
}

func randomHex32() string { return fmt.Sprintf("%032x", time.Now().UnixNano()) }

// Warming that refreshes a stale stored image asks the source, not
// this server's disk, though the disk holds a copy of the stored image made
// later.
func TestAStaleImageIsRefreshedFromItsSource(t *testing.T) {
	host := tinyLogoHost(t)
	d := newDeployment()
	shared := func(_ *harness, cfg *Config) { cfg.Shared, cfg.sharedEvery = d.shared, testSharedEvery }
	b := newWarmSetupOf(t, host.URL, 1, false, shared)
	a := d.server(t, nil)
	address := host.URL + "/l/0.png"
	digest, _ := storeOne(t, d, a, address)
	// Five days on, server b copies the stored image to its disk, and a
	// list read names it.
	b.advance(5 * 24 * time.Hour)
	route := b.svc.signer.url("ch-0", digest, *b.now.Load())
	if rec, err := b.get(route, "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("server b's route: %v", err)
	}
	if u := b.urlOf("ch-0"); !strings.HasPrefix(u, assetBase) {
		t.Fatalf("list read: %q", u)
	}
	if n := host.requests.Load(); n != 1 {
		t.Fatalf("%d requests before the refresh", n)
	}
	b.advance(3*24*time.Hour + time.Hour)
	b.warm.set("source:src", "1", b.ids)
	waitFor(t, "the stale image fetched from its source", func() bool { return host.requests.Load() == 2 })
}

// A failure another server holds under an older stamp does not undo
// this server's under the current one.
func TestAnOlderStampsFailureDoesNotUndoACurrentOne(t *testing.T) {
	h := newHarness(t)
	current := Candidate{Address: playlistLogo("http://192.0.2.1/l.png").Address, Origin: OriginPlaylist, SourceID: "src", Stamp: "1/200"}
	digest := h.svc.signer.digest(current.Address.Reveal())
	now := *h.now.Load()
	h.svc.fetcher.merge([]SharedFailure{{Digest: digest, SourceID: "src", Stamp: "1/200", Failures: 1, RetryAt: now.Add(time.Hour)}})
	h.svc.fetcher.merge([]SharedFailure{{Digest: digest, SourceID: "src", Stamp: "1/100", Failures: 3, RetryAt: now.Add(24 * time.Hour)}})
	if !h.svc.fetcher.failedNow(digest, current) {
		t.Error("an older stamp's failure undid the current stamp's")
	}
}

// An image stored in the shared store is served on a disk miss though
// another server holds a failure for it.
func TestAStoredImageBeatsAnotherServersFailure(t *testing.T) {
	host := tinyLogoHost(t)
	d := newDeployment()
	a := d.server(t, nil)
	digest, _ := storeOne(t, d, a, host.URL+"/l/a.png")
	_ = d.index.RecordFailure(context.Background(), LogoKind.Domain,
		SharedFailure{Digest: digest, SourceID: "src", Failures: 1, RetryAt: time.Now().Add(24 * time.Hour)})
	c := d.server(t, nil)
	c.candidates.set("ch", playlistLogo(host.URL+"/l/a.png"))
	route := c.svc.signer.url("ch", digest, *c.now.Load())
	waitFor(t, "server c to hold the failure", func() bool { return c.svc.fetcher.failedNow(digest, playlistLogo(host.URL+"/l/a.png")) })
	if rec, err := c.get(route, "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("server c's route: %v", err)
	}
	if n := host.requests.Load(); n != 1 {
		t.Errorf("%d requests to the provider", n)
	}
}

// A provider that fails for a while hides nothing the deployment has: the stored
// image is shown, also once it is due to be fetched again, and the provider is not
// asked for every request.
func TestAStaleStoredImageIsShownWhileItsProviderFails(t *testing.T) {
	t.Run("on the server refreshing the logo", func(t *testing.T) { checkStaleLogo(t, true) })
	t.Run("on a different server", func(t *testing.T) { checkStaleLogo(t, false) })
}

func checkStaleLogo(t *testing.T, sameServer bool) {
	var failing atomic.Bool
	release := make(chan struct{})
	tiny := pngOf(t, 8, 8)
	host := newLogoHost(t, func(w http.ResponseWriter, _ *http.Request) {
		if failing.Load() {
			<-release
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write(tiny)
	})
	d := newDeployment()
	storeOne(t, d, d.server(t, nil), host.URL+"/l/a.png")
	failing.Store(true)
	h := d.server(t, nil) // it has no copy on its disk
	c := playlistLogo(host.URL + "/l/a.png")
	h.candidates.set("ch", c)
	// Keep the image named across the refresh boundary so the shared
	// store's cleanup cannot collect it while the provider is failing.
	h.advance(RefreshAfter - time.Hour)
	h.urlOf("ch")
	h.advance(2 * time.Hour)
	digest := h.svc.signer.digest(c.Address.Reveal())
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	urls, _ := h.svc.ServerLogos(t.Context(), []string{"ch"})
	route := urls["ch"]
	waitFor(t, "the refresh to reach the provider", func() bool { return host.requests.Load() == 2 })
	if !sameServer {
		nowAtIssue := h.now.Load()
		h = d.server(t, nil)
		h.now.Store(nowAtIssue)
		h.candidates.set("ch", c)
		// Other logos already occupy the provider's fetch slots here.
		for i := range maxPerHost {
			other := playlistLogo(fmt.Sprintf("%s/other-%d.png", host.URL, i))
			if _, err := h.svc.fetcher.enqueue(h.svc.signer.digest(other.Address.Reveal()), other, false); err != nil {
				t.Fatal(err)
			}
		}
		waitFor(t, "the provider's slots to fill", func() bool { return host.requests.Load() == 2+maxPerHost })
	}
	if rec, err := h.get(route, "", nil); err != nil || rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("first read on a cold server during refresh: %v, %d bytes", err, rec.Body.Len())
	}
	unblock()
	waitFor(t, "the provider's failure", func() bool { return h.svc.fetcher.failedNow(digest, c) })
	// The other server's failure may arrive while our own refresh is queued.
	waitFor(t, "the local refresh to finish", func() bool {
		h.svc.fetcher.mu.Lock()
		defer h.svc.fetcher.mu.Unlock()
		return len(h.svc.fetcher.jobs[digest]) == 0
	})
	asked := host.requests.Load()
	for range 3 {
		if rec, err := h.get(route, "", nil); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("the stored image while its provider fails: %v", err)
		}
	}
	if n := host.requests.Load() - asked; n != 0 {
		t.Errorf("the failing provider was asked %d more times", n)
	}
}

// An upload that times out is said, as any other that fails.
func TestAnUploadThatTimesOutIsSaid(t *testing.T) {
	host := tinyLogoHost(t)
	d := newDeployment()
	gate := make(chan struct{})
	d.store.gate.Store(&gate)
	defer close(gate)
	h := d.server(t, func(_ *harness, cfg *Config) { cfg.uploadTimeout = 50 * time.Millisecond })
	h.candidates.set("ch", playlistLogo(host.URL+"/l/a.png"))
	if rec, err := h.get(h.urlOf("ch"), "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatal(err)
	}
	waitFor(t, "the warning", func() bool { return strings.Contains(h.logText(), "could not be stored in the assets store") })
}

// The warming lease is held only while there is warming to do.
func TestTheWarmingLeaseIsHeldOnlyWhileWarming(t *testing.T) {
	host := tinyLogoHost(t)
	d := newDeployment()
	newWarmSetup(t, host.URL, 5, func(_ *harness, cfg *Config) { cfg.Shared, cfg.sharedEvery = d.shared, testSharedEvery })
	waitFor(t, "warmed", func() bool { return d.index.count() == 5 })
	waitFor(t, "the lease given up", func() bool {
		d.lease.mu.Lock()
		defer d.lease.mu.Unlock()
		return len(d.lease.held) == 0
	})
	d2 := newDeployment()
	newWarmSetup(t, host.URL, 5, func(h *harness, cfg *Config) {
		h.live.Store(false)
		cfg.Shared, cfg.sharedEvery = d2.shared, testSharedEvery
	})
	settle()
	if n := d2.lease.took.Load(); n != 0 {
		t.Errorf("the lease was taken %d times with live channels off", n)
	}
}

// A server with no shared store lets go of the images a former one
// held, so their rows and any copies a storage move brought are collected.
func TestAServerWithoutASharedStoreLetsTheFormerOneGo(t *testing.T) {
	former := newMemIndex()
	_ = former.Record(context.Background(), LogoKind.Domain, "s3|old", randomHex32(), "k", "", time.Now())
	newHarnessOf(t, func(_ *harness, cfg *Config) { cfg.Former = former })
	waitFor(t, "the former store's images let go", func() bool { return former.count() == 0 })
}

// Each kind of image goes under a directory of its own, and a name that never
// comes to mean another image, for clients to keep it by.
func TestStoredImagesAreKeptByClients(t *testing.T) {
	host := tinyLogoHost(t)
	for _, tc := range []struct {
		kind        Kind
		dir, object string
	}{{LogoKind, "logos", "logo"}, {ProgramImageKind, "programs", "still"}} {
		t.Run(tc.dir, func(t *testing.T) {
			d := newDeployment()
			h := d.server(t, func(_ *harness, cfg *Config) { cfg.Kind = tc.kind })
			digest, key := storeOne(t, d, h, host.URL+"/p/a.png")
			if !strings.HasPrefix(key, sharedRoot+"/"+tc.dir+"/"+digest+"/") || !strings.Contains(key, "/"+tc.object+"/") {
				t.Errorf("stored as %q", key)
			}
			if got := artworkkey.CacheControl(key); got != artworkkey.CacheMonth {
				t.Errorf("%q is stored with Cache-Control %q, want %q", key, got, artworkkey.CacheMonth)
			}
			if group, ok := BlobNamespace().Group(key); !ok || !strings.HasPrefix(key, group) {
				t.Errorf("%q is collected under %q", key, group)
			}
		})
	}
}

func blobstoreMemory() blobstore.Store { return newDeployment().store }

// slowStore is a memory store whose reads wait for release, whatever their
// context says: a store that answers slowly.
type slowStore struct {
	*gatedStore
	release chan struct{}
	reading atomic.Int64
}

func (s *slowStore) Get(ctx context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	s.reading.Add(1)
	<-s.release
	return s.gatedStore.Get(ctx, key)
}

// Close returns only once every fetch under way has ended, so none
// stores or uploads after it.
func TestCloseWaitsForFetchesUnderWay(t *testing.T) {
	host := tinyLogoHost(t)
	d := newDeployment()
	a := d.server(t, nil)
	digest, _ := storeOne(t, d, a, host.URL+"/l/a.png")
	slow := &slowStore{gatedStore: d.store, release: make(chan struct{})}
	shared := *d.shared
	shared.Store = slow
	c := newHarnessOf(t, func(_ *harness, cfg *Config) { cfg.Shared, cfg.sharedEvery = &shared, testSharedEvery })
	c.candidates.set("ch", playlistLogo(host.URL+"/l/a.png"))
	route := c.svc.signer.url("ch", digest, *c.now.Load())
	go func() { _, _ = c.get(route, "", nil) }()
	waitFor(t, "the fetch reading the store", func() bool { return slow.reading.Load() > 0 })
	closed := make(chan struct{})
	go func() { _ = c.svc.Close(); close(closed) }()
	select {
	case <-closed:
		t.Error("Close returned while a fetch was under way")
	case <-time.After(300 * time.Millisecond):
	}
	close(slow.release)
	<-closed
}
