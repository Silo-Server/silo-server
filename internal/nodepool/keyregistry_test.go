package nodepool

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
)

// fakeCredentialRows is a loader the test can rewrite between reloads.
type fakeCredentialRows struct {
	mu    sync.Mutex
	rows  []nodeCredentialRow
	err   error
	loads atomic.Int32
}

func (f *fakeCredentialRows) set(rows ...nodeCredentialRow) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows = rows
}

func (f *fakeCredentialRows) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakeCredentialRows) load(context.Context) ([]nodeCredentialRow, error) {
	f.loads.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]nodeCredentialRow(nil), f.rows...), f.err
}

func credentialRow(id int, nodeType, nodeURL string) nodeCredentialRow {
	return nodeCredentialRow{Identity: Identity{ID: id, Name: "node", Type: nodeType, URL: nodeURL}}
}

func keyedRow(t *testing.T, id int, nodeURL string) (nodeCredentialRow, string) {
	t.Helper()
	key, err := GenerateNodeKey(id)
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := EncryptNodeKey(testDataCipher(t), id, key)
	if err != nil {
		t.Fatal(err)
	}
	row := credentialRow(id, NodeTypeTranscode, nodeURL)
	row.Ciphertext = &ciphertext
	return row, key
}

// keyedProxyRow is keyedRow for a proxy.
func keyedProxyRow(t *testing.T, id int, nodeURL string) (nodeCredentialRow, string) {
	t.Helper()
	row, key := keyedRow(t, id, nodeURL)
	row.Type = NodeTypeProxy
	return row, key
}

// manualClock lets a test move the registry's clock without sleeping.
type manualClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newTestKeyRegistry(t *testing.T, rows *fakeCredentialRows) (*KeyRegistry, *manualClock) {
	t.Helper()
	registry := newKeyRegistry(rows.load, testDataCipher(t))
	clock := &manualClock{now: time.Unix(1_760_000_000, 0)}
	registry.now = clock.Now
	if err := registry.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	return registry, clock
}

func TestKeyRegistryTracksKeysRotationAndDeletion(t *testing.T) {
	keyed, key := keyedRow(t, 1, "http://gpu-1")
	undecryptable, _ := keyedRow(t, 2, "http://gpu-2")
	undecryptable.ID = 4 // node 2's ciphertext on node 4's row
	rows := &fakeCredentialRows{}
	rows.set(keyed,
		credentialRow(2, NodeTypeTranscode, "http://gpu-2"),
		credentialRow(3, NodeTypeProxy, "http://proxy-3"),
		undecryptable)
	registry, clock := newTestKeyRegistry(t, rows)

	for _, tc := range []struct {
		id   int
		want string
		err  error
	}{
		{1, key, nil},
		{2, "", ErrNoNodeKey},
		{3, "", ErrNoNodeKey},
		{4, "", ErrNoNodeKey},
		{99, "", ErrNodeNotFound},
	} {
		if got, err := registry.NodeKey(tc.id); got != tc.want || !errors.Is(err, tc.err) {
			t.Errorf("NodeKey(%d) = %q, %v; want %q, %v", tc.id, got, err, tc.want, tc.err)
		}
	}

	rotated, rotatedKey := keyedRow(t, 1, "http://gpu-1")
	rows.set(rotated)
	if err := registry.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, _ := registry.NodeKey(1); got != rotatedKey {
		t.Fatal("the rotated key was not adopted on refresh")
	}
	if registry.HasKey(2) {
		t.Fatal("a deleted node still has a key")
	}

	// A failed reload keeps what the registry already had, and Identity
	// answers from the last load without reading again.
	rows.fail(errors.New("database unavailable"))
	if err := registry.Refresh(t.Context()); err == nil {
		t.Fatal("a failed reload reported success")
	}
	clock.Advance(time.Hour)
	loads := rows.loads.Load()
	if got, ok := registry.Identity(1); !ok || got != rotated.Identity {
		t.Fatalf("Identity(1) = %+v, %v", got, ok)
	}
	if _, ok := registry.Identity(2); ok {
		t.Fatal("Identity answered for a deleted node")
	}
	if rows.loads.Load() != loads {
		t.Fatal("Identity reloaded the registry")
	}
	if got, _ := registry.NodeKey(1); got != rotatedKey {
		t.Fatal("a failed reload dropped the loaded credentials")
	}
}

