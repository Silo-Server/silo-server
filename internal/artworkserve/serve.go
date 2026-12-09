// Package artworkserve streams stored artwork objects for every route that
// answers with their bytes: the native artwork route, the native item poster
// route and the Jellyfin image route. One copy of the serving code means one
// key guard, one repair rule and one set of response headers.
package artworkserve

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path"
	"strings"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore"
)

const (
	ifNoneMatchHeader = "If-None-Match"
	rangeHeader       = "Range"
)

// Repairer queues the repair of artwork whose stored object is missing: it
// regenerates the revisions of the given original keys, at most limit of them.
type Repairer interface {
	EnqueueArtworkRepair(ctx context.Context, originals []string, limit int) (int, error)
}

// Errors renders each caller's own error body, so every route keeps the
// problem format its clients read.
type Errors struct {
	// NotFound answers a key the route does not serve, or a missing object.
	NotFound func(http.ResponseWriter, *http.Request)
	// Unavailable answers a failed storage read.
	Unavailable func(http.ResponseWriter, *http.Request)
}

// Servable reports whether the artwork routes may serve key at all. It is the
// one key guard every caller asks before any store call, signature, redirect or
// HEAD answer: backups, diagnostic bundles and job artifacts can share a root
// with artwork, and a key read from a database row can hold any string.
func Servable(key string) bool {
	return blobstore.ValidateKey(key) == nil && !blobstore.Unserved(key)
}

// Serve streams the stored object key from store with the artwork headers:
// Content-Type from the key, the storage ETag, nosniff, a sandboxing
// Content-Security-Policy, and Cache-Control from cacheControl, which is
// evaluated once the object has been read so a lifetime derived from the clock
// is not stale after a slow read. It answers 304 to an exact If-None-Match and
// serves ranges through a forward-only seeker.
//
// A key that is not Servable answers NotFound before any store call or repair.
// A missing object queues a repair of its original, and answers NotFound, only
// when the key is Repairable: an upload has no source to fetch again.
func Serve(w http.ResponseWriter, r *http.Request, store blobstore.Store, repair Repairer, key string, cacheControl func() string, errs Errors) {
	if !Servable(key) {
		errs.NotFound(w, r)
		return
	}
	reader, info, err := store.Get(r.Context(), key)
	if err != nil {
		if errors.Is(err, blobstore.ErrNotFound) {
			if repair != nil && artworkkey.Repairable(key) {
				_, _ = repair.EnqueueArtworkRepair(r.Context(), []string{artworkkey.OriginalOf(key)}, 1)
			}
			errs.NotFound(w, r)
			return
		}
		errs.Unavailable(w, r)
		return
	}
	defer func() { _ = reader.Close() }()

	w.Header().Set("Content-Type", blobstore.MediaType(key))
	if info.ETag != "" {
		w.Header().Set("ETag", info.ETag)
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Cache-Control", cacheControl())
	if r.Header.Get(ifNoneMatchHeader) != "" && r.Header.Get(ifNoneMatchHeader) == info.ETag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	content, ok := reader.(io.ReadSeeker)
	if !ok {
		// Object storage streams are forward-only. ServeContent only needs the
		// size and a forward seek to a single range start, so wrap the stream
		// rather than buffer the object. A multi-range request would seek
		// backwards; answer it with the whole object, which HTTP permits.
		if strings.Contains(r.Header.Get(rangeHeader), ",") {
			r.Header.Del(rangeHeader)
		}
		content = &forwardSeeker{reader: reader, size: info.Size}
	}
	http.ServeContent(w, r, path.Base(key), info.ModTime, content)
}

// forwardSeeker adapts a forward-only stream of known size to io.ReadSeeker
// for http.ServeContent, which seeks to the end for the size and then forward
// to the requested offset. Skipped bytes are read and discarded.
type forwardSeeker struct {
	reader io.Reader
	size   int64
	pos    int64
}

func (f *forwardSeeker) Read(p []byte) (int, error) {
	n, err := f.reader.Read(p)
	f.pos += int64(n)
	return n, err
}

func (f *forwardSeeker) Seek(offset int64, whence int) (int64, error) {
	var target int64
	switch whence {
	case io.SeekStart:
		target = offset
	case io.SeekCurrent:
		target = f.pos + offset
	case io.SeekEnd:
		target = f.size + offset
	default:
		return 0, errors.New("artwork: invalid seek")
	}
	if target < 0 {
		return 0, errors.New("artwork: negative seek")
	}
	if target == f.size {
		// ServeContent reads the size this way; nothing has to be consumed.
		return target, nil
	}
	if target < f.pos {
		return 0, errors.New("artwork: backward seek on a stream")
	}
	if _, err := io.CopyN(io.Discard, f.reader, target-f.pos); err != nil {
		return 0, err
	}
	f.pos = target
	return target, nil
}
