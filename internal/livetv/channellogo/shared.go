package channellogo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/cache"
)

// Shared is where a deployment whose artwork is in object storage keeps TV
// images: in its assets store, as posters are, so that one server's fetch
// serves every server and clients read them the way they read posters
// (Resolver). Without it each server keeps its own on disk.
type Shared struct {
	// Index records what is stored and the failures every server holds
	// (PGIndex).
	Index SharedIndex
	// Store is the deployment's assets store, and Resolver its artwork
	// resolver: the URLs clients are given for its keys.
	Store    blobstore.Store
	Resolver artworkurl.Resolver
	// Lease runs work once per deployment (PGLease).
	Lease Lease
}

// StoredImage is an image in the shared store: its original's key, when it
// was fetched, and when a list read or warming last found a subject naming
// it.
type StoredImage struct {
	Key       string
	FetchedAt time.Time
	NamedAt   time.Time
	// Tone is a logo's plate, judged as it was rendered: "" for none.
	Tone string
}

// SharedFailure is a failure every server holds: the image of Digest gave
// none for SourceID as it was (Stamp), and is not tried again before
// RetryAt.
type SharedFailure struct {
	Digest, SourceID, Stamp string
	Failures                int
	RetryAt                 time.Time
}

// SharedIndex is the shared store's record (PGIndex). kind is a Kind's
// Domain; store is the identity of the store an image is in.
type SharedIndex interface {
	// Stored answers which of digests are stored in store.
	Stored(ctx context.Context, kind, store string, digests []string) (map[string]StoredImage, error)
	// Record says the image of digest is stored under key, fetched at,
	// with its plate (tone, "" for none) and its size in bytes.
	Record(ctx context.Context, kind, store, digest, key, tone string, at time.Time, size int64) error
	// Named says digests were named at, for those last said to be named
	// before at less namedEvery.
	Named(ctx context.Context, kind string, digests []string, at time.Time) error
	// Failures answers the failures whose horizon is after now.
	Failures(ctx context.Context, kind string, now time.Time) ([]SharedFailure, error)
	RecordFailure(ctx context.Context, kind string, failure SharedFailure) error
	// Drop removes the image of digest if it is still stored under key: a
	// read found its object missing.
	Drop(ctx context.Context, kind, digest, key string) error
	// ClearFailure removes a failure: the image was had after all.
	ClearFailure(ctx context.Context, kind, digest, sourceID, stamp string) error
	// Postpone pushes out the queued deletion of a prefix before an upload
	// writes under it, waiting for a collector deleting it to finish.
	Postpone(ctx context.Context, prefix string) error
	// Forget removes the images of other stores and those not named since
	// unnamedSince, and failures past their horizon; it answers how many
	// images went. A database trigger queues their objects for deletion.
	Forget(ctx context.Context, kind, store string, unnamedSince, now time.Time) (int, error)
	// Trim removes the images of store named longest ago until the rest take
	// at most nine tenths of maxBytes, when they take more than maxBytes.
	Trim(ctx context.Context, kind, store string, maxBytes int64) (int, error)
	// Clear removes the images fetched before.
	Clear(ctx context.Context, kind string, before time.Time) (int, error)
	// Usage answers how many images store holds and their size: one several
	// addresses name counts once.
	Usage(ctx context.Context, kind, store string) (images int, bytes int64, err error)
}

// Lease runs work on one server of a deployment at a time (PGLease).
type Lease interface {
	// TryAcquire takes the lease name if no server holds it.
	TryAcquire(ctx context.Context, name string) (HeldLease, bool, error)
}

// HeldLease is a lease this server holds until Release, or until Check
// finds it lost.
type HeldLease interface {
	Check(ctx context.Context) error
	Release(ctx context.Context) error
}

const (
	// namedEvery is how often an image's naming is written down at most.
	namedEvery = 24 * time.Hour
	// forgetAfter is how long an image nothing names is kept.
	forgetAfter = 7 * 24 * time.Hour
)

// sharedRoot is the top of the shared store's keys. A program image is
// tv-images/programs/c<content>/still/original.<sha256>.webp (keyOf). A logo, and
// a program image stored before those were shared by content, is
// tv-images/<logos|programs>/<digest>/<content>/<logo|still>/original.<sha256>.webp,
// where digest stands for the address (the URL's digest: keyed by the
// server's secret, so neither guessable nor found from a channel), sha256 is of
// the image's bytes, and content is how that begins: a changed image gets keys of
// its own. Clients may keep an image for a month because its name has the whole
// hash (artworkkey.CacheControl).
const sharedRoot = "tv-images"