// After a proxy's URL is given to a transcode node, a cached proxy entry is a
// miss for a transcode lookup: it reloads, and inside the miss cooldown it
// finds nothing rather than the proxy.
func TestKeyRegistryNeverAnswersATranscodeLookupWithAStaleProxy(t *testing.T) {
	rows := &fakeCredentialRows{}
	rows.set(credentialRow(1, NodeTypeProxy, "http://reused:8080"))
	registry, clock := newTestKeyRegistry(t, rows)
	transcode, key := keyedRow(t, 2, "http://reused:8080")
	rows.set(transcode)

	if cred := registry.transcodeByURL("http://reused:8080"); cred.keyed() {
		t.Fatal("a transcode lookup inside the cooldown found a key it cannot have loaded")
	}
	clock.Advance(keyRegistryMissInterval)
	if cred := registry.transcodeByURL("http://reused:8080"); cred == nil || cred.key != key {
		t.Fatalf("transcodeByURL after the reload = %+v; want node 2", cred)
	}
	if registry.proxyByURL("http://reused:8080") != nil {
		t.Fatal("the URL still answers as a proxy")
	}
}

func TestKeyRegistryReloadsOnAMissAtMostOncePerSecond(t *testing.T) {
	rows := &fakeCredentialRows{}
	registry, clock := newTestKeyRegistry(t, rows)
	loadsAfterStart := rows.loads.Load()

	// Within a second of the last load, misses do not query.
	for range 5 {
		if _, err := registry.NodeKey(4); !errors.Is(err, ErrNodeNotFound) {
			t.Fatalf("NodeKey = %v", err)
		}
	}
	if got := rows.loads.Load(); got != loadsAfterStart {
		t.Fatalf("misses inside the interval loaded %d times", got-loadsAfterStart)
	}

	// A keyless node is a miss too: its key may have just been issued.
	issued, key := keyedRow(t, 4, "http://gpu-4")
	rows.set(issued)
	clock.Advance(keyRegistryMissInterval)
	if got, err := registry.NodeKey(4); err != nil || got != key {
		t.Fatalf("NodeKey after the interval = %q, %v", got, err)
	}
	// A hit never reloads.
	clock.Advance(time.Hour)
	if _, err := registry.NodeKey(4); err != nil {
		t.Fatal(err)
	}
	if got := rows.loads.Load() - loadsAfterStart; got != 1 {
		t.Fatalf("loads = %d, want 1", got)
	}
}

// gatedLoader reads the rows and then holds the load until the test releases
// it, so a test can keep a reload in flight that has already read. started
// receives once per load.
type gatedLoader struct {
	rows    *fakeCredentialRows
	started chan struct{}
	release chan struct{}
}

func newGatedLoader(rows *fakeCredentialRows) *gatedLoader {
	return &gatedLoader{rows: rows, started: make(chan struct{}, 64), release: make(chan struct{}, 64)}
}

func (g *gatedLoader) load(ctx context.Context) ([]nodeCredentialRow, error) {
	rows, err := g.rows.load(ctx)
	g.started <- struct{}{}
	<-g.release
	return rows, err
}

// Concurrent misses share one reload, and the cooldown runs from when that
// reload finishes: a load slower than the cooldown must not let each waiting
// miss start another.
func TestKeyRegistryCoalescesMissReloadsAndCoolsDownAfterThem(t *testing.T) {
	rows := &fakeCredentialRows{}
	registry, clock := newTestKeyRegistry(t, rows)
	gate := newGatedLoader(rows)
	registry.load = gate.load
	created, key := keyedRow(t, 4, "http://new-node")
	rows.set(created)
	clock.Advance(keyRegistryMissInterval)
	before := rows.loads.Load()

	var wg sync.WaitGroup
	wg.Go(func() {
		if got, err := registry.NodeKey(4); err != nil || got != key {
			t.Errorf("first miss = %q, %v", got, err)
		}
	})
	<-gate.started
	for range 7 {
		wg.Go(func() {
			if _, err := registry.NodeKey(99); !errors.Is(err, ErrNodeNotFound) {
				t.Errorf("concurrent miss = %v", err)
			}
		})
	}
	// The load takes longer than the cooldown.
	clock.Advance(3 * keyRegistryMissInterval / 2)
	// One release per miss, so a registry that let the waiting misses reload
	// one after another fails the count below instead of hanging.
	for range 8 {
		gate.release <- struct{}{}
	}
	wg.Wait()
	if got := rows.loads.Load() - before; got != 1 {
		t.Fatalf("8 concurrent misses loaded %d times, want 1", got)
	}

	// Inside the cooldown a miss neither loads nor waits.
	registry.load = func(context.Context) ([]nodeCredentialRow, error) {
		t.Error("a miss inside the cooldown reloaded")
		return nil, errors.New("unexpected load")
	}
	if _, err := registry.NodeKey(99); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("NodeKey miss inside the cooldown = %v", err)
	}
}

