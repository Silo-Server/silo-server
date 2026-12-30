package metadata

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// Local sidecar change detection: an edited NFO or a replaced poster reaches a
// matched item without a manual refresh.
//
// Each item, season and episode stores, per library, a fingerprint of the
// sidecar files the local provider applied to it (path, size and modification
// time). Items also store a digest of every sidecar-type file in their
// folders. A scan compares that digest with the directory listing it already
// read, so an unchanged item costs no provider lookup. When the digest
// differs, the provider's lookups run again; when the applied files'
// fingerprint differs, the local metadata is re-applied.
//
// An item seen for the first time is only recorded: detection reacts to edits
// made after Silo first saw an item's files. A match that moves an item to
// matched is that first sight, and records the files it read (see
// local_sidecar_match.go), so an edit made after the match is applied. New
// seasons and episodes take local metadata once their level has had its
// first check. A fingerprint advances only after its re-apply
// succeeds, so a failure is retried by the next check.

// LocalSidecarProvider is implemented by a provider that reads local sidecar
// files (the builtin NFO provider). Each method returns the files that the
// provider's GetMetadata and GetImages, GetSeasons, or GetEpisodes apply for
// the same request.
//
// The three artwork view methods run the walk that GetImages, GetSeasons and
// GetEpisodes run, and return what the walk saw per slot: the candidates in the
// order the provider applies them, each with its name tier and origin, and
// whether the slot was read cleanly. The first candidate of a slot is the one
// the provider's own method returns.
type LocalSidecarProvider interface {
	ItemSidecarPaths(ctx context.Context, req MetadataRequest) LocalSidecars
	SeasonSidecarPaths(ctx context.Context, req SeasonsRequest) map[int]LocalSidecars
	EpisodeSidecarPaths(ctx context.Context, req EpisodesRequest) map[int]LocalSidecars
	ItemArtworkView(ctx context.Context, req ImageRequest) LocalArtworkView
	SeasonArtworkViews(ctx context.Context, req SeasonsRequest) map[int]LocalArtworkView
	EpisodeArtworkViews(ctx context.Context, req EpisodesRequest) map[int]LocalArtworkView
}

// ArtworkSlot names one image slot of an item, season or episode as the
// artwork observations store it.
type ArtworkSlot string

const (
	ArtworkSlotPoster   ArtworkSlot = "poster"
	ArtworkSlotLogo     ArtworkSlot = "logo"
	ArtworkSlotBanner   ArtworkSlot = "banner"
	ArtworkSlotThumb    ArtworkSlot = "thumb"
	ArtworkSlotClearArt ArtworkSlot = "clearart"
	ArtworkSlotDisc     ArtworkSlot = "disc"
	ArtworkSlotBackdrop ArtworkSlot = "backdrop"
	ArtworkSlotStill    ArtworkSlot = "still"
)

// LocalArtworkCandidate is one local image a library offers for a slot. Tier
// is the name tier alone (which sidecar name matched, never which media file or
// folder held it), so a library with more versions does not rank lower. Origin
// is the file that supplied the image: the sidecar, or the NFO that names it.
type LocalArtworkCandidate struct {
	Source string `json:"source"`
	Tier   int    `json:"tier"`
	Origin string `json:"origin"`
}

// LocalArtworkSlot is what one walk saw for one slot. Known is false when the
// walk could not tell whether the slot holds art: a file, folder or NFO it
// needed could not be read. An empty Candidates with Known true means the
// library holds no art for the slot.
type LocalArtworkSlot struct {
	Known      bool
	Candidates []LocalArtworkCandidate
}

// LocalArtworkView maps each slot a walk covered to what it saw. A slot the
// walk did not cover is absent, which reads as unknown.
type LocalArtworkView map[ArtworkSlot]LocalArtworkSlot

// LocalSidecars are the sidecar files a local provider applies to one target.
type LocalSidecars struct {
	// Metadata are the documents whose values apply (an NFO).
	Metadata []string
	// Artwork are the images that apply.
	Artwork []string
	// MetadataErr reports a metadata document that exists but cannot be
	// read and that may be the one that should apply: until it can be read,
	// the metadata files must not read as changed or removed.
	MetadataErr error
}

// localSidecarSource is a chain provider that reads local sidecar files.
type localSidecarSource interface {
	Provider
	LocalSidecarProvider
}

// localSidecarUpsertBatch bounds how many records a scan check holds before
// storing them. localSidecarCheckWorkers bounds concurrent sidecar stat/NFO
// checks across items so large libraries on networked filesystems do not run
// serially on a single goroutine.
const (
	localSidecarUpsertBatch  = 500
	localSidecarCheckWorkers = 24
)

// emptySidecarFingerprint is the fingerprint of a target with no sidecars.
var emptySidecarFingerprint = hashSidecarEntries(nil)

// Prefix the folder hash or pending marker with the child levels that
// still need a baseline when a local provider becomes available.
const (
	noLocalSeason  = "no-season:"
	noLocalEpisode = "no-episode:"
)

func disabledChildPrefix(seasons, episodes localSources) string {
	var prefix string
	if len(seasons) == 0 {
		prefix += noLocalSeason
	}
	if len(episodes) == 0 {
		prefix += noLocalEpisode
	}
	return prefix
}

// Keep disabled levels when invalidating a digest or waiting on child rows.
func childBaselinePrefix(digests ...string) string {
	var season, episode string
	for _, digest := range digests {
		if strings.Contains(digest, noLocalSeason) {
			season = noLocalSeason
		}
		if strings.Contains(digest, noLocalEpisode) {
			episode = noLocalEpisode
		}
	}
	return season + episode
}

// childrenPendingDigest is stored in place of a series' folder digest while
// files of its seasons or episodes have no row yet: a match marks a series
// matched before it writes its children, and a scan that lists it between the
// two would otherwise save a digest of folders whose children it never
// checked, and skip the series from then on. missing is how many such seasons
// and episodes the scan counted. The text is not a hex digest, so it never
// equals a folder's digest and never takes the shortcut.
func childrenPendingDigest(missing int) string {
	return "children-pending:" + strconv.Itoa(missing)
}

// seriesFolderDigest is the folder digest a scan stores for a series after
// counting its seasons and episodes without a row. With none, it is the
// folder's digest. Otherwise it is the pending marker, until a scan counts the
// same number again: a count that does not move is a series whose files no row
// will take (episodes numbered in another order), which is checked as often as
// its folders change, like any other. previous is the stored record, nil when
// the series has none.
func seriesFolderDigest(previous *localSidecarRecord, digest string, missing int) string {
	if missing == 0 {
		return digest
	}
	var old string
	if previous != nil {
		old = previous.FolderDigest
	}
	baseline := childBaselinePrefix(old, digest)
	marker := baseline + childrenPendingDigest(missing)
	if old == marker {
		// Stop polling a stable gap, but keep first sight for rows that
		// were still absent at activation. A later check must not apply
		// an untouched file if the match failed to record it.
		if baseline != childBaselinePrefix(digest) {
			return digest + "|" + baseline
		}
		return digest
	}
	return marker
}

// errLocalSidecarBusy reports that another check, on this node or another,
// held an item's lock for longer than LockItem waits. Nothing is stored for
// the item; the next check looks again.
var errLocalSidecarBusy = errors.New("another check is applying this item's local metadata")

// localSidecarFaultError is a busy result whose cause is a failure, not another
// holder of the lock: the state a fenced write needs could not be read, or the
// lock could not be asked for. It retries like busy, but its cause is logged
// at warn level, since a fault that persists retries on every check.
type localSidecarFaultError struct {
	doing string
	err   error
}

func (e *localSidecarFaultError) Error() string {
	return errLocalSidecarBusy.Error() + ": " + e.doing + ": " + e.err.Error()
}

func (e *localSidecarFaultError) Unwrap() []error { return []error{errLocalSidecarBusy, e.err} }

