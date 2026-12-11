package scanner

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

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

// walkListings collects what a video walk records of each directory it
// reads; nil records nothing.
type walkListings struct {
	metadata  SidecarListing
	trickplay TrickplaySidecarListing
}

func (l *walkListings) record(dir string, entries []os.DirEntry) {
	if l == nil {
		return
	}
	l.metadata.record(dir, entries)
	l.trickplay.record(dir, entries)
}

// into stores the listings on a scan result.
func (l *walkListings) into(result *ScanResult) {
	if l == nil {
		return
	}
	result.Sidecars, result.TrickplaySidecars = l.metadata, l.trickplay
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