// Timings of the shared store's upkeep.
const (
	// sharedCheck is how often a server reads the failures every server
	// holds.
	sharedCheck = time.Minute
	// keepEvery is how often the deployment forgets what nothing names.
	keepEvery = time.Hour
	// uploadTimeout bounds one image's upload; maxUploads run at once, and
	// at most maxPendingUploads wait. One past that is not uploaded now:
	// its list reads keep the route, and warming or a later fetch uploads
	// it.
	uploadTimeout = 30 * time.Second
	// displacedGrace is the least time objects stay stored once nothing
	// names them, past the day and a half a URL handed out for them lasts:
	// the trigger's two days, and an upload's postponement.
	displacedGrace    = 48 * time.Hour
	maxUploads        = 4
	maxPendingUploads = 512
)

// sharedState is a service's part of the shared store.
type sharedState struct {
	*Shared
	kind     string
	dir      string
	object   string
	identity string

	slots   chan struct{}
	mu      sync.Mutex
	uploads map[string]chan struct{}
	// puts joins the writes of one program image under several addresses.
	puts     singleflight.Group
	failures chan sharedWrite
	ioWG     sync.WaitGroup
	// closing is set once Close has begun: no shared read or upload starts after.
	closing bool
	warned  atomic.Int64
	// urls keeps the URLs Resolver gave, as posters' are kept: a presigned
	// URL costs a signature.
	urls *cache.TTLCache[string]
}

// maxResolvedURLs bounds the URLs kept.
const maxResolvedURLs = 20_000

// A stored image's URL is kept as the poster path keeps a stored artwork's
// (metadata.PluginImageResolver, resolveStoredBatch and
// cacheTTLForResolvedURL): for at most storedURLAge, and never handed out
// with less than resolvedURLMargin of its life left.
const (
	resolvedURLMargin = 5 * time.Minute
	storedURLAge      = 5 * time.Minute
)

func newSharedState(shared *Shared, kind Kind) *sharedState {
	dir, object := "logos", "logo"
	if kind.Domain == ProgramImageKind.Domain {
		dir, object = "programs", "still"
	}
	return &sharedState{Shared: shared, kind: kind.Domain, dir: dir, object: object, identity: shared.Store.Identity(),
		slots: make(chan struct{}, maxUploads), uploads: map[string]chan struct{}{},
		failures: make(chan sharedWrite, 256), urls: cache.NewBoundedTTLCache[string](maxResolvedURLs)}
}

// resolve answers the URL clients read each of keys from, from those kept
// and in one call to Resolver for the rest.
func (sh *sharedState) resolve(ctx context.Context, keys []string) map[string]string {
	out := make(map[string]string, len(keys))
	var missing []string
	for _, key := range keys {
		if kept, ok := sh.urls.Get(key); ok {
			out[key] = kept
		} else {
			missing = append(missing, key)
		}
	}
	if len(missing) == 0 {
		return out
	}
	for key, resolved := range sh.Resolver.ResolveURLs(ctx, missing) {
		if resolved.URL == "" {
			continue
		}
		out[key] = resolved.URL
		keep := storedURLAge
		if resolved.ExpiresAt != nil {
			keep = min(keep, time.Until(*resolved.ExpiresAt)-resolvedURLMargin)
		}
		if keep > 0 {
			sh.urls.Set(key, resolved.URL, keep)
		}
	}
	return out
}

// stored answers which of digests are in the shared store; nil when it
// cannot be read, and every image is then not stored yet.
func (sh *sharedState) stored(ctx context.Context, digests []string) map[string]StoredImage {
	if len(digests) == 0 {
		return nil
	}
	rows, _ := sh.read(ctx, digests)
	return rows
}

// read is stored, answering also an index that could not be read.
func (sh *sharedState) read(ctx context.Context, digests []string) (map[string]StoredImage, error) {
	if len(digests) == 0 {
		return nil, nil
	}
	return sh.Index.Stored(ctx, sh.kind, sh.identity, digests)
}

