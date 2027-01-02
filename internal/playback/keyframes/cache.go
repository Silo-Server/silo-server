package keyframes

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

// maxCachedFiles bounds the process-wide result cache. An index is a few
// kilobytes to a few hundred, one float per keyframe.
const maxCachedFiles = 256

// Version identifies the source of an index. A local revision distinguishes
// replacements even when a library preserves size and modification time.
// Relayed reads use the revision granted by the core.
type Version struct {
	Path     string
	Size     int64
	ModTime  time.Time
	Revision string
	Stamp    fspath.FileStamp
}

// SourceVersion uses the open file whose bytes supplied the index.
func SourceVersion(path string, reader fspath.Reader, info fs.FileInfo) Version {
	v := Version{Path: path, Size: info.Size(), ModTime: info.ModTime()}
	if f, ok := reader.(*os.File); ok && info.Mode().IsRegular() {
		v.Revision, v.Stamp, _ = fspath.FileRevision(f, info)
	}
	return v
}

type cacheEntry struct {
	key   Version
	index Index
	err   error
}

// maxRejectedFiles bounds the rejections kept. A file is rejected only when a
// playback finds its Cues wrong, which mainstream muxers don't produce.
const maxRejectedFiles = 4096

// indexCache holds read results, including files without a usable index, so
// a later playback, a rebuilt session or a second viewer doesn't read the
// file again. A replacement has a new source version. Rejections (Reject)
// are kept apart from the results, so evicting results never forgets one.
var indexCache = struct {
	sync.Mutex
	order    *list.List
	entries  map[Version]*list.Element
	rejected map[Version]struct{}
}{order: list.New(), entries: map[Version]*list.Element{}, rejected: map[Version]struct{}{}}

// Load returns the keyframe index of the media file at path, with VideoEnd
// and the File version it was read from (readPlanIndex). It reads only the
// file's metadata and a few clusters' block headers, so a playback can plan
// from it on its first start, and it reads nothing in the background (#2453).
// A file without a usable index, including any that isn't Matroska or WebM or
// is malformed, gets ErrNoIndex, as does a version Reject marked.
//
// path may be a relayed input (fspath.IsRelayed): its index reads go over
// HTTP to the core, end when ctx does, and its version is the granted
// revision.
func Load(ctx context.Context, path string) (Index, error) {
	f, err := fspath.OpenReader(ctx, path)
	if err != nil {
		return Index{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return Index{}, err
	}
	key := SourceVersion(path, f, info)
	if idx, err, ok := cached(key); ok {
		return idx, err
	}

	idx, err := readPlanIndex(ctx, f, info.Size())
	if err != nil && transient(err) {
		return Index{}, err
	}
	idx, err = settle(idx, err)
	if err == nil {
		idx.File = key
	}
	return storeFirst(key, idx, err)
}

// LookupCached returns a previously cached keyframe index for path matching
// revision without performing any filesystem or network I/O. It returns false
// on a cache miss, a rejected version, or a cached error.
func LookupCached(path, revision string) (Index, bool) {
	if path == "" || revision == "" {
		return Index{}, false
	}
	indexCache.Lock()
	defer indexCache.Unlock()
	for el := indexCache.order.Front(); el != nil; el = el.Next() {
		entry, ok := el.Value.(*cacheEntry)
		if !ok || entry.key.Path != path || entry.key.Revision != revision {
			continue
		}
		if _, rejected := indexCache.rejected[entry.key]; rejected {
			return Index{}, false
		}
		if entry.err != nil {
			return Index{}, false
		}
		indexCache.order.MoveToFront(el)
		return entry.index, true
	}
	return Index{}, false
}

// Reject records that file has an index FFmpeg doesn't cut at: its Cues
// leave out keyframes the checks didn't read. Until the file changes, Load
// reports ErrIncompleteIndex for it, so later playbacks keep FFmpeg's
// playlist. It takes the version Load read rather than looking at the path
// again, so a file replaced since isn't rejected for its predecessor, and it
// reads nothing. The cache is in memory, so a restart reads the file again.
func Reject(file Version) {
	if file == (Version{}) {
		return
	}
	indexCache.Lock()
	defer indexCache.Unlock()
	if len(indexCache.rejected) >= maxRejectedFiles {
		// Forget an arbitrary one: its file is read and checked again.
		for k := range indexCache.rejected {
			delete(indexCache.rejected, k)
			break
		}
	}
	indexCache.rejected[file] = struct{}{}
}

// transient reports a failed or canceled read, which says nothing lasting
// about the file: a later playback tries again. Anything else describes the
// file.
func transient(err error) bool {
	return errors.As(err, new(*fs.PathError)) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

// settle turns a lasting failure into ErrNoIndex: the file isn't Matroska, is
// malformed, or has no complete index.
func settle(idx Index, err error) (Index, error) {
	if err == nil || errors.Is(err, ErrNoIndex) {
		return idx, err
	}
	return Index{}, fmt.Errorf("%w: %w", ErrNoIndex, err)
}

func cached(key Version) (Index, error, bool) {
	indexCache.Lock()
	defer indexCache.Unlock()
	if _, ok := indexCache.rejected[key]; ok {
		return Index{}, ErrIncompleteIndex, true
	}
	el, ok := indexCache.entries[key]
	if !ok {
		return Index{}, nil, false
	}
	indexCache.order.MoveToFront(el)
	entry, _ := el.Value.(*cacheEntry)
	return entry.index, entry.err, true
}

// storeFirst stores a read result unless the cache already has one for key,
// and returns the result the cache holds. A Reject that landed while this
// read ran isn't undone.
func storeFirst(key Version, idx Index, err error) (Index, error) {
	indexCache.Lock()
	defer indexCache.Unlock()
	if _, ok := indexCache.rejected[key]; ok {
		return Index{}, ErrIncompleteIndex
	}
	if el, ok := indexCache.entries[key]; ok {
		indexCache.order.MoveToFront(el)
		entry, _ := el.Value.(*cacheEntry)
		return entry.index, entry.err
	}
	storeLocked(key, idx, err)
	return idx, err
}

func storeLocked(key Version, idx Index, err error) {
	if el, ok := indexCache.entries[key]; ok {
		entry, _ := el.Value.(*cacheEntry)
		entry.index, entry.err = idx, err
		indexCache.order.MoveToFront(el)
		return
	}
	indexCache.entries[key] = indexCache.order.PushFront(&cacheEntry{key: key, index: idx, err: err})
	for indexCache.order.Len() > maxCachedFiles {
		oldest := indexCache.order.Back()
		indexCache.order.Remove(oldest)
		if entry, ok := oldest.Value.(*cacheEntry); ok {
			delete(indexCache.entries, entry.key)
		}
	}
}
