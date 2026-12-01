package pluginsig

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/sigstore/sigstore/pkg/signature"
	"github.com/theupdateframework/go-tuf/v2/metadata"
)

// With no cached metadata and the mirror unreachable there is no trust root:
// nothing bundled stands in for TUF.
func TestTUFTrustRootFailsClosedWithoutCache(t *testing.T) {
	mirror := httptest.NewServer(http.NotFoundHandler())
	mirror.Close()
	cacheDir := filepath.Join(t.TempDir(), "tuf")

	trust := NewTUFTrustRoot(TUFTrustRootOptions{CacheDir: cacheDir, Transport: http.DefaultTransport, RepositoryURL: mirror.URL})
	if trusted, err := trust.TrustedMaterial(context.Background()); err == nil {
		t.Fatalf("TrustedMaterial() = %v, want an error with TUF unreachable and no cache", trusted)
	}
	info, err := os.Stat(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("cache dir mode = %v, want 0700", perm)
	}
}

// A cache directory another local account could write, as a host can leave a
// bind-mounted plugin cache, is never used: the cached root.json decides which
// signatures verify. The trust root still loads, from a new private directory
// under the temp dir, and nothing is written to the refused one.
func TestTUFTrustRootReplacesCacheOthersCanWrite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("privatedir checks ownership and mode only on unix")
	}
	tempRoot := t.TempDir()
	t.Setenv("TMPDIR", tempRoot)
	repo := newTestTUFRepo(t)
	server := httptest.NewServer(repo)
	t.Cleanup(server.Close)
	refused := filepath.Join(t.TempDir(), "tuf")
	if err := os.Mkdir(refused, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(refused, 0o770); err != nil {
		t.Fatal(err)
	}

	trust := NewTUFTrustRoot(TUFTrustRootOptions{
		CacheDir:      refused,
		Transport:     http.DefaultTransport,
		RepositoryURL: server.URL,
		embeddedRoot:  repo.files["/1.root.json"],
	})
	if _, err := trust.TrustedMaterial(context.Background()); err != nil {
		t.Fatalf("TrustedMaterial() with a group-writable cache dir error = %v", err)
	}
	if entries, err := os.ReadDir(refused); err != nil || len(entries) != 0 {
		t.Fatalf("refused cache dir holds %d entries (err %v), want it untouched", len(entries), err)
	}
	replacements, err := filepath.Glob(filepath.Join(tempRoot, "silo-sigstore-tuf-*"))
	if err != nil || len(replacements) != 1 {
		t.Fatalf("temporary cache dirs = %v (err %v), want one", replacements, err)
	}
	info, err := os.Stat(replacements[0])
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("temporary cache dir mode = %v, want 0700", perm)
	}

	// A temporary cache that stops being private is replaced, not trusted.
	if err := os.Chmod(replacements[0], 0o770); err != nil {
		t.Fatal(err)
	}
	if _, err := trust.TrustedMaterial(context.Background()); err != nil {
		t.Fatalf("TrustedMaterial() after the temporary cache was widened error = %v", err)
	}
	if replacements, _ = filepath.Glob(filepath.Join(tempRoot, "silo-sigstore-tuf-*")); len(replacements) != 2 {
		t.Fatalf("temporary cache dirs = %v, want a second one", replacements)
	}

	// A refused directory stays unused until restart, even once it is
	// private again: it may be stale, and it held whatever others wrote.
	if err := os.Chmod(refused, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := trust.TrustedMaterial(context.Background()); err != nil {
		t.Fatalf("TrustedMaterial() after the cache dir was made private error = %v", err)
	}
	if entries, err := os.ReadDir(refused); err != nil || len(entries) != 0 {
		t.Fatalf("refused cache dir holds %d entries (err %v), want it unused until restart", len(entries), err)
	}
}