// localSidecarFaultOf wraps a failure met while doing something a fenced write
// needs.
func localSidecarFaultOf(doing string, err error) error {
	return &localSidecarFaultError{doing: doing, err: err}
}

// localSidecarOnlyBusy reports a busy result that another check's lock caused,
// with no failure behind it.
func localSidecarOnlyBusy(err error) bool {
	var fault *localSidecarFaultError
	return errors.Is(err, errLocalSidecarBusy) && !errors.As(err, &fault)
}

// SetLocalSidecarStore enables local sidecar change detection.
func (s *MetadataService) SetLocalSidecarStore(store *LocalSidecarRepository) {
	if s == nil || store == nil {
		return
	}
	s.localSidecars = store
}

// CheckLocalSidecars re-applies the local metadata of matched items with files
// under scopePath in a library when their sidecar files changed since it was
// last applied. It returns the content IDs of the items whose local metadata
// (their own, or their seasons' and episodes') it re-applied.
//
// listing is what the scan read, nil when it read no directories. An item
// whose folders the listing covers and whose sidecars match the stored digest
// is skipped. One item's failure is logged and does not stop the others.
func (s *MetadataService) CheckLocalSidecars(ctx context.Context, folderID int, scopePath string, listing scanner.SidecarListing) ([]string, error) {
	if s == nil || s.localSidecars == nil || folderID <= 0 {
		return nil, nil
	}
	if hasProviders, err := s.libraryHasLocalSidecarProviders(ctx, folderID); err != nil || !hasProviders {
		return nil, err
	}
	contents, err := s.localSidecars.ListScopeContents(ctx, folderID, scopePath)
	if err != nil || len(contents) == 0 {
		return nil, err
	}
	contentIDs := make([]string, 0, len(contents))
	for _, content := range contents {
		contentIDs = append(contentIDs, content.ContentID)
	}
	stored, err := s.localSidecars.Get(ctx, folderID, RefreshTargetItem, contentIDs)
	if err != nil {
		return nil, err
	}
	check := &localSidecarCheck{
		s:         s,
		folderID:  folderID,
		listing:   listing,
		digests:   make(map[string]func() string),
		providers: make(map[string]localSources),
	}
	if err := check.runContents(ctx, contents, stored); err != nil {
		return check.reapplied, err
	}
	if err := check.flush(ctx); err != nil {
		return check.reapplied, err
	}
	// Targets whose stored observations are out of date, for a library that
	// mounts them (a title another library joined or left).
	if err := s.reconcileLocalArtwork(ctx, folderID, scopePath, contents); err != nil {
		slog.WarnContext(ctx, "metadata: local artwork reconcile failed", "component", "metadata",
			"folder_id", folderID, "scope", scopePath, "error", err)
	}
	if lookedUp := check.lookedUp.Load(); lookedUp > 0 {
		slog.DebugContext(ctx, "metadata: checked local sidecars", "component", "metadata",
			"folder_id", folderID, "scope", scopePath, "items", len(contents), "looked_up", lookedUp, "reapplied", len(check.reapplied))
	}
	return check.reapplied, nil
}

// CheckLocalSidecarTarget re-applies an item's local metadata when its
// sidecar files changed since it was last applied. The scheduled refresh
// calls it for each item target it visits, before its own refresh; season and
// episode targets, and items no scan has recorded yet, are left to scans.
// It returns the target's content ID after the check: contentID, the new one
// when a changed identity ran a refresh that moved the item, or "" when the
// item moved and its new ID is unknown, leaving nothing to refresh.
func (s *MetadataService) CheckLocalSidecarTarget(ctx context.Context, targetType, contentID string) (currentID string, err error) {
	currentID = contentID
	if s == nil || s.localSidecars == nil || NormalizeRefreshTargetType(targetType) != RefreshTargetItem || strings.TrimSpace(contentID) == "" {
		return currentID, nil
	}
	contents, err := s.localSidecars.ListContents(ctx, contentID)
	if err != nil {
		return currentID, err
	}
	for _, content := range contents {
		hasProviders, err := s.libraryHasLocalSidecarProviders(ctx, content.FolderID)
		if err != nil {
			return currentID, err
		}
		if !hasProviders {
			continue
		}
		stored, err := s.localSidecars.Get(ctx, content.FolderID, RefreshTargetItem, []string{contentID})
		if err != nil {
			return currentID, err
		}
		previous, ok := stored[contentID]
		if !ok || !localMediaReachable(content) {
			continue
		}
		item, err := s.itemRepo.GetByID(ctx, contentID)
		if err != nil {
			return currentID, err
		}
		// No listing here: the folder digest stays what the last scan stored.
		// A changed item's record is stored under its lock; an unchanged one
		// has nothing new to store.
		record, outcome, err := s.checkLocalItemSidecars(ctx, content.FolderID, item, previous.FolderDigest, &previous)
		switch {
		case outcome == localReapplyRefreshed:
			if err != nil || record.ContentID != contentID {
				// The refresh moved the item, and its records in every
				// library with it, or whether it did is unknown.
				return record.ContentID, err
			}
			// The refresh kept the content ID; the other libraries' files
			// are checked as usual.
		case errors.Is(err, errLocalSidecarBusy):
			if !localSidecarOnlyBusy(err) {
				slog.WarnContext(ctx, "metadata: local sidecar check failed; the next check retries", "component", "metadata",
					"folder_id", content.FolderID, "content_id", contentID, "error", err)
			}
			exists, err := s.itemExists(ctx, contentID)
			if err != nil {
				return currentID, err
			}
			if !exists {
				// Another check re-anchored the item meanwhile.
				return "", nil
			}
		case err != nil:
			return currentID, err
		}
	}
	return currentID, nil
}

// localSidecarCheck is one scan check of a library's items: the scan's
// listing, the directory digests computed from it, the records waiting to be
// stored, and the items re-applied.
type localSidecarCheck struct {
	s        *MetadataService
	folderID int
	listing  scanner.SidecarListing

	digestsMu sync.Mutex
	digests   map[string]func() string

	providersMu sync.RWMutex
	providers   map[string]localSources

	childSourcesOnce              sync.Once
	seasonSources, episodeSources localSources
	childSourceErr                error
	seriesDigestPrefix            string

	mu        sync.Mutex
	pending   []localSidecarRecord
	reapplied []string

	flushMu  sync.Mutex
	lookedUp atomic.Int64
}

// Resolve the child providers once for both the shortcut and the actual
// check. A scan with a level off has not inspected that level's files. Its
// digest must miss after activation, even if no file has changed yet.
func (c *localSidecarCheck) loadChildSources(ctx context.Context) {
	c.childSourcesOnce.Do(func() {
		c.seasonSources, c.childSourceErr = c.s.localSidecarProviders(ctx, c.folderID, "season")
		if c.childSourceErr != nil {
			return
		}
		c.episodeSources, c.childSourceErr = c.s.localSidecarProviders(ctx, c.folderID, "episode")
		if c.childSourceErr != nil {
			return
		}
		c.seriesDigestPrefix = disabledChildPrefix(c.seasonSources, c.episodeSources)
	})
}

func (c *localSidecarCheck) runContents(ctx context.Context, contents []localSidecarContent, stored map[string]localSidecarRecord) error {
	if len(contents) <= 1 {
		for _, content := range contents {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := c.processOne(ctx, content, stored); err != nil {
				return err
			}
		}
		return nil
	}

	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	workers := min(localSidecarCheckWorkers, len(contents))
	jobs := make(chan localSidecarContent, workers*2)

	var (
		errOnce  sync.Once
		firstErr error
		wg       sync.WaitGroup
	)
	recordErr := func(err error) {
		errOnce.Do(func() {
			firstErr = err
			cancel()
		})
	}

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for content := range jobs {
				if workCtx.Err() != nil {
					continue
				}
				if err := c.processOne(workCtx, content, stored); err != nil {
					recordErr(err)
				}
			}
		}()
	}

	for _, content := range contents {
		if workCtx.Err() != nil {
			break
		}
		select {
		case jobs <- content:
		case <-workCtx.Done():
		}
	}
	close(jobs)
	wg.Wait()

	slices.Sort(c.reapplied)
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

