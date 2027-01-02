//go:build !silo_node

package channellogo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/s3client"
	"github.com/Silo-Server/silo-server/internal/s3client/s3test"
)

const testSharedEvery = 20 * time.Millisecond

// memIndex is PGIndex in memory, shared by the servers of a test's
// deployment.
type memIndex struct {
	mu         sync.Mutex
	objects    map[string]memObject
	failures   map[string]SharedFailure
	postponed  []string
	onPostpone func(prefix string)
}

type memObject struct {
	store string
	StoredImage
}

func newMemIndex() *memIndex {
	return &memIndex{objects: map[string]memObject{}, failures: map[string]SharedFailure{}}
}

func (m *memIndex) Stored(_ context.Context, kind, store string, digests []string) (map[string]StoredImage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]StoredImage{}
	for _, d := range digests {
		if o, ok := m.objects[kind+"/"+d]; ok && o.store == store {
			out[d] = o.StoredImage
		}
	}
	return out, nil
}

func (m *memIndex) Record(_ context.Context, kind, store, digest, key, tone string, at time.Time, _ int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[kind+"/"+digest] = memObject{store: store, StoredImage: StoredImage{Key: key, FetchedAt: at, NamedAt: at, Tone: tone}}
	return nil
}

func (m *memIndex) Named(_ context.Context, kind string, digests []string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range digests {
		if o, ok := m.objects[kind+"/"+d]; ok && o.NamedAt.Before(at.Add(-namedEvery)) {
			o.NamedAt = at
			m.objects[kind+"/"+d] = o
		}
	}
	return nil
}

func (m *memIndex) Failures(_ context.Context, kind string, now time.Time) ([]SharedFailure, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []SharedFailure
	for key, f := range m.failures {
		if strings.HasPrefix(key, kind+"/") && f.RetryAt.After(now) {
			out = append(out, f)
		}
	}
	return out, nil
}

func (m *memIndex) RecordFailure(_ context.Context, kind string, f SharedFailure) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failures[kind+"/"+f.Digest+"/"+f.SourceID+"/"+f.Stamp] = f
	return nil
}

func (m *memIndex) Forget(_ context.Context, kind, store string, unnamedSince, now time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for key, o := range m.objects {
		if strings.HasPrefix(key, kind+"/") && (o.store != store || o.NamedAt.Before(unnamedSince)) {
			delete(m.objects, key)
			n++
		}
	}
	for key, f := range m.failures {
		if strings.HasPrefix(key, kind+"/") && !f.RetryAt.After(now) {
			delete(m.failures, key)
		}
	}
	return n, nil
}

func (m *memIndex) Trim(context.Context, string, string, int64) (int, error) { return 0, nil }

func (m *memIndex) Usage(context.Context, string, string) (int, int64, error) {
	return m.count(), 0, nil
}

func (m *memIndex) Clear(_ context.Context, kind string, before time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for key, o := range m.objects {
		if strings.HasPrefix(key, kind) && o.FetchedAt.Before(before) {
			delete(m.objects, key)
			n++
		}
	}
	return n, nil
}

func (m *memIndex) Drop(_ context.Context, kind, digest, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o, ok := m.objects[kind+"/"+digest]; ok && o.Key == key {
		delete(m.objects, kind+"/"+digest)
	}
	return nil
}

func (m *memIndex) ClearFailure(_ context.Context, kind, digest, sourceID, stamp string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.failures, kind+"/"+digest+"/"+sourceID+"/"+stamp)
	return nil
}

func (m *memIndex) Postpone(_ context.Context, prefix string) error {
	m.mu.Lock()
	m.postponed = append(m.postponed, prefix)
	hook := m.onPostpone
	m.mu.Unlock()
	if hook != nil {
		hook(prefix)
	}
	return nil
}

func (m *memIndex) object(kind, digest string) (memObject, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[kind+"/"+digest]
	return o, ok
}