// node_pool_changed reaches the registry through Invalidate, which reloads in
// the Start loop without the caller waiting.
func TestKeyRegistryInvalidateReloadsInTheBackground(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rows := &fakeCredentialRows{}
		registry, _ := newTestKeyRegistry(t, rows)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		registry.Start(ctx)

		row, key := keyedRow(t, 8, "http://gpu-8")
		rows.set(row)
		registry.Invalidate()
		synctest.Wait()
		if cred := registry.lookupID(8); cred == nil || cred.key != key {
			t.Fatal("Invalidate did not reload the registry")
		}
		if got := rows.loads.Load(); got != 2 {
			t.Fatalf("loads = %d, want the initial load and one reload", got)
		}
	})
}

// The keyring never hands the shared secret to a transcode target or a node
// key to a proxy target, and an unknown or keyless node is an error rather
// than a reason to fall back to the shared secret.
func TestKeyringKeepsTranscodeNodesOffTheSharedSecret(t *testing.T) {
	const shared = "shared-jwt-secret"
	keyed, key := keyedRow(t, 1, "http://gpu-1")
	rows := &fakeCredentialRows{}
	rows.set(keyed,
		credentialRow(2, NodeTypeTranscode, "http://gpu-2"),
		credentialRow(3, NodeTypeProxy, "http://proxy-3"))
	registry, _ := newTestKeyRegistry(t, rows)
	keys := registry.Keyring(func() string { return shared })

	for _, tc := range []struct {
		target nodeauth.Target
		url    string
		want   string
		err    error
	}{
		{nodeauth.TargetTranscode, "http://gpu-1/", key, nil},
		{nodeauth.TargetTranscode, "http://gpu-2", "", nodeauth.ErrNoNodeKey},
		{nodeauth.TargetTranscode, "http://proxy-3", "", nodeauth.ErrUnknownNode},
		{nodeauth.TargetTranscode, "http://nowhere", "", nodeauth.ErrUnknownNode},
		{nodeauth.TargetProxy, "http://proxy-3", shared, nil},
		{nodeauth.TargetProxy, "http://gpu-1", "", nodeauth.ErrUnknownNode},
		{nodeauth.TargetProxy, "http://gpu-2", "", nodeauth.ErrUnknownNode},
		{nodeauth.TargetProxy, "http://nowhere", "", nodeauth.ErrUnknownNode},
	} {
		got, err := keys.KeyFor(tc.target, tc.url)
		if got != tc.want || !errors.Is(err, tc.err) {
			t.Errorf("KeyFor(%v, %q) = %q, %v; want %q, %v", tc.target, tc.url, got, err, tc.want, tc.err)
		}
	}
	// Callers test one sentinel for a keyless node, whichever package
	// reported it.
	if _, err := registry.NodeKey(2); !errors.Is(err, nodeauth.ErrNoNodeKey) {
		t.Fatalf("NodeKey(2) = %v, want nodeauth.ErrNoNodeKey", err)
	}
}

