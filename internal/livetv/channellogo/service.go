package channellogo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/imageutil"
)

// waitForFetch is how long a request for a logo not yet stored waits for its
// fetch. Most logos arrive well within it; one that does not is answered 503
// with retryAfter, and its fetch goes on while anyone still waits for it.
const (
	waitForFetch = 4 * time.Second
	retryAfter   = 3
)

// liveCheckAge is how often the live switch is read in the background; a
// settings write reads it at once (SettingsWritten). liveReadTimeout bounds
// one read.
const (
	liveCheckAge    = 15 * time.Second
	liveReadTimeout = 5 * time.Second
)

// viewTTL is how long what a channel names is believed: the logo addresses
// a read found for it. A logo the channel no longer names (it was turned
// off, removed, given an uploaded logo, or its source names another) stops
// being served within this long, and the route reads the database for a
// channel at most once in it, however many images are asked for.
const viewTTL = 30 * time.Second

// maxViews bounds the channels whose view is kept.
const maxViews = 100_000

// maxAge is how long a client may keep a logo without asking again. Asking
// again costs a 304.
const maxAge = time.Hour

// storageWarnEvery bounds the warnings that the cache cannot be written.
const storageWarnEvery = time.Minute

// Errors the route answers with, for the API to write as a problem.
var (
	// ErrNotFound: the URL is not one this server signed, has expired, names
	// a channel that has no such logo now, or the logo could not be had.
	ErrNotFound = errors.New("channel logo: not found")
	// ErrNotReady: the logo is being fetched, or too many are; ask again
	// after RetryAfter seconds.
	ErrNotReady = errors.New("channel logo: not ready")
	// ErrBadSignature is ErrNotFound for a URL this server did not sign, or
	// that has expired: the API logs it apart from a logo that is missing.
	ErrBadSignature = fmt.Errorf("%w: not a URL this server signed", ErrNotFound)
)

// RetryAfter is the Retry-After, in seconds, of ErrNotReady.
const RetryAfter = retryAfter

// CandidateReader answers channels' logo addresses (Store).
type CandidateReader interface {
	Candidates(ctx context.Context, channelIDs []string) (map[string][]Candidate, error)
}

// AdminCandidateReader is a CandidateReader that also answers what an
// administrator's read of live channels shows (Store.AdminCandidates).
// Without it, no administrator's URL is signed.
type AdminCandidateReader interface {
	AdminCandidates(ctx context.Context, channelIDs []string) (map[string][]Candidate, error)
}

// adminView is the key an administrator's view of a channel is kept under,
// apart from the viewers' one.
func adminView(channelID string) string { return "\x00admin\x00" + channelID }

// Config is a service's setup.
type Config struct {
	// Kind is what the service serves: LogoKind when zero.
	Kind Kind
	// Dir is the cache directory, which only this process's user may
	// control; it is made when missing. FallbackParent, when set, is called
	// if Dir cannot be opened at Start and returns a parent directory (or ""
	// to skip fallback) in which Start creates a fresh private directory
	// removed on Close. MaxBytes bounds the cache, DefaultMaxCacheBytes
	// when 0.
	Dir            string
	FallbackParent func() string
	MaxBytes       int64
	// Secret keys the URL signatures and the address digests: the server's
	// signing secret, the same on every server of a deployment.
	Secret     string
	Candidates CandidateReader
	Requests   func(ctx context.Context, c Candidate) (Request, error)
	// LiveEnabled reports whether live channels are turned on. It is read
	// when the service starts, every liveCheckAge after, and on
	// SettingsWritten, never on a request. Until a read has succeeded no
	// logo is served; after, a read that fails keeps the last answer. Nil is
	// always on.
	LiveEnabled func(context.Context) (bool, error)
	// Tune, when set, answers what an administrator can change while the
	// service runs. It is read when LiveEnabled is; a read that fails keeps
	// the last answer.
	Tune func(context.Context) (Tuning, error)
	// Budget bounds each client address's costly requests; DefaultBudget
	// when zero.
	Budget Budget
	// Warm, when set, has the service fetch the logos of the channels
	// viewers can see in the background (warmer): at start, and after each
	// refresh of a source or guide source. Nil fetches only what viewers
	// ask for.
	Warm WarmReader
	// Shared, when set, keeps images in the deployment's assets store
	// (Shared): list reads hand out its URLs once an image is stored there.
	Shared *Shared
	Log    *slog.Logger
	Now    func() time.Time

	// warmEvery is how often the warmer reads the stamps: warmCheck when
	// zero. Tests shorten it.
	warmEvery time.Duration
	// Former, when set on a service with no shared store, is the record of
	// one the deployment had: its images are let go at start.
	Former SharedIndex
	// uploadTimeout bounds one upload: the package's when zero. Tests
	// shorten it.
	uploadTimeout time.Duration
	// sharedEvery is how often the shared failures are read and the shared
	// store is kept (sharedCheck, keepEvery) when zero. Tests shorten it.
	sharedEvery time.Duration
}

