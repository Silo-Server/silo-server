package scanner

import (
	"container/list"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/naming"
)

// subtitleExtensions lists the recognized external subtitle file extensions.
// External bitmap subtitles are left out: playback serves no external bitmap
// sidecar and cannot burn one in, so they would be tracks that never load.
// That means .sup, and a VobSub .sub, which is told apart from a text .sub by
// the .idx beside it (see newExternalSubtitleDirListing).
var subtitleExtensions = map[string]bool{
	".srt": true,
	".vtt": true,
	".ass": true,
	".ssa": true,
	".sub": true,
}

// subtitleDirLabels are the normalized names (normalizeScannerDirLabel) of the
// folders beside a video that releases put its subtitles in. A movie walk
// skips them as media folders.
var subtitleDirLabels = map[string]bool{
	"subs":      true,
	"subtitles": true,
}

// IsSubtitleSidecar reports whether path names a file subtitle discovery
// reads: a text subtitle, or a VobSub .idx, which decides whether the .sub
// beside it is read. A hidden file (SkippedFileName) is never one.
func IsSubtitleSidecar(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return (subtitleExtensions[ext] || ext == ".idx") && !SkippedFileName(path)
}

// isSubtitleEntry reports whether Detect would look at entry in a video's
// folder; a folder without one holds no subtitles for its videos.
func isSubtitleEntry(entry os.DirEntry) bool {
	if entry.IsDir() {
		return !SkippedDirName(entry.Name()) && subtitleDirLabels[normalizeScannerDirLabel(entry.Name())]
	}
	return IsSubtitleSidecar(entry.Name())
}

// SubtitleFolderOwner returns the directory whose videos read the subtitles
// in dir: the one holding dir when dir is a Subs/ or Subtitles/ folder, or
// the one holding that folder when dir is inside it (Subs/<video>/). ok is
// false for any other directory.
func SubtitleFolderOwner(dir string) (string, bool) {
	parent := filepath.Dir(dir)
	if subtitleDirLabels[normalizeScannerDirLabel(filepath.Base(dir))] {
		return parent, true
	}
	if subtitleDirLabels[normalizeScannerDirLabel(filepath.Base(parent))] {
		return filepath.Dir(parent), true
	}
	return "", false
}

// externalSubtitleDirCacheSize is how many directory listings a scan keeps.
// A scan processes files in walk order, so a video's lookups stay in its own
// directory, the subtitle folders under it and, after a subfolder, the
// directories above it. A few hundred listings cover that; keeping every
// directory of a large library for the whole scan does not help.
const externalSubtitleDirCacheSize = 512

// externalSubtitleDirCache keeps the listings of the directories a scan read
// most recently. Every video in a directory reads the same listings, so a
// season of episodes costs one read of the season folder and of each subtitle
// folder in it. A directory that has dropped out is read again when asked for.
type externalSubtitleDirCache struct {
	walk       *walkListings
	folderType string
	size       int

	mu   sync.Mutex
	dirs map[string]*list.Element
	// recent holds an externalSubtitleDirEntry per cached directory, the most
	// recently used first.
	recent *list.List
}

type externalSubtitleDirEntry struct {
	dir     string
	listing externalSubtitleDirListing
}

type externalSubtitleDirListing struct {
	candidates []externalSubtitleCandidate
	// videos holds the base names, without extension, of the video files.
	videos []string
	// features counts, in a movie library, the videos a movie scan keeps as
	// the folder's own title: not samples and not extras named with a suffix.
	features     int
	subtitleDirs []string
	childDirs    []string
	err          error
}

type externalSubtitleCandidate struct {
	name string
	base string
	ext  string
}

func newExternalSubtitleDirCache(folderType string) *externalSubtitleDirCache {
	return &externalSubtitleDirCache{
		folderType: folderType,
		size:       externalSubtitleDirCacheSize,
		dirs:       make(map[string]*list.Element),
		recent:     list.New(),
	}
}