// When no temporary cache can be made, the plugin is refused with
// ErrTrustCacheUnusable, and the refused directory stays unused for the rest
// of the process even once it is private again.
func TestTUFTrustRootNeverFallsBackToARefusedCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("privatedir checks ownership and mode only on unix")
	}
	repo := newTestTUFRepo(t)
	server := httptest.NewServer(repo)
	t.Cleanup(server.Close)
	refused := filepath.Join(t.TempDir(), "tuf")
	if err := os.Mkdir(refused, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(refused, 0o770); err != nil {
		t.Fatal(err)
	}
	// Point TMPDIR at a missing directory only after the test's own temp
	// directories exist, so no temporary cache can be made.
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	trust := NewTUFTrustRoot(TUFTrustRootOptions{
		CacheDir:      refused,
		Transport:     http.DefaultTransport,
		RepositoryURL: server.URL,
		embeddedRoot:  repo.files["/1.root.json"],
	})

	for _, mode := range []os.FileMode{0o770, 0o700} {
		if err := os.Chmod(refused, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := trust.TrustedMaterial(context.Background()); !errors.Is(err, ErrTrustCacheUnusable) {
			t.Fatalf("TrustedMaterial() with cache dir mode %v and no temp dir: error = %v, want ErrTrustCacheUnusable", mode, err)
		}
	}
	if entries, err := os.ReadDir(refused); err != nil || len(entries) != 0 {
		t.Fatalf("refused cache dir holds %d entries (err %v), want it unused", len(entries), err)
	}
}

// After one refresh the cache serves verifications without the mirror until
// its metadata expires, even though the embedded root has expired and the
// repository has rotated past it, as sigstore-go's embedded root has. With
// the cached metadata expired and the mirror unreachable, it fails.
func TestTUFTrustRootServesCacheOffline(t *testing.T) {
	repo := newTestTUFRepo(t)
	server := httptest.NewServer(repo)
	t.Cleanup(server.Close)
	transport := &switchableTransport{}
	trust := NewTUFTrustRoot(TUFTrustRootOptions{
		CacheDir:      filepath.Join(t.TempDir(), "tuf"),
		Transport:     transport,
		RepositoryURL: server.URL,
		embeddedRoot:  repo.files["/1.root.json"],
	})

	if _, err := trust.TrustedMaterial(context.Background()); err != nil {
		t.Fatalf("first TrustedMaterial() error = %v", err)
	}
	transport.offline.Store(true)
	if _, err := trust.TrustedMaterial(context.Background()); err != nil {
		t.Fatalf("offline TrustedMaterial() with an unexpired cache error = %v", err)
	}

	// The cached timestamp expires: a timestamp the repository's own key
	// signed, as a later refresh would have persisted it.
	expired := metadata.Timestamp(time.Now().Add(-time.Minute))
	expired.Signed.Version = 2
	expired.Signed.Meta["snapshot.json"] = metadata.MetaFile(1)
	cachedTimestamp := filepath.Join(trust.opts.CacheDir, tuf.URLToPath(server.URL), "timestamp.json")
	if err := os.WriteFile(cachedTimestamp, repo.sign(t, expired), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := trust.TrustedMaterial(context.Background()); err == nil {
		t.Fatal("offline TrustedMaterial() with expired cached metadata succeeded, want it to fail closed")
	}
}

// A verification whose context ends stops waiting, both on a mirror that
// doesn't answer and behind another verification holding the cache, instead
// of waiting out the fetch timeout.
func TestTUFTrustRootStopsWithItsContext(t *testing.T) {
	arrived := make(chan struct{}, 1)
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case arrived <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	t.Cleanup(mirror.Close)
	waiting := make(chan struct{}, 1)
	trust := NewTUFTrustRoot(TUFTrustRootOptions{
		CacheDir:      filepath.Join(t.TempDir(), "tuf"),
		Transport:     http.DefaultTransport,
		RepositoryURL: mirror.URL,
		onLockWait:    func() { waiting <- struct{}{} },
	})
	start := func(ctx context.Context) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := trust.TrustedMaterial(ctx)
			done <- err
		}()
		return done
	}
	// A fetcher or lock that ignores the context returns only at
	// tufFetchTimeout.
	requireCanceled := func(who string, done <-chan error) {
		t.Helper()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("%s: TrustedMaterial() error = %v, want context.Canceled", who, err)
			}
		case <-time.After(tufFetchTimeout / 2):
			t.Fatalf("%s: TrustedMaterial() kept waiting after its context was canceled", who)
		}
	}

	fetchCtx, cancelFetch := context.WithCancel(context.Background())
	defer cancelFetch()
	fetching := start(fetchCtx)
	<-arrived

	waitCtx, cancelWait := context.WithCancel(context.Background())
	queued := start(waitCtx)
	<-waiting
	cancelWait()
	requireCanceled("caller waiting for the cache", queued)

	cancelFetch()
	requireCanceled("caller fetching", fetching)
	// Once both returned, the cache lock is free and nothing else runs.
	if !trust.refreshFailedAt.IsZero() {
		t.Error("a canceled verification was recorded as a failed refresh")
	}
}

// switchableTransport counts every request it is asked to send, including
// those it fails while offline.
type switchableTransport struct {
	offline  atomic.Bool
	attempts atomic.Int32
}

func (s *switchableTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	s.attempts.Add(1)
	if s.offline.Load() {
		return nil, errors.New("offline")
	}
	return http.DefaultTransport.RoundTrip(r)
}

// testTUFRepo is a TUF repository without consistent snapshots whose root
// v1 has expired and was rotated to v2, serving trusted_root.json.
type testTUFRepo struct {
	signer signature.Signer
	files  map[string][]byte
}

type signable interface {
	Sign(signature.Signer) (*metadata.Signature, error)
	ToBytes(bool) ([]byte, error)
}

