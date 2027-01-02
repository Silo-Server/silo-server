package channellogo

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/privatedir"
)

// DefaultMaxCacheBytes bounds the logos one server keeps on disk. A logo's
// three variants are commonly a few tens of kilobytes together, so this
// holds several thousand.
const DefaultMaxCacheBytes = 256 << 20

// RefreshAfter is how long a stored logo is served before it is fetched
// again, in the background, while the stored one is still served: a source
// that changes the picture behind an address it keeps shows the new one
// within about this long.
const RefreshAfter = 7 * 24 * time.Hour

// diskCache keeps logo variants as files under a directory only this
// process's user controls, named by address digest and size:
// <first two digest characters>/<digest>.<size>.webp. Every read and write
// goes through an os.Root, so nothing it opens resolves outside the
// directory. It keeps an index in memory, built from the directory when it
// opens, and evicts the least recently used logos when it holds more than
// max bytes.
type diskCache struct {
	root         *os.Root
	dir          string
	ephemeralDir string
	max          int64
	now          func() time.Time
	sizes        []int

	mu      sync.Mutex
	entries map[string]*cacheEntry
	total   int64
}

// cacheEntry is one logo: all its variants, which are written and removed
// together.
type cacheEntry struct {
	// files are the variants on disk, which identical images share.
	files   *cacheFiles
	fetched time.Time
	used    time.Time
	// named is when a subject was last found to name the image, or the cache
	// was opened.
	named time.Time
	// tone is the logo's plate (toneOfImage), once judged: when it is
	// stored, or on the first read of it after the cache was loaded.
	tone      string
	toneKnown bool
}

// cacheFiles are one picture's variants, hard links under the name of each
// digest that holds them: refs of those, counted once in the cache's total.
// largest is the size of the largest variant, which finds identical pictures.
type cacheFiles struct {
	bytes, largest int64
	refs           int
}

func openDiskCacheFor(dir string, maxBytes int64, now func() time.Time, sizes []int) (*diskCache, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxCacheBytes
	}
	root, err := privatedir.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("channel logo cache: %w", err)
	}
	c := &diskCache{root: root, dir: dir, max: maxBytes, now: now, sizes: sizes, entries: map[string]*cacheEntry{}}
	c.load()
	c.evict()
	return c, nil
}

func (c *diskCache) close() error { return c.root.Close() }

func variantName(digest string, size int) string {
	return digest[:2] + "/" + digest + "." + strconv.Itoa(size) + ".webp"
}

// load builds the index from what the directory holds. A logo missing any
// variant, and every entry that is not a variant file, is removed: a write
// that was cut short, a temporary file, a size the server no longer makes,
// or anything that is not a regular file. It runs before the cache is
// shared.
func (c *diskCache) load() {
	found := map[string][]fs.FileInfo{}
	var stray []string
	// Only what this cache could have written is ever removed. The folder can
	// be one an administrator chose, with files of their own in it.
	ours := func(name string) bool {
		dir, file := path.Split(name)
		return len(file) > digestHexLen && validDigest(file[:digestHexLen]) && dir == file[:2]+"/"
	}
	_ = fs.WalkDir(c.root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || name == "." {
			// An entry that cannot be read is passed over, and the walk goes
			// on: the cache is rebuilt by fetching, never trusted blindly.
			return nil //nolint:nilerr // see above
		}
		if d.IsDir() {
			if len(name) != 2 {
				return fs.SkipDir
			}
			return nil
		}
		digest, size, ok := parseVariantName(name)
		info, infoErr := d.Info()
		if !ok || infoErr != nil || !d.Type().IsRegular() || !slices.Contains(c.sizes, size) {
			if ours(name) {
				stray = append(stray, name)
			}
			return nil //nolint:nilerr // a file that cannot be read is removed as a stray
		}
		found[digest] = append(found[digest], info)
		return nil
	})
	for _, name := range stray {
		_ = c.root.RemoveAll(name)
	}
	// Files linked under several digests, by what links share.
	type linkKey struct{ size, modified int64 }
	type linked struct {
		info  fs.FileInfo
		files *cacheFiles
	}
	links := map[linkKey][]linked{}
	for digest, infos := range found {
		if len(infos) != len(c.sizes) {
			c.removeFilesLocked(digest)
			continue
		}
		entry := &cacheEntry{files: &cacheFiles{}}
		largest := infos[0]
		for _, info := range infos {
			entry.files.bytes += info.Size()
			if sizeOf(info) > sizeOf(largest) {
				largest = info
			}
			if entry.fetched.IsZero() || info.ModTime().Before(entry.fetched) {
				entry.fetched = info.ModTime()
			}
		}
		entry.used, entry.named = entry.fetched, c.now()
		entry.files.largest = largest.Size()
		key := linkKey{largest.Size(), largest.ModTime().UnixNano()}
		if i := slices.IndexFunc(links[key], func(l linked) bool { return os.SameFile(l.info, largest) }); i >= 0 {
			entry.files = links[key][i].files
		} else {
			links[key] = append(links[key], linked{largest, entry.files})
		}
		c.holdLocked(digest, entry)
	}
}

