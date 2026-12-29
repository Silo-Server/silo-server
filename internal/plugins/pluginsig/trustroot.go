package pluginsig

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/theupdateframework/go-tuf/v2/metadata"

	"github.com/Silo-Server/silo-server/internal/privatedir"
)

// tufCacheValidityDays is how long a refreshed TUF cache is used before the
// next verification refreshes it again. A refresh that fails falls back to
// the cache until its metadata expires.
const tufCacheValidityDays = 1

// tufFetchTimeout bounds one TUF metadata or target download. The files are
// a few kilobytes.
const tufFetchTimeout = 30 * time.Second

// tufRefreshRetryInterval is how long after a failed refresh verifications use
// the unexpired cache without contacting the mirror. A stalled mirror costs up
// to tufFetchTimeout per attempt, and an automatic update verifies its plugins
// one after another, so without it every plugin would wait. Ten minutes covers
// one update pass, and is short against the day between scheduled refreshes
// and the days Sigstore's TUF metadata stays valid, so a recovered mirror is
// used again well before anything depends on it.
const tufRefreshRetryInterval = 10 * time.Minute

// TUFTrustRootOptions configures a TUFTrustRoot.
type TUFTrustRootOptions struct {
	// CacheDir holds the TUF metadata and the fetched trusted root, and
	// TUF starts from the root.json cached there, so whoever can write it
	// can choose which signatures verify. It is created with mode 0700. While
	// privatedir.Ensure refuses it, because another local account owns it or
	// could write it, nothing in it is read: the TUFTrustRoot logs why and
	// caches in a private temporary directory until the process exits
	// (useCacheDir).
	CacheDir string
	// Transport carries the TUF fetches. Requests carry no private-access
	// mark, so a netguard transport limits them to public addresses.
	Transport http.RoundTripper
	// RepositoryURL is the TUF mirror; empty means Sigstore's public-good
	// mirror.
	RepositoryURL string

	// embeddedRoot replaces sigstore-go's embedded root.json in tests, which
	// serve their own TUF repository.
	embeddedRoot []byte
	// now replaces time.Now in tests.
	now func() time.Time
	// onLockWait, in tests, runs when a caller starts waiting for another
	// verification to release the cache.
	onLockWait func()
}

// TUFTrustRoot loads Sigstore's public-good trusted root through TUF. Nothing
// is fetched until the first verification, so a server without network
// access still starts, and each node keeps its own cache. There is no bundled
// trusted_root.json to fall back on: with TUF unreachable and the cached
// metadata expired, TrustedMaterial fails.
type TUFTrustRoot struct {
	opts TUFTrustRootOptions
	// lock holds one token while a caller uses the cache directory and
	// refreshFailedAt. A channel rather than a mutex, so a caller whose
	// context ends stops waiting behind a slow fetch.
	lock chan struct{}
	// refreshFailedAt is when the last refresh from the mirror failed; zero
	// after a refresh succeeds.
	refreshFailedAt time.Time
	// cacheDir is the cache the current verification uses: opts.CacheDir,
	// or tempDir once privatedir has refused opts.CacheDir (useCacheDir).
	cacheDir string
	// tempDir is the temporary cache in use once opts.CacheDir is refused;
	// empty before that and after a failed replacement.
	tempDir string
	// refusal is why privatedir last refused a cache directory. Once set,
	// opts.CacheDir is not used again before the process exits.
	refusal error
}

// NewTUFTrustRoot returns a TUFTrustRoot for opts.
func NewTUFTrustRoot(opts TUFTrustRootOptions) *TUFTrustRoot {
	if opts.RepositoryURL == "" {
		opts.RepositoryURL = tuf.DefaultMirror
	}
	if opts.embeddedRoot == nil {
		opts.embeddedRoot = tuf.DefaultRoot()
	}
	if opts.now == nil {
		opts.now = time.Now
	}
	return &TUFTrustRoot{opts: opts, lock: make(chan struct{}, 1)}
}