func (c *localSidecarCheck) processOne(ctx context.Context, content localSidecarContent, stored map[string]localSidecarRecord) error {
	digest, covered := c.folderDigest(content.Dirs)
	record, recorded := stored[content.ContentID]
	// A stable gap can carry first-sight flags after the folder hash.
	// They govern missing records, not whether the folders changed.
	checked, _, _ := strings.Cut(record.FolderDigest, "|")
	if covered && recorded && checked == digest {
		return nil
	}
	prefix := ""
	if strings.EqualFold(content.Type, matchContentTypeSeries) {
		c.loadChildSources(ctx)
		prefix = c.seriesDigestPrefix
	}
	var previous *localSidecarRecord
	if recorded {
		previous = &record
	}
	// A scan narrower than a recorded item (one season's folder) checks
	// only the seasons and episodes it read, so it keeps the stored folder
	// digest: the next full scan still sees what changed in the folders it
	// skipped. An item seen for the first time is recorded whole, reading
	// the folders the scan did not, so no season or episode outside the
	// scan later reads as new.
	inScope := func(string) bool { return true }
	switch {
	case covered:
		if prefix != "" {
			digest = prefix + digest
			if recorded && checked == digest {
				return nil
			}
		}
	case c.listing != nil && previous != nil:
		inScope = func(dir string) bool { _, ok := c.listing[dir]; return ok }
		digest = previous.FolderDigest
	default:
		digest = prefix + c.diskFolderDigest(content.Dirs)
	}
	c.lookedUp.Add(1)
	pending, reappliedID, err := c.content(ctx, content, digest, previous, inScope)
	if localSidecarOnlyBusy(err) {
		slog.DebugContext(ctx, "metadata: local sidecar check skipped an item another check is applying", "component", "metadata",
			"folder_id", c.folderID, "content_id", content.ContentID)
	} else if err != nil {
		slog.WarnContext(ctx, "metadata: local sidecar check failed", "component", "metadata",
			"folder_id", c.folderID, "content_id", content.ContentID, "error", err)
	}
	return c.recordItemResult(ctx, pending, reappliedID)
}

func (c *localSidecarCheck) recordItemResult(ctx context.Context, pending []localSidecarRecord, reappliedID string) error {
	if len(pending) == 0 && reappliedID == "" {
		return nil
	}
	var batch []localSidecarRecord
	c.mu.Lock()
	if reappliedID != "" {
		c.reapplied = append(c.reapplied, reappliedID)
	}
	if len(pending) > 0 {
		c.pending = append(c.pending, pending...)
		if len(c.pending) >= localSidecarUpsertBatch {
			batch = c.pending
			c.pending = make([]localSidecarRecord, 0, localSidecarUpsertBatch)
		}
	}
	c.mu.Unlock()
	if len(batch) == 0 {
		return nil
	}
	c.flushMu.Lock()
	defer c.flushMu.Unlock()
	return c.s.localSidecars.Upsert(ctx, batch)
}

func (c *localSidecarCheck) sidecarProvidersForLevel(ctx context.Context, level string) (localSources, error) {
	c.providersMu.RLock()
	sources, ok := c.providers[level]
	c.providersMu.RUnlock()
	if ok {
		return sources, nil
	}
	sources, err := c.s.localSidecarProviders(ctx, c.folderID, level)
	if err != nil {
		return nil, err
	}
	c.providersMu.Lock()
	c.providers[level] = sources
	c.providersMu.Unlock()
	return sources, nil
}

// content checks one item in one library: the item itself and, for a series,
// its seasons and episodes in scope. folderDigest is the item's current
// folder digest; previous is its stored record, nil when it has none.
func (c *localSidecarCheck) content(
	ctx context.Context,
	content localSidecarContent,
	folderDigest string,
	previous *localSidecarRecord,
	inScope func(dir string) bool,
) ([]localSidecarRecord, string, error) {
	s := c.s
	item, err := s.itemRepo.GetByID(ctx, content.ContentID)
	if err != nil {
		return nil, "", err
	}
	// An unreadable media file or folder means an offline mount or a deleted
	// file: its sidecars would read as removed. Record nothing until it is back.
	if !strings.EqualFold(strings.TrimSpace(item.Status), "matched") || !localMediaReachable(content) {
		return nil, "", nil
	}
	sources, err := c.sidecarProvidersForLevel(ctx, providerChainContentLevel(item.Type))
	if err != nil {
		return nil, "", err
	}
	record, outcome, err := s.checkLocalItemSidecarsWithSources(ctx, content.FolderID, item, folderDigest, previous, sources)
	if outcome == localReapplyRefreshed {
		// A full refresh rewrote the seasons and episodes too, and the record
		// was stored under the item's content ID after it, the new one when
		// the refresh re-anchored the item.
		return nil, record.ContentID, err
	}
	if err != nil {
		return nil, "", err
	}
	// A merged or newly recorded item's record was stored under its lock and
	// is not stored again here, outside it, where it could overwrite a newer
	// one. A series was stored there without its folder digest, which
	// advances once its seasons and episodes were checked.
	isSeries := strings.EqualFold(item.Type, matchContentTypeSeries)
	merged := outcome == localReapplyMerged
	storedUnderLock := merged || outcome == localReapplyRecorded
	reappliedID := ""
	if merged {
		reappliedID = item.ContentID
	}
	// Written outside the lock below: a first record only where none exists,
	// any other only while the stored record is still the one read here.
	record.Baseline = previous == nil
	if previous != nil {
		read := previous.Fingerprint
		record.ifFingerprint = &read
	}
	var pending []localSidecarRecord
	missingChildren := 0
	if isSeries {
		children, reapplied, missing, err := c.checkLocalSeriesChildSidecars(ctx, item, record.ProviderIDs, previous, inScope)
		if err != nil && previous == nil {
			// Recorded without all its children, the series would see the
			// rest as new on the next check: leave it all to that check's
			// first sight.
			return nil, reappliedID, err
		}
		pending = append(pending, children...)
		if reapplied > 0 && !merged {
			reappliedID = item.ContentID
		}
		if err != nil {
			if !storedUnderLock {
				// Without the new digest the next scan checks the children
				// again.
				record.FolderDigest = childBaselinePrefix(previous.FolderDigest, record.FolderDigest)
				pending = append(pending, record)
			}
			return pending, reappliedID, err
		}
		missingChildren = missing
	}
	// A scan narrower than the series keeps the stored digest; any other scan
	// stores the digest only once every child its files name has a row.
	if previous == nil || record.FolderDigest != previous.FolderDigest {
		record.FolderDigest = seriesFolderDigest(previous, record.FolderDigest, missingChildren)
	}
	switch {
	case storedUnderLock && isSeries:
		// Do not clear a level's first-sight marker before its children
		// are durable. A stopped scan must leave the series retryable.
		if len(pending) > 0 && childBaselinePrefix(previous.FolderDigest) != "" {
			if err := s.localSidecars.Upsert(ctx, pending); err != nil {
				return nil, reappliedID, err
			}
			pending = nil
		}
		return pending, reappliedID, s.localSidecars.AdvanceFolderDigest(ctx, record.FolderID, record.ContentID, record.Fingerprint, record.FolderDigest)
	case storedUnderLock:
		return pending, reappliedID, nil
	}
	pending = append(pending, record)
	return pending, reappliedID, nil
}