// Tuning is what can change while a service runs.
type Tuning struct {
	// MaxBytes bounds the cache, or the shared store's images.
	MaxBytes int64
	// ClearedAt, when set, lets go of every image fetched before it.
	ClearedAt time.Time
}

// Service signs logo URLs for viewer reads and serves the route.
type Service struct {
	cfg      Config
	signer   signer
	fetcher  *fetcher
	renderer *renderer

	cache   atomic.Pointer[diskCache]
	cancel  context.CancelFunc
	stopped chan struct{}

	liveOn, liveKnown atomic.Bool
	// liveMu serializes reads of the live switch, so a read that started
	// later always stores last.
	liveMu sync.Mutex

	budgets *budgets
	// warmer warms the cache, when Config.Warm is set.
	warmer *warmer
	// shared is the shared store's part, when Config.Shared is set.
	shared *sharedState
	// running is the context Start runs the service's work under.
	running context.Context //nolint:containedctx // the started service's lifetime, read by uploads it starts later

	viewMu sync.Mutex
	views  map[string]channelView
	reads  singleflight.Group
	// storedReads coalesces reads that don't need the provider (readStored).
	storedReads singleflight.Group

	storageWarned atomic.Int64
	// tuneMu serializes tune, as liveMu does readLive.
	tuneMu sync.Mutex
	// tuned is the last Tuning read.
	tuned atomic.Pointer[Tuning]
}

// channelView is what a channel named when it was last read: each logo
// address with its digest.
type channelView struct {
	at         time.Time
	candidates []Candidate
	digests    []string
}

// New makes a service. It touches neither disk nor network until Start.
func New(cfg Config) *Service {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	cfg.Kind = cfg.Kind.orLogo()
	s := &Service{cfg: cfg, signer: newSignerFor(cfg.Secret, cfg.Kind), fetcher: newFetcher(), renderer: newRendererFor(cfg.Kind),
		views: map[string]channelView{}, budgets: newBudgets(cfg.Budget, cfg.Now)}
	if cfg.Warm != nil {
		s.warmer = newWarmer(s, cfg.Warm, cfg.warmEvery)
	}
	if cfg.Shared != nil {
		s.shared = newSharedState(cfg.Shared, cfg.Kind)
		s.fetcher.load = s.load
		s.fetcher.failed = s.shareFailure
		s.fetcher.succeeded = s.shareSuccess
	}
	s.fetcher.maxBytes = cfg.Kind.MaxBytes
	s.fetcher.now = cfg.Now
	s.fetcher.render = s.renderer.render
	s.fetcher.requests = func(ctx context.Context, c Candidate) (Request, error) {
		if cfg.Requests == nil {
			return Request{}, errNoStore
		}
		return cfg.Requests(ctx, c)
	}
	s.fetcher.store = func(j *job, variants map[int][]byte) error {
		cache := s.cache.Load()
		if cache == nil {
			return errBusy
		}
		var fetched time.Time
		if j.from == fromShared {
			fetched = j.storedAt
		}
		tone := s.toneOfVariants(variants)
		err := cache.putAt(j.digest, variants, fetched, tone)
		if err != nil {
			s.warnStorage(err)
			return err
		}
		if j.from == "" && !j.candidate.SavedAs.IsZero() {
			// For the other programs whose image is at the same address now
			// (fetchedNow). Without it they fetch it themselves.
			_ = cache.putAt(s.signer.digest(j.candidate.Address.Reveal()), variants, time.Time{}, tone)
		}
		if s.shared != nil && j.from != fromShared && !j.candidate.AdminOnly {
			s.upload(j.digest, variants, tone)
		}
		return nil
	}
	s.fetcher.fetchedNow = s.fetchedNow
	s.fetcher.fetched = func(_, code string) {
		if code != "" && code != codeBusy && code != codeSourceOff {
			// The code only: never the address, its host or the channel's
			// name.
			cfg.Log.Debug("a TV image could not be fetched", "component", "tv", "kind", cfg.Kind.Name, "reason", code)
		}
	}
	return s
}