func (m *memIndex) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.objects)
}

// memLease is PGLease in memory: one holder a name; took counts the
// warming lease's takings.
type memLease struct {
	mu   sync.Mutex
	held map[string]bool
	took atomic.Int64
}

func (l *memLease) TryAcquire(_ context.Context, name string) (HeldLease, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held[name] {
		return nil, false, nil
	}
	l.held[name] = true
	if strings.HasPrefix(name, "warm:") {
		l.took.Add(1)
	}
	return memHeld{l, name}, true, nil
}

type memHeld struct {
	l    *memLease
	name string
}

func (h memHeld) Check(context.Context) error { return nil }
func (h memHeld) Release(context.Context) error {
	h.l.mu.Lock()
	defer h.l.mu.Unlock()
	delete(h.l.held, h.name)
	return nil
}

// assetResolver gives a key the URL of a public bucket.
type assetResolver struct{}

const assetBase = "https://assets.example/"

func (assetResolver) ResolveURLs(_ context.Context, keys []string) map[string]catalog.ResolvedImageURL {
	out := map[string]catalog.ResolvedImageURL{}
	for _, k := range keys {
		out[k] = catalog.ResolvedImageURL{URL: assetBase + k}
	}
	return out
}

// gatedStore is a memory store whose writes wait while gate is set.
type gatedStore struct {
	*blobstoretest.Memory
	gate atomic.Pointer[chan struct{}]
	// getGate holds reads; gets counts them by key; getErr, when set,
	// fails them.
	getGate atomic.Pointer[chan struct{}]
	getErr  atomic.Pointer[error]
	getsMu  sync.Mutex
	gets    map[string]int
	// puts counts the writes.
	puts atomic.Int64
}

func (g *gatedStore) Get(ctx context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	g.getsMu.Lock()
	if g.gets == nil {
		g.gets = map[string]int{}
	}
	g.gets[key]++
	g.getsMu.Unlock()
	if gate := g.getGate.Load(); gate != nil {
		select {
		case <-*gate:
		case <-ctx.Done():
			return nil, blobstore.ObjectInfo{}, ctx.Err()
		}
	}
	if err := g.getErr.Load(); err != nil {
		return nil, blobstore.ObjectInfo{}, *err
	}
	return g.Memory.Get(ctx, key)
}

// getsOf counts the reads of the keys that hold digest's image.
func (g *gatedStore) getsOf(digest string) int {
	g.getsMu.Lock()
	defer g.getsMu.Unlock()
	n := 0
	for key, count := range g.gets {
		if strings.Contains(key, digest) {
			n += count
		}
	}
	return n
}