// uploadOf answers a channel closed when the upload of digest under way
// ends, or nil when there is none.
func (sh *sharedState) uploadOf(digest string) <-chan struct{} {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	return sh.uploads[digest]
}

// largest is an image's largest variant: what is stored, and drawn at every
// size.
func largest(variants map[int][]byte) []byte {
	top := -1
	for size := range variants {
		top = max(top, size)
	}
	return variants[top]
}

// upload stores an image in the shared store, in the background, under the
// digest's key, and then records it. A list read hands out the route until it is
// recorded.
func (s *Service) upload(digest string, variants map[int][]byte, tone *string) {
	sh := s.shared
	data := largest(variants)
	if len(data) == 0 {
		return
	}
	sh.mu.Lock()
	if _, pending := sh.uploads[digest]; sh.closing || pending || len(sh.uploads) >= maxPendingUploads {
		sh.mu.Unlock()
		return
	}
	done := make(chan struct{})
	sh.uploads[digest] = done
	sh.ioWG.Add(1)
	sh.mu.Unlock()
	go func() {
		defer sh.ioWG.Done()
		defer func() {
			sh.mu.Lock()
			delete(sh.uploads, digest)
			sh.mu.Unlock()
			close(done)
		}()
		ctx := s.running
		select {
		case sh.slots <- struct{}{}:
			defer func() { <-sh.slots }()
		case <-ctx.Done():
			return
		}
		timeout := uploadTimeout
		if s.cfg.uploadTimeout > 0 {
			timeout = s.cfg.uploadTimeout
		}
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		sum := sha256.Sum256(data)
		content := hex.EncodeToString(sum[:])
		key, kept := sh.storedUnder(ctx, digest, content)
		var err error
		if !kept {
			var group string
			key, group = s.keyOf(digest, content)
			// The group may be queued for deletion: it was let go, or
			// replaced, and the same image is back. Postponing first waits for
			// a collector deleting it, and keeps a queued deletion off the
			// object.
			err = sh.Index.Postpone(ctx, group)
			if err == nil {
				err = sh.put(ctx, key, data)
			}
		}
		if err == nil {
			plate := ""
			if tone != nil {
				plate = *tone
			}
			err = sh.Index.Record(ctx, sh.kind, sh.identity, digest, key, plate, s.cfg.Now(), int64(len(data)))
		}
		// Said unless the service is stopping, a timeout included.
		if err != nil && s.running.Err() == nil {
			s.warnShared(err)
		}
	}()
}

// keyOf is the key an image of digest whose bytes hash to content is stored
// under, and the group its deletion is queued by. A program image is stored
// once for its content, whatever addresses name it, and alone in its group: a
// guide can give one picture a new address on every refresh. The group's name
// is keyed by the server's secret, as a digest is.
func (s *Service) keyOf(digest, content string) (key, group string) {
	sh := s.shared
	if sh.kind == ProgramImageKind.Domain {
		key = artworkkey.Original(sharedRoot+"/"+sh.dir+"/c"+s.signer.digest("content:"+content)+"/"+sh.object, content, ".webp")
		return key, key
	}
	group = sharedRoot + "/" + sh.dir + "/" + digest + "/" + content[:8] + "/"
	return artworkkey.Original(group+sh.object, content, ".webp"), group
}

// put writes data under key. Another address may have stored the same program
// image, or be storing it now, as when a guide page is opened: it is then not
// written again.
func (sh *sharedState) put(ctx context.Context, key string, data []byte) error {
	if sh.kind != ProgramImageKind.Domain {
		return sh.Store.Put(ctx, key, data)
	}
	_, err, _ := sh.puts.Do(key, func() (any, error) {
		if sh.holds(ctx, key) {
			return nil, nil
		}
		return nil, sh.Store.Put(ctx, key, data)
	})
	return err
}

// holds reports whether the store has an object under key. One that cannot be
// looked at is taken as missing, and is written again.
func (sh *sharedState) holds(ctx context.Context, key string) bool {
	_, err := sh.Store.Stat(ctx, key)
	return err == nil
}

// storedUnder answers the key digest is already stored under when that holds
// content: a storage provider can charge for every write, and most images are
// the same at each weekly check.
func (sh *sharedState) storedUnder(ctx context.Context, digest, content string) (string, bool) {
	rows, err := sh.read(ctx, []string{digest})
	key := rows[digest].Key
	return key, err == nil && strings.Contains(key, "."+content+".") && sh.holds(ctx, key)
}