// warnStorage says that the cache cannot be written, at most once every
// storageWarnEvery. The error names the cache's own files, not a logo's
// address.
func (s *Service) warnStorage(err error) {
	now := time.Now().UnixNano()
	last := s.storageWarned.Load()
	if last != 0 && now-last < int64(storageWarnEvery) || !s.storageWarned.CompareAndSwap(last, now) {
		return
	}
	dir := s.cfg.Dir
	if cache := s.cache.Load(); cache != nil && cache.dir != "" {
		dir = cache.dir
	}
	s.cfg.Log.Warn("a TV image could not be stored in its cache; it is fetched again later", "component", "tv", "kind", s.cfg.Kind.Name, "dir", dir, "error", err)
}

// Start opens the cache, reads the live switch and starts the fetcher and
// the switch's reader. Until it has, no URL is signed and the route answers
// not found.
func (s *Service) Start(ctx context.Context) error {
	if !imageutil.ProcessingAvailable {
		// A build without the image library (a transcode node's) cannot make
		// a logo: the service stays off, so no URL is signed, the route
		// answers not found and clients draw monograms.
		s.cfg.Log.InfoContext(ctx, "TV images are off: this build does not process images", "component", "tv", "kind", s.cfg.Kind.Name)
		return nil
	}
	cache, err := openDiskCacheFor(s.cfg.Dir, s.cfg.MaxBytes, s.cfg.Now, s.cfg.Kind.Sizes)
	if err != nil && s.cfg.FallbackParent != nil {
		if parent := s.cfg.FallbackParent(); parent != "" {
			prefix := filepath.Base(s.cfg.Dir)
			if prefix == "" || prefix == "." || prefix == string(filepath.Separator) {
				prefix = "tv-images"
			}
			fallbackDir, mkErr := os.MkdirTemp(parent, prefix+"-*")
			if mkErr != nil {
				err = fmt.Errorf("%w (fallback in %q: %w)", err, parent, mkErr)
			} else {
				fallbackCache, fallbackErr := openDiskCacheFor(fallbackDir, s.cfg.MaxBytes, s.cfg.Now, s.cfg.Kind.Sizes)
				if fallbackErr == nil {
					s.cfg.Log.WarnContext(ctx, "TV image cache directory could not be opened; using temporary fallback directory",
						"component", "tv", "kind", s.cfg.Kind.Name, "dir", s.cfg.Dir, "fallback_dir", fallbackDir, "error", err)
					fallbackCache.ephemeralDir = fallbackDir
					cache, err = fallbackCache, nil
				} else {
					_ = os.RemoveAll(fallbackDir)
					err = fmt.Errorf("%w (fallback %q: %w)", err, fallbackDir, fallbackErr)
				}
			}
		}
	}
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	s.cancel, s.stopped, s.running = cancel, make(chan struct{}), runCtx
	s.readLive(ctx)
	s.cache.Store(cache)
	s.tune(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { s.fetcher.run(runCtx) })
	if s.warmer != nil {
		wg.Go(func() { s.warmer.run(runCtx) })
	}
	if s.shared != nil {
		wg.Go(func() { s.runShared(runCtx, s.cfg.sharedEvery) })
	} else if s.cfg.Former != nil {
		wg.Go(func() { s.forgetFormer(runCtx) })
	}
	wg.Go(func() {
		ticker := time.NewTicker(liveCheckAge)
		defer ticker.Stop()
		unused := time.NewTicker(keepEvery)
		defer unused.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				// Under the service's own context: Close ends a read that
				// hangs.
				s.readLiveUnder(runCtx)
				s.tune(runCtx)
			case <-unused.C:
				s.forgetUnused()
			}
		}
	})
	go func() {
		wg.Wait()
		close(s.stopped)
	}()
	logos, bytes := cache.stats()
	s.cfg.Log.InfoContext(ctx, "TV image cache opened", "component", "tv", "kind", s.cfg.Kind.Name, "images", logos, "bytes", bytes)
	return nil
}