func (g *gatedStore) Put(ctx context.Context, key string, data []byte) error {
	if gate := g.gate.Load(); gate != nil {
		select {
		case <-*gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	g.puts.Add(1)
	return g.Memory.Put(ctx, key, data)
}

// deployment is the shared part of a test's servers: one index, store and
// lease, as one database and one bucket.
type deployment struct {
	index  *memIndex
	store  *gatedStore
	lease  *memLease
	shared *Shared
}

func newDeployment() *deployment {
	d := &deployment{index: newMemIndex(), store: &gatedStore{Memory: blobstoretest.New()}, lease: &memLease{held: map[string]bool{}}}
	d.shared = &Shared{Index: d.index, Store: d.store, Resolver: assetResolver{}, Lease: d.lease}
	return d
}

// server is one API server of the deployment.
func (d *deployment) server(t *testing.T, configure func(*harness, *Config)) *harness {
	t.Helper()
	return newHarnessOf(t, func(h *harness, cfg *Config) {
		cfg.Shared, cfg.sharedEvery = d.shared, testSharedEvery
		if configure != nil {
			configure(h, cfg)
		}
	})
}

func (d *deployment) keys() []string {
	d.store.Mu.Lock()
	defer d.store.Mu.Unlock()
	var keys []string
	for k := range d.store.Objects {
		keys = append(keys, k)
	}
	return keys
}

func logoKind() string { return LogoKind.Domain }

// A list read hands out the server's own route until the image is in the
// assets store, then the store's URL, under a key made of the address's
// digest.
func TestAListReadHandsTheRouteUntilStoredThenTheAssetsURL(t *testing.T) {
	host := tinyLogoHost(t)
	d := newDeployment()
	h := d.server(t, nil)
	address := host.URL + "/l/a.png"
	h.candidates.set("ch", playlistLogo(address))
	digest := h.svc.signer.digest(address)
	first := h.urlOf("ch")
	if !strings.HasPrefix(first, Route) {
		t.Fatalf("before the image is stored: %q, want the route", first)
	}
	if rec, err := h.get(first, "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("the route: %v", err)
	}
	waitFor(t, "the image recorded as stored", func() bool { _, ok := d.index.object(logoKind(), digest); return ok })
	stored := h.urlOf("ch")
	prefix := assetBase + "tv-images/logos/" + digest + "/"
	if !strings.HasPrefix(stored, prefix) {
		t.Fatalf("once stored: %q, want under %q", stored, prefix)
	}
	if _, err := blobstore.GetBytes(context.Background(), d.store, strings.TrimPrefix(stored, assetBase)); err != nil {
		t.Errorf("the URL's object: %v", err)
	}
	if keys := d.keys(); len(keys) != 1 {
		t.Errorf("one image is stored as %v; clients are given one of them", keys)
	}
}

// A viewer waiting for an image is answered once it is on the server's
// disk, never after the upload to the assets store.
func TestAViewerNeverWaitsForAnUpload(t *testing.T) {
	host := tinyLogoHost(t)
	d := newDeployment()
	gate := make(chan struct{})
	d.store.gate.Store(&gate)
	defer close(gate)
	h := d.server(t, nil)
	h.candidates.set("ch", playlistLogo(host.URL+"/l/a.png"))
	start := time.Now()
	if rec, err := h.get(h.urlOf("ch"), "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("the route while uploads hang: %v", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the viewer waited %v", took)
	}
	start = time.Now()
	if u := h.urlOf("ch"); !strings.HasPrefix(u, Route) || time.Since(start) > time.Second {
		t.Errorf("a list read while the upload hangs: %q after %v", u, time.Since(start))
	}
}

// One server's fetch serves every server: another hands out the stored
// URL, and its route reads the stored image, not the provider.
func TestOneServersFetchServesEveryServer(t *testing.T) {
	host := tinyLogoHost(t)
	d := newDeployment()
	a, b := d.server(t, nil), d.server(t, nil)
	address := host.URL + "/l/a.png"
	for _, h := range []*harness{a, b} {
		h.candidates.set("ch", playlistLogo(address))
	}
	routeOnB := b.urlOf("ch")
	if rec, err := a.get(a.urlOf("ch"), "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("server a: %v", err)
	}
	waitFor(t, "stored", func() bool { _, ok := d.index.object(logoKind(), a.svc.signer.digest(address)); return ok })
	if u := b.urlOf("ch"); !strings.HasPrefix(u, assetBase) {
		t.Errorf("server b's list read: %q", u)
	}
	if rec, err := b.get(routeOnB, "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("server b's route: %v", err)
	}
	if n := host.requests.Load(); n != 1 {
		t.Errorf("%d requests to the provider for one image on two servers", n)
	}
}

// Warming runs once per deployment, whichever server holds the lease.
func TestWarmingRunsOncePerDeployment(t *testing.T) {
	host := tinyLogoHost(t)
	d := newDeployment()
	shared := func(_ *harness, cfg *Config) { cfg.Shared, cfg.sharedEvery = d.shared, testSharedEvery }
	a := newWarmSetup(t, host.URL, 8, shared)
	newWarmSetup(t, host.URL, 8, shared)
	waitFor(t, "every image stored", func() bool { return d.index.count() == 8 })
	settle()
	if n := host.requests.Load(); n != 8 {
		t.Errorf("%d requests to the provider for 8 images warmed by two servers", n)
	}
	if u := a.urlOf("ch-3"); !strings.HasPrefix(u, assetBase) {
		t.Errorf("a warmed image's list read: %q", u)
	}
}

// A failure on one server holds on every server.
func TestAFailureHoldsOnEveryServer(t *testing.T) {
	host := newLogoHost(t, http.NotFound)
	d := newDeployment()
	a, b := d.server(t, nil), d.server(t, nil)
	c := playlistLogo(host.URL + "/l/missing.png")
	for _, h := range []*harness{a, b} {
		h.candidates.set("ch", c)
	}
	routeOnB := b.urlOf("ch")
	if _, err := a.get(a.urlOf("ch"), "", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("server a: %v, want not found", err)
	}
	digest := b.svc.signer.digest(c.Address.Reveal())
	waitFor(t, "server b to hold the failure", func() bool { return b.svc.fetcher.failedNow(digest, c) })
	if u, ok := b.svc.URLs(context.Background(), []string{"ch"})["ch"]; ok {
		t.Errorf("server b offers %q", u)
	}
	if _, err := b.get(routeOnB, "", nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("server b's route: %v", err)
	}
	if n := host.requests.Load(); n != 1 {
		t.Errorf("%d requests to the provider; the failure was not shared", n)
	}
}

// An image nothing has named for forgetAfter is forgotten; one a list read
// still names is kept.
func TestAnImageNothingNamesIsForgotten(t *testing.T) {
	host := tinyLogoHost(t)
	d := newDeployment()
	h := d.server(t, nil)
	for _, id := range []string{"gone", "kept"} {
		h.candidates.set(id, playlistLogo(host.URL+"/l/"+id+".png"))
		if rec, err := h.get(h.urlOf(id), "", nil); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s: %v", id, err)
		}
	}
	waitFor(t, "both stored", func() bool { return d.index.count() == 2 })
	// Short of forgetAfter a list read names one of them; past it the other
	// has gone unnamed.
	h.advance(forgetAfter - time.Hour)
	h.urlOf("kept")
	h.advance(2 * time.Hour)
	waitFor(t, "the unnamed image forgotten", func() bool { return d.index.count() == 1 })
	if _, ok := d.index.object(logoKind(), h.svc.signer.digest(host.URL+"/l/kept.png")); !ok {
		t.Error("the image a list read named was forgotten")
	}
}

