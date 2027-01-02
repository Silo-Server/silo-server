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
	"github.com/Silo-Server/silo-server/internal/scanignore"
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
	// lacks holds what each directory was last listed without. It outlives
	// eviction, so on a library larger than the cache the subtitle lookups and
	// the theme pass don't list nearly every directory again.
	lacks map[string]listingLacks
	// offline holds the directories the scan must not touch
	// (ScanResult.OfflineDirs). Listing the one above must not look them up.
	offline []string
}

// leaveOut adds directories that listings must not look up.
func (l *walkListings) leaveOut(dirs ...string) {
	if l == nil || len(dirs) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.offline = append(l.offline, dirs...)
}

func (l *walkListings) offlineIn(dir string) []string {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return offlineIn(l.offline, dir)
}

// offlineIn returns the names of the offline directories directly below any of
// dirs, which are paths of one directory.
func offlineIn(offline []string, dirs ...string) []string {
	var names []string
	for _, path := range offline {
		if slices.Contains(dirs, filepath.Dir(path)) {
			names = append(names, filepath.Base(path))
		}
	}
	return names
}

// listingLacks says what a directory's listing held nothing of.
type listingLacks uint8

const (
	lacksThemes    listingLacks = 1 << iota // theme files and theme-music folders
	lacksSubtitles                          // subtitle files and subtitle folders
)

func newWalkListings() *walkListings {
	return newBoundedWalkListings(walkListingsMaxEntries, walkListingsMaxBytes)
}

func newBoundedWalkListings(maxEntries, maxBytes int) *walkListings {
	return &walkListings{
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		items:      make(map[string]*list.Element),
		recent:     list.New(),
		lacks:      make(map[string]listingLacks),
	}
}

// release drops everything recorded once the scan is over. Pooled database
// connections can keep the scan's context, and so this value, long after it.
func (l *walkListings) release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.items = make(map[string]*list.Element)
	l.recent = list.New()
	l.lacks = make(map[string]listingLacks)
	l.totalEntries, l.totalBytes = 0, 0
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

	var lacks listingLacks
	if !slices.ContainsFunc(entries, isThemeEntry) {
		lacks |= lacksThemes
	}
	if !slices.ContainsFunc(entries, isSubtitleEntry) {
		lacks |= lacksSubtitles
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if lacks == 0 {
		delete(l.lacks, dir)
	} else {
		l.lacks[dir] = lacks
	}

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

// listedWithoutTheme reports whether dir's last listing held nothing the theme
// pass looks for.
func (l *walkListings) listedWithoutTheme(dir string) bool {
	return l.listedWithout(dir, lacksThemes)
}

// listedWithout reports whether dir's last listing held nothing of what.
func (l *walkListings) listedWithout(dir string, what listingLacks) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lacks[dir]&what != 0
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
	return fspath.ReadDirAround(dir, l.offlineIn(dir))
}

// readAndRemember caches directory listings read during the walk and theme pass.
func (l *walkListings) readAndRemember(dir string) ([]os.DirEntry, error) {
	if entries, ok := l.get(dir); ok {
		return entries, nil
	}
	entries, err := fspath.ReadDirAround(dir, l.offlineIn(dir))
	if err == nil && l != nil {
		l.set(dir, entries)
	}
	return entries, err
}

// readAncestor is readAndRemember for a directory whose ignore files are all
// the caller needs. Of a large directory it returns nothing else
// (scanignore.ListAncestor), and doesn't remember that as its listing.
func (l *walkListings) readAncestor(dir string) ([]os.DirEntry, error) {
	if entries, ok := l.get(dir); ok {
		return entries, nil
	}
	entries, complete, err := scanignore.ListAncestor(dir, l.offlineIn(dir)...)
	if err == nil && complete {
		l.set(dir, entries)
	}
	return entries, err
}