// Close stops the fetcher, closes its idle connections and closes the
// cache. Fetches under way end with it.
func (s *Service) Close() error {
	if s.shared != nil {
		s.shared.mu.Lock()
		s.shared.closing = true
		s.shared.mu.Unlock()
	}
	cache := s.cache.Swap(nil)
	if s.cancel != nil {
		s.cancel()
		<-s.stopped
	}
	if s.shared != nil {
		s.shared.ioWG.Wait()
		s.shared.urls.Close()
	}
	s.fetcher.closeIdle()
	var err error
	if cache != nil {
		err = cache.close()
		if cache.ephemeralDir != "" {
			if rmErr := os.RemoveAll(cache.ephemeralDir); err == nil {
				err = rmErr
			}
		}
	}
	return err
}

// SettingsWritten reads the live switch again at once: the server calls it
// when TV settings are written, so turning live channels off stops logos on
// this server without waiting for the next read. A service that is not
// running reads nothing.
func (s *Service) SettingsWritten(ctx context.Context) {
	if s.cache.Load() == nil {
		return
	}
	s.readLive(ctx)
	s.tune(context.WithoutCancel(ctx))
	if s.warmer != nil {
		s.warmer.nudge()
	}
}

// readLive reads the switch for a caller whose context may end before the
// read should: a settings write's request.
func (s *Service) readLive(ctx context.Context) { s.readLiveUnder(context.WithoutCancel(ctx)) }

// readLiveUnder reads the switch under ctx, bounded by liveReadTimeout. The
// reads are one at a time: one that starts after another has stored its
// answer stores after it, so an old read cannot undo a settings write.
func (s *Service) readLiveUnder(ctx context.Context) {
	if s.cfg.LiveEnabled == nil {
		return
	}
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, liveReadTimeout)
	defer cancel()
	on, err := s.cfg.LiveEnabled(ctx)
	if err != nil {
		return
	}
	s.liveOn.Store(on)
	s.liveKnown.Store(true)
}

// tune reads Tuning and applies what changed: the cache's bound at once, and
// a clearing on every server that reads it, this one's disk and the shared
// store alike.
func (s *Service) tune(ctx context.Context) {
	cache := s.cache.Load()
	if s.cfg.Tune == nil || cache == nil {
		return
	}
	s.tuneMu.Lock()
	defer s.tuneMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, liveReadTimeout)
	defer cancel()
	tuning, err := s.cfg.Tune(ctx)
	if err != nil {
		return
	}
	cache.setMax(tuning.MaxBytes)
	before := s.tuned.Load()
	if !tuning.ClearedAt.IsZero() && (before == nil || tuning.ClearedAt.After(before.ClearedAt)) {
		cache.drop(func(e *cacheEntry) bool { return e.fetched.Before(tuning.ClearedAt) })
		if s.shared != nil {
			if _, err := s.shared.Index.Clear(ctx, s.shared.kind, tuning.ClearedAt); err != nil {
				return // tried again at the next read
			}
		}
	}
	s.tuned.Store(&tuning)
}

// forgetUnused removes from this server's disk the program images nothing
// has named or asked for since forgetAfter. Logos are few, and bounded.
func (s *Service) forgetUnused() {
	cache := s.cache.Load()
	if cache == nil || s.cfg.Kind.Domain != ProgramImageKind.Domain {
		return
	}
	since := s.cfg.Now().Add(-forgetAfter)
	cache.drop(func(e *cacheEntry) bool { return e.used.Before(since) && e.named.Before(since) })
}

// Usage answers how many images are saved and the bytes they take: in the
// shared store, or on this server's disk.
func (s *Service) Usage(ctx context.Context) (images int, bytes int64, err error) {
	if s.shared != nil {
		return s.shared.Index.Usage(ctx, s.shared.kind, s.shared.identity)
	}
	if cache := s.cache.Load(); cache != nil {
		images, bytes = cache.stats()
	}
	return images, bytes, nil
}

// Dir answers the folder this server's images are in, and whether it is a
// temporary one that goes when the service closes.
func (s *Service) Dir() (dir string, temporary bool) {
	if cache := s.cache.Load(); cache != nil && cache.ephemeralDir != "" {
		return cache.ephemeralDir, true
	}
	return s.cfg.Dir, false
}

// live reports whether live channels are on, from memory.
func (s *Service) live() bool {
	if s.cfg.LiveEnabled == nil {
		return true
	}
	return s.liveKnown.Load() && s.liveOn.Load()
}

