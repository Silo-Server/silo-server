package nfo

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/metadata"
)

// localArtworkExtensions lists the sidecar extensions the image pipeline can
// decode, in precedence order. libvips sniffs the content rather than the
// extension, so Kodi's .tbn (a JPEG) and .gif decode like the others.
var localArtworkExtensions = []string{".jpg", ".jpeg", ".png", ".webp", ".tbn", ".gif"}

// itemArtworkNames returns an item's sidecar names for one image type in
// precedence order. Suffixes attach to the basename of one of the item's own
// media files ("Film (2020)-poster") and beat the generic directory names, as
// in Kodi. Generic names are searched only in the directory-level sidecar
// search paths, which upstream code restricts to single-content observed roots
// (canUseObservedRootForDirectorySidecars), so one folder.jpg in a flat
// multi-movie folder attaches to none of them.
func itemArtworkNames(contentType string, imageType metadata.ImageType) (suffixes, names []string) {
	switch imageType {
	case metadata.ImagePoster:
		suffixes = []string{"-poster"}
		names = []string{"poster", "folder", "cover", "default"}
		if contentType == typeSeries {
			names = append(names, "show")
		} else {
			names = append(names, "movie")
		}
	case metadata.ImageBackdrop:
		// The first match is the primary backdrop; findBackdropHits lists
		// the rest after it.
		suffixes = []string{"-fanart"}
		names = []string{"fanart", "backdrop", "background", "art"}
	case metadata.ImageLogo:
		suffixes = []string{"-logo", "-clearlogo"}
		names = []string{"logo", "clearlogo"}
	case metadata.ImageBanner:
		suffixes = []string{"-banner"}
		names = []string{"banner"}
	case metadata.ImageThumb:
		suffixes = []string{"-landscape", "-thumb"}
		names = []string{"landscape", "thumb"}
	case metadata.ImageClearArt:
		// art.jpg is a backdrop, not clear art.
		suffixes = []string{"-clearart"}
		names = []string{"clearart"}
	case metadata.ImageDisc:
		suffixes = []string{"-disc", "-cdart", "-discart"}
		names = []string{"disc", "cdart", "discart"}
	}
	return suffixes, names
}

// itemImageTypes lists the sidecar image types an item can carry. Disc art
// belongs to a movie's disc, so a series has none, as in Jellyfin.
func itemImageTypes(contentType string) []metadata.ImageType {
	types := []metadata.ImageType{
		metadata.ImagePoster, metadata.ImageBackdrop, metadata.ImageLogo,
		metadata.ImageBanner, metadata.ImageThumb, metadata.ImageClearArt,
	}
	if contentType != typeSeries {
		types = append(types, metadata.ImageDisc)
	}
	return types
}

// GetImages implements metadata.ImageProvider by discovering sidecar artwork
// (poster.jpg, fanart.jpg, clearlogo.png, banner.jpg, landscape.jpg,
// clearart.png, disc.png, <basename>-poster.jpg, ...) next to the item's media
// files. It returns one image per type, except backdrops, which come in
// display order (findBackdropHits). Returned URLs are file:// sources with a size and
// mtime fingerprint (metadata.LocalImageSourceURL); the image cache processor
// copies them into artwork storage so library files are never served
// directly. Local art applies even when no .nfo file is present. A slot with
// no sidecar file takes the artwork the item's NFO names, if any (see
// nfoItemArt).
func (p *Provider) GetImages(ctx context.Context, req metadata.ImageRequest) ([]metadata.RemoteImage, error) {
	images, _ := p.discoverItemArt(ctx, req)
	return images, nil
}

// ItemArtworkView implements metadata.LocalSidecarProvider: the walk GetImages
// runs, reported per slot with each candidate's name tier and origin and
// whether the slot was read cleanly. A request with no folder or media file to
// search reports no slot, which reads as unknown. So does one whose media is
// not there to vouch for its folders (an unmounted share): the folders' missing
// sidecars say nothing about the item, as for its NFO (findItemNFO) and its
// seasons' and episodes' views.
func (p *Provider) ItemArtworkView(ctx context.Context, req metadata.ImageRequest) metadata.LocalArtworkView {
	if !p.itemMediaThere(ctx, req) {
		return nil
	}
	_, view := p.discoverItemArt(ctx, req)
	// A share that dropped while the walk ran showed it the empty mountpoint,
	// so the media is checked again, from the filesystem, as findItemNFO does
	// after a lookup (confirmMounted).
	if !p.itemMediaThere(ctx, req) {
		return nil
	}
	return view
}

