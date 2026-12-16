package nfo

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/metadata"
)

// Numbered backdrops follow Jellyfin's LocalImageProvider: each family is
// tried from 1 to maxNumberedBackdrop and stops after maxBackdropGap numbers in
// a row are missing. Kodi spells extra fanart without the dash (fanart1.jpg),
// so a number counts as present under either spelling.
var numberedBackdropFamilies = [][]string{
	{"fanart-%d", "fanart%d"},
	{"background-%d"},
	{"art-%d"},
	{"backdrop%d"},
}

const (
	maxNumberedBackdrop = 20
	maxBackdropGap      = 3
)

// findBackdropHits returns the item's backdrops in display order, at most
// metadata.MaxItemBackdrops, each with its name tier. The first is the primary
// backdrop, found by the same precedence findItemArtworkHit uses: the media
// file's "-fanart" sidecar, then fanart, backdrop, background and art, each at
// the index of the suffix or name that matched. The numbered families follow,
// then the images in extrafanart/, sorted by name, while room remains, one tier
// past every name; images past the cap are never checked.
func (f *sidecarFinder) findBackdropHits(contentType string, searchDirs, mediaFiles []string) []artworkHit {
	var hits []artworkHit
	seen := make(map[string]bool)
	add := func(source string, tier int) bool {
		if source == "" {
			return false
		}
		if !seen[source] && len(hits) < metadata.MaxItemBackdrops {
			seen[source] = true
			hits = append(hits, artworkHit{source: source, tier: tier})
		}
		return true
	}

	// A full list takes no more names: a file that could not join it could
	// only add a fault that leaves the slot unknown.
	full := func() bool { return len(hits) >= metadata.MaxItemBackdrops }

	suffixes, names := itemArtworkNames(contentType, metadata.ImageBackdrop)
	extraTier := len(suffixes) + len(names)
	for tier, suffix := range suffixes {
		for _, mediaFile := range mediaFiles {
			if full() {
				return hits
			}
			add(f.find(filepath.Dir(mediaFile), mediaBasename(mediaFile)+suffix), tier)
		}
	}
	for index, name := range names {
		for _, dir := range searchDirs {
			if full() {
				return hits
			}
			add(f.find(dir, name), len(suffixes)+index)
		}
	}
	for _, dir := range searchDirs {
		for _, family := range numberedBackdropFamilies {
			missing := 0
			for n := 1; n <= maxNumberedBackdrop && missing < maxBackdropGap; n++ {
				if full() {
					return hits
				}
				found := false
				for _, pattern := range family {
					if add(f.find(dir, fmt.Sprintf(pattern, n)), extraTier) {
						found = true
						break
					}
				}
				if found {
					missing = 0
				} else {
					missing++
				}
			}
		}
		if room := metadata.MaxItemBackdrops - len(hits); room > 0 {
			for _, source := range f.extraFanart(dir, room) {
				add(source, extraTier)
			}
		}
	}
	return hits
}

// extraFanart returns up to limit visible, usable images in dir's extrafanart folder,
// sorted by name ignoring case. It stops checking files once it has limit, so a
// large folder on a network share is not checked file by file.
func (f *sidecarFinder) extraFanart(dir string, limit int) []string {
	if limit <= 0 {
		return nil
	}
	folders := []string{metadata.ExtraFanartFolder}
	if listing := f.listing(dir); listing != nil {
		folders = listing[metadata.ExtraFanartFolder]
	}
	var sources []string
	for _, folder := range folders {
		entries := f.listing(filepath.Join(dir, folder))
		names := make([]string, 0, len(entries))
		for lower := range entries {
			if strings.HasPrefix(lower, ".") {
				continue
			}
			if slices.Contains(localArtworkExtensions, strings.ToLower(filepath.Ext(lower))) {
				names = append(names, lower)
			}
		}
		slices.Sort(names)
		for _, lower := range names {
			for _, entry := range entries[lower] {
				if source := f.usableSource(filepath.Join(dir, folder, entry)); source != "" {
					sources = append(sources, source)
					if len(sources) >= limit {
						return sources
					}
				}
			}
		}
	}
	return sources
}