// warnShared says that the shared store cannot be written, at most once
// every storageWarnEvery. The error names a key (a digest), not an address.
func (s *Service) warnShared(err error) {
	now := time.Now().UnixNano()
	last := s.shared.warned.Load()
	if last != 0 && now-last < int64(storageWarnEvery) || !s.shared.warned.CompareAndSwap(last, now) {
		return
	}
	s.cfg.Log.Warn("a TV image could not be stored in the assets store; this server serves it meanwhile", "component", "tv",
		"kind", s.cfg.Kind.Name, "error", err)
}

// loadShared reads the stored object an index row names.
func (s *Service) loadShared(ctx context.Context, j *job, row StoredImage) ([]byte, string, bool) {
	data, err := blobstore.GetBytes(ctx, s.shared.Store, row.Key)
	switch {
	case err == nil:
		j.storedAt = row.FetchedAt
		return data, fromShared, true
	case errors.Is(err, blobstore.ErrNotFound):
		// The object is gone: list reads hand out the route again, and
		// this fetch asks the source.
		_ = s.shared.Index.Drop(ctx, s.shared.kind, j.digest, row.Key)
	default:
		j.unreadable = true
	}
	return nil, "", false
}

// load prefers the shared store to this server's disk. A foreground
// request can use an older shared copy: serve schedules its refresh.
func (s *Service) load(ctx context.Context, j *job) ([]byte, string, bool) {
	now := s.cfg.Now()
	rows, err := s.shared.read(ctx, []string{j.digest})
	if err != nil {
		j.unreadable = true
		return nil, "", false
	}
	if row, ok := rows[j.digest]; ok {
		if !j.storedOnly && now.Sub(row.FetchedAt) > RefreshAfter {
			// Warming is itself responsible for refreshing the image.
			return nil, "", false
		}
		return s.loadShared(ctx, j, row)
	}
	// Not in the shared store: a copy on this disk from before it was, if
	// fresh, is uploaded without asking the source.
	cache := s.cache.Load()
	if cache == nil {
		return nil, "", false
	}
	if fetched, ok := cache.fetchedAt(j.digest); !ok || (now.Sub(fetched) > RefreshAfter && !j.storedOnly) {
		return nil, "", false
	}
	f, _, ok := cache.open(j.digest, cache.sizes[len(cache.sizes)-1])
	if !ok {
		return nil, "", false
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, s.cfg.Kind.MaxBytes+1))
	if err != nil {
		return nil, "", false
	}
	return data, fromDisk, true
}

// sharedURLs signs a URL for each subject as URLs does, in one read of the
// shared store: the store's URL for an image stored there, else the route,
// which fetches and stores it. A stored image older than RefreshAfter keeps
// its URL and is fetched again in the background. Without direct every URL is
// the route's, which reads a stored image from the store.
func (s *Service) sharedURLs(ctx context.Context, ids []string, views map[string]channelView, now time.Time, direct bool) (map[string]string, map[string]string) {
	var digests []string
	for _, v := range views {
		digests = append(digests, v.digests...)
	}
	rows := s.shared.stored(ctx, digests)
	urls, tones := map[string]string{}, map[string]string{}
	type storedAs struct{ key, digest string }
	keys := map[string]storedAs{}
	var named, wanted []string
	for _, id := range ids {
		v := views[id]
		for i, c := range v.candidates {
			digest := v.digests[i]
			if row, ok := rows[digest]; ok && c.keeps(row.FetchedAt, now) {
				keys[id] = storedAs{row.Key, digest}
				wanted = append(wanted, row.Key)
				if row.Tone != "" {
					tones[id] = row.Tone
				}
				if now.Sub(row.NamedAt) > namedEvery {
					named = append(named, digest)
				}
				if now.Sub(row.FetchedAt) > RefreshAfter && !s.fetcher.failedNow(digest, c) {
					_, _ = s.fetcher.enqueue(digest, c, true)
				}
				break
			}
			if !s.keepsOnDisk(digest, c, now) || s.fetcher.failedNow(digest, c) && !s.stored(digest) {
				continue
			}
			urls[id] = s.signer.url(id, digest, now)
			if tone := s.diskTone(digest); tone != "" {
				tones[id] = tone
			}
			break
		}
	}
	if len(wanted) > 0 {
		var resolved map[string]string
		if direct {
			resolved = s.shared.resolve(ctx, wanted)
		}
		for id, stored := range keys {
			if u := resolved[stored.key]; u != "" {
				urls[id] = u
			} else {
				// No URL from the store: the route still serves it.
				urls[id] = s.signer.url(id, stored.digest, now)
			}
		}
	}
	if len(named) > 0 {
		_ = s.shared.Index.Named(ctx, s.shared.kind, named, now)
	}
	return urls, tones
}