// seriesLocalIdentityConflicts reports whether the IDs the series' local
// files declare name a different title than the identity the series
// keeps, by the rule a refresh of one season or episode follows
// (seriesChildSkipsLocal): a stored ID they contradict, or an admin's
// Identify choice they do not confirm. Its season and episode files then
// describe that other title, so none of them apply.
func (s *MetadataService) seriesLocalIdentityConflicts(ctx context.Context, declared map[string]string, series *models.MediaItem) (bool, error) {
	if len(declared) == 0 {
		return false, nil
	}
	return s.seriesIdentityConflict(ctx, series, []localIdentityHint{{ids: declared}})
}

func (c *localSidecarCheck) flush(ctx context.Context) error {
	c.mu.Lock()
	batch := c.pending
	c.pending = nil
	c.mu.Unlock()
	if len(batch) == 0 {
		return nil
	}
	c.flushMu.Lock()
	defer c.flushMu.Unlock()
	return c.s.localSidecars.Upsert(ctx, batch)
}

// folderDigest hashes the sidecars the scan listed in dirs, or reports false
// when the scan did not read one of them.
func (c *localSidecarCheck) folderDigest(dirs []string) (string, bool) {
	if c.listing == nil || len(dirs) == 0 {
		return "", false
	}
	entries := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if _, ok := c.listing[dir]; !ok {
			return "", false
		}
		entries = append(entries, dir+"\x00"+c.dirDigest(dir))
	}
	return hashSidecarEntries(entries), true
}

// diskFolderDigest is folderDigest for an item the scan did not fully cover:
// the folders the scan did not read are listed now. A folder that cannot be
// read counts as empty.
func (c *localSidecarCheck) diskFolderDigest(dirs []string) string {
	entries := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		entries = append(entries, dir+"\x00"+c.dirDigest(dir))
	}
	return hashSidecarEntries(entries)
}

// dirDigest hashes each named sidecar in dir, once per check: in a flat folder
// every item shares the digest. An entry holds whether the name is a symbolic
// link and the size and modification time of what it names, so editing a
// linked file changes the digest, and so does replacing a link with a copy
// (artwork discovery skips linked images but applies the copy).
func (c *localSidecarCheck) dirDigest(dir string) string {
	c.digestsMu.Lock()
	digest := c.digests[dir]
	if digest == nil {
		digest = sync.OnceValue(func() string {
			names, ok := c.listing[dir]
			if !ok {
				names = scanner.ReadSidecarListing([]string{dir})[dir]
			}
			return sidecarDirectoryDigest(dir, names)
		})
		c.digests[dir] = digest
	}
	c.digestsMu.Unlock()
	return digest()
}

func sidecarDirectoryDigest(dir string, names []string) string {
	entries := make([]string, 0, len(names))
	for _, name := range names {
		path := filepath.Join(dir, name)
		leaf, err := fspath.Lstat(path)
		if err != nil {
			continue
		}
		info, linked := leaf, leaf.Mode()&fs.ModeSymlink != 0
		if linked {
			if target, err := fspath.Stat(path); err == nil {
				info = target
			}
		}
		entries = append(entries, sidecarEntryKey(name, info.Size(), info.ModTime().UnixNano())+"\x00"+strconv.FormatBool(linked))
	}
	return hashSidecarEntries(entries)
}

// checkLocalItemSidecars compares an item's applied sidecar files with its
// stored record (previous, nil on first sight) and re-applies its local
// metadata when they changed. It returns the record to store.
func (s *MetadataService) checkLocalItemSidecars(
	ctx context.Context,
	folderID int,
	item *models.MediaItem,
	folderDigest string,
	previous *localSidecarRecord,
) (localSidecarRecord, localReapplyOutcome, error) {
	sources, err := s.localSidecarProviders(ctx, folderID, providerChainContentLevel(item.Type))
	if err != nil {
		return localSidecarRecord{
			FolderID:     folderID,
			TargetType:   RefreshTargetItem,
			ContentID:    item.ContentID,
			ItemID:       item.ContentID,
			Fingerprint:  emptySidecarFingerprint,
			FolderDigest: folderDigest,
		}, localReapplyNone, err
	}
	return s.checkLocalItemSidecarsWithSources(ctx, folderID, item, folderDigest, previous, sources)
}

func (s *MetadataService) checkLocalItemSidecarsWithSources(
	ctx context.Context,
	folderID int,
	item *models.MediaItem,
	folderDigest string,
	previous *localSidecarRecord,
	sources localSources,
) (localSidecarRecord, localReapplyOutcome, error) {
	record := localSidecarRecord{
		FolderID:     folderID,
		TargetType:   RefreshTargetItem,
		ContentID:    item.ContentID,
		ItemID:       item.ContentID,
		Fingerprint:  emptySidecarFingerprint,
		FolderDigest: folderDigest,
	}
	if folderDigest == matchedBeforeDigest {
		// A check that did not list the film's folders passes the stored digest
		// on, but the mark goes with the check that uses it.
		record.FolderDigest = ""
	}
	if len(sources) == 0 {
		// Only the seasons or episodes take local metadata; the record keeps
		// the folder digest, and no fingerprint or identity baseline, so a
		// local provider added to this level later starts from first sight.
		record.Fingerprint = ""
		return record, localReapplyNone, nil
	}
	if previous != nil && previous.marked() {
		if err := s.foldersSaved(ctx, folderID, item.ContentID); err != nil {
			return record, localReapplyNone, err
		}
	}
	req, _, err := s.localItemRequests(ctx, item, folderID)
	if err != nil {
		return record, localReapplyNone, err
	}
	if record.Fingerprint, err = itemSidecarFingerprint(ctx, sources, req); err != nil {
		return record, localReapplyNone, err
	}
	switch {
	case previous == nil:
		record.ProviderIDs, err = s.localDeclaredProviderIDs(ctx, sources, req)
		return record, localReapplyNone, err
	case previous.Fingerprint == "":
		// A record made while this level had no local provider: the first
		// baseline replaces it under the item's lock, so concurrent checks
		// store one, and the scheduled check stores it too.
		return s.reapplyChangedLocalItem(ctx, item, sources, record)
	case record.Fingerprint == emptySidecarFingerprint && previous.FolderDigest == matchedBeforeDigest &&
		slices.Contains([]string{emptySidecarFingerprint, unsettledSidecarFingerprint}, previous.appliedFingerprint()):
		// Most films of a library that comes back have no files of their own,
		// so there is nothing to apply under a lock.
		return record, localReapplyNone, nil
	case previous.Fingerprint == record.Fingerprint && previous.FolderDigest != matchedBeforeDigest:
		record.ProviderIDs = previous.ProviderIDs
		return record, localReapplyNone, nil
	}
	return s.reapplyChangedLocalItem(ctx, item, sources, record)
}

