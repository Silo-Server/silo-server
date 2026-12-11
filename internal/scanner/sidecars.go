package scanner

import (
	"container/list"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

type walkListingsKey struct{}

// walkListingsMaxEntries and walkListingsMaxBytes bound how many ReadDir
// entries one video scan retains for subtitle, theme, and symlink-rerun reuse.
// Directories past the cap are evicted least-recently-used, and a single
// directory larger than one quarter of either cap is skipped so one bloated
// directory cannot exhaust heap or flush the rest of the cache; any miss falls
// back to reading from disk.
const (
	walkListingsMaxEntries = 131072
	walkListingsMaxBytes   = 16 << 20
	walkListingsDirBytes   = 64
	walkListingsEntryBytes = 128
)

type walkListingItem struct {
	dir        string
	physical   string
	entries    []os.DirEntry
	entryCount int
	byteSize   int
}

// walkListings retains bounded directory listings of a video scan for its
// subtitle, theme, and symlink-rerun discovery. File scans, evicted entries,
// and directories the walk skipped read directly from disk. Safe for
// concurrent use by parallel walk workers and file workers.
type walkListings struct {
	mu           sync.Mutex
	maxEntries   int
	maxBytes     int
	totalEntries int
	totalBytes   int
	items        map[string]*list.Element
	recent       *list.List
}

func newWalkListings() *walkListings {
	return newBoundedWalkListings(walkListingsMaxEntries, walkListingsMaxBytes)
}

func newBoundedWalkListings(maxEntries, maxBytes int) *walkListings {
	return &walkListings{
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		items:      make(map[string]*list.Element),
		recent:     list.New(),
	}
}

func walkListingCost(dir, physical string, entries []os.DirEntry) (entryCount, byteSize int) {
	// Charge empty directories one entry slot and base overhead so many empty
	// directories are bounded by both caps.
	entryCount = max(len(entries), 1)
	byteSize = walkListingsDirBytes + len(dir) + len(physical)
	for _, entry := range entries {
		byteSize += walkListingsEntryBytes + len(entry.Name())
	}
	return entryCount, byteSize
}

func scanWalkListings(ctx context.Context) *walkListings {
	if ctx == nil {
		return nil
	}
	listings, _ := ctx.Value(walkListingsKey{}).(*walkListings)
	return listings
}

func (l *walkListings) get(dir string) ([]os.DirEntry, bool) {
	return l.getPhysical(dir, "")
}

// getPhysical returns a cached listing for dir, requiring it to match physical
// when physical is non-empty so a retargeted symlink during a rerun does not
// reuse the old target's entries.
func (l *walkListings) getPhysical(dir, physical string) ([]os.DirEntry, bool) {
	if l == nil {
		return nil, false
	}
	l.mu.Lock()
	elem, ok := l.items[dir]
	if !ok {
		l.mu.Unlock()
		return nil, false
	}
	item, ok := elem.Value.(*walkListingItem)
	if !ok || (physical != "" && item.physical != physical) {
		l.mu.Unlock()
		return nil, false
	}
	l.recent.MoveToFront(elem)
	entries := item.entries
	l.mu.Unlock()
	return entries, true
}

func (l *walkListings) set(dir string, entries []os.DirEntry) {
	l.setPhysical(dir, "", entries)
}

func (l *walkListings) setPhysical(dir, physical string, entries []os.DirEntry) {
	if l == nil || l.maxEntries <= 0 || l.maxBytes <= 0 {
		return
	}
	entryCount, byteSize := walkListingCost(dir, physical, entries)
	maxSingleEntries := l.maxEntries
	if maxSingleEntries >= 4 {
		maxSingleEntries /= 4
	}
	maxSingleBytes := l.maxBytes
	if maxSingleBytes >= 4 {
		maxSingleBytes /= 4
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if entryCount > maxSingleEntries || byteSize > maxSingleBytes {
		if existing, ok := l.items[dir]; ok {
			l.removeLocked(existing)
		}
		return
	}

	if existing, ok := l.items[dir]; ok {
		item, ok := existing.Value.(*walkListingItem)
		if !ok {
			l.removeLocked(existing)
		} else {
			l.totalEntries += entryCount - item.entryCount
			l.totalBytes += byteSize - item.byteSize
			item.physical = physical
			item.entries = entries
			item.entryCount = entryCount
			item.byteSize = byteSize
			l.recent.MoveToFront(existing)
		}
	}
	if _, exists := l.items[dir]; !exists {
		item := &walkListingItem{
			dir:        dir,
			physical:   physical,
			entries:    entries,
			entryCount: entryCount,
			byteSize:   byteSize,
		}
		l.items[dir] = l.recent.PushFront(item)
		l.totalEntries += entryCount
		l.totalBytes += byteSize
	}

	for (l.totalEntries > l.maxEntries || l.totalBytes > l.maxBytes) && l.recent.Len() > 0 {
		l.removeLocked(l.recent.Back())
	}
}

func (l *walkListings) removeLocked(elem *list.Element) {
	item, ok := l.recent.Remove(elem).(*walkListingItem)
	if !ok {
		return
	}
	delete(l.items, item.dir)
	l.totalEntries -= item.entryCount
	l.totalBytes -= item.byteSize
}

func (l *walkListings) read(dir string) ([]os.DirEntry, error) {
	if entries, ok := l.get(dir); ok {
		return entries, nil
	}
	return fspath.ReadDir(dir)
}

// readAndRemember caches directory listings read during the walk and theme pass.
func (l *walkListings) readAndRemember(dir string) ([]os.DirEntry, error) {
	if entries, ok := l.get(dir); ok {
		return entries, nil
	}
	entries, err := fspath.ReadDir(dir)
	if err == nil && l != nil {
		l.set(dir, entries)
	}
	return entries, err
}

// localMetadataSidecarExtensions are the files the builtin NFO provider reads
// beside media: .nfo documents and sidecar artwork. It must cover every
// extension internal/metadata/nfo reads (TestSidecarExtensionsCoverNFOReads).
var localMetadataSidecarExtensions = strings.Fields(".nfo .jpg .jpeg .png .webp .tbn .gif")

// IsLocalMetadataSidecar reports whether path names a local metadata sidecar:
// an .nfo document or sidecar artwork next to media.
func IsLocalMetadataSidecar(path string) bool {
	return slices.Contains(localMetadataSidecarExtensions, strings.ToLower(filepath.Ext(path)))
}

// SidecarListing maps each directory a video scan read to the names of the
// local metadata sidecars in it. A directory without sidecars maps to an empty
// slice; a directory the scan did not read is absent. It comes from the
// directory listings the walk already reads, so it costs the scan no extra
// filesystem call; metadata compares it with what it last applied to notice
// an edited NFO or replaced poster.
type SidecarListing map[string][]string

// record adds the sidecars among a directory's entries.
func (l SidecarListing) record(dir string, entries []os.DirEntry) {
	names := make([]string, 0)
	for _, entry := range entries {
		if !entry.IsDir() && IsLocalMetadataSidecar(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	l[dir] = names
}

// merge adds other's directories to l.
func (l SidecarListing) merge(other SidecarListing) {
	for dir, names := range other {
		l[dir] = names
	}
}

// ReadSidecarListing lists the local metadata sidecars in each of dirs the way
// a scan does. A directory that cannot be read is left out.
func ReadSidecarListing(dirs []string) SidecarListing {
	listing := make(SidecarListing, len(dirs))
	for _, dir := range dirs {
		entries, err := fspath.ReadDir(dir)
		if err != nil {
			continue
		}
		listing.record(dir, entries)
	}
	return listing
}