// remember keeps what a read found a channel names.
func (s *Service) remember(channelID string, list []Candidate, at time.Time) channelView {
	v := channelView{at: at, candidates: list, digests: make([]string, len(list))}
	for i, c := range list {
		v.digests[i] = s.signer.digest(c.identity())
	}
	if cache := s.cache.Load(); cache != nil && len(v.digests) > 0 {
		cache.name(v.digests, at)
	}
	s.viewMu.Lock()
	defer s.viewMu.Unlock()
	if _, known := s.views[channelID]; !known && len(s.views) >= maxViews {
		// Make room: what is no longer believed goes, and if that is not
		// enough, a tenth of the rest, whichever the map gives first. A
		// channel forgotten that way is only read again sooner.
		for id, old := range s.views {
			if at.Sub(old.at) >= viewTTL {
				delete(s.views, id)
			}
		}
		target := maxViews - maxViews/10
		for id := range s.views {
			if len(s.views) <= target {
				break
			}
			delete(s.views, id)
		}
	}
	s.views[channelID] = v
	return v
}

// view answers what a channel names, from memory when it was read less than
// viewTTL ago, else from one read, shared by every request for the channel
// that needs it at the same time.
//
// admin reads what an administrator's read names (AdminCandidates), kept
// apart from what viewers' reads name.
func (s *Service) view(ctx context.Context, channelID string, admin bool) (channelView, error) {
	now := s.cfg.Now()
	key := channelID
	if admin {
		key = adminView(channelID)
	}
	s.viewMu.Lock()
	v, ok := s.views[key]
	s.viewMu.Unlock()
	if ok && now.Sub(v.at) < viewTTL {
		return v, nil
	}
	read, err, _ := s.reads.Do(key, func() (any, error) {
		// A read that ended just before this one began has stored what it
		// found: no second read for it.
		s.viewMu.Lock()
		v, ok := s.views[key]
		s.viewMu.Unlock()
		if ok && now.Sub(v.at) < viewTTL {
			return v, nil
		}
		var candidates map[string][]Candidate
		var err error
		if admin {
			reader, ok := s.cfg.Candidates.(AdminCandidateReader)
			if !ok {
				return s.remember(key, nil, now), nil
			}
			candidates, err = reader.AdminCandidates(context.WithoutCancel(ctx), []string{channelID})
		} else {
			candidates, err = s.cfg.Candidates.Candidates(context.WithoutCancel(ctx), []string{channelID})
		}
		if err != nil {
			return channelView{}, err
		}
		return s.remember(key, candidates[channelID], now), nil
	})
	if err != nil {
		return channelView{}, err
	}
	v, _ = read.(channelView)
	return v, nil
}

// candidateFor answers the channel's logo address that digest stands for,
// if the channel names it now.
func (s *Service) candidateFor(ctx context.Context, channelID, digest string, admin bool) (Candidate, bool, error) {
	v, err := s.view(ctx, channelID, admin)
	if err != nil {
		return Candidate{}, false, err
	}
	found := -1
	for i, d := range v.digests {
		// An address one of the program's images has left can be another's
		// now: that one is fetched.
		if d == digest && (found < 0 || v.candidates[i].MovedAt.IsZero()) {
			found = i
		}
	}
	if found < 0 {
		return Candidate{}, false, nil
	}
	return v.candidates[found], true, nil
}

// URLs signs an image URL for each channel or program that has a candidate
// whose fetch has not failed. The list read touches no network.
func (s *Service) URLs(ctx context.Context, channelIDs []string) map[string]string {
	urls, _ := s.sign(ctx, channelIDs, true)
	return urls
}

// Logos signs channels' logo URLs as URLs does, and answers the plate
// of each that is stored (ToneLight, ToneDark, or none): the server judged
// it when it rendered the logo. A logo not stored yet has no entry, and
// its client judges it from its pixels.
func (s *Service) Logos(ctx context.Context, channelIDs []string) (urls, tones map[string]string) {
	return s.sign(ctx, channelIDs, true)
}

// ServerLogos is Logos for a reader that may reach only this server, such as
// a monitoring tool: every URL is a path on it, also for an image in the
// shared store, which the route reads from there.
func (s *Service) ServerLogos(ctx context.Context, channelIDs []string) (urls, tones map[string]string) {
	return s.sign(ctx, channelIDs, false)
}