// sizeOf is the variant size a file's name carries.
func sizeOf(info fs.FileInfo) int {
	parts := strings.Split(info.Name(), ".")
	if len(parts) < 2 {
		return 0
	}
	size, _ := strconv.Atoi(parts[1])
	return size
}

// holdLocked puts entry in the index under digest, counting its files once.
func (c *diskCache) holdLocked(digest string, entry *cacheEntry) {
	if entry.files.refs == 0 {
		c.total += entry.files.bytes
	}
	entry.files.refs++
	c.entries[digest] = entry
}

// releaseLocked takes the entry of digest, if any, out of the index.
func (c *diskCache) releaseLocked(digest string) {
	entry, ok := c.entries[digest]
	if !ok {
		return
	}
	delete(c.entries, digest)
	if entry.files.refs--; entry.files.refs == 0 {
		c.total -= entry.files.bytes
	}
}

// twin answers a stored image with the same variants, digest's own before
// another's, and its files. Only images whose largest variant is as long are
// read, each picture once.
func (c *diskCache) twin(digest string, variants map[int][]byte) (string, *cacheFiles) {
	length := int64(len(largest(variants)))
	c.mu.Lock()
	if own, ok := c.entries[digest]; ok && own.files.largest == length {
		c.mu.Unlock()
		if c.holds(digest, variants) {
			return digest, own.files
		}
		c.mu.Lock()
	}
	same := map[*cacheFiles]string{}
	for other, entry := range c.entries {
		if other != digest && entry.files.largest == length {
			same[entry.files] = other
		}
	}
	c.mu.Unlock()
	for files, other := range same {
		if c.holds(other, variants) {
			return other, files
		}
	}
	return "", nil
}

// read answers every variant of a stored image, nil when one cannot be read.
func (c *diskCache) read(digest string) map[int][]byte {
	out := make(map[int][]byte, len(c.sizes))
	for _, size := range c.sizes {
		f, _, ok := c.open(digest, size)
		if !ok {
			return nil
		}
		data, err := io.ReadAll(f)
		_ = f.Close()
		if err != nil {
			return nil
		}
		out[size] = data
	}
	return out
}

// holds reports whether the files of digest are variants.
func (c *diskCache) holds(digest string, variants map[int][]byte) bool {
	for _, size := range c.sizes {
		data, ok := variants[size]
		stored, err := c.root.ReadFile(variantName(digest, size))
		if !ok || err != nil || !bytes.Equal(stored, data) {
			return false
		}
	}
	return true
}

// touchLocked gives the files of digest the time they were fetched, which a
// restart reads back (load), unless theirs is later. Links share one time: of
// the images that share files, a restart takes all as fetched with the last.
func (c *diskCache) touchLocked(digest string, fetched time.Time) {
	for _, size := range c.sizes {
		name := variantName(digest, size)
		if info, err := c.root.Stat(name); err == nil && info.ModTime().Before(fetched) {
			_ = c.root.Chtimes(name, fetched, fetched)
		}
	}
}

func parseVariantName(name string) (digest string, size int, ok bool) {
	dir, file := path.Split(name)
	rest, ok := strings.CutSuffix(file, ".webp")
	if !ok {
		return "", 0, false
	}
	digest, sizeText, ok := strings.Cut(rest, ".")
	if !ok || !validDigest(digest) || dir != digest[:2]+"/" {
		return "", 0, false
	}
	size, err := strconv.Atoi(sizeText)
	return digest, size, err == nil
}

// Every change to a variant's final name (rename into place, removal) is
// made under mu, with the index change that goes with it, so the index and
// the disk agree whenever mu is free. Writing the bytes, which is the slow
// part, happens outside it under names no one else uses.