// TrustedMaterial returns the current trusted root. It refreshes TUF once the
// cache is older than a day; when that refresh fails it uses the cached
// metadata while it is unexpired, and otherwise fails. For
// tufRefreshRetryInterval after a failed refresh it goes straight to the
// unexpired cache; with the cache expired or missing it still tries the
// mirror, as go-tuf does for a cache-only load. Fetches stop when ctx ends.
func (t *TUFTrustRoot) TrustedMaterial(ctx context.Context) (root.TrustedMaterial, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := t.acquire(ctx); err != nil {
		return nil, err
	}
	defer func() { <-t.lock }()
	// Another verification may have held the lock until ctx ended.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := t.useCacheDir(ctx); err != nil {
		return nil, err
	}
	if !t.refreshFailedAt.IsZero() && t.opts.now().Before(t.refreshFailedAt.Add(tufRefreshRetryInterval)) {
		cached, err := t.load(ctx, true)
		if err != nil {
			return nil, t.noteFailure(ctx, err)
		}
		return cached, nil
	}
	trusted, err := t.load(ctx, false)
	if err == nil {
		t.refreshFailedAt = time.Time{}
		return trusted, nil
	}
	err = t.noteFailure(ctx, err)
	if ctx.Err() != nil {
		return nil, err
	}
	cached, cacheErr := t.load(ctx, true)
	if cacheErr != nil {
		return nil, errors.Join(err, t.noteFailure(ctx, cacheErr))
	}
	return cached, nil
}

// acquire takes the cache lock, or returns ctx's error once ctx ends first.
func (t *TUFTrustRoot) acquire(ctx context.Context) error {
	select {
	case t.lock <- struct{}{}:
		return nil
	default:
	}
	if t.opts.onLockWait != nil {
		t.opts.onLockWait()
	}
	select {
	case t.lock <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// useCacheDir checks the cache directory before each use and sets cacheDir.
// Once privatedir refuses opts.CacheDir, typically because a host widened a
// bind mount's permissions, this TUFTrustRoot caches in tempDir until the
// process exits, creating a new one with os.MkdirTemp when it has none or
// the current one stops being private. It does not go back to opts.CacheDir:
// that cache may be stale, and it held whatever was written while it was
// refused. Temporary caches start empty and are not removed.
func (t *TUFTrustRoot) useCacheDir(ctx context.Context) error {
	if t.opts.CacheDir == "" {
		return fmt.Errorf("%w: no TUF cache directory configured", ErrTrustCacheUnusable)
	}
	current := t.opts.CacheDir
	if t.refusal != nil {
		current = t.tempDir // empty after a failed replacement
	}
	if current != "" {
		err := privatedir.Ensure(current)
		if err == nil {
			t.cacheDir = current
			return nil
		}
		t.refusal = err
	}
	// Forget the refused directory first, so a failed replacement can't
	// leave it in use for a later call.
	t.tempDir, t.cacheDir = "", ""
	dir, err := newTempCacheDir()
	if err != nil {
		return fmt.Errorf("%w: TUF cache dir %w; no temporary one either: %w", ErrTrustCacheUnusable, t.refusal, err)
	}
	slog.WarnContext(ctx, "Sigstore TUF cache dir refused; caching in a temporary directory until restart",
		"component", "plugins", "error", t.refusal, "temporary_dir", dir)
	t.tempDir, t.cacheDir = dir, dir
	return nil
}

// newTempCacheDir creates a temporary TUF cache directory and checks it as
// any other cache directory, since a temp filesystem can widen modes or map
// owners.
func newTempCacheDir() (string, error) {
	dir, err := os.MkdirTemp("", "silo-sigstore-tuf-")
	if err != nil {
		return "", err
	}
	if err := privatedir.Ensure(dir); err != nil {
		_ = os.Remove(dir)
		return "", err
	}
	return dir, nil
}

// noteFailure records a failed load as a failed refresh, unless ctx ended,
// which says nothing about the mirror. It returns the error to report.
func (t *TUFTrustRoot) noteFailure(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	t.refreshFailedAt = t.opts.now()
	return err
}

// load builds a TUF client and reads the trusted root target. forceCache uses
// unexpired cached metadata without contacting the mirror; once that
// metadata has expired, go-tuf refreshes anyway and fails when it can't.
func (t *TUFTrustRoot) load(ctx context.Context, forceCache bool) (*root.TrustedRoot, error) {
	opts := &tuf.Options{
		Root:              t.anchorRoot(),
		CachePath:         t.cacheDir,
		RepositoryBaseURL: t.opts.RepositoryURL,
		CacheValidity:     tufCacheValidityDays,
		ForceCache:        forceCache,
		Fetcher: &contextFetcher{ctx: ctx, client: &http.Client{
			Transport: t.opts.Transport,
			Timeout:   tufFetchTimeout,
		}},
	}
	client, err := tuf.New(opts)
	if err != nil {
		return nil, fmt.Errorf("load TUF metadata: %w", err)
	}
	trusted, err := root.GetTrustedRoot(client)
	if err != nil {
		return nil, fmt.Errorf("load trusted root: %w", err)
	}
	return trusted, nil
}

// anchorRoot is the root.json TUF starts from: the cached one when it is at
// least as new as the embedded one, otherwise the embedded one.
//
// go-tuf writes the root it is given over the cached root.json, so always
// passing the embedded root would throw away every rotation the cache had
// verified since. Once the embedded root expires, every load then needs the
// mirror, and the cache never serves offline. Anchoring on the cached root
// keeps TUF's checks: go-tuf requires it to be self-signed, persisted it only
// after verifying it against the root before it, refuses it once expired, and
// walks newer root versions from it on refresh. useCacheDir has checked that
// cacheDir's owner and mode let no other local account write it; files
// already in it are trusted as they are.
func (t *TUFTrustRoot) anchorRoot() []byte {
	embedded := t.opts.embeddedRoot
	cachedPath := filepath.Join(t.cacheDir, tuf.URLToPath(t.opts.RepositoryURL), "root.json")
	cached, err := readFileLimited(cachedPath, 512<<10)
	if err != nil {
		return embedded
	}
	cachedRoot, err := metadata.Root().FromBytes(cached)
	if err != nil {
		return embedded
	}
	embeddedRoot, err := metadata.Root().FromBytes(embedded)
	if err != nil || cachedRoot.Signed.Version >= embeddedRoot.Signed.Version {
		return cached
	}
	return embedded
}

func readFileLimited(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // a fixed name under the private TUF cache dir
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxBytes)
	}
	return data, nil
}