// toneOfVariants judges the plate of a logo just rendered, from its largest
// variant; an image of another kind has none.
func (s *Service) toneOfVariants(variants map[int][]byte) *string {
	if s.cfg.Kind.Domain != LogoKind.Domain {
		return nil
	}
	tone := toneOfImage(largest(variants))
	return &tone
}

// diskTone answers the plate of a logo on this server's disk, "" for none.
func (s *Service) diskTone(digest string) string {
	cache := s.cache.Load()
	if cache == nil || s.cfg.Kind.Domain != LogoKind.Domain {
		return ""
	}
	tone, _ := cache.toneOf(digest)
	return tone
}

// sign is Logos and ServerLogos: direct allows the shared store's own URLs.
func (s *Service) sign(ctx context.Context, channelIDs []string, direct bool) (urls, tones map[string]string) {
	urls, tones = map[string]string{}, map[string]string{}
	if s == nil || s.cache.Load() == nil || len(channelIDs) == 0 || s.cfg.Candidates == nil {
		return urls, tones
	}
	candidates, err := s.cfg.Candidates.Candidates(ctx, channelIDs)
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Log.WarnContext(ctx, "TV images could not be read", "component", "tv", "kind", s.cfg.Kind.Name, "error", err)
		}
		return urls, tones
	}
	now := s.cfg.Now()
	if s.shared != nil {
		views := make(map[string]channelView, len(channelIDs))
		for _, id := range channelIDs {
			views[id] = s.remember(id, candidates[id], now)
		}
		return s.sharedURLs(ctx, channelIDs, views, now, direct)
	}
	for _, id := range channelIDs {
		v := s.remember(id, candidates[id], now)
		for i, c := range v.candidates {
			if !s.keepsOnDisk(v.digests[i], c, now) {
				continue
			}
			// A logo whose fetch failed is passed over, unless it is stored:
			// a weekly refresh that failed leaves the stored one served.
			if s.fetcher.failedNow(v.digests[i], c) && !s.stored(v.digests[i]) {
				continue
			}
			urls[id] = s.signer.url(id, v.digests[i], now)
			if tone := s.diskTone(v.digests[i]); tone != "" {
				tones[id] = tone
			}
			break
		}
	}
	return urls, tones
}

// reuseFor is how long what was fetched from an address serves the other
// programs whose image moved there.
const reuseFor = 24 * time.Hour

// fetchedNow answers the image at c's address when this server has just
// fetched it for another program: an image many programs share moves for them
// all, and each keeps it under a name of its own (SavedAs).
func (s *Service) fetchedNow(c Candidate) map[int][]byte {
	cache := s.cache.Load()
	if cache == nil || c.SavedAs.IsZero() {
		return nil
	}
	digest := s.signer.digest(c.Address.Reveal())
	fetched, ok := cache.fetchedAt(digest)
	if !ok || s.cfg.Now().Sub(fetched) > reuseFor {
		return nil
	}
	return cache.read(digest)
}

// keepsOnDisk reports whether c may be handed out: an address its image has
// left only while what was fetched from it is on disk and good (keeps).
func (s *Service) keepsOnDisk(digest string, c Candidate, now time.Time) bool {
	if c.MovedAt.IsZero() {
		return true
	}
	cache := s.cache.Load()
	if cache == nil {
		return false
	}
	fetched, ok := cache.fetchedAt(digest)
	return ok && c.keeps(fetched, now)
}

// stored reports whether the logo of digest is on disk.
func (s *Service) stored(digest string) bool {
	cache := s.cache.Load()
	return cache != nil && cache.has(digest)
}

// ServeLogo writes the logo a signed URL names, fetching it first when it is
// not stored. It answers ErrNotFound (ErrBadSignature for a URL this server
// did not sign), ErrNotReady or a *RateLimitedError, and writes nothing
// then.
//
// A stored logo is served from disk at once, whatever is being fetched,
// its own refresh included, once the channel is known to still name it.
// Only a request that costs something is counted against its address's
// budget (Budget): a logo not stored yet, or a URL that does not verify. A
// request for a logo whose fetch is under way joins it only under the
// same source generation. A full queue refuses new URLs before a read.
func (s *Service) ServeLogo(w http.ResponseWriter, r *http.Request) error {
	cache := s.cache.Load()
	if cache == nil {
		return ErrNotFound
	}
	channelID, digest, exp, admin, ok := s.parse(r)
	if !ok {
		if err := s.charge(r); err != nil {
			return err
		}
		return ErrBadSignature
	}
	if !s.live() {
		return ErrNotFound
	}
	return s.serveDigest(w, r, cache, channelID, digest, exp, admin)
}