// reapplyChangedLocalItem re-applies an item whose sidecars changed and stores
// its record, both under the item's lock. Under it the record and the files
// are read again: another scan or the scheduled refresh, on any node, may
// have applied the same or a newer change meanwhile.
func (s *MetadataService) reapplyChangedLocalItem(
	ctx context.Context,
	item *models.MediaItem,
	sources localSources,
	record localSidecarRecord,
) (localSidecarRecord, localReapplyOutcome, error) {
	unlock, locked, err := s.localSidecars.LockItem(ctx, item.ContentID)
	if err != nil {
		return record, localReapplyNone, err
	}
	if !locked {
		return record, localReapplyNone, errLocalSidecarBusy
	}
	defer unlock()
	// The write below reuses this lock as its artwork fence.
	ctx = withHeldArtworkFence(ctx, item.ContentID)
	stored, err := s.localSidecars.Get(ctx, record.FolderID, RefreshTargetItem, []string{item.ContentID})
	if err != nil {
		return record, localReapplyNone, err
	}
	previous, ok := stored[item.ContentID]
	if !ok {
		exists, err := s.itemExists(ctx, item.ContentID)
		if err != nil {
			return record, localReapplyNone, err
		}
		if !exists {
			// Another check re-anchored or removed the item while this one
			// waited for the lock; it stored what it applied.
			return record, localReapplyNone, errLocalSidecarBusy
		}
	}
	if previous.marked() {
		if err := s.foldersSaved(ctx, record.FolderID, item.ContentID); err != nil {
			return record, localReapplyNone, err
		}
	}
	// Read after the record, so a version that marked it is among the files.
	req, imageReq, err := s.localItemRequests(ctx, item, record.FolderID)
	if err != nil {
		return record, localReapplyNone, err
	}
	if record.Fingerprint, err = itemSidecarFingerprint(ctx, sources, req); err != nil {
		return record, localReapplyNone, err
	}
	if !ok || previous.Fingerprint == "" {
		// The record went away meanwhile (its library row was replaced), or
		// was made while this level had no local provider: record a
		// baseline, as on first sight.
		if record.ProviderIDs, err = s.localDeclaredProviderIDs(ctx, sources, req); err != nil {
			return record, localReapplyNone, err
		}
		return record, localReapplyRecorded, s.storeLockedItemRecord(ctx, item, record, previous, localReapplyRecorded)
	}
	matchedBefore := previous.FolderDigest == matchedBeforeDigest
	marked := previous.marked()
	joined := marked && !matchedBefore && !contentid.IsLocal(item.ContentID) && !strings.HasSuffix(previous.Fingerprint, sidecarReapplyMark)
	// A match of a matched film fills only what the film lacks, so its files are
	// applied here also when the match has read them all.
	reapply := (matchedBefore || strings.Contains(previous.Fingerprint, sidecarReapplyMark)) && record.Fingerprint != emptySidecarFingerprint
	unchanged := previous.appliedFingerprint() == record.Fingerprint
	elsewhere := false
	if matchedBefore || reapply {
		if elsewhere, err = s.textFromElsewhere(ctx, item.ContentID, record.FolderID, matchedBefore); err != nil {
			return record, localReapplyNone, err
		}
	}
	if unchanged && !reapply {
		record.ProviderIDs = previous.ProviderIDs
		if !marked {
			return record, localReapplyNone, nil
		}
		return record, localReapplyRecorded, s.storeLockedItemRecord(ctx, item, record, previous, localReapplyRecorded)
	}
	// Files that came into view because a version joined are no edit, so an ID
	// they declare does not make the film another one.
	previousIDs, fillEmpty := previous.ProviderIDs, elsewhere && (matchedBefore || unchanged)
	if matchedBefore || joined {
		if previousIDs, err = s.localDeclaredProviderIDs(ctx, sources, req); err != nil {
			return record, localReapplyNone, err
		}
	}
	apply := ctx
	if joined {
		// Another language's text is not the movie's. Its artwork is, unless the
		// files name another film.
		foreign, err := s.libraryInOtherLanguage(ctx, item, record.FolderID)
		if err != nil {
			return record, localReapplyNone, err
		}
		if foreign {
			record.ProviderIDs = previousIDs
			if len(previousIDs) > 0 {
				same, err := s.localItemIdentityOutcome(ctx, record.FolderID, item, previousIDs, previousIDs)
				if err != nil {
					return record, localReapplyNone, err
				}
				if same != localReapplyMerged {
					return record, localReapplyRecorded, s.storeLockedItemRecord(ctx, item, record, previous, localReapplyRecorded)
				}
			}
			apply = withArtworkOnly(ctx)
		}
	}
	outcome, declared, err := s.reapplyLocalItem(apply, record.FolderID, item, sources, req, imageReq, previousIDs, fillEmpty)
	if err != nil {
		return record, localReapplyNone, err
	}
	if !artworkOnlyOf(apply) {
		record.ProviderIDs = declared
	}
	if outcome == localReapplyRefreshed {
		exists, err := s.itemExists(ctx, item.ContentID)
		if err != nil {
			// Whether the refresh moved the item is unknown.
			record.ContentID, record.ItemID = "", ""
			return record, outcome, err
		}
		if !exists {
			// The refresh re-anchored the item under another content ID,
			// which its media file now names: the record belongs there.
			newID, err := s.localSidecars.ContentIDOfFile(ctx, record.FolderID, req.RepresentativeFilePath)
			if err != nil || newID == "" {
				record.ContentID, record.ItemID = "", ""
				return record, outcome, err
			}
			record.ContentID, record.ItemID = newID, newID
		}
	}
	return record, outcome, s.storeLockedItemRecord(ctx, item, record, previous, outcome)
}

// recheckJoinedMovie makes the next check look at a matched movie's local files,
// because a version joined it in a library without leaving a record of a match
// there. wrote tells whether the version's match changed the movie. In a library
// in another language than the movie's, the mark only keeps an NFO that comes
// into view from passing for an edit: its text is not the movie's.
func (s *MetadataService) recheckJoinedMovie(ctx context.Context, folderID int, contentID string, wrote bool) error {
	if s.localSidecars == nil {
		return nil
	}
	if ok, err := s.libraryHasLocalSidecarProviders(ctx, folderID); err != nil || !ok {
		return err
	}
	item, err := s.itemRepo.GetByID(ctx, contentID)
	if err != nil {
		return err
	}
	foreign, err := s.libraryInOtherLanguage(ctx, item, folderID)
	if err != nil {
		return err
	}
	return s.localSidecars.RecheckJoinedMovie(ctx, folderID, contentID, wrote && !foreign, !foreign)
}

// libraryInOtherLanguage reports whether a library's metadata language is
// another than the one an item's own text is in.
func (s *MetadataService) libraryInOtherLanguage(ctx context.Context, item *models.MediaItem, folderID int) (bool, error) {
	language := strings.TrimSpace(item.DefaultMetadataLanguage)
	library, err := s.localItemLanguage(ctx, &models.MediaItem{}, folderID)
	return language != "" && !strings.EqualFold(language, library), err
}

// foldersSaved fails with errLocalSidecarBusy, which leaves an item's mark for a
// later check, while no scan has saved the folder of one of its files. An NFO in
// there would come into view later and look like an edit.
func (s *MetadataService) foldersSaved(ctx context.Context, folderID int, contentID string) error {
	saved, err := s.localSidecars.FoldersSaved(ctx, folderID, contentID)
	if err == nil && !saved {
		err = errLocalSidecarBusy
	}
	return err
}

// textFromElsewhere reports whether a matched item's text can come from
// another library's files or from an admin's Identify choice. With anyLibrary,
// another library that holds the item counts even without local files.
func (s *MetadataService) textFromElsewhere(ctx context.Context, contentID string, folderID int, anyLibrary bool) (bool, error) {
	libraries, _, err := s.localSidecars.ItemArtworkState(ctx, contentID)
	if err != nil {
		return false, err
	}
	for _, id := range libraries {
		if id == folderID {
			continue
		}
		stored, err := s.localSidecars.Get(ctx, id, RefreshTargetItem, []string{contentID})
		if err != nil {
			return false, err
		}
		if applied := stored[contentID].appliedFingerprint(); anyLibrary || (applied != "" && applied != emptySidecarFingerprint) {
			return true, nil
		}
	}
	return s.identityChosen(ctx, contentID)
}

// storeLockedItemRecord stores an item's record under its lock. Until
// a series check finishes, keep the disabled levels but clear the folder
// hash so the next scan can retry after an interruption.
func (s *MetadataService) storeLockedItemRecord(ctx context.Context, item *models.MediaItem, record, previous localSidecarRecord, outcome localReapplyOutcome) error {
	if outcome != localReapplyRefreshed && strings.EqualFold(item.Type, matchContentTypeSeries) {
		record.FolderDigest = childBaselinePrefix(previous.FolderDigest, record.FolderDigest)
	}
	if previous.ContentID != "" && previous.ContentID == record.ContentID {
		// A match can add a version to a movie without this lock. The record
		// it marked (recheckJoinedMovie) stays for the next check.
		record.ifFingerprint = &previous.Fingerprint
	}
	return s.localSidecars.Upsert(ctx, []localSidecarRecord{record})
}

