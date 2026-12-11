package catalog

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/database/pglock"
)

// Catalog facet snapshots.
//
// A filter list (genres, studios, resolutions, audio and subtitle languages,
// and the rest) over whole libraries reads every title or every present file
// in them: seconds for a very large library. A FacetSnapshots
// holds each library's lists, built in the background, and answers a list
// whose scope is whole libraries and item types (facetSnapshotServe) from
// memory. Every other list, and any library it has not built yet, runs the
// live query.
//
// A library's snapshot holds, per item type, every file facet value tagged
// with the library its file is stored in and its playback-quality rank, so a
// viewer's file access and quality ceiling still apply, and the first
// catalogFacetMaxValues values of each column facet in the database's
// collation (facetOrder), whose union over several libraries holds the first
// catalogFacetMaxValues of their combined list, as the live queries keep.
//
// A snapshot is as old as its last build: a scan that changes a library
// rebuilds it, and every library sharing a title with it, after
// facetSnapshotDelay, and every library is rebuilt once the
// last full build is facetSnapshotInterval old, which catches metadata
// enrichment and edits. A value can outlive its last title until then. With
// Redis the snapshots are built once, under facetSnapshotLock, and shared:
// every API server loads them at startup and when a build is announced on
// cache.ChannelCatalog. A scan's rebuild that Redis could not take is built
// and shared again after facetSnapshotRetry, and a lost shared full build is
// built again at the next poll. Without Redis each process builds its own.

const (
	// facetSnapshotInterval is the age at which every library is rebuilt.
	facetSnapshotInterval = time.Hour
	// facetSnapshotPoll is how often a server reloads shared snapshots that
	// changed, in case it missed an announcement, and checks the full
	// build's age.
	facetSnapshotPoll = time.Minute
	// facetSnapshotDelay folds a burst of scans, such as autoscan adding one
	// episode at a time, into one rebuild of each library.
	facetSnapshotDelay = 5 * time.Minute
	// facetSnapshotBuildTimeout bounds one library's build.
	facetSnapshotBuildTimeout = 5 * time.Minute
	// facetSnapshotRetry pauses builds after one fails.
	facetSnapshotRetry = 10 * time.Minute
	// facetSnapshotRedisTimeout bounds each Redis call, some of which run
	// while this server holds facetSnapshotLock.
	facetSnapshotRedisTimeout = 10 * time.Second

	// facetSnapshotLock serializes snapshot builds across API servers.
	facetSnapshotLock int64 = 0x53494C4F46435453 // "SILOFCTS"

	facetSnapshotRedisPrefix   = "silo:catalog:facets:v1:"
	facetSnapshotManifestKey   = facetSnapshotRedisPrefix + "manifest"
	facetSnapshotLibraryPrefix = facetSnapshotRedisPrefix + "lib:"
)

// File facets of a snapshot.
const (
	facetSnapshotResolution = "resolution"
	facetSnapshotAudio      = "audio"
	facetSnapshotSubtitle   = "subtitle"
	// facetSnapshotYear names the years among the column facets a build
	// reads.
	facetSnapshotYear = "year"
)

// facetSnapshotColumns are the media_items columns whose values a snapshot
// keeps, as the facet queries name them.
var facetSnapshotColumns = []string{columnGenres, columnStudios, columnNetworks, columnCountries, columnOriginalLanguage, columnContentRating}

// facetSnapshotLibrary is one library's facet values.
type facetSnapshotLibrary struct {
	LibraryID int       `json:"library_id"`
	BuiltAt   time.Time `json:"built_at"`
	// Types holds the values of the library's titles of each item type.
	Types map[string]*facetSnapshotType `json:"types"`
}

type facetSnapshotType struct {
	Files []facetSnapshotFileValue `json:"files,omitempty"`
	// Columns holds each column's first catalogFacetMaxValues trimmed
	// values in facetOrder.
	Columns map[string][]string `json:"columns,omitempty"`
	// Years holds the first catalogFacetMaxValues years, latest first.
	Years []int `json:"years,omitempty"`

	// sortKeys holds the Columns' sort keys in sortKeysOrder, sorted, made
	// once, so a list over several libraries merges them without a collator.
	sortKeysOnce  sync.Once
	sortKeysOrder *facetOrder
	sortKeys      map[string][]facetSortKey
}