// open opens a stored variant and reports when its logo was fetched. A
// logo not in the index is a miss even if a file is there. The file is
// opened under the lock, so a removal cannot come between the index and the
// open; once open, it reads to its end whatever happens to its name.
func (c *diskCache) open(digest string, size int) (*os.File, time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[digest]
	if !ok {
		return nil, time.Time{}, false
	}
	f, err := c.root.Open(variantName(digest, size))
	if err != nil {
		// Removed under the index: forget it, and fetch again.
		c.dropLocked(digest)
		return nil, time.Time{}, false
	}
	entry.used = c.now()
	return f, entry.fetched, true
}

// toneOf answers a stored logo's plate and whether it is stored, judging it
// from its largest variant the first time it is asked after a load.
func (c *diskCache) toneOf(digest string) (string, bool) {
	c.mu.Lock()
	entry, ok := c.entries[digest]
	if ok && entry.toneKnown {
		tone := entry.tone
		c.mu.Unlock()
		return tone, true
	}
	c.mu.Unlock()
	if !ok {
		return "", false
	}
	f, _, ok := c.open(digest, c.sizes[len(c.sizes)-1])
	if !ok {
		return "", false
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxLogoBytes))
	_ = f.Close()
	if err != nil {
		return "", true
	}
	tone := toneOfImage(data)
	c.mu.Lock()
	if entry, ok := c.entries[digest]; ok && !entry.toneKnown {
		entry.tone, entry.toneKnown = tone, true
	}
	c.mu.Unlock()
	return tone, true
}

// fetchedAt answers when a stored logo was fetched.
func (c *diskCache) fetchedAt(digest string) (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[digest]
	if !ok {
		return time.Time{}, false
	}
	return entry.fetched, true
}

// bound answers the bytes the cache holds at most.
func (c *diskCache) bound() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.max
}

// has reports whether a logo is stored.
func (c *diskCache) has(digest string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.entries[digest]
	return ok
}

// putAt stores every variant of a logo, replacing what was stored, all or
// nothing. Each variant is first written whole under a temporary name of
// its own; only when all are written are they renamed into place, together,
// under the lock. A failure removes every temporary file, and a failure
// halfway through the renames removes the logo altogether, so no variant is
// left on disk that the index does not count.
//
// The image was fetched at fetched (now when zero): a copy of one the shared
// store holds keeps that image's age. tone, when set, is its plate, judged as
// it was rendered.
func (c *diskCache) putAt(digest string, variants map[int][]byte, fetched time.Time, tone *string) error {
	if err := c.root.MkdirAll(digest[:2], 0o700); err != nil {
		return err
	}
	suffix := make([]byte, 8)
	_, _ = rand.Read(suffix)
	temps := make(map[int]string, len(c.sizes))
	removeTemps := func() {
		for _, temp := range temps {
			_ = c.root.Remove(temp)
		}
	}
	files := &cacheFiles{largest: int64(len(largest(variants)))}
	// An identical image's files are linked, not written again, and the
	// digest's own are left as they are. Should one have been replaced or
	// removed since, or the disk not link, every variant is written.
	twin, shared := c.twin(digest, variants)
	for _, size := range c.sizes {
		if shared == nil || twin == digest {
			break
		}
		temp := variantName(digest, size) + "." + hex.EncodeToString(suffix) + ".tmp"
		if c.root.Link(variantName(twin, size), temp) != nil {
			removeTemps()
			clear(temps)
			shared = nil
			break
		}
		temps[size] = temp
	}
	for _, size := range c.sizes {
		if shared != nil {
			break
		}
		data, ok := variants[size]
		if !ok {
			removeTemps()
			return errors.New("channel logo cache: a variant is missing")
		}
		temp := variantName(digest, size) + "." + hex.EncodeToString(suffix) + ".tmp"
		temps[size] = temp
		if err := c.root.WriteFile(temp, data, 0o600); err != nil {
			removeTemps()
			return err
		}
		files.bytes += int64(len(data))
	}
	c.mu.Lock()
	if shared != nil {
		if entry, ok := c.entries[twin]; !ok || entry.files != shared {
			// The twin went, or changed, while its files were linked.
			c.mu.Unlock()
			removeTemps()
			return c.putAt(digest, variants, fetched, tone)
		}
		files = shared
	}
	// A refresh can finish while a shared copy is being rendered.
	// Keep the newer variants if they reached the disk first.
	if old := c.entries[digest]; old != nil && !fetched.IsZero() && old.fetched.After(fetched) {
		c.mu.Unlock()
		removeTemps()
		return nil
	}
	if old := c.entries[digest]; old != nil && old.files == shared {
		// The digest has these files already. A rename onto a link to the
		// same file would do nothing and leave the temporary name.
		removeTemps()
		clear(temps)
	}
	for size, temp := range temps {
		if err := c.root.Rename(temp, variantName(digest, size)); err != nil {
			// Some variants may be the new ones now and some the old: the
			// logo is neither, so it goes.
			c.dropLocked(digest)
			c.mu.Unlock()
			removeTemps()
			return err
		}
	}
	now := c.now()
	if fetched.IsZero() {
		fetched = now
	}
	entry := &cacheEntry{files: files, fetched: fetched, used: now, named: now}
	if tone != nil {
		entry.tone, entry.toneKnown = *tone, true
	}
	c.releaseLocked(digest)
	c.holdLocked(digest, entry)
	if shared != nil {
		c.touchLocked(digest, fetched)
	}
	c.evictLocked()
	c.mu.Unlock()
	return nil
}