// runShared reads the failures every server holds, writes this server's,
// and, on the server holding the lease, forgets what nothing names, until
// ctx ends.
func (s *Service) runShared(ctx context.Context, every time.Duration) {
	keep := keepEvery
	if every > 0 {
		keep = every
	} else {
		every = sharedCheck
	}
	sh := s.shared
	read := time.NewTicker(every)
	defer read.Stop()
	forget := time.NewTicker(keep)
	defer forget.Stop()
	s.readFailures(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case w := <-sh.failures:
			if w.clear {
				_ = sh.Index.ClearFailure(ctx, sh.kind, w.Digest, w.SourceID, w.Stamp)
			} else {
				_ = sh.Index.RecordFailure(ctx, sh.kind, w.SharedFailure)
			}
		case <-read.C:
			s.readFailures(ctx)
		case <-forget.C:
			s.forget(ctx)
		}
	}
}

func (s *Service) readFailures(ctx context.Context) {
	failures, err := s.shared.Index.Failures(ctx, s.shared.kind, s.cfg.Now())
	if err == nil {
		s.fetcher.merge(failures)
	}
}

// forget removes, once per deployment, the images nothing has named for
// forgetAfter and those of another store; a trigger queues their objects
// for the blob collector.
func (s *Service) forget(ctx context.Context) {
	sh := s.shared
	held, ok, err := sh.Lease.TryAcquire(ctx, "forget:"+sh.kind)
	if err != nil || !ok {
		return
	}
	defer func() { _ = held.Release(context.WithoutCancel(ctx)) }()
	now := s.cfg.Now()
	n, err := sh.Index.Forget(ctx, sh.kind, sh.identity, now.Add(-forgetAfter), now)
	if tuned := s.tuned.Load(); err == nil && tuned != nil && tuned.MaxBytes > 0 {
		var over int
		over, err = sh.Index.Trim(ctx, sh.kind, sh.identity, tuned.MaxBytes)
		n += over
	}
	if err == nil && n > 0 {
		s.cfg.Log.InfoContext(ctx, "TV images nothing names any more were let go", "component", "tv", "kind", s.cfg.Kind.Name, "images", n)
	}
}

// shareFailure is the fetcher's failed hook: it hands a failure to the
// writer, or drops it when the writer is behind (the other servers then
// try the image themselves).
func (s *Service) shareFailure(key failKey, rec failed) {
	s.shareWrite(sharedWrite{SharedFailure: SharedFailure{Digest: key.digest, SourceID: key.source, Stamp: key.stamp,
		Failures: rec.failures, RetryAt: rec.until}})
}

// shareSuccess is the fetcher's succeeded hook: a failure any server holds
// for the image as it was fetched is cleared.
func (s *Service) shareSuccess(key failKey) {
	s.shareWrite(sharedWrite{SharedFailure: SharedFailure{Digest: key.digest, SourceID: key.source, Stamp: key.stamp}, clear: true})
}

// sharedWrite is a failure to record, or one to clear.
type sharedWrite struct {
	SharedFailure
	clear bool
}

func (s *Service) shareWrite(w sharedWrite) {
	select {
	case s.shared.failures <- w:
	default:
	}
}

// forgetFormer lets go, once at start, of the images a shared store this
// deployment no longer has held: their rows, and through the trigger any
// copies a storage move brought.
func (s *Service) forgetFormer(ctx context.Context) {
	if n, err := s.cfg.Former.Forget(ctx, s.cfg.Kind.Domain, "", time.Time{}, s.cfg.Now()); err == nil && n > 0 {
		s.cfg.Log.InfoContext(ctx, "TV images of a former shared store were let go", "component", "tv", "kind", s.cfg.Kind.Name, "images", n)
	}
}
