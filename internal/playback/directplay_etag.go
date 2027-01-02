package playback

import (
	"container/list"
	"crypto/sha256"
	"fmt"
	"hash"
	"io"
	"os"
	"strconv"
	"sync"

	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	// directPlayETagVersion prefixes every tag and its hash header, so a change
	// to the tag's inputs starts a new tag family.
	directPlayETagVersion = "dsr2"

	// directPlaySampleBytes is the length read at each end of a file.
	directPlaySampleBytes = 64 << 10

	// directPlayWholeFileBytes is the size from which only the two ends are
	// read; a smaller file is hashed whole.
	directPlayWholeFileBytes = 2 * directPlaySampleBytes

	// directPlayTagCacheEntries bounds the process-wide tag cache.
	directPlayTagCacheEntries = 4096
)

// DirectPlayEntityTag is the strong-form ETag ServeDirectPlay sends for file.
// A route that serves the same bytes through another writer sends it so
// If-Range resumes match.
//
// The tag is a SHA-256 over the file's size, its modification time to the
// microsecond, and its first and last 64 KiB (the whole file under 128 KiB).
// It holds no device, inode or change time, so it is the same wherever a
// reader sees the same size, modification time and sampled bytes: after inode
// churn on a FUSE mount, after chmod or a hardlink removal, and on another API
// server.
//
// The local stat decides only when to read the file again. A cache keyed by
// the path, the platform's filesystem revision and the hash header returns a
// stored tag without a read; any change of those inputs misses and samples
// again. The header is part of the key because Windows takes its revision from
// separate handle queries (fspath/revision_windows.go), apart from the
// size and modification time in info, and a write between them could otherwise
// store one file's tag under another's revision. Without a revision (the
// fallback build, a failed handle query, a Unix FileInfo without Sys) the
// file is sampled on every call and the cache is skipped; the tag is the
// same.
//
// Two changes keep the old tag: a same-size edit with the modification time
// kept or restored that leaves both ends unchanged, and, on a mount whose
// stat hides a write, an edit at an end until the next stat change, restart
// or eviction.
//
// A failed read, including a short one, returns an error and no tag, and
// nothing is cached; the caller logs the error and serves without a tag.
func DirectPlayEntityTag(file *os.File, info os.FileInfo) (string, error) {
	header := directPlayTagHeader(info)
	revision, _, ok := fspath.FileRevision(file, info)
	if !ok {
		return sampleDirectPlayTag(file, info.Size(), header)
	}

	key := file.Name() + "\x00" + revision + "\x00" + header
	if tag, hit := directPlayTags.get(key); hit {
		return tag, nil
	}
	v, err, _ := directPlayTagGroup.Do(key, func() (any, error) {
		if tag, hit := directPlayTags.get(key); hit {
			return tag, nil
		}
		tag, err := sampleDirectPlayTag(file, info.Size(), header)
		if err != nil {
			return "", err
		}
		directPlayTags.put(key, tag)
		return tag, nil
	})
	if err != nil {
		return "", err
	}
	tag, _ := v.(string)
	return tag, nil
}

// WarmDirectPlayEntityTag prewarms DirectPlayEntityTag for filePath in the
// background so the client's first GET /stream request hits the tag cache
// without blocking on cold head+tail reads. Bounded so bursts never accumulate
// background file reads.
func WarmDirectPlayEntityTag(filePath string) {
	if filePath == "" || fspath.IsRelayed(filePath) {
		return
	}
	select {
	case directPlayWarmSlots <- struct{}{}:
	default:
		return
	}
	go func() {
		defer func() { <-directPlayWarmSlots }()
		f, err := fspath.Open(filePath)
		if err != nil {
			return
		}
		defer func() { _ = f.Close() }()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			return
		}
		_, _ = DirectPlayEntityTag(f, info)
	}()
}

// directPlayTagHeader is the part of the hashed input that comes from info.
func directPlayTagHeader(info os.FileInfo) string {
	mtime := models.NormalizeFileModifiedAt(info.ModTime()).UnixMicro()
	return directPlayETagVersion + "\x00" + strconv.FormatInt(info.Size(), 10) + "\x00" + strconv.FormatInt(mtime, 10) + "\x00"
}