// A proxy that has been issued a key is signed for with that key and never
// with the shared secret, also when the stored key cannot be read, which the
// registry reports so health can say so; a rotated key signs after one
// reload. Its key never answers a transcode lookup at its URL, and a proxy
// without a key is asked for nothing: reading its loaded key does not reload.
// A proxy's own key is a proxy row's key only: a transcode node's key, which
// every API server and proxy holds, is never handed out as one.
func TestKeyringSignsForAKeyedProxyWithItsOwnKey(t *testing.T) {
	const shared = "shared-jwt-secret"
	keyed, key := keyedProxyRow(t, 1, "http://proxy-1")
	unreadable, _ := keyedProxyRow(t, 2, "http://proxy-2")
	unreadable.ID = 3 // node 2's ciphertext on node 3's row
	unreadable.URL = "http://proxy-3"
	rows := &fakeCredentialRows{}
	transcode, _ := keyedRow(t, 5, "http://gpu-5")
	rows.set(keyed, unreadable, credentialRow(4, NodeTypeProxy, "http://proxy-4"), transcode)
	registry, _ := newTestKeyRegistry(t, rows)
	keys := registry.Keyring(func() string { return shared })

	for _, tc := range []struct {
		target nodeauth.Target
		url    string
		want   string
		err    error
	}{
		{nodeauth.TargetProxy, "http://proxy-1/", key, nil},
		{nodeauth.TargetProxy, "http://proxy-3", "", nodeauth.ErrNoNodeKey},
		{nodeauth.TargetProxy, "http://proxy-4", shared, nil},
		{nodeauth.TargetTranscode, "http://proxy-1", "", nodeauth.ErrUnknownNode},
	} {
		got, err := keys.KeyFor(tc.target, tc.url)
		if got != tc.want || !errors.Is(err, tc.err) {
			t.Errorf("KeyFor(%v, %q) = %q, %v; want %q, %v", tc.target, tc.url, got, err, tc.want, tc.err)
		}
	}
	if got, err := registry.NodeKey(1); err != nil || got != key {
		t.Fatalf("NodeKey of the keyed proxy = %q, %v; want its key", got, err)
	}
	if registry.HasKey(1) {
		t.Fatal("HasKey answered for a proxy; placement asks it only about transcode nodes")
	}
	loads := rows.loads.Load()
	if got := registry.LoadedProxyKey(4); got != "" || rows.loads.Load() != loads {
		t.Fatalf("LoadedProxyKey of the proxy without a key = %q after %d reloads; want none of either", got, rows.loads.Load()-loads)
	}
	if got := registry.LoadedProxyKey(1); got != key {
		t.Fatal("LoadedProxyKey did not return the proxy's own key")
	}
	if loaded, reloaded := registry.LoadedProxyKey(5), registry.ReloadProxyKey(5); loaded != "" || reloaded != "" {
		t.Fatal("a transcode node's key was handed out as a proxy's own key")
	}
	for id, want := range map[int]bool{1: false, 3: true, 4: false} {
		if got := registry.KeyUnreadable(id); got != want {
			t.Errorf("KeyUnreadable(%d) = %v, want %v", id, got, want)
		}
	}

	rotated, rotatedKey := keyedProxyRow(t, 1, "http://proxy-1")
	rows.set(rotated)
	if got, _ := keys.KeyFor(nodeauth.TargetProxy, "http://proxy-1"); got != key {
		t.Fatal("the registry changed keys without a reload")
	}
	if err := registry.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, err := keys.KeyFor(nodeauth.TargetProxy, "http://proxy-1"); err != nil || got != rotatedKey {
		t.Fatalf("KeyFor after the rotation reloaded = %q, %v; want the new key", got, err)
	}
	if got := registry.LoadedProxyKey(1); got != rotatedKey {
		t.Fatal("LoadedProxyKey kept the replaced key after the reload")
	}
}

// A proxy reloads for a signed request that matches no key it holds, and that
// request is not authenticated. Those reloads have a bound of their own: they
// happen at most once a second, and they do not use up the reload a relay's
// lookup of a new transcode node waits for.
func TestKeyRegistryOwnKeyReloadsDoNotDelayALookupMiss(t *testing.T) {
	rows := &fakeCredentialRows{}
	rows.set(credentialRow(1, NodeTypeProxy, "http://proxy-1"))
	registry, clock := newTestKeyRegistry(t, rows)
	clock.Advance(keyRegistryMissInterval)
	loads := func() int32 { return rows.loads.Load() }

	before := loads()
	for range 5 {
		registry.ReloadProxyKey(1)
	}
	if got := loads() - before; got != 1 {
		t.Fatalf("five own-key reloads at one moment loaded %d times, want 1", got)
	}

	// A transcode node is added, and a relay looks it up at once.
	added, key := keyedRow(t, 2, "http://gpu-2")
	rows.set(credentialRow(1, NodeTypeProxy, "http://proxy-1"), added)
	if got, err := registry.Keyring(nil).KeyFor(nodeauth.TargetTranscode, "http://gpu-2"); err != nil || got != key {
		t.Fatalf("lookup of a new node right after an own-key reload = %v; want its key", err)
	}

	clock.Advance(keyRegistryOwnKeyInterval)
	before = loads()
	registry.ReloadProxyKey(1)
	if got := loads() - before; got != 1 {
		t.Fatalf("an own-key reload after its interval loaded %d times, want 1", got)
	}
}