// itemSidecarFingerprint fingerprints the sidecar files the local sources
// apply to an item and change detection tracks.
func itemSidecarFingerprint(ctx context.Context, sources localSources, req MetadataRequest) (string, error) {
	var paths []string
	for _, provider := range sources {
		found, err := provider.ItemSidecarPaths(ctx, req).tracked()
		if err != nil {
			return "", fmt.Errorf("%s: %w", provider.Slug(), err)
		}
		paths = append(paths, found...)
	}
	return localSidecarFingerprint(paths)
}

// checkLocalSeriesChildSidecars compares a series' seasons and episodes in
// scope with their stored records and re-applies the local metadata of those
// whose sidecar files changed. An unrecorded child gets a baseline on first
// sight of its series or level. Otherwise it takes local metadata.
// Nothing is checked while the IDs the series' files
// declare (declaredIDs) name another title. It returns the records to store,
// how many children it re-applied, and how many seasons and episodes in scope
// the series' files name that have no row yet (pendingSeriesChildren), counted
// when the rows were read.
func (c *localSidecarCheck) checkLocalSeriesChildSidecars(
	ctx context.Context,
	series *models.MediaItem,
	declaredIDs map[string]string,
	previous *localSidecarRecord,
	inScope func(dir string) bool,
) ([]localSidecarRecord, int, int, error) {
	c.loadChildSources(ctx)
	if c.childSourceErr != nil {
		return nil, 0, 0, c.childSourceErr
	}
	s, folderID := c.s, c.folderID
	seasonSources, episodeSources := c.seasonSources, c.episodeSources
	if len(seasonSources) == 0 && len(episodeSources) == 0 {
		return nil, 0, 0, nil
	}
	if conflicts, err := s.seriesLocalIdentityConflicts(ctx, declaredIDs, series); err != nil || conflicts {
		return nil, 0, 0, err
	}
	childCtx, err := s.loadSeriesChildLocalContext(ctx, series.ContentID, folderID)
	if err != nil {
		return nil, 0, 0, err
	}
	seasonIDs, episodeIDs, err := s.localSidecars.SeriesChildren(ctx, series.ContentID)
	if err != nil {
		return nil, 0, 0, err
	}
	missing := pendingSeriesChildren(childCtx, seasonSources, episodeSources, seasonIDs, episodeIDs, inScope)
	children, err := localSidecarChildren(ctx, folderID, series.ContentID, seasonSources, episodeSources, childCtx, seasonIDs, episodeIDs, inScope)
	if err != nil || len(children) == 0 {
		return nil, 0, missing, err
	}

	unchanged, changed, err := s.classifyLocalSidecarChildren(ctx, folderID, children, previous)
	if err != nil || len(changed) == 0 {
		return unchanged, 0, missing, err
	}

	// Re-apply and store under the series' lock, after reading the records
	// and fingerprinting the changed children again, as for an item: another
	// scan or node may have applied the same or a newer change meanwhile.
	unlock, locked, err := s.localSidecars.LockItem(ctx, series.ContentID)
	if err != nil {
		return unchanged, 0, missing, err
	}
	if !locked {
		return unchanged, 0, missing, errLocalSidecarBusy
	}
	defer unlock()
	ctx = withHeldArtworkFence(ctx, series.ContentID)
	exists, err := s.itemExists(ctx, series.ContentID)
	if err != nil {
		return unchanged, 0, missing, err
	}
	if !exists {
		// A refresh re-anchored the series while this check waited for the
		// lock; it rewrote the seasons and episodes too.
		return unchanged, 0, missing, errLocalSidecarBusy
	}
	changedSeasonIDs, changedEpisodeIDs := localSidecarChildIDs(changed)
	if changed, err = localSidecarChildren(ctx, folderID, series.ContentID, seasonSources, episodeSources, childCtx, changedSeasonIDs, changedEpisodeIDs, inScope); err != nil {
		return unchanged, 0, missing, err
	}
	recorded, changed, err := s.classifyLocalSidecarChildren(ctx, folderID, changed, previous)
	unchanged = append(unchanged, recorded...)
	if err != nil || len(changed) == 0 {
		return unchanged, 0, missing, err
	}
	var changedSeasons []int
	var changedEpisodes []episodeResultKey
	records := make([]localSidecarRecord, 0, len(changed))
	for _, c := range changed {
		records = append(records, c.record)
		if c.record.TargetType == RefreshTargetSeason {
			changedSeasons = append(changedSeasons, c.key.seasonNumber)
		} else {
			changedEpisodes = append(changedEpisodes, c.key)
		}
	}
	if err := s.reapplyLocalSeriesChildren(ctx, folderID, series, childCtx, seasonSources, episodeSources, changedSeasons, changedEpisodes); err != nil {
		return unchanged, 0, missing, err
	}
	return unchanged, len(changed), missing, s.localSidecars.Upsert(ctx, records)
}

// pendingSeriesChildren counts the seasons and episodes in scope that the
// series' files name and that have no row yet. A level with no local source
// has none counted: nothing is checked there.
func pendingSeriesChildren(
	childCtx seriesChildLocalContext,
	seasonSources, episodeSources localSources,
	seasonIDs map[int]string,
	episodeIDs map[episodeResultKey]string,
	inScope func(dir string) bool,
) int {
	missing := 0
	if len(seasonSources) > 0 {
		for number, dirs := range childCtx.seasonDirectoryPaths {
			if seasonIDs[number] == "" && slices.ContainsFunc(dirs, inScope) {
				missing++
			}
		}
	}
	if len(episodeSources) > 0 {
		for seasonNumber, files := range childCtx.episodeFilePaths {
			for episodeNumber, paths := range files {
				if episodeIDs[episodeResultKey{seasonNumber, episodeNumber}] == "" &&
					slices.ContainsFunc(paths, func(path string) bool { return inScope(filepath.Dir(path)) }) {
					missing++
				}
			}
		}
	}
	return missing
}

func (series *localSidecarRecord) childLevelWasOff(target string) bool {
	return target == RefreshTargetSeason && strings.Contains(series.FolderDigest, noLocalSeason) ||
		target == RefreshTargetEpisode && strings.Contains(series.FolderDigest, noLocalEpisode)
}

// classifyLocalSidecarChildren compares children with their stored records.
// It returns the records to store as they are (first sight, or no sidecars)
// and the children whose local metadata must be applied.
func (s *MetadataService) classifyLocalSidecarChildren(
	ctx context.Context,
	folderID int,
	children []localSidecarChild,
	series *localSidecarRecord,
) ([]localSidecarRecord, []localSidecarChild, error) {
	stored := make(map[string]map[string]localSidecarRecord, 2)
	for _, targetType := range []string{RefreshTargetSeason, RefreshTargetEpisode} {
		var ids []string
		for _, c := range children {
			if c.record.TargetType == targetType {
				ids = append(ids, c.record.ContentID)
			}
		}
		records, err := s.localSidecars.Get(ctx, folderID, targetType, ids)
		if err != nil {
			return nil, nil, err
		}
		stored[targetType] = records
	}
	var unchanged []localSidecarRecord
	var changed []localSidecarChild
	for _, c := range children {
		previous, ok := stored[c.record.TargetType][c.record.ContentID]
		switch {
		case ok && previous.Fingerprint == c.record.Fingerprint:
		case series == nil, ok && previous.Fingerprint == "",
			!ok && (c.record.Fingerprint == emptySidecarFingerprint || series.childLevelWasOff(c.record.TargetType)):
			// First sight records only, even over a child stored before;
			// outside the lock, so only over the record read here.
			c.record.Baseline = !ok
			if ok {
				read := previous.Fingerprint
				c.record.ifFingerprint = &read
			}
			unchanged = append(unchanged, c.record)
		default:
			changed = append(changed, c)
		}
	}
	return unchanged, changed, nil
}

// localSidecarChild is a season or episode with its current fingerprint. key
// holds the season number, and for an episode its episode number.
type localSidecarChild struct {
	record localSidecarRecord
	key    episodeResultKey
}