// A stored image older than RefreshAfter is fetched again, and its URL
// meanwhile is the stored one.
func TestAStaleStoredImageIsFetchedAgain(t *testing.T) {
	host := tinyLogoHost(t)
	d := newDeployment()
	h := d.server(t, nil)
	address := host.URL + "/l/a.png"
	h.candidates.set("ch", playlistLogo(address))
	if rec, err := h.get(h.urlOf("ch"), "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatal(err)
	}
	digest := h.svc.signer.digest(address)
	waitFor(t, "stored", func() bool { _, ok := d.index.object(logoKind(), digest); return ok })
	h.advance(RefreshAfter + time.Hour)
	if u := h.urlOf("ch"); !strings.HasPrefix(u, assetBase) {
		t.Errorf("a stale image's URL: %q", u)
	}
	now := *h.now.Load()
	waitFor(t, "fetched again", func() bool {
		o, ok := d.index.object(logoKind(), digest)
		return ok && !o.FetchedAt.Before(now)
	})
	if n := host.requests.Load(); n != 2 {
		t.Errorf("%d requests", n)
	}
	// The picture is the same, so its object is not written again.
	if n := d.store.puts.Load(); n != 1 {
		t.Errorf("%d writes to the store; want the first alone", n)
	}
	// One whose object went missing is, or its URL would answer 404.
	for _, key := range d.keys() {
		_, _ = d.store.Delete(t.Context(), []string{key})
	}
	h.advance(RefreshAfter + time.Hour)
	h.urlOf("ch")
	waitFor(t, "the missing object written again", func() bool { return d.store.puts.Load() == 2 })
}

