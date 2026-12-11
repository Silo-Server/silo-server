package scanner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

type walkListingsKey struct{}

// walkListings retains the listings of a video scan for its subtitle and
// theme discovery. File scans and directories the walk skipped read directly.
// Safe for concurrent use by parallel walk workers and file workers.
type walkListings struct {
	mu      sync.RWMutex
	entries map[string][]os.DirEntry
}

func newWalkListings() *walkListings {
	return &walkListings{entries: make(map[string][]os.DirEntry)}
}

func scanWalkListings(ctx context.Context) *walkListings {
	if ctx == nil {
		return nil
	}
	listings, _ := ctx.Value(walkListingsKey{}).(*walkListings)
	return listings
}

func (l *walkListings) get(dir string) ([]os.DirEntry, bool) {
	if l == nil {
		return nil, false
	}
	l.mu.RLock()
	entries, ok := l.entries[dir]
	l.mu.RUnlock()
	return entries, ok
}

func (l *walkListings) set(dir string, entries []os.DirEntry) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.entries[dir] = entries
	l.mu.Unlock()
}

func (l *walkListings) read(dir string) ([]os.DirEntry, error) {
	if entries, ok := l.get(dir); ok {
		return entries, nil
	}
	return fspath.ReadDir(dir)
}

// readAndRemember caches directory listings read during the walk and theme pass.
func (l *walkListings) readAndRemember(dir string) ([]os.DirEntry, error) {
	entries, err := l.read(dir)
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