// itemMediaThere reports whether the item's media still vouches for its
// folders, reading the filesystem afresh on each call.
func (p *Provider) itemMediaThere(ctx context.Context, req metadata.ImageRequest) bool {
	searchDirs, groupFiles, _ := itemArtPaths(req)
	if err := p.newLookup(ctx).itemMediaMissing(req.ContentType, groupFiles, searchDirs); err != nil {
		slog.DebugContext(ctx, "nfo: item media is not there; its artwork view is unknown", "component", "metadata",
			"error", err)
		return false
	}
	return true
}

// itemArtPaths returns the folders an item's art walk searches, every file of
// its content group, and the media files basename art attaches to. A series
// has no media file of its own: its request lists every episode file, so
// basename art such as "S01E01-poster.jpg" belongs to an episode and never
// becomes series art.
func itemArtPaths(req metadata.ImageRequest) (searchDirs, groupFiles, mediaFiles []string) {
	searchDirs = compactNFOPaths(req.PrimarySidecarSearchPaths)
	groupFiles = compactNFOPaths(append([]string{req.RepresentativeFilePath}, req.AllGroupFilePaths...))
	if req.ContentType != typeSeries {
		mediaFiles = groupFiles
	}
	return searchDirs, groupFiles, mediaFiles
}

// discoverItemArt is the one walk behind GetImages and ItemArtworkView, so the
// first candidate of each slot in the view is the image GetImages returns.
func (p *Provider) discoverItemArt(ctx context.Context, req metadata.ImageRequest) ([]metadata.RemoteImage, metadata.LocalArtworkView) {
	searchDirs, groupFiles, mediaFiles := itemArtPaths(req)
	if len(searchDirs) == 0 && len(mediaFiles) == 0 {
		return nil, nil
	}

	finder := newSidecarFinder(ctx)
	view := make(metadata.LocalArtworkView)
	var images []metadata.RemoteImage
	for _, imageType := range itemImageTypes(req.ContentType) {
		suffixes, names := itemArtworkNames(req.ContentType, imageType)
		mark, unlistedMark := finder.faultMark(), finder.unlistedMark()
		var hits []artworkHit
		if imageType == metadata.ImageBackdrop {
			hits = finder.findBackdropHits(req.ContentType, searchDirs, mediaFiles)
		} else if hit, ok := finder.findItemArtworkHit(suffixes, names, searchDirs, mediaFiles); ok {
			hits = []artworkHit{hit}
		}
		// A folder searched by exact name (execute-only) still shows the art
		// it holds, so a slot whose lookup found it there is known; only a
		// spelling in another case went unchecked. A backdrop list needs the
		// listing, and a lookup that found nothing proves nothing.
		known := !finder.faultedSince(mark) ||
			(len(hits) > 0 && imageType != metadata.ImageBackdrop && finder.onlyUnlistedSince(mark, unlistedMark))
		slot := metadata.LocalArtworkSlot{Known: known}
		for _, hit := range hits {
			images = append(images, metadata.RemoteImage{
				ProviderID: p.Slug(),
				URL:        hit.source,
				Type:       imageType,
				Rating:     0,
			})
			origin, _ := artworkFile(hit.source)
			slot.Candidates = append(slot.Candidates, metadata.LocalArtworkCandidate{Source: hit.source, Tier: hit.tier, Origin: origin})
		}
		view[artworkSlotOfType(imageType)] = slot
	}
	nfoArt := p.nfoItemArt(ctx, req, finder, groupFiles, searchDirs, images)
	for _, image := range nfoArt.images {
		slot := artworkSlotOfType(image.Type)
		suffixes, names := itemArtworkNames(req.ContentType, image.Type)
		entry := view[slot]
		entry.Candidates = append(entry.Candidates, metadata.LocalArtworkCandidate{
			// One tier past every sidecar name, numbered and extrafanart
			// backdrops included: a sidecar file outranks NFO art.
			Source: image.URL, Tier: len(suffixes) + len(names) + 1, Origin: nfoArt.path,
		})
		view[slot] = entry
	}
	for _, imageType := range nfoArtImageTypes {
		// The NFO could have named art for the slots sidecar files left empty,
		// or named art that could not be examined.
		if !nfoArt.unreadable && !slices.Contains(nfoArt.faulted, imageType) {
			continue
		}
		slot := artworkSlotOfType(imageType)
		if entry := view[slot]; len(entry.Candidates) == 0 {
			entry.Known = false
			view[slot] = entry
		}
	}
	return append(images, nfoArt.images...), view
}