// contextFetcher is go-tuf's fetcher with the caller's context on every
// request, so a canceled verification stops waiting on the mirror. go-tuf's
// own fetcher builds requests without one. A fetcher is built per load,
// since the Fetcher interface carries no context.
type contextFetcher struct {
	ctx    context.Context //nolint:containedctx // go-tuf's Fetcher interface takes no context; one fetcher is built per load
	client *http.Client
}

func (f *contextFetcher) DownloadFile(urlPath string, maxLength int64, _ time.Duration) ([]byte, error) {
	req, err := http.NewRequestWithContext(f.ctx, http.MethodGet, urlPath, nil)
	if err != nil {
		return nil, err
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		// go-tuf reads a 404 for the next root version as "no newer root".
		return nil, &metadata.ErrDownloadHTTP{StatusCode: resp.StatusCode, URL: urlPath}
	}
	if header := resp.Header.Get("Content-Length"); header != "" {
		if length, err := strconv.ParseInt(header, 10, 64); err == nil && length > maxLength {
			return nil, &metadata.ErrDownloadLengthMismatch{Msg: fmt.Sprintf("download failed for %s, length %d is larger than expected %d", urlPath, length, maxLength)}
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxLength+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxLength {
		return nil, &metadata.ErrDownloadLengthMismatch{Msg: fmt.Sprintf("download failed for %s, length %d is larger than expected %d", urlPath, len(data), maxLength)}
	}
	return data, nil
}