// No address, host or part of one reaches a key, a URL or a log line.
func TestNoAddressReachesTheSharedStore(t *testing.T) {
	host := tinyLogoHost(t)
	d := newDeployment()
	h := d.server(t, nil)
	address := host.URL + "/l/account-1234/logo.png?token=account-1234"
	h.candidates.set("ch", playlistLogo(address))
	if rec, err := h.get(h.urlOf("ch"), "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatal(err)
	}
	waitFor(t, "stored", func() bool { return d.index.count() == 1 })
	hostPort := strings.TrimPrefix(host.URL, "http://")
	seen := append(d.keys(), h.urlOf("ch"))
	d.index.mu.Lock()
	for k, o := range d.index.objects {
		seen = append(seen, k, o.Key)
	}
	d.index.mu.Unlock()
	seen = append(seen, h.logText())
	for _, s := range seen {
		if strings.Contains(s, "account-1234") || strings.Contains(s, hostPort) {
			t.Errorf("an address reached %q", s)
		}
	}
}

// Clients read stored images in each delivery mode the deployment's
// assets bucket has: presigned, public and token URLs, as posters.
func TestStoredImagesAreReadInEveryDeliveryMode(t *testing.T) {
	for _, mode := range []string{s3client.URLAuthPresigned, s3client.URLAuthPublic, s3client.URLAuthCloudflareToken} {
		t.Run(mode, func(t *testing.T) {
			srv := s3test.New(t, "assets")
			cfg := s3client.BucketConfig{Endpoint: srv.URL, Bucket: "assets", Region: "us-east-1", AccessKey: "test", SecretKey: "test-secret",
				PathStyle: true, URLAuth: mode}
			if mode != s3client.URLAuthPresigned {
				cfg.PublicEndpoint, cfg.TokenSecret, cfg.TokenParam, cfg.TokenTTL = srv.URL+"/assets", "token-secret", "verify", 3600
			}
			store := blobstore.NewS3(s3client.NewClient(cfg))
			d := newDeployment()
			d.shared.Store, d.shared.Resolver = store, artworkurl.NewDirectResolver(store, 4*time.Hour)
			host := tinyLogoHost(t)
			h := d.server(t, nil)
			address := host.URL + "/l/a.png"
			h.candidates.set("ch", playlistLogo(address))
			if rec, err := h.get(h.urlOf("ch"), "", nil); err != nil || rec.Code != http.StatusOK {
				t.Fatal(err)
			}
			waitFor(t, "stored", func() bool { return d.index.count() == 1 })
			u := h.urlOf("ch")
			switch mode {
			case s3client.URLAuthPresigned:
				if !strings.Contains(u, "X-Amz-Signature=") {
					t.Errorf("presigned URL %q", u)
				}
			case s3client.URLAuthPublic:
				if strings.Contains(u, "?") {
					t.Errorf("public URL %q", u)
				}
			case s3client.URLAuthCloudflareToken:
				if !strings.Contains(u, "verify=") {
					t.Errorf("token URL %q", u)
				}
			}
			if !strings.Contains(u, "tv-images/logos/"+h.svc.signer.digest(address)+"/") {
				t.Errorf("URL %q is not under the digest's key", u)
			}
			resp, err := http.Get(u)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || !bytes.HasPrefix(body, []byte("RIFF")) {
				t.Errorf("reading %q: %d, %d bytes", u, resp.StatusCode, len(body))
			}
			for _, key := range srv.Keys("assets", "") {
				if strings.Contains(key, strings.TrimPrefix(host.URL, "http://")) {
					t.Errorf("key %q names the address", key)
				}
			}
		})
	}
}