// artworkHit is a usable sidecar a walk found and the name tier it matched:
// a basename suffix ranks at its index in the suffix list, a generic name after
// every suffix at its index in the name list.
type artworkHit struct {
	source string
	tier   int
}

// findItemArtworkHit returns the first usable sidecar and the tier it matched:
// basename suffixes across the media files first, then generic names across
// the search directories.
func (f *sidecarFinder) findItemArtworkHit(suffixes, names, searchDirs, mediaFiles []string) (artworkHit, bool) {
	for tier, suffix := range suffixes {
		for _, mediaFile := range mediaFiles {
			if source := f.find(filepath.Dir(mediaFile), mediaBasename(mediaFile)+suffix); source != "" {
				return artworkHit{source: source, tier: tier}, true
			}
		}
	}
	for index, name := range names {
		for _, dir := range searchDirs {
			if source := f.find(dir, name); source != "" {
				return artworkHit{source: source, tier: len(suffixes) + index}, true
			}
		}
	}
	return artworkHit{}, false
}

// artworkSlotOfType maps an image type to the slot name observations store.
func artworkSlotOfType(imageType metadata.ImageType) metadata.ArtworkSlot {
	switch imageType {
	case metadata.ImageBackdrop:
		return metadata.ArtworkSlotBackdrop
	case metadata.ImageLogo:
		return metadata.ArtworkSlotLogo
	case metadata.ImageBanner:
		return metadata.ArtworkSlotBanner
	case metadata.ImageThumb:
		return metadata.ArtworkSlotThumb
	case metadata.ImageClearArt:
		return metadata.ArtworkSlotClearArt
	case metadata.ImageDisc:
		return metadata.ArtworkSlotDisc
	case metadata.ImageStill:
		return metadata.ArtworkSlotStill
	default:
		return metadata.ArtworkSlotPoster
	}
}

func mediaBasename(mediaFile string) string {
	base := filepath.Base(mediaFile)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// sidecarFinder lists each directory once per request and matches sidecar
// names case-insensitively, so Poster.JPG and Folder.jpg are found on
// case-sensitive filesystems too.
type sidecarFinder struct {
	ctx context.Context
	// listings maps a directory to its entries keyed by lower-cased name. A
	// name can map to several entries that differ only in case. A directory
	// that exists but cannot be listed maps to nil.
	listings map[string]map[string][]string
	// realDirs maps a folder to its path with symlinks resolved, or "" when
	// it cannot be resolved (see realDir).
	realDirs map[string]string
	// faults counts the reads that failed for a reason other than "not
	// found": a folder that could not be listed, a file that could not be
	// examined. A slot whose walk saw one cannot say it holds no art.
	faults int
	// unlisted counts, among those faults, the folders that refused a listing
	// for permission (execute-only) and are searched by exact name instead;
	// unlistable names them.
	unlisted   int
	unlistable map[string]bool
}

// faultMark and faultedSince bracket one slot's walk.
func (f *sidecarFinder) faultMark() int { return f.faults }

func (f *sidecarFinder) faultedSince(mark int) bool { return f.faults != mark }

// unlistedMark and onlyUnlistedSince bracket a slot's walk for the faults of
// folders searched by exact name: onlyUnlistedSince reports that every fault
// since the marks was such a folder's.
func (f *sidecarFinder) unlistedMark() int { return f.unlisted }

func (f *sidecarFinder) onlyUnlistedSince(mark, unlistedMark int) bool {
	return f.faults-mark == f.unlisted-unlistedMark
}

func newSidecarFinder(ctx context.Context) *sidecarFinder {
	return &sidecarFinder{ctx: ctx, listings: make(map[string]map[string][]string), unlistable: make(map[string]bool)}
}

func (f *sidecarFinder) listing(dir string) map[string][]string {
	if listing, ok := f.listings[dir]; ok {
		if listing == nil {
			f.fault(dir)
		}
		return listing
	}
	listing, err := listDirectory(dir)
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist) && !isSymlink(dir):
		listing = map[string][]string{}
	default:
		slog.DebugContext(f.ctx, "nfo: cannot list folder for sidecar artwork; looking up exact names", "component", "metadata",
			"dir", dir, "error", err)
		listing = nil
		f.unlistable[dir] = errors.Is(err, fs.ErrPermission)
		f.fault(dir)
	}
	f.listings[dir] = listing
	return listing
}