// sampleDirectPlayTag hashes header and the sampled bytes of file, a file of
// size bytes. Reads use ReadAt, so the descriptor's offset stays where
// http.ServeContent expects it.
func sampleDirectPlayTag(file *os.File, size int64, header string) (string, error) {
	digest := sha256.New()
	_, _ = io.WriteString(digest, header)
	for _, section := range directPlaySampleSections(size) {
		if err := hashFileSection(digest, file, section.off, section.n); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("\"%s-%x\"", directPlayETagVersion, digest.Sum(nil)), nil
}

// sampleSection is a byte range of a file: n bytes from offset off.
type sampleSection struct{ off, n int64 }

// directPlaySampleSections lists the ranges of a size-byte file that the tag
// hashes, in order: the whole file under 128 KiB, else its first and last
// 64 KiB.
func directPlaySampleSections(size int64) []sampleSection {
	if size < directPlayWholeFileBytes {
		return []sampleSection{{off: 0, n: size}}
	}
	return []sampleSection{
		{off: 0, n: directPlaySampleBytes},
		{off: size - directPlaySampleBytes, n: directPlaySampleBytes},
	}
}

var directPlaySamplePool = sync.Pool{
	New: func() any {
		buf := make([]byte, directPlaySampleBytes)
		return &buf
	},
}

// hashFileSection feeds n bytes of file from off into digest. A file that
// ends early is an error, so a short read is never hashed as complete.
func hashFileSection(digest hash.Hash, file *os.File, off, n int64) error {
	if n <= 0 {
		return nil
	}
	bufPtr := directPlaySamplePool.Get().(*[]byte) //nolint:errcheck,forcetypeassert // directPlaySamplePool only stores *[]byte
	defer directPlaySamplePool.Put(bufPtr)
	buf := *bufPtr
	remaining := n
	pos := off
	for remaining > 0 {
		chunk := int64(len(buf))
		if remaining < chunk {
			chunk = remaining
		}
		readN, err := io.ReadFull(io.NewSectionReader(file, pos, chunk), buf[:chunk])
		if err != nil {
			return fmt.Errorf("read %d bytes at offset %d: %w", n, off, err)
		}
		_, _ = digest.Write(buf[:readN])
		pos += int64(readN)
		remaining -= int64(readN)
	}
	return nil
}

// directPlayTags is the process-wide tag cache.
var (
	directPlayTags      = newDirectPlayTagCache(directPlayTagCacheEntries)
	directPlayTagGroup  singleflight.Group
	directPlayWarmSlots = make(chan struct{}, 8)
)

// directPlayTagCache is a least-recently-used map from a tag key to its tag.
// The mutex covers only the map and list, never a file read.
type directPlayTagCache struct {
	mu       sync.Mutex
	capacity int
	order    *list.List // front is the most recently used
	entries  map[string]*list.Element
}

type directPlayTagEntry struct {
	key string
	tag string
}

func newDirectPlayTagCache(capacity int) *directPlayTagCache {
	return &directPlayTagCache{capacity: capacity, order: list.New(), entries: make(map[string]*list.Element, capacity)}
}

func (c *directPlayTagCache) get(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	element, ok := c.entries[key]
	if !ok {
		return "", false
	}
	entry, ok := element.Value.(*directPlayTagEntry)
	if !ok {
		return "", false
	}
	c.order.MoveToFront(element)
	return entry.tag, true
}

func (c *directPlayTagCache) put(key, tag string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if element, ok := c.entries[key]; ok {
		if entry, ok := element.Value.(*directPlayTagEntry); ok {
			entry.tag = tag
		}
		c.order.MoveToFront(element)
		return
	}
	c.entries[key] = c.order.PushFront(&directPlayTagEntry{key: key, tag: tag})
	if c.order.Len() > c.capacity {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		if entry, ok := oldest.Value.(*directPlayTagEntry); ok {
			delete(c.entries, entry.key)
		}
	}
}