// serveMoved serves a URL for an address the image has left (MovedAt): what
// was fetched from it before, of any age, else the image as it is fetched now,
// which the next candidate names. A guide page read before the move, or before
// the stored image was due again, still shows its pictures.
func (s *Service) serveMoved(w http.ResponseWriter, r *http.Request, cache *diskCache, channelID, digest string, c Candidate, exp int64) error {
	if s.shared != nil && !cache.has(digest) {
		ctx, cancel := context.WithTimeout(r.Context(), waitForFetch)
		_ = s.readStored(ctx, cache, c, digest) // the next candidate is served without it
		cancel()
	}
	if fetched, ok := cache.fetchedAt(digest); ok && !fetched.After(c.MovedAt) &&
		s.serve(w, r, cache, c, digest, s.cfg.Kind.sizeFor(r.URL.Query().Get("w")), exp, nil) {
		return nil
	}
	v, err := s.view(r.Context(), channelID, false)
	if err != nil {
		return ErrNotReady
	}
	next := slices.Index(v.digests, digest) + 1
	if next == 0 || next == len(v.digests) || !v.candidates[next].MovedAt.IsZero() {
		return ErrNotFound
	}
	return s.serveDigest(w, r, cache, channelID, v.digests[next], exp, false)
}

// serveDigest is ServeLogo once the URL is known to be good.
func (s *Service) serveDigest(w http.ResponseWriter, r *http.Request, cache *diskCache, channelID, digest string, exp int64, admin bool) error {
	size := s.cfg.Kind.sizeFor(r.URL.Query().Get("w"))
	refresh := func(c Candidate) {
		_, _ = s.fetcher.enqueue(digest, s.toFetch(r.Context(), channelID, digest, c, admin), true)
	}
	if cache.has(digest) {
		c, err := s.named(r.Context(), channelID, digest, admin)
		if err != nil {
			return err
		}
		if !c.MovedAt.IsZero() {
			return s.serveMoved(w, r, cache, channelID, digest, c, exp)
		}
		if s.serve(w, r, cache, c, digest, size, exp, refresh) {
			return nil
		}
		// Evicted since: fetched again, as any other.
	}
	if err := s.charge(r); err != nil {
		return err
	}
	// An administrator can read a stored logo even with its source off.
	if !admin && s.fetcher.fullFor(digest) {
		return ErrNotReady
	}
	c, err := s.named(r.Context(), channelID, digest, admin)
	if err != nil {
		return err
	}
	if !c.MovedAt.IsZero() {
		return s.serveMoved(w, r, cache, channelID, digest, c, exp)
	}
	if admin && !c.SourceOff && s.fetcher.fullFor(digest) {
		return ErrNotReady
	}
	if s.serve(w, r, cache, c, digest, size, exp, refresh) {
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), waitForFetch)
	defer cancel()
	c = s.toFetch(ctx, channelID, digest, c, admin)
	// A shared copy needs no provider slot. Read it before joining a
	// refresh or waiting behind other images from the same host.
	miss := ErrNotFound
	if s.shared != nil {
		if err := s.readStored(ctx, cache, c, digest); err != nil {
			miss = err
		}
		if s.serve(w, r, cache, c, digest, size, exp, refresh) {
			return nil
		}
	}
	if ctx.Err() != nil || s.running.Err() != nil {
		return ErrNotReady
	}
	if c.SourceOff || s.fetcher.failedNow(digest, c) {
		return miss
	}
	job, err := s.fetcher.enqueue(digest, c, false)
	if err != nil {
		return ErrNotReady
	}
	if err := s.await(ctx, job); err != nil {
		return err
	}
	if s.serve(w, r, cache, c, digest, size, exp, refresh) {
		return nil
	}
	return ErrNotReady
}

// named answers the candidate digest stands for if the channel still names
// it, as seen at most viewTTL ago: ErrNotFound when it does not.
func (s *Service) named(ctx context.Context, channelID, digest string, admin bool) (Candidate, error) {
	c, named, err := s.candidateFor(ctx, channelID, digest, admin)
	switch {
	case err != nil:
		return Candidate{}, ErrNotReady
	case !named:
		return Candidate{}, ErrNotFound
	}
	return c, nil
}