// localMetadataSidecarExtensions are the files the builtin NFO provider reads
// beside media: .nfo documents and sidecar artwork. It must cover every
// extension internal/metadata/nfo reads (TestSidecarExtensionsCoverNFOReads).
var localMetadataSidecarExtensions = strings.Fields(".nfo .jpg .jpeg .png .webp .tbn .gif")

// IsLocalMetadataSidecar reports whether path names a local metadata sidecar:
// an .nfo document or sidecar artwork next to media. A hidden file
// (SkippedFileName) is never one.
func IsLocalMetadataSidecar(path string) bool {
	return slices.Contains(localMetadataSidecarExtensions, strings.ToLower(filepath.Ext(path))) && !SkippedFileName(path)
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

// TrickplaySidecarListing maps each directory a video scan read to the names
// of the seek-preview sidecars in it: Jellyfin .trickplay folders and
// Emby/Roku .bif files, plus video names when a BIF needs an owner. A
// directory without any maps to an empty slice. Like SidecarListing it comes
// from listings the walk already reads.
type TrickplaySidecarListing map[string][]string

// record adds the seek-preview sidecars among a directory's entries.
func (l TrickplaySidecarListing) record(dir string, entries []os.DirEntry) {
	names := make([]string, 0)
	hasBIF := false
	for _, entry := range entries {
		name := entry.Name()
		bif := strings.HasSuffix(name, ".bif")
		if bif || strings.HasSuffix(name, ".trickplay") {
			names = append(names, name)
			hasBIF = hasBIF || bif
		}
	}
	// A numeric suffix may be part of a sibling video's name.
	if hasBIF {
		for _, entry := range entries {
			if !entry.IsDir() && SupportsVideoFile(entry.Name()) {
				names = append(names, entry.Name())
			}
		}
	}
	l[dir] = names
}

// IsTrickplaySidecarFile reports whether path names an Emby/Roku BIF
// seek-preview file or its journal.
func IsTrickplaySidecarFile(path string) bool {
	return strings.HasSuffix(path, ".bif") || strings.HasSuffix(path, ".bif.meta")
}

// TrickplaySidecarOwner returns the directory of the videos a seek-preview
// sidecar sits beside, for a path that is a Jellyfin .trickplay folder or
// lies inside one (a resolution folder, a sheet, a journal), or a BIF file or
// its journal. A change there is a change beside those videos, so a scan of
// that directory is the one that sees it.
func TrickplaySidecarOwner(path string) (string, bool) {
	p := filepath.Clean(path)
	for range 3 {
		parent := filepath.Dir(p)
		if strings.HasSuffix(filepath.Base(p), ".trickplay") {
			return parent, true
		}
		if parent == p {
			break
		}
		p = parent
	}
	if IsTrickplaySidecarFile(path) {
		return filepath.Dir(filepath.Clean(path)), true
	}
	return "", false
}

// walkSidecars collects what a walk records of each directory it reads; nil
// records nothing. A video walk records metadata and trickplay, an ebook walk
// only bookInfo, the info files its ignore rules let through.
type walkSidecars struct {
	metadata  SidecarListing
	trickplay TrickplaySidecarListing
	bookInfo  bookInfoListing
	// offline lists links and other aliases of an offline directory that the
	// walk left unread.
	offline []string
}

func newWalkSidecars() *walkSidecars {
	return &walkSidecars{metadata: make(SidecarListing), trickplay: make(TrickplaySidecarListing), bookInfo: make(bookInfoListing)}
}

func (l *walkSidecars) record(dir string, entries []os.DirEntry) {
	if l == nil {
		return
	}
	l.metadata.record(dir, entries)
	l.trickplay.record(dir, entries)
}

// into stores the listings on a scan result.
func (l *walkSidecars) into(result *ScanResult) {
	if l == nil {
		return
	}
	result.Sidecars, result.TrickplaySidecars = l.metadata, l.trickplay
	result.offlinePaths = append(result.offlinePaths, l.offline...)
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
