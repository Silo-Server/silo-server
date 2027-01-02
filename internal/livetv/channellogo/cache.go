package channellogo

import (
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
	bytes   int64
	fetched time.Time
	used    time.Time
	// tone is the logo's plate (toneOfImage), once judged: when it is
	// stored, or on the first read of it after the cache was loaded.
	tone      string
	toneKnown bool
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
	_ = fs.WalkDir(c.root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || name == "." {
			// An entry that cannot be read is passed over, and the walk goes
			// on: the cache is rebuilt by fetching, never trusted blindly.
			return nil //nolint:nilerr // see above
		}
		if d.IsDir() {
			if len(name) != 2 {
				stray = append(stray, name)
				return fs.SkipDir
			}
			return nil
		}
		digest, size, ok := parseVariantName(name)
		info, infoErr := d.Info()
		if !ok || infoErr != nil || !d.Type().IsRegular() || !slices.Contains(c.sizes, size) {
			stray = append(stray, name)
			return nil //nolint:nilerr // a file that cannot be read is removed as a stray
		}
		found[digest] = append(found[digest], info)
		return nil
	})
	for _, name := range stray {
		_ = c.root.RemoveAll(name)
	}
	for digest, infos := range found {
		if len(infos) != len(c.sizes) {
			c.removeFilesLocked(digest)
			continue
		}
		entry := &cacheEntry{}
		for _, info := range infos {
			entry.bytes += info.Size()
			if entry.fetched.IsZero() || info.ModTime().Before(entry.fetched) {
				entry.fetched = info.ModTime()
			}
		}
		entry.used = entry.fetched
		c.entries[digest] = entry
		c.total += entry.bytes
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
	var bytes int64
	for _, size := range c.sizes {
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
		bytes += int64(len(data))
	}
	c.mu.Lock()
	// A refresh can finish while a shared copy is being rendered.
	// Keep the newer variants if they reached the disk first.
	if old := c.entries[digest]; old != nil && !fetched.IsZero() && old.fetched.After(fetched) {
		c.mu.Unlock()
		removeTemps()
		return nil
	}
	for _, size := range c.sizes {
		if err := c.root.Rename(temps[size], variantName(digest, size)); err != nil {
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
	if old, ok := c.entries[digest]; ok {
		c.total -= old.bytes
	}
	entry := &cacheEntry{bytes: bytes, fetched: fetched, used: now}
	if tone != nil {
		entry.tone, entry.toneKnown = *tone, true
	}
	c.entries[digest] = entry
	c.total += bytes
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
	if entry, ok := c.entries[digest]; ok {
		c.total -= entry.bytes
		delete(c.entries, digest)
	}
	c.removeFilesLocked(digest)
}

func (c *diskCache) removeFilesLocked(digest string) {
	for _, size := range c.sizes {
		_ = c.root.Remove(variantName(digest, size))
	}
}

// stats answers how many logos and bytes are stored.
func (c *diskCache) stats() (logos int, bytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries), c.total
}