// toFetch is a candidate as it is given to the fetcher: AdminOnly for one an
// administrator asks for and the viewers' read of the channel does not name now.
// That is read afresh (viewedNow), since a channel turned off moments ago is
// still in the viewers' remembered view.
func (s *Service) toFetch(ctx context.Context, channelID, digest string, c Candidate, admin bool) Candidate {
	c.AdminOnly = admin && !s.viewedNow(ctx, channelID, digest)
	return c
}

// viewedNow reports whether the viewers' read of the channel names digest,
// read from the database now; the read is remembered for the viewers'
// reads too. A failed read names nothing.
func (s *Service) viewedNow(ctx context.Context, channelID, digest string) bool {
	candidates, err := s.cfg.Candidates.Candidates(ctx, []string{channelID})
	if err != nil {
		return false
	}
	return slices.Contains(s.remember(channelID, candidates[channelID], s.cfg.Now()).digests, digest)
}

// charge spends one of the request's address's budget.
func (s *Service) charge(r *http.Request) error {
	if wait, ok := s.budgets.admit(clientip.FromContext(r.Context()), s.cfg.Now()); !ok {
		return &RateLimitedError{RetryAfter: wait}
	}
	return nil
}

// await waits for the request's job for at most waitForFetch.
func (s *Service) await(ctx context.Context, job *job) error {
	defer s.fetcher.leave(job)
	select {
	case <-job.done:
	case <-ctx.Done():
		return ErrNotReady
	}
	var fail *failure
	switch {
	case job.err == nil:
		return nil
	case errors.As(job.err, &fail) && fail.busy():
		return ErrNotReady
	}
	return ErrNotFound
}

// parse reads and checks a logo URL: the channel and digest of its path,
// and the signature and expiry of its query.
// An administrator's URL carries scope=admin and verifies under its own
// key; any other scope is not a URL this server signed.
func (s *Service) parse(r *http.Request) (channelID, digest string, exp int64, admin, ok bool) {
	rest, found := strings.CutPrefix(r.URL.EscapedPath(), s.cfg.Kind.Route)
	if !found {
		return "", "", 0, false, false
	}
	escaped, digest, found := strings.Cut(rest, "/")
	if !found || !validDigest(digest) {
		return "", "", 0, false, false
	}
	channelID, err := url.PathUnescape(escaped)
	if err != nil || channelID == "" {
		return "", "", 0, false, false
	}
	query := r.URL.Query()
	if len(query["scope"]) > 1 {
		return "", "", 0, false, false
	}
	switch query.Get("scope") {
	case "":
	case adminScope:
		admin = true
	default:
		return "", "", 0, false, false
	}
	exp, err = strconv.ParseInt(query.Get("exp"), 10, 64)
	if err != nil || !s.signer.verify(channelID, digest, exp, query.Get("sig"), admin, s.cfg.Now()) {
		return "", "", 0, false, false
	}
	return channelID, digest, exp, admin, true
}

// serve writes a stored variant, or answers false when there is none. A
// logo stored longer than RefreshAfter is still served, and refresh, when set,
// is to fetch it again in the background.
func (s *Service) serve(w http.ResponseWriter, r *http.Request, cache *diskCache, c Candidate, digest string, size int, exp int64, refresh func(Candidate)) bool {
	f, fetched, ok := cache.open(digest, size)
	if !ok {
		return false
	}
	defer func() { _ = f.Close() }()
	if refresh != nil && s.cfg.Now().Sub(fetched) > RefreshAfter && !c.SourceOff && !s.fetcher.failedNow(digest, c) {
		refresh(c)
	}
	// The variant changes only when the logo is fetched again, so its size
	// and fetch time are its validator. A client keeps it for maxAge, then
	// asks again and gets a 304 while the channel still names it.
	etag := `"` + digest[:16] + "-" + strconv.Itoa(size) + "-" + strconv.FormatInt(fetched.Unix(), 36) + `"`
	age := min(int64(maxAge/time.Second), max(exp-s.cfg.Now().Unix(), 0))
	h := w.Header()
	h.Set("Content-Type", "image/webp")
	h.Set("ETag", etag)
	h.Set("Cache-Control", "private, max-age="+strconv.FormatInt(age, 10))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	if match := r.Header.Get("If-None-Match"); match != "" && match == etag {
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	http.ServeContent(w, r, "", fetched, struct{ io.ReadSeeker }{f})
	return true
}