// columnKeys returns column's sort keys in order, sorted. Columns must not change
// once it is first called.
func (t *facetSnapshotType) columnKeys(order *facetOrder, column string) []facetSortKey {
	t.sortKeysOnce.Do(func() {
		t.sortKeysOrder = order
		t.sortKeys = make(map[string][]facetSortKey, len(t.Columns))
		for name, values := range t.Columns {
			t.sortKeys[name] = slices.SortedFunc(slices.Values(order.keys(values)), compareFacetKeys)
		}
	})
	if t.sortKeysOrder != order {
		return slices.SortedFunc(slices.Values(order.keys(t.Columns[column])), compareFacetKeys)
	}
	return t.sortKeys[column]
}

// facetSnapshotFileValue is a value some present file of the library's titles
// has: the library the file is stored in and its quality rank
// (mediaFileQualityRankSQL) decide whether a viewer may play it.
type facetSnapshotFileValue struct {
	Facet  string `json:"f"`
	Value  string `json:"v"`
	Folder int    `json:"d"`
	Rank   int    `json:"q"`
	// Order ranks a resolution as overlays do (overlaySummaryResolutionRankSQL).
	Order int64 `json:"o,omitempty"`
}

// facetSnapshotManifest names the shared snapshots: when each library was
// built, and when the last full build ran. A snapshot is complete once a full
// build has run: it then holds every library there was.
type facetSnapshotManifest struct {
	FullBuiltAt time.Time         `json:"full_built_at"`
	Libraries   map[int]time.Time `json:"libraries"`
}

// FacetSnapshots holds every library's facet snapshot; see the comment at the
// top of this file. A nil *FacetSnapshots answers nothing, so every list runs
// the live query.
type FacetSnapshots struct {
	pool  *pgxpool.Pool
	redis *redis.Client

	mu        sync.RWMutex
	libraries map[int]*facetSnapshotLibrary
	// complete is set once a full build has run, so an all-libraries scope
	// can use the held snapshots.
	complete    bool
	fullBuiltAt time.Time

	// order is the database's collation, once a build or Run has read it.
	order atomic.Pointer[facetOrder]

	pendingMu sync.Mutex
	pending   map[int]struct{}
	// unshared holds the libraries a scan's rebuild covered that Redis did
	// not take, besides the scanned ones in pending. The next attempt
	// rebuilds and shares them without widening to the libraries sharing
	// titles with them.
	unshared map[int]struct{}
	wake     chan struct{}
	reload   chan struct{}
}

// NewFacetSnapshots returns the snapshots of pool's libraries, shared through
// client when it is not nil. Some Redis calls run while this server holds the
// build lock, so client must let a context deadline end a stalled read
// (cache.NewDeadlineRedisClientForRole). Start building them with Run.
func NewFacetSnapshots(pool *pgxpool.Pool, client *redis.Client) *FacetSnapshots {
	s := &FacetSnapshots{
		pool:      pool,
		libraries: map[int]*facetSnapshotLibrary{},
		pending:   map[int]struct{}{},
		unshared:  map[int]struct{}{},
		wake:      make(chan struct{}, 1),
		reload:    make(chan struct{}, 1),
		redis:     client,
	}
	return s
}