// evict removes the least recently used logos until the cache holds at
// most nine tenths of its bound, so it does not evict on every write.
func (c *diskCache) evict() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evictLocked()
}

func (c *diskCache) evictLocked() {
	if c.total <= c.max {
		return
	}
	type aged struct {
		digest string
		used   time.Time
	}
	order := make([]aged, 0, len(c.entries))
	for digest, entry := range c.entries {
		order = append(order, aged{digest, entry.used})
	}
	slices.SortFunc(order, func(a, b aged) int { return a.used.Compare(b.used) })
	for _, a := range order {
		if c.total <= c.max/10*9 {
			break
		}
		c.dropLocked(a.digest)
	}
}

// dropLocked takes a logo out of the index and off the disk.
func (c *diskCache) dropLocked(digest string) {
	c.releaseLocked(digest)
	c.removeFilesLocked(digest)
}

func (c *diskCache) removeFilesLocked(digest string) {
	for _, size := range c.sizes {
		_ = c.root.Remove(variantName(digest, size))
	}
}

// setMax changes the cache's bound, and evicts down to it.
func (c *diskCache) setMax(maxBytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if maxBytes > 0 && maxBytes != c.max {
		c.max = maxBytes
		c.evictLocked()
	}
}

// drop removes the images gone answers true for, and says how many.
func (c *diskCache) drop(gone func(*cacheEntry) bool) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for digest, entry := range c.entries {
		if gone(entry) {
			c.dropLocked(digest)
			n++
		}
	}
	return n
}

// name says that a list read or warming found the images of digests named.
func (c *diskCache) name(digests []string, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, digest := range digests {
		if entry, ok := c.entries[digest]; ok {
			entry.named = at
		}
	}
}

// RemoveCache removes the images a cache of kind kept in dir, and dir when
// nothing else is in it: one the server no longer uses.
func RemoveCache(dir string, kind Kind) error {
	if _, err := os.Lstat(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	c, err := openDiskCacheFor(dir, 1, time.Now, kind.orLogo().Sizes)
	if err != nil {
		return err
	}
	c.drop(func(*cacheEntry) bool { return true })
	_ = fs.WalkDir(c.root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && name != "." {
			if len(name) == 2 {
				_ = c.root.Remove(name) // only when empty
			}
			return fs.SkipDir
		}
		return nil
	})
	_ = c.close()
	_ = os.Remove(dir) // only when empty
	return nil
}

// CheckDir reports whether images can be kept in dir: it is made when
// missing, as the cache makes it, and a file is written to it and removed. A
// folder made for the check goes again.
func CheckDir(dir string) error {
	_, missing := os.Lstat(dir)
	root, err := privatedir.OpenRoot(dir)
	if err != nil {
		return err
	}
	suffix := make([]byte, 8)
	_, _ = rand.Read(suffix)
	probe := ".silo-write-test-" + hex.EncodeToString(suffix)
	err = root.WriteFile(probe, []byte("ok"), 0o600)
	if removeErr := root.Remove(probe); err == nil {
		err = removeErr
	}
	_ = root.Close()
	if errors.Is(missing, fs.ErrNotExist) {
		_ = os.Remove(dir)
	}
	return err
}

// stats answers how many logos and bytes are stored.
func (c *diskCache) stats() (logos int, bytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries), c.total
}