func (r *testTUFRepo) sign(t *testing.T, m signable) []byte {
	t.Helper()
	if _, err := m.Sign(r.signer); err != nil {
		t.Fatal(err)
	}
	data, err := m.ToBytes(false)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func newTestTUFRepo(t *testing.T) *testTUFRepo {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := signature.LoadECDSASigner(priv, crypto.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	key, err := metadata.KeyFromPublicKey(priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	repo := &testTUFRepo{signer: signer, files: map[string][]byte{}}
	valid := time.Now().Add(24 * time.Hour)

	rootAt := func(version int64, expires time.Time) *metadata.Metadata[metadata.RootType] {
		root := metadata.Root(expires)
		root.Signed.Version = version
		root.Signed.ConsistentSnapshot = false
		for _, role := range []string{metadata.ROOT, metadata.TIMESTAMP, metadata.SNAPSHOT, metadata.TARGETS} {
			if err := root.Signed.AddKey(key, role); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}
	repo.files["/1.root.json"] = repo.sign(t, rootAt(1, time.Now().Add(-time.Hour)))
	repo.files["/2.root.json"] = repo.sign(t, rootAt(2, valid))

	trustedRoot := []byte(`{"mediaType":"application/vnd.dev.sigstore.trustedroot+json;version=0.1"}`)
	targets := metadata.Targets(valid)
	target, err := metadata.TargetFile().FromBytes("trusted_root.json", trustedRoot, "sha256")
	if err != nil {
		t.Fatal(err)
	}
	targets.Signed.Targets["trusted_root.json"] = target
	repo.files["/targets.json"] = repo.sign(t, targets)
	repo.files["/targets/trusted_root.json"] = trustedRoot

	snapshot := metadata.Snapshot(valid)
	snapshot.Signed.Meta["targets.json"] = metadata.MetaFile(1)
	repo.files["/snapshot.json"] = repo.sign(t, snapshot)

	timestamp := metadata.Timestamp(valid)
	timestamp.Signed.Meta["snapshot.json"] = metadata.MetaFile(1)
	repo.files["/timestamp.json"] = repo.sign(t, timestamp)
	return repo
}

func (r *testTUFRepo) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	data, ok := r.files[req.URL.Path]
	if !ok {
		http.NotFound(w, req)
		return
	}
	_, _ = w.Write(data)
}

// After a refresh fails, verifications inside tufRefreshRetryInterval use the
// unexpired cache without waiting on the mirror; after it they try the mirror
// again. Expired cached metadata still fails closed inside the interval.
func TestTUFTrustRootBacksOffAfterFailedRefresh(t *testing.T) {
	repo := newTestTUFRepo(t)
	server := httptest.NewServer(repo)
	t.Cleanup(server.Close)
	transport := &switchableTransport{}
	now := time.Now()
	trust := NewTUFTrustRoot(TUFTrustRootOptions{
		CacheDir:      filepath.Join(t.TempDir(), "tuf"),
		Transport:     transport,
		RepositoryURL: server.URL,
		embeddedRoot:  repo.files["/1.root.json"],
		now:           func() time.Time { return now },
	})
	call := func() (int32, error) {
		t.Helper()
		transport.attempts.Store(0)
		_, err := trust.TrustedMaterial(context.Background())
		return transport.attempts.Load(), err
	}
	if _, err := call(); err != nil {
		t.Fatalf("first TrustedMaterial() error = %v", err)
	}

	// The cache passes its one-day validity and the mirror stalls.
	cacheConfig := filepath.Join(trust.opts.CacheDir, tuf.URLToPath(server.URL)+".json")
	if err := (&tuf.Config{LastTimestamp: time.Now().Add(-48 * time.Hour)}).Persist(cacheConfig); err != nil {
		t.Fatal(err)
	}
	transport.offline.Store(true)
	if attempts, err := call(); err != nil || attempts == 0 {
		t.Fatalf("stale cache: attempts = %d, error = %v; want a refresh attempt, then the cache", attempts, err)
	}
	now = now.Add(tufRefreshRetryInterval / 2)
	if attempts, err := call(); err != nil || attempts != 0 {
		t.Fatalf("inside the interval: attempts = %d, error = %v; want the cache without the mirror", attempts, err)
	}
	now = now.Add(tufRefreshRetryInterval)
	if attempts, err := call(); err != nil || attempts == 0 {
		t.Fatalf("after the interval: attempts = %d, error = %v; want a refresh attempt, then the cache", attempts, err)
	}

	// Inside the interval again, the cached metadata expires.
	now = now.Add(time.Minute)
	expired := metadata.Timestamp(time.Now().Add(-time.Minute))
	expired.Signed.Version = 2
	expired.Signed.Meta["snapshot.json"] = metadata.MetaFile(1)
	cachedTimestamp := filepath.Join(trust.opts.CacheDir, tuf.URLToPath(server.URL), "timestamp.json")
	if err := os.WriteFile(cachedTimestamp, repo.sign(t, expired), 0o600); err != nil {
		t.Fatal(err)
	}
	if attempts, err := call(); err == nil || attempts == 0 {
		t.Fatalf("expired cache inside the interval: attempts = %d, error = %v; want the mirror tried and a failure", attempts, err)
	}
}