// LibraryChanged marks a library a scan changed, to rebuild after
// facetSnapshotDelay. It never blocks, so it is safe to call from an event bus
// observer.
func (s *FacetSnapshots) LibraryChanged(libraryID int) {
	if s == nil || libraryID <= 0 {
		return
	}
	s.pendingMu.Lock()
	s.pending[libraryID] = struct{}{}
	s.pendingMu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Refreshed reloads the shared snapshots another server announced. It never
// blocks.
func (s *FacetSnapshots) Refreshed() {
	if s == nil {
		return
	}
	select {
	case s.reload <- struct{}{}:
	default:
	}
}

// Run loads the shared snapshots, builds what is missing or stale, and keeps
// them current until ctx ends. It announces each shared build to the other
// API servers on cache.ChannelCatalog.
func (s *FacetSnapshots) Run(ctx context.Context) {
	if s == nil || s.pool == nil {
		return
	}
	// A server that only loads shared snapshots still merges them in the
	// database's order, so it loads none until it has read that order.
	loadShared := func() {
		if s.detectOrder(ctx, s.pool) {
			s.load(ctx)
		}
	}
	announce := func() {
		if s.redis == nil {
			return
		}
		// The announcement goes through the snapshots' own client, whose
		// sockets honor the deadline, so a stalled Redis cannot hold up
		// this loop.
		publishCtx, cancel := context.WithTimeout(ctx, facetSnapshotRedisTimeout)
		defer cancel()
		event := cache.Event{Type: cache.EventCatalogFacetsRefreshed}
		if err := cache.PublishEvent(publishCtx, s.redis, cache.ChannelCatalog, event); err != nil {
			slog.WarnContext(ctx, "facet snapshots: announcing a build failed", "component", "catalog", "err", err)
		}
	}
	// heldUntil pauses builds after one fails, so a build that keeps failing
	// does not run every poll.
	var heldUntil time.Time
	backstop := func() {
		if time.Now().Before(heldUntil) {
			return
		}
		if built, err := s.buildAllIfStale(ctx); err != nil {
			if ctx.Err() == nil {
				slog.WarnContext(ctx, "facet snapshots: full build failed", "component", "catalog", "err", err)
			}
			heldUntil = time.Now().Add(facetSnapshotRetry)
		} else if built {
			announce()
		}
	}
	loadShared()
	backstop()

	ticker := time.NewTicker(facetSnapshotPoll)
	defer ticker.Stop()
	// due fires facetSnapshotDelay after the first scan since the last
	// rebuild.
	var due <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			loadShared()
			backstop()
		case <-s.reload:
			loadShared()
		case <-s.wake:
			if due == nil {
				due = time.After(facetSnapshotDelay)
			}
		case <-due:
			due = nil
			if wait := time.Until(heldUntil); wait > 0 {
				due = time.After(wait)
				continue
			}
			built, busy, err := s.buildPending(ctx)
			switch {
			case err != nil:
				if ctx.Err() == nil {
					slog.WarnContext(ctx, "facet snapshots: library build failed", "component", "catalog", "err", err)
				}
				heldUntil = time.Now().Add(facetSnapshotRetry)
				due = time.After(facetSnapshotRetry)
			case busy:
				due = time.After(facetSnapshotDelay)
			}
			if built && err == nil {
				announce()
			}
		}
	}
}

// buildAllIfStale rebuilds every library once the last full build is
// facetSnapshotInterval old. built reports whether it ran.
func (s *FacetSnapshots) buildAllIfStale(ctx context.Context) (bool, error) {
	if s.fresh(ctx) {
		return false, nil
	}
	lock, acquired, err := pglock.TryAcquire(ctx, s.pool, facetSnapshotLock)
	if err != nil || !acquired {
		// Another server is building; its announcement or the next poll
		// brings its snapshots.
		return false, err
	}
	defer func() { _ = lock.Release(context.WithoutCancel(ctx)) }()
	conn := lock.Conn()
	if !s.detectOrder(ctx, conn) {
		return false, errFacetOrderUnknown
	}
	// That server may have finished between the check and the lock.
	s.load(ctx)
	if s.fresh(ctx) {
		return false, nil
	}
	began := time.Now()
	startedAt := s.now(ctx)
	libraryIDs, err := facetSnapshotLibraryIDs(ctx, conn)
	if err != nil {
		return false, err
	}
	built := make(map[int]*facetSnapshotLibrary, len(libraryIDs))
	for _, libraryID := range libraryIDs {
		library, err := s.build(ctx, conn, libraryID)
		if err != nil {
			return false, err
		}
		built[libraryID] = library
		// Each library serves as soon as it is built.
		s.mu.Lock()
		s.libraries[libraryID] = library
		s.mu.Unlock()
	}
	manifest := facetSnapshotManifest{FullBuiltAt: startedAt, Libraries: map[int]time.Time{}}
	for id, library := range built {
		manifest.Libraries[id] = library.BuiltAt
	}
	s.mu.Lock()
	s.libraries = built
	s.complete = true
	s.fullBuiltAt = startedAt
	s.mu.Unlock()
	if s.redis != nil {
		// This server serves the build already. Run pauses before the
		// next attempt, which load brings on when Redis holds no full
		// build at all.
		if err := s.share(ctx, built, manifest, true); err != nil {
			return true, fmt.Errorf("sharing: %w", err)
		}
	}
	slog.InfoContext(ctx, "facet snapshots built", "component", "catalog",
		"libraries", len(built), "duration", time.Since(began).Round(time.Millisecond))
	return true, nil
}