// fault counts a folder that could not be listed.
func (f *sidecarFinder) fault(dir string) {
	f.faults++
	if f.unlistable[dir] {
		f.unlisted++
	}
}

// isSymlink reports whether path is a link. A link whose target is missing
// reads as a missing folder, but the folder may only be unavailable (an
// unmounted target), so it is no proof that the folder is empty.
func isSymlink(path string) bool {
	info, err := fspath.Lstat(path)
	return err == nil && info.Mode()&fs.ModeSymlink != 0
}

// find returns the file:// source of the first usable image in dir whose name
// is name plus a supported extension, ignoring case. An entry spelled exactly
// as asked wins over other spellings of the same name.
func (f *sidecarFinder) find(dir, name string) string {
	listing := f.listing(dir)
	if listing == nil {
		// A folder that can be searched but not listed (execute-only
		// permission) still serves names looked up exactly.
		for _, ext := range localArtworkExtensions {
			path := filepath.Join(dir, name+ext)
			if _, err := fspath.Lstat(path); err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					// Not even searchable: no lookup here proves anything.
					f.faults++
				}
				continue
			}
			if source := f.usableSource(path); source != "" {
				return source
			}
		}
		return ""
	}
	for _, ext := range localArtworkExtensions {
		exact := name + ext
		spellings := listing[strings.ToLower(exact)]
		if slices.Contains(spellings, exact) {
			if source := f.usableSource(filepath.Join(dir, exact)); source != "" {
				return source
			}
		}
		for _, entry := range spellings {
			if entry == exact {
				continue
			}
			if source := f.usableSource(filepath.Join(dir, entry)); source != "" {
				return source
			}
		}
	}
	return ""
}

// Listings of large folders are shared across requests. A folder holding one
// title is cheap to list for each request, but a flat folder of many movies
// would otherwise be listed again for every movie in it. A shared listing is
// used only while the folder's mtime is unchanged (adding, removing or
// renaming an entry changes it) and for at most sharedListingTTL. A folder
// changed within sharedListingSettle is not shared: on a filesystem with
// coarse timestamps, an entry added in the same tick as the listing would
// leave the mtime unchanged.
const (
	sharedListingMinEntries = 256
	sharedListingMaxDirs    = 8
	sharedListingTTL        = time.Minute
	sharedListingSettle     = 5 * time.Second
)

type sharedListing struct {
	modTime time.Time
	expires time.Time
	names   map[string][]string
}

type sharedListingCache struct {
	mu    sync.Mutex
	dirs  map[string]sharedListing
	timer *time.Timer
	gen   uint64
	ttl   time.Duration
	now   func() time.Time
}

func (c *sharedListingCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *sharedListingCache) entryTTL() time.Duration {
	if c.ttl > 0 {
		return c.ttl
	}
	return sharedListingTTL
}

func (c *sharedListingCache) get(dir string, modTime, now time.Time) (map[string][]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cached, ok := c.dirs[dir]
	if !ok {
		return nil, false
	}
	if !now.Before(cached.expires) {
		delete(c.dirs, dir)
		if len(c.dirs) == 0 {
			c.resetEmptyLocked()
		}
		return nil, false
	}
	if !cached.modTime.Equal(modTime) {
		return nil, false
	}
	return cached.names, true
}