// A relay whose signature a transcode node refused asks the keyring to
// reload: the registry picks up a key rotated on another server at once,
// without the relay waiting, and a stream of refusals reloads at most once a
// second.
func TestKeyringReloadsAfterANodeRefusesItsSignature(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, _ := keyedRow(t, 8, "http://gpu-8")
		rows := &fakeCredentialRows{}
		rows.set(old)
		registry, clock := newTestKeyRegistry(t, rows)
		keys := registry.Keyring(func() string { return "shared" })
		before := rows.loads.Load()

		rotated, key := keyedRow(t, 8, "http://gpu-8")
		rows.set(rotated)
		clock.Advance(keyRegistryMissInterval)
		for range 20 {
			nodeauth.ReloadAfterRefusal(keys)
		}
		synctest.Wait()
		if got, err := keys.KeyFor(nodeauth.TargetTranscode, "http://gpu-8"); err != nil || got != key {
			t.Fatalf("KeyFor after a refusal = %q, %v; want the rotated key", got, err)
		}
		if got := rows.loads.Load() - before; got != 1 {
			t.Fatalf("20 refusals loaded %d times, want 1", got)
		}
		for range 20 {
			nodeauth.ReloadAfterRefusal(keys)
		}
		synctest.Wait()
		if got := rows.loads.Load() - before; got != 1 {
			t.Fatalf("refusals inside the interval loaded %d more times", got-1)
		}
	})
}

// ProxyKey is the key a stream token's media path is sealed with for one
// proxy. It answers only for a proxy's own key: a transcode node's key, which
// every API server and proxy signs with, must never seal a path.
func TestKeyRegistryProxyKeyIsAProxysOwnKeyOnly(t *testing.T) {
	rows := &fakeCredentialRows{}
	transcode, _ := keyedRow(t, 1, "http://node:8090")
	keyed, proxyKey := keyedProxyRow(t, 2, "http://proxy-a:8090")
	rows.set(transcode, keyed, credentialRow(3, NodeTypeProxy, "http://proxy-b:8090"))
	registry, clock := newTestKeyRegistry(t, rows)
	if err := registry.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !registry.HasKeyedProxy() {
		t.Fatal("HasKeyedProxy = false with a keyed proxy loaded")
	}
	if got, err := registry.ProxyKey(2); err != nil || got != proxyKey {
		t.Fatalf("ProxyKey(keyed proxy) = %q, %v", got, err)
	}
	loads := rows.loads.Load()
	for id, want := range map[int]error{1: ErrNoNodeKey, 3: ErrNoNodeKey, 9: ErrNodeNotFound} {
		clock.Advance(2 * keyRegistryMissInterval)
		if got, err := registry.ProxyKey(id); !errors.Is(err, want) || got != "" {
			t.Errorf("ProxyKey(%d) = %q, %v, want %v", id, got, err, want)
		}
	}
	if rows.loads.Load() == loads {
		t.Fatal("a miss did not reload: a key issued since the last load would stay unseen")
	}

	// A proxy issued its first key is seen on the next lookup, and a fleet
	// whose proxies all lost theirs has none.
	second, secondKey := keyedProxyRow(t, 3, "http://proxy-b:8090")
	rows.set(transcode, keyed, second)
	clock.Advance(2 * keyRegistryMissInterval)
	if got, err := registry.ProxyKey(3); err != nil || got != secondKey {
		t.Fatalf("ProxyKey after the key was issued = %q, %v", got, err)
	}
	rows.set(transcode, credentialRow(2, NodeTypeProxy, "http://proxy-a:8090"), credentialRow(3, NodeTypeProxy, "http://proxy-b:8090"))
	if err := registry.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if registry.HasKeyedProxy() {
		t.Fatal("HasKeyedProxy = true with only a keyed transcode node")
	}
}