// now is the time snapshots are stamped and aged by: Redis's clock when it is
// configured, so every server compares the same clock, else this process's.
func (s *FacetSnapshots) now(ctx context.Context) time.Time {
	if s.redis != nil {
		ctx, cancel := context.WithTimeout(ctx, facetSnapshotRedisTimeout)
		defer cancel()
		if now, err := s.redis.Time(ctx).Result(); err == nil {
			return now
		}
	}
	return time.Now()
}

// fresh reports whether the last full build is younger than
// facetSnapshotInterval. A timestamp more than a minute ahead needs a rebuild.
func (s *FacetSnapshots) fresh(ctx context.Context) bool {
	now := s.now(ctx)
	s.mu.RLock()
	defer s.mu.RUnlock()
	age := now.Sub(s.fullBuiltAt)
	return s.complete && age >= -time.Minute && age < facetSnapshotInterval
}

// buildPending rebuilds the libraries scans changed and the libraries whose
// snapshots hold files stored in them: those sharing a title with them now,
// and those that held such a file before the scan removed it. busy
// reports that another server held the build lock; the libraries stay
// pending. A rebuild Redis could not take stays pending and returns the error.
func (s *FacetSnapshots) buildPending(ctx context.Context) (built, busy bool, err error) {
	s.pendingMu.Lock()
	libraryIDs := slices.Sorted(maps.Keys(s.pending))
	unshared := slices.Sorted(maps.Keys(s.unshared))
	clear(s.pending)
	clear(s.unshared)
	s.pendingMu.Unlock()
	if len(libraryIDs) == 0 && len(unshared) == 0 {
		return false, false, nil
	}
	// requeue keeps the scanned libraries pending and the other libraries
	// to rebuild in unshared, so a retry rebuilds the same set and does not
	// widen to the libraries sharing titles with those.
	requeue := func(others []int) {
		s.pendingMu.Lock()
		for _, id := range libraryIDs {
			s.pending[id] = struct{}{}
		}
		for _, id := range slices.Concat(unshared, others) {
			s.unshared[id] = struct{}{}
		}
		s.pendingMu.Unlock()
	}
	lock, acquired, err := pglock.TryAcquire(ctx, s.pool, facetSnapshotLock)
	if err != nil || !acquired {
		requeue(nil)
		return false, err == nil, err
	}
	defer func() { _ = lock.Release(context.WithoutCancel(ctx)) }()
	conn := lock.Conn()
	if !s.detectOrder(ctx, conn) {
		requeue(nil)
		return false, false, errFacetOrderUnknown
	}
	// holdingFilesOf reads the held snapshots, so first load those another
	// server shared since the last poll.
	s.load(ctx)
	var sharing []int
	if len(libraryIDs) > 0 {
		sharing, err = facetSnapshotSharingLibraryIDs(ctx, conn, libraryIDs)
		if err != nil {
			requeue(nil)
			return false, false, err
		}
	}
	// The libraries holding files of the scanned ones are found in the
	// snapshots this rebuild replaces, so a retry must keep them.
	targets := slices.Concat(libraryIDs, sharing, s.holdingFilesOf(libraryIDs), unshared)
	slices.Sort(targets)
	targets = slices.Compact(targets)
	rebuilt := make(map[int]*facetSnapshotLibrary, len(targets))
	for _, libraryID := range targets {
		library, err := s.build(ctx, conn, libraryID)
		if err != nil {
			requeue(nil)
			return false, false, err
		}
		rebuilt[libraryID] = library
	}
	s.mu.Lock()
	maps.Copy(s.libraries, rebuilt)
	s.mu.Unlock()
	if s.redis != nil {
		manifest, err := s.readManifest(ctx)
		if err == nil {
			for id, library := range rebuilt {
				manifest.Libraries[id] = library.BuiltAt
			}
			err = s.share(ctx, rebuilt, manifest, false)
		}
		if err != nil {
			// This server serves the rebuild already; the others get it
			// when a later attempt shares it.
			requeue(targets)
			return true, false, fmt.Errorf("sharing: %w", err)
		}
	}
	return true, false, nil
}