// cached returns the listing held for dir and marks it as just used. The
// caller holds c.mu.
func (c *externalSubtitleDirCache) cached(dir string) (externalSubtitleDirListing, bool) {
	element, ok := c.dirs[dir]
	if !ok {
		return externalSubtitleDirListing{}, false
	}
	entry, ok := element.Value.(externalSubtitleDirEntry)
	if !ok {
		return externalSubtitleDirListing{}, false
	}
	c.recent.MoveToFront(element)
	return entry.listing, true
}

func (c *externalSubtitleDirCache) listing(dir string) (externalSubtitleDirListing, error) {
	c.mu.Lock()
	listing, ok := c.cached(dir)
	c.mu.Unlock()
	if !ok {
		entries, err := c.walk.read(dir)
		listing = newExternalSubtitleDirListing(dir, entries, librarykind.IsMovie(c.folderType))
		listing.err = err
		c.mu.Lock()
		if existing, found := c.cached(dir); found {
			listing = existing
		} else {
			c.dirs[dir] = c.recent.PushFront(externalSubtitleDirEntry{dir: dir, listing: listing})
			for c.recent.Len() > c.size {
				oldest := c.recent.Back()
				if entry, ok := oldest.Value.(externalSubtitleDirEntry); ok {
					delete(c.dirs, entry.dir)
				}
				c.recent.Remove(oldest)
			}
		}
		c.mu.Unlock()
	}
	if listing.err != nil {
		return listing, fmt.Errorf("subtitles: read dir %s: %w", dir, listing.err)
	}
	return listing, nil
}

// Detect finds the sidecar subtitles of the video at mediaFilePath:
//
//   - files beside it named for it ("Movie.en.srt", "movie.EN.srt");
//   - in a Subs/ or Subtitles/ folder beside it, files named for it, and
//     every file in a folder named for it ("Subs/Episode/2_English.srt");
//   - in a movie library, the other files in that folder when they name only
//     a language or flags ("Subs/English.srt") and the video is the folder's
//     only feature. Several features (versions, parts, a mixed folder) or a
//     season folder of episodes leave such a file without an owner.
//
// The language and flags come from the name, as ParseSubtitleSuffix reads
// them. When a subtitle folder can't be read, Detect returns the error with
// the sidecars it found before it.
func (c *externalSubtitleDirCache) Detect(mediaFilePath string) ([]ExternalSubtitleInfo, error) {
	dir := filepath.Dir(mediaFilePath)
	mediaBase := stripExtension(filepath.Base(mediaFilePath))
	top, err := c.listing(dir)
	if err != nil {
		return nil, err
	}

	var results []ExternalSubtitleInfo
	add := func(dir string, candidate externalSubtitleCandidate, tags naming.SubtitleTags) {
		results = append(results, ExternalSubtitleInfo{
			Path:            filepath.Join(dir, candidate.name),
			Format:          strings.TrimPrefix(candidate.ext, "."),
			Title:           fspath.Display(candidate.name),
			Language:        tags.Language,
			Forced:          tags.Forced,
			HearingImpaired: tags.HearingImpaired,
		})
	}
	// addNamed adds the candidates named for the video. Every video in a
	// folder goes through all the folder's subtitles, so it keeps no list of
	// the others.
	addNamed := func(dir string, candidates []externalSubtitleCandidate) {
		for _, candidate := range candidates {
			if suffix, ok := sidecarSuffix(mediaBase, candidate.base, top.videos); ok {
				add(dir, candidate, naming.ParseSubtitleSuffix(suffix))
			}
		}
	}
	named := func(candidate externalSubtitleCandidate) bool {
		_, ok := sidecarSuffix(mediaBase, candidate.base, top.videos)
		return ok
	}

	addNamed(dir, top.candidates)
	soleFeature := librarykind.IsMovie(c.folderType) && top.features == 1 && isMovieFeature(mediaFilePath)
	for _, name := range top.subtitleDirs {
		subsDir := filepath.Join(dir, name)
		subs, err := c.listing(subsDir)
		if err != nil {
			return results, err
		}
		addNamed(subsDir, subs.candidates)
		if soleFeature {
			for _, candidate := range subs.candidates {
				if named(candidate) {
					continue
				}
				if tags, ok := naming.SubtitleDescriptorTags(candidate.base); ok {
					add(subsDir, candidate, tags)
				}
			}
		}
		for _, child := range subs.childDirs {
			if suffix, ok := sidecarSuffix(mediaBase, child, top.videos); !ok || suffix != "" {
				continue
			}
			videoDir := filepath.Join(subsDir, child)
			own, err := c.listing(videoDir)
			if err != nil {
				return results, err
			}
			for _, candidate := range own.candidates {
				// Every file here is the video's, even one that another
				// video's name also matches. A name that isn't a descriptor
				// just leaves the language unknown.
				tags, ok := naming.SidecarSubtitleTags(mediaFilePath, candidate.name)
				if !ok {
					tags, _ = naming.SubtitleDescriptorTags(candidate.base)
				}
				add(videoDir, candidate, tags)
			}
		}
	}
	return results, nil
}