// localSidecarChildren fingerprints the sidecars of a series' seasons and
// episodes in scope that have a content ID in seasonIDs or episodeIDs.
func localSidecarChildren(
	ctx context.Context,
	folderID int,
	seriesID string,
	seasonSources, episodeSources localSources,
	childCtx seriesChildLocalContext,
	seasonIDs map[int]string,
	episodeIDs map[episodeResultKey]string,
	inScope func(dir string) bool,
) ([]localSidecarChild, error) {
	seasons, err := localSeasonSidecarChildren(ctx, folderID, seasonSources, childCtx, seasonIDs, inScope)
	if err != nil {
		return nil, err
	}
	episodes, err := localEpisodeSidecarChildren(ctx, folderID, episodeSources, childCtx, episodeIDs, inScope)
	if err != nil {
		return nil, err
	}
	children := append(seasons, episodes...)
	for i := range children {
		children[i].record.ItemID = seriesID
	}
	return children, nil
}

// localSidecarChildIDs returns the content IDs of children by season number
// and by season and episode number.
func localSidecarChildIDs(children []localSidecarChild) (map[int]string, map[episodeResultKey]string) {
	seasonIDs, episodeIDs := make(map[int]string), make(map[episodeResultKey]string)
	for _, c := range children {
		if c.record.TargetType == RefreshTargetSeason {
			seasonIDs[c.key.seasonNumber] = c.record.ContentID
		} else {
			episodeIDs[c.key] = c.record.ContentID
		}
	}
	return seasonIDs, episodeIDs
}

// localSeasonSidecarChildren fingerprints the sidecars of a series' seasons
// with a content ID whose folders are in scope.
func localSeasonSidecarChildren(
	ctx context.Context,
	folderID int,
	sources localSources,
	childCtx seriesChildLocalContext,
	seasonIDs map[int]string,
	inScope func(dir string) bool,
) ([]localSidecarChild, error) {
	fingerprints, err := localSeasonFingerprints(ctx, sources, childCtx, func(number int) bool { return seasonIDs[number] != "" }, inScope)
	if err != nil {
		return nil, err
	}
	var children []localSidecarChild
	for number, fingerprint := range fingerprints {
		children = append(children, localSidecarChild{
			record: localSidecarRecord{FolderID: folderID, TargetType: RefreshTargetSeason, ContentID: seasonIDs[number], Fingerprint: fingerprint},
			key:    episodeResultKey{seasonNumber: number},
		})
	}
	return children, nil
}

// localSeasonFingerprints fingerprints, by season number, the sidecars of the
// seasons that want accepts and whose folders are in scope. A nil want accepts
// every season, as a match does before its seasons have content IDs.
func localSeasonFingerprints(
	ctx context.Context,
	sources localSources,
	childCtx seriesChildLocalContext,
	want func(number int) bool,
	inScope func(dir string) bool,
) (map[int]string, error) {
	if len(sources) == 0 {
		return nil, nil
	}
	seasonDirs := make(map[int][]string)
	for number, dirs := range childCtx.seasonDirectoryPaths {
		if (want == nil || want(number)) && slices.ContainsFunc(dirs, inScope) {
			seasonDirs[number] = dirs
		}
	}
	if len(seasonDirs) == 0 {
		return nil, nil
	}
	showFiles := showFilePaths(childCtx.episodeFilePaths)
	paths := make(map[int][]string)
	for _, provider := range sources {
		bySeason := provider.SeasonSidecarPaths(ctx, SeasonsRequest{
			ContentType:          matchContentTypeSeries,
			SeriesRootPaths:      childCtx.seriesRootPaths,
			SeasonDirectoryPaths: seasonDirs,
			ShowFilePaths:        showFiles,
		})
		for number, sidecars := range bySeason {
			found, err := sidecars.tracked()
			if err != nil {
				return nil, fmt.Errorf("%s season %d: %w", provider.Slug(), number, err)
			}
			paths[number] = append(paths[number], found...)
		}
	}
	fingerprints := make(map[int]string, len(seasonDirs))
	for number := range seasonDirs {
		fingerprint, err := localSidecarFingerprint(paths[number])
		if err != nil {
			return nil, err
		}
		fingerprints[number] = fingerprint
	}
	return fingerprints, nil
}

// localEpisodeSidecarChildren fingerprints the sidecars of a series' episodes
// with a content ID whose files are in scope.
func localEpisodeSidecarChildren(
	ctx context.Context,
	folderID int,
	sources localSources,
	childCtx seriesChildLocalContext,
	episodeIDs map[episodeResultKey]string,
	inScope func(dir string) bool,
) ([]localSidecarChild, error) {
	fingerprints, err := localEpisodeFingerprints(ctx, sources, childCtx, func(key episodeResultKey) bool { return episodeIDs[key] != "" }, inScope)
	if err != nil {
		return nil, err
	}
	var children []localSidecarChild
	for key, fingerprint := range fingerprints {
		children = append(children, localSidecarChild{
			record: localSidecarRecord{FolderID: folderID, TargetType: RefreshTargetEpisode, ContentID: episodeIDs[key], Fingerprint: fingerprint},
			key:    key,
		})
	}
	return children, nil
}

// localEpisodeFingerprints fingerprints, by season and episode number, the
// sidecars of the episodes that want accepts and whose files are in scope. A
// nil want accepts every episode.
func localEpisodeFingerprints(
	ctx context.Context,
	sources localSources,
	childCtx seriesChildLocalContext,
	want func(key episodeResultKey) bool,
	inScope func(dir string) bool,
) (map[episodeResultKey]string, error) {
	if len(sources) == 0 {
		return nil, nil
	}
	showFiles := showFilePaths(childCtx.episodeFilePaths)
	fingerprints := make(map[episodeResultKey]string)
	for seasonNumber, files := range childCtx.episodeFilePaths {
		episodeFiles := make(map[int][]string)
		for episodeNumber, paths := range files {
			if (want == nil || want(episodeResultKey{seasonNumber, episodeNumber})) &&
				slices.ContainsFunc(paths, func(path string) bool { return inScope(filepath.Dir(path)) }) {
				episodeFiles[episodeNumber] = paths
			}
		}
		if len(episodeFiles) == 0 {
			continue
		}
		paths := make(map[int][]string)
		for _, provider := range sources {
			byEpisode := provider.EpisodeSidecarPaths(ctx, EpisodesRequest{
				SeasonNumber:     seasonNumber,
				SeriesRootPaths:  childCtx.seriesRootPaths,
				EpisodeFilePaths: episodeFiles,
				ShowFilePaths:    showFiles,
			})
			for number, sidecars := range byEpisode {
				found, err := sidecars.tracked()
				if err != nil {
					return nil, fmt.Errorf("%s episode %dx%d: %w", provider.Slug(), seasonNumber, number, err)
				}
				paths[number] = append(paths[number], found...)
			}
		}
		for episodeNumber := range episodeFiles {
			fingerprint, err := localSidecarFingerprint(paths[episodeNumber])
			if err != nil {
				return nil, err
			}
			fingerprints[episodeResultKey{seasonNumber, episodeNumber}] = fingerprint
		}
	}
	return fingerprints, nil
}