func (s *FacetSnapshots) build(ctx context.Context, q rowQuerier, libraryID int) (*facetSnapshotLibrary, error) {
	buildCtx, cancel := context.WithTimeout(ctx, facetSnapshotBuildTimeout)
	defer cancel()
	startedAt := s.now(ctx)
	// A library's first values are kept in the database's order, so a
	// build never guesses it.
	if !s.detectOrder(ctx, q) {
		return nil, fmt.Errorf("library %d: %w", libraryID, errFacetOrderUnknown)
	}
	library, err := buildFacetSnapshotLibrary(buildCtx, q, s.pool, s.facetOrder(), libraryID)
	if err != nil {
		return nil, fmt.Errorf("library %d: %w", libraryID, err)
	}
	library.BuiltAt = startedAt
	library.sortKeys(s.facetOrder())
	return library, nil
}

// sortKeys makes the sort keys of library's column values now rather than
// on the first list that needs them.
func (l *facetSnapshotLibrary) sortKeys(order *facetOrder) {
	for _, t := range l.Types {
		t.columnKeys(order, "")
	}
}

// load brings the shared snapshots that changed since the last load into
// memory. Without Redis it does nothing.
func (s *FacetSnapshots) load(ctx context.Context) {
	if s.redis == nil {
		return
	}
	manifest, err := s.readManifest(ctx)
	if err != nil {
		slog.WarnContext(ctx, "facet snapshots: loading failed", "component", "catalog", "err", err)
		return
	}
	if manifest.FullBuiltAt.IsZero() {
		// Redis holds no full build: none has run yet, or Redis lost it.
		// This server's own full build then counts as stale, so the next
		// poll builds one and shares it again. Its snapshots keep serving.
		s.mu.Lock()
		s.fullBuiltAt = time.Time{}
		s.mu.Unlock()
		return
	}
	s.mu.RLock()
	var stale []int
	for id, builtAt := range manifest.Libraries {
		held, ok := s.libraries[id]
		switch {
		case ok:
			if builtAt.After(held.BuiltAt) {
				stale = append(stale, id)
			}
		// A library this server does not hold loads unless its last full
		// build, newer than the shared one and not shared, dropped it.
		case builtAt.After(s.fullBuiltAt):
			stale = append(stale, id)
		}
	}
	s.mu.RUnlock()
	loaded := make(map[int]*facetSnapshotLibrary, len(stale))
	failed := false
	for _, id := range stale {
		library, err := s.readLibrary(ctx, id)
		if err != nil {
			slog.WarnContext(ctx, "facet snapshots: loading a library failed", "component", "catalog", "library_id", id, "err", err)
			failed = true
			continue
		}
		library.sortKeys(s.facetOrder())
		loaded[id] = library
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.Copy(s.libraries, loaded)
	if failed {
		// The libraries that loaded serve. The full build counts, and
		// the libraries it no longer holds go, once every library it
		// names has loaded; until then a server that never had one keeps
		// all-library lists on the live query and builds one itself.
		return
	}
	// A library the last full build did not find is gone, unless this
	// server's own full build, which it could not share, is newer, or this
	// server built the library since, as a scan's rebuild not yet shared.
	if !manifest.FullBuiltAt.Before(s.fullBuiltAt) {
		for id, held := range s.libraries {
			if _, ok := manifest.Libraries[id]; !ok && !held.BuiltAt.After(manifest.FullBuiltAt) {
				delete(s.libraries, id)
			}
		}
		s.fullBuiltAt = manifest.FullBuiltAt
	}
	s.complete = true
}

// share writes libraries and then the manifest naming them, so a server that
// reads the manifest finds every snapshot it names. full replaces the
// manifest's library list rather than adding to it.
func (s *FacetSnapshots) share(ctx context.Context, libraries map[int]*facetSnapshotLibrary, manifest facetSnapshotManifest, full bool) error {
	ctx, cancel := context.WithTimeout(ctx, facetSnapshotRedisTimeout)
	defer cancel()
	pipe := s.redis.Pipeline()
	for id, library := range libraries {
		encoded, err := encodeFacetSnapshot(library)
		if err != nil {
			return err
		}
		pipe.Set(ctx, facetSnapshotLibraryPrefix+strconv.Itoa(id), encoded, 0)
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	pipe.Set(ctx, facetSnapshotManifestKey, encoded, 0)
	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}
	if full {
		// Drop the snapshots of libraries that are gone.
		var gone []string
		iter := s.redis.Scan(ctx, 0, facetSnapshotLibraryPrefix+"*", 100).Iterator()
		for iter.Next(ctx) {
			id, err := strconv.Atoi(strings.TrimPrefix(iter.Val(), facetSnapshotLibraryPrefix))
			if _, ok := manifest.Libraries[id]; err != nil || !ok {
				gone = append(gone, iter.Val())
			}
		}
		if err := iter.Err(); err != nil {
			return err
		}
		for _, key := range gone {
			if err := s.redis.Del(ctx, key).Err(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *FacetSnapshots) readManifest(ctx context.Context) (facetSnapshotManifest, error) {
	manifest := facetSnapshotManifest{Libraries: map[int]time.Time{}}
	ctx, cancel := context.WithTimeout(ctx, facetSnapshotRedisTimeout)
	defer cancel()
	encoded, err := s.redis.Get(ctx, facetSnapshotManifestKey).Bytes()
	if errors.Is(err, redis.Nil) {
		return manifest, nil
	}
	if err != nil {
		return manifest, err
	}
	if err := json.Unmarshal(encoded, &manifest); err != nil {
		return manifest, fmt.Errorf("decoding facet snapshot manifest: %w", err)
	}
	if manifest.Libraries == nil {
		manifest.Libraries = map[int]time.Time{}
	}
	return manifest, nil
}

func (s *FacetSnapshots) readLibrary(ctx context.Context, libraryID int) (*facetSnapshotLibrary, error) {
	ctx, cancel := context.WithTimeout(ctx, facetSnapshotRedisTimeout)
	defer cancel()
	encoded, err := s.redis.Get(ctx, facetSnapshotLibraryPrefix+strconv.Itoa(libraryID)).Bytes()
	if err != nil {
		return nil, err
	}
	return decodeFacetSnapshot(encoded, libraryID)
}

func encodeFacetSnapshot(library *facetSnapshotLibrary) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if err := json.NewEncoder(zw).Encode(library); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// decodeFacetSnapshot decodes the shared snapshot of libraryID. A body that
// decodes but names another library or an item type without values is
// rejected, so a malformed one fails its load rather than being served or
// dereferenced.
func decodeFacetSnapshot(encoded []byte, libraryID int) (*facetSnapshotLibrary, error) {
	zr, err := gzip.NewReader(bytes.NewReader(encoded))
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		return nil, err
	}
	var library facetSnapshotLibrary
	if err := json.Unmarshal(raw, &library); err != nil {
		return nil, err
	}
	if library.LibraryID != libraryID {
		return nil, fmt.Errorf("facet snapshot of library %d names library %d", libraryID, library.LibraryID)
	}
	for itemType, t := range library.Types {
		if t == nil {
			return nil, fmt.Errorf("facet snapshot of library %d: item type %q has no values", libraryID, itemType)
		}
	}
	return &library, nil
}

// facetOrder is the database's collation, or defaultFacetOrder before a
// build or Run has read it.
func (s *FacetSnapshots) facetOrder() *facetOrder {
	if order := s.order.Load(); order != nil {
		return order
	}
	return defaultFacetOrder
}

// errFacetOrderUnknown stops a build until detectOrder has read the
// database's collation.
var errFacetOrderUnknown = errors.New("the database collation is not known yet")

// detectOrder reads the database's collation once, and reports whether it is
// known.
func (s *FacetSnapshots) detectOrder(ctx context.Context, q rowQuerier) bool {
	if s.order.Load() != nil {
		return true
	}
	order, err := detectFacetOrder(ctx, q)
	if err != nil {
		slog.WarnContext(ctx, "facet snapshots: reading the database collation failed", "component", "catalog", "err", err)
		return false
	}
	s.order.Store(order)
	return true
}

// holdingFilesOf lists the held libraries outside libraryIDs whose snapshots
// hold a file stored in one of them. It finds a library whose only title
// shared with them lost its last file there, which the scan already removed
// from that library.
func (s *FacetSnapshots) holdingFilesOf(libraryIDs []int) []int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var holding []int
	for id, library := range s.libraries {
		if slices.Contains(libraryIDs, id) {
			continue
		}
	types:
		for _, t := range library.Types {
			for _, file := range t.Files {
				if slices.Contains(libraryIDs, file.Folder) {
					holding = append(holding, id)
					break types
				}
			}
		}
	}
	return holding
}

// facetSnapshotSharingLibraryIDs lists the libraries outside libraryIDs that
// share a title with one of them.
func facetSnapshotSharingLibraryIDs(ctx context.Context, q rowQuerier, libraryIDs []int) ([]int, error) {
	rows, err := q.Query(ctx, `
		SELECT DISTINCT other.media_folder_id
		FROM media_item_libraries mil
		JOIN media_item_libraries other ON other.content_id = mil.content_id
		WHERE mil.media_folder_id = ANY($1)
		  AND other.media_folder_id <> ALL($1)
		ORDER BY 1`, libraryIDs)
	if err != nil {
		return nil, fmt.Errorf("listing libraries sharing titles: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[int])
}

func facetSnapshotLibraryIDs(ctx context.Context, q rowQuerier) ([]int, error) {
	rows, err := q.Query(ctx, `SELECT id FROM media_folders ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("listing libraries: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[int])
}

// facetSnapshotFilesSQL reads the file facets of a library's titles: one row
// per item type, storage library, quality rank, facet and value. Its value
// conditions are those of listResolutionsWithSource,
// listDistinctJSONBLanguageWithSource and listSubtitleLanguagesWithSource.
//
// The inner query zips each file's track languages into rows (ROWS FROM pads
// the shorter lists with NULL; a file without tracks still gives one row for
// its resolution) and keeps each combination once, so parallel workers do
// the per-file work and only a few thousand rows reach the outer query,
// which splits them into facets and ranks the resolutions.
var facetSnapshotFilesSQL = `
	SELECT type, folder, quality_rank, facet, value, MAX(resolution_order)
	FROM (
		SELECT mf.type, mf.folder, ` + mediaFileQualityRankSQL("mf") + ` AS quality_rank, v.facet, v.value,
			CASE WHEN v.facet = '` + facetSnapshotResolution + `' THEN (` + overlaySummaryResolutionRankSQL + `)::bigint ELSE 0 END AS resolution_order
		FROM (
			SELECT mi.type, mf.media_folder_id AS folder, mf.resolution, u.audio, u.subtitle,
				LOWER(COALESCE(u.track->>'language', '')) AS external_subtitle
			FROM media_item_libraries mil
			JOIN media_items mi ON mi.content_id = mil.content_id
			JOIN media_files mf ON mf.content_id = mi.content_id
			LEFT JOIN LATERAL ROWS FROM (
				UNNEST(mf.audio_language_codes),
				UNNEST(mf.subtitle_language_codes),
				jsonb_array_elements(COALESCE(mf.external_subtitles, '[]'::jsonb))
			) AS u(audio, subtitle, track) ON true
			WHERE mil.media_folder_id = $1
			  AND mf.missing_since IS NULL
			GROUP BY 1, 2, 3, 4, 5, 6
		) mf
		CROSS JOIN LATERAL (VALUES
			('` + facetSnapshotResolution + `', CASE WHEN mf.resolution IS NOT NULL AND BTRIM(mf.resolution) <> '' THEN mf.resolution END),
			('` + facetSnapshotAudio + `', NULLIF(mf.audio, '')),
			('` + facetSnapshotSubtitle + `', NULLIF(mf.subtitle, '')),
			('` + facetSnapshotSubtitle + `', NULLIF(mf.external_subtitle, ''))
		) AS v(facet, value)
		WHERE v.value IS NOT NULL
	) facets
	GROUP BY 1, 2, 3, 4, 5`

// facetSnapshotColumnsSQL reads the column facets and years of a library's
// titles: one row per item type, facet and trimmed value. Its value conditions
// are those of listDistinctArrayColumnWithSource,
// listDistinctScalarColumnWithSource and ListYears.
var facetSnapshotColumnsSQL = `
	SELECT mi.type, v.facet, v.value
	FROM media_item_libraries mil
	JOIN media_items mi ON mi.content_id = mil.content_id
	CROSS JOIN LATERAL (
		SELECT 'genres' AS facet, BTRIM(x, ` + SQLTrimSpaceChars + `) AS value FROM UNNEST(mi.genres) AS x
		UNION ALL SELECT 'studios', BTRIM(x, ` + SQLTrimSpaceChars + `) FROM UNNEST(mi.studios) AS x
		UNION ALL SELECT 'networks', BTRIM(x, ` + SQLTrimSpaceChars + `) FROM UNNEST(mi.networks) AS x
		UNION ALL SELECT 'countries', BTRIM(x, ` + SQLTrimSpaceChars + `) FROM UNNEST(mi.countries) AS x
		UNION ALL SELECT 'original_language', BTRIM(mi.original_language, ` + SQLTrimSpaceChars + `)
		UNION ALL SELECT 'content_rating', BTRIM(mi.content_rating, ` + SQLTrimSpaceChars + `)
		UNION ALL SELECT '` + facetSnapshotYear + `', mi.year::text WHERE mi.year > 0
	) v
	WHERE mil.media_folder_id = $1
	  AND v.value <> ''
	GROUP BY 1, 2, 3`

// buildFacetSnapshotLibrary reads one library's facet values. A full build
// runs its queries once per library on one session, so, like the live facet
// queries, they are planned for each library (database.PlanPerRunArgs on pool).
func buildFacetSnapshotLibrary(ctx context.Context, q rowQuerier, pool *pgxpool.Pool, order *facetOrder, libraryID int) (*facetSnapshotLibrary, error) {
	library := &facetSnapshotLibrary{LibraryID: libraryID, BuiltAt: time.Now(), Types: map[string]*facetSnapshotType{}}
	typeOf := func(itemType string) *facetSnapshotType {
		t := library.Types[itemType]
		if t == nil {
			t = &facetSnapshotType{Columns: map[string][]string{}}
			library.Types[itemType] = t
		}
		return t
	}

	rows, err := q.Query(ctx, facetSnapshotFilesSQL, database.PlanPerRunArgs(pool, []any{libraryID})...)
	if err != nil {
		return nil, fmt.Errorf("reading file facets: %w", err)
	}
	for rows.Next() {
		var itemType string
		var value facetSnapshotFileValue
		if err := rows.Scan(&itemType, &value.Folder, &value.Rank, &value.Facet, &value.Value, &value.Order); err != nil {
			rows.Close()
			return nil, fmt.Errorf("reading file facets: %w", err)
		}
		t := typeOf(itemType)
		t.Files = append(t.Files, value)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading file facets: %w", err)
	}

	rows, err = q.Query(ctx, facetSnapshotColumnsSQL, database.PlanPerRunArgs(pool, []any{libraryID})...)
	if err != nil {
		return nil, fmt.Errorf("reading column facets: %w", err)
	}
	for rows.Next() {
		var itemType, facet, value string
		if err := rows.Scan(&itemType, &facet, &value); err != nil {
			rows.Close()
			return nil, fmt.Errorf("reading column facets: %w", err)
		}
		t := typeOf(itemType)
		if facet == facetSnapshotYear {
			year, err := strconv.Atoi(value)
			if err != nil {
				rows.Close()
				return nil, fmt.Errorf("reading column facets: year %q: %w", value, err)
			}
			t.Years = append(t.Years, year)
			continue
		}
		t.Columns[facet] = append(t.Columns[facet], value)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading column facets: %w", err)
	}

	for _, t := range library.Types {
		for column, values := range t.Columns {
			t.Columns[column] = order.first(values)
		}
		t.Years = latestFacetYears(t.Years)
	}
	return library, nil
}

// latestFacetYears sorts years latest first, drops repeats and keeps the first
// catalogFacetMaxValues.
func latestFacetYears(years []int) []int {
	slices.SortFunc(years, func(a, b int) int { return cmp.Compare(b, a) })
	years = slices.Compact(years)
	return years[:min(len(years), catalogFacetMaxValues):min(len(years), catalogFacetMaxValues)]
}