func (c *sharedListingCache) put(dir string, modTime, now time.Time, names map[string][]string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dirs == nil {
		c.dirs = make(map[string]sharedListing)
	}
	if _, ok := c.dirs[dir]; !ok && len(c.dirs) >= sharedListingMaxDirs {
		for key, entry := range c.dirs {
			if !now.Before(entry.expires) {
				delete(c.dirs, key)
			}
		}
		if len(c.dirs) >= sharedListingMaxDirs {
			for key := range c.dirs {
				delete(c.dirs, key)
				break
			}
		}
	}
	ttl := c.entryTTL()
	c.dirs[dir] = sharedListing{modTime: modTime, expires: now.Add(ttl), names: names}
	if c.timer == nil {
		gen := c.gen
		c.timer = time.AfterFunc(ttl, func() { c.expire(gen) })
	}
}

func (c *sharedListingCache) resetEmptyLocked() {
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
		c.gen++
	}
	c.dirs = nil
}

func (c *sharedListingCache) expire(gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen || c.timer == nil {
		return
	}
	now := c.clock()
	var earliest time.Time
	for key, entry := range c.dirs {
		if !now.Before(entry.expires) {
			delete(c.dirs, key)
			continue
		}
		if earliest.IsZero() || entry.expires.Before(earliest) {
			earliest = entry.expires
		}
	}
	if len(c.dirs) == 0 {
		c.dirs = nil
		c.timer = nil
		return
	}
	wait := max(earliest.Sub(now), time.Millisecond)
	c.timer.Reset(wait)
}

var sharedListings = &sharedListingCache{}

// listDirectory returns dir's entries keyed by lower-cased name, each key's
// entries sorted so the choice among case variants is stable.
func listDirectory(dir string) (map[string][]string, error) {
	info, err := fspath.Stat(dir)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if cached, ok := sharedListings.get(dir, info.ModTime(), now); ok {
		return cached, nil
	}

	d, err := fspath.Open(dir)
	if err != nil {
		return nil, err
	}
	entries, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		return nil, err
	}
	for i, entry := range entries {
		entries[i] = fspath.Encode(entry)
	}
	names := make(map[string][]string, len(entries))
	for _, entry := range entries {
		lower := strings.ToLower(entry)
		names[lower] = append(names[lower], entry)
	}
	for _, spellings := range names {
		if len(spellings) > 1 {
			slices.Sort(spellings)
		}
	}
	if len(entries) >= sharedListingMinEntries && now.Sub(info.ModTime()) > sharedListingSettle {
		sharedListings.put(dir, info.ModTime(), now, names)
	}
	return names, nil
}

// usableSource returns the fingerprinted source for path, or "" when the file
// cannot be used. Symlinked leaves are rejected and the size is capped so the
// image-cache processor's re-checks agree with discovery. Skips an admin can
// fix (a symlink, an oversized or unreadable file) log at warn level.
func (f *sidecarFinder) usableSource(path string) string {
	info, err := fspath.Lstat(path)
	attrs := []any{"component", "metadata", "path", path}
	switch {
	case err != nil:
		if errors.Is(err, fs.ErrNotExist) {
			slog.DebugContext(f.ctx, "nfo: sidecar artwork disappeared during discovery", attrs...)
		} else {
			f.faults++
			slog.WarnContext(f.ctx, "nfo: skipping unreadable sidecar artwork", append(attrs, "error", err)...)
		}
	case info.Mode()&fs.ModeSymlink != 0:
		slog.WarnContext(f.ctx, "nfo: skipping symlinked sidecar artwork; place the image file itself in the folder", attrs...)
	case !info.Mode().IsRegular():
		slog.DebugContext(f.ctx, "nfo: skipping sidecar artwork that is not a regular file", attrs...)
	case info.Size() == 0:
		slog.DebugContext(f.ctx, "nfo: skipping empty sidecar artwork", attrs...)
	case info.Size() > metadata.MaxArtworkSourceBytes:
		slog.WarnContext(f.ctx, "nfo: skipping sidecar artwork over the size limit",
			append(attrs, "size_bytes", info.Size(), "limit_bytes", metadata.MaxArtworkSourceBytes)...)
	default:
		return metadata.LocalImageSourceURL(path, info.Size(), info.ModTime())
	}
	return ""
}