// DetectNew is Detect for a video without stored subtitles. It takes the
// walk's word that the video's folder holds none instead of listing it again.
// A stored subtitle is only given up after another look, because the walk may
// have listed the folder just as the file was being replaced.
func (c *externalSubtitleDirCache) DetectNew(mediaFilePath string) ([]ExternalSubtitleInfo, error) {
	if c.walk.listedWithout(filepath.Dir(mediaFilePath), lacksSubtitles) {
		return nil, nil
	}
	return c.Detect(mediaFilePath)
}

func newExternalSubtitleDirListing(dir string, entries []os.DirEntry, movies bool) externalSubtitleDirListing {
	var listing externalSubtitleDirListing
	vobSubs := make(map[string]bool)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() {
			if SkippedDirName(name) {
				continue
			}
			listing.childDirs = append(listing.childDirs, name)
			if subtitleDirLabels[normalizeScannerDirLabel(name)] {
				listing.subtitleDirs = append(listing.subtitleDirs, name)
			}
			continue
		}
		if SkippedFileName(name) {
			continue
		}
		path := filepath.Join(dir, name)
		ext := strings.ToLower(filepath.Ext(name))
		base := stripExtension(name)
		switch {
		case ext == ".idx":
			vobSubs[strings.ToLower(base)] = true
		case subtitleExtensions[ext]:
			listing.candidates = append(listing.candidates, externalSubtitleCandidate{name: name, base: base, ext: ext})
		case SupportsVideoFile(path):
			listing.videos = append(listing.videos, base)
			if movies && isMovieFeature(path) {
				listing.features++
			}
		}
	}
	listing.candidates = slices.DeleteFunc(listing.candidates, func(candidate externalSubtitleCandidate) bool {
		return candidate.ext == ".sub" && vobSubs[strings.ToLower(candidate.base)]
	})
	return listing
}

// isMovieFeature reports whether a movie scan keeps the video at path as its
// folder's title rather than skipping it as a sample or filing it as an extra
// by its name.
func isMovieFeature(path string) bool {
	if shouldSkipMovieSupplementalFile(path) {
		return false
	}
	_, extra := naming.ParseExtraSuffix(path)
	return !extra
}

// Prefer the longest matching video name (Film.CD2 over Film). When
// names differ only in case, require an exact match to break the tie.
func sidecarSuffix(mediaBase, base string, videos []string) (string, bool) {
	suffix, ok := naming.SubtitleSuffix(mediaBase, base)
	if !ok || base == mediaBase {
		return suffix, ok
	}
	exact := base[:len(base)-len(suffix)] == mediaBase
	for _, video := range videos {
		if video == mediaBase {
			continue
		}
		other, matches := naming.SubtitleSuffix(video, base)
		if matches && (len(other) < len(suffix) || len(other) == len(suffix) && !exact) {
			return "", false
		}
	}
	return suffix, true
}

// stripExtension removes the file extension from a filename.
func stripExtension(name string) string {
	ext := filepath.Ext(name)
	return name[:len(name)-len(ext)]
}