// localItemRequests builds the metadata and image requests a refresh would
// send the local provider for an item in a library. It fails when the item's
// files cannot be loaded, so a database error never reads as an item without
// sidecars.
func (s *MetadataService) localItemRequests(ctx context.Context, item *models.MediaItem, folderID int) (MetadataRequest, ImageRequest, error) {
	localCtx, err := s.loadLocalProviderContext(ctx, item.ContentID, folderID)
	if err != nil {
		return MetadataRequest{}, ImageRequest{}, err
	}
	if localCtx.representativeFilePath == "" {
		return MetadataRequest{}, ImageRequest{}, fmt.Errorf("no files of %s in library %d", item.ContentID, folderID)
	}
	// Only a re-apply needs the library's language for an item without one.
	language := strings.TrimSpace(item.DefaultMetadataLanguage)
	ids := canonicalIdentityProviderIDs(storedIdentityProviderIDs(item))
	req := MetadataRequest{
		ProviderIDs:               ids,
		ContentType:               item.Type,
		Language:                  language,
		FilePath:                  localCtx.filePath,
		RepresentativeFilePath:    localCtx.representativeFilePath,
		ObservedRootPath:          localCtx.observedRootPath,
		AllGroupFilePaths:         localCtx.allGroupFilePaths,
		PrimarySidecarSearchPaths: localCtx.primarySidecarSearchPaths,
	}
	imageReq := ImageRequest{
		ProviderIDs:               ids,
		ContentType:               item.Type,
		Language:                  language,
		RepresentativeFilePath:    localCtx.representativeFilePath,
		AllGroupFilePaths:         localCtx.allGroupFilePaths,
		PrimarySidecarSearchPaths: localCtx.primarySidecarSearchPaths,
	}
	return req, imageReq, nil
}

// loadSeriesChildLocalContext is seriesChildLocalContextForContent that fails
// when the series' files cannot be read.
func (s *MetadataService) loadSeriesChildLocalContext(ctx context.Context, seriesID string, folderID int) (seriesChildLocalContext, error) {
	localCtx, err := s.loadLocalProviderContext(ctx, seriesID, folderID)
	if err != nil {
		return seriesChildLocalContext{}, err
	}
	roots, err := s.configuredNamingRootsForContent(ctx, seriesID, folderID)
	if err != nil {
		return seriesChildLocalContext{}, err
	}
	return buildSeriesChildLocalContext(localCtx.primarySidecarSearchPaths, localCtx.allGroupFilePaths, roots...), nil
}

// localItemLanguage is the language an item's local metadata is written in:
// the item's own, or its library's for an item that has none. Unlike
// resolveFolderLanguage it fails when the library cannot be read, so English
// is never written for a library in another language.
func (s *MetadataService) localItemLanguage(ctx context.Context, item *models.MediaItem, folderID int) (string, error) {
	if language := strings.TrimSpace(item.DefaultMetadataLanguage); language != "" {
		return language, nil
	}
	if folderID <= 0 || s.folderRepo == nil {
		return "en", nil
	}
	folder, err := s.folderRepo.GetByID(ctx, folderID)
	if err != nil {
		return "", fmt.Errorf("loading library %d: %w", folderID, err)
	}
	if language := strings.TrimSpace(folder.MetadataLanguage); language != "" {
		return language, nil
	}
	return "en", nil
}

// itemExists reports whether an item is still cataloged under contentID.
func (s *MetadataService) itemExists(ctx context.Context, contentID string) (bool, error) {
	_, err := s.itemRepo.GetByID(ctx, contentID)
	if errors.Is(err, catalog.ErrItemNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("loading item %s: %w", contentID, err)
	}
	return true, nil
}

// localMediaReachable reports whether one of an item's media files and every
// folder its files and sidecars sit in can be read. An item spread over
// several roots waits until all of them are reachable: a sidecar on an
// offline root cannot be told from a removed one.
func localMediaReachable(content localSidecarContent) bool {
	for _, path := range append([]string{content.File}, content.Dirs...) {
		if _, err := fspath.Stat(path); err != nil {
			return false
		}
	}
	return true
}

// localDeclaredProviderIDs returns the provider IDs the local files declare
// for an item.
func (s *MetadataService) localDeclaredProviderIDs(ctx context.Context, providers localSources, req MetadataRequest) (map[string]string, error) {
	declared := map[string]string{}
	for _, provider := range providers {
		mp, ok := provider.(MetadataProvider)
		if !ok {
			continue
		}
		result, err := mp.GetMetadata(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", provider.Slug(), err)
		}
		addDeclaredProviderIDs(declared, localResultProviderIDs(ctx, provider, req, result))
	}
	return declared, nil
}

// localResultProviderIDs returns the provider IDs a local provider's files
// declare, given its GetMetadata result. A URL-only NFO carries no metadata
// but still names its title, and a refresh reads its IDs as identity hints,
// so they are read the same way here.
func localResultProviderIDs(ctx context.Context, provider Provider, req MetadataRequest, result *MetadataResult) map[string]string {
	if result != nil && result.HasMetadata {
		return result.ProviderIDs
	}
	hinter, ok := provider.(IdentityHintProvider)
	if !ok {
		return nil
	}
	return hinter.IdentityHints(ctx, SearchQuery{
		ContentType:               req.ContentType,
		FilePath:                  req.FilePath,
		RepresentativeFilePath:    req.RepresentativeFilePath,
		AllGroupFilePaths:         req.AllGroupFilePaths,
		PrimarySidecarSearchPaths: req.PrimarySidecarSearchPaths,
	})
}

// addDeclaredProviderIDs adds the valid identity IDs in ids that declared
// does not hold yet; the first local provider wins a key.
func addDeclaredProviderIDs(declared, ids map[string]string) {
	for key, value := range canonicalIdentityProviderIDs(ids) {
		if _, ok := declared[key]; !ok {
			declared[key] = value
		}
	}
}

// libraryHasLocalSidecarProviders reports whether any content level of a
// library takes local metadata. A mixed library has every level.
func (s *MetadataService) libraryHasLocalSidecarProviders(ctx context.Context, folderID int) (bool, error) {
	for _, level := range ContentLevelsForLibraryType("mixed") {
		sources, err := s.localSidecarProviders(ctx, folderID, level)
		if err != nil {
			return false, err
		}
		if len(sources) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// localSources are the enabled local providers in a library's chain for one
// content level. The chain runs them ahead of every remote provider (the
// pinned local tier), so their files always lead the level.
type localSources []localSidecarSource

// tracked returns the sidecar files change detection follows. An NFO that
// may apply but cannot be read fails it.
func (l LocalSidecars) tracked() ([]string, error) {
	if l.MetadataErr != nil {
		return nil, l.MetadataErr
	}
	return append(slices.Clone(l.Metadata), l.Artwork...), nil
}

// localSidecarProviders returns a content level's local sources. A chain that
// cannot be resolved is an error, not a level without local providers, so
// nothing is recorded for it.
func (s *MetadataService) localSidecarProviders(ctx context.Context, folderID int, level string) (localSources, error) {
	chain, err := s.resolveChainCached(ctx, folderID, level)
	if err != nil {
		return nil, fmt.Errorf("resolving %s provider chain of library %d: %w", level, folderID, err)
	}
	return localSourcesInChain(chain), nil
}

func localSourcesInChain(chain []Provider) localSources {
	var sources localSources
	for _, provider := range chain {
		if source, ok := provider.(localSidecarSource); ok {
			sources = append(sources, source)
		}
	}
	return sources
}

// localSidecarFingerprint hashes the path, size and modification time of each
// file in paths. A file that no longer exists counts as absent; any other
// error is returned, so an unreadable mount never reads as removed files.
func localSidecarFingerprint(paths []string) (string, error) {
	entries := make([]string, 0, len(paths))
	for _, path := range compactUniqueFilePaths(paths) {
		info, err := fspath.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("reading local sidecar %s: %w", path, err)
		}
		entries = append(entries, sidecarEntryKey(path, info.Size(), info.ModTime().UnixNano()))
	}
	return hashSidecarEntries(entries), nil
}

func sidecarEntryKey(name string, size, modTime int64) string {
	return name + "\x00" + strconv.FormatInt(size, 10) + "\x00" + strconv.FormatInt(modTime, 10)
}

func hashSidecarEntries(entries []string) string {
	entries = slices.Clone(entries)
	slices.Sort(entries)
	entries = slices.Compact(entries)
	sum := sha256.Sum256([]byte(strings.Join(entries, "\n")))
	return hex.EncodeToString(sum[:])
}
