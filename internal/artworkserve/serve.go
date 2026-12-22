// Package artworkserve streams stored artwork objects for every route that
// answers with their bytes: the native artwork route, the native item poster
// route and the Jellyfin image route. One copy of the serving code means one
// key guard, one repair rule and one set of response headers.
package artworkserve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/httpetag"
)

const (
	ifNoneMatchHeader     = "If-None-Match"
	ifModifiedSinceHeader = "If-Modified-Since"
	ifMatchHeader         = "If-Match"
	ifUnmodifiedHeader    = "If-Unmodified-Since"
	ifRangeHeader         = "If-Range"
	rangeHeader           = "Range"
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
// evaluated once the object has been checked so a lifetime derived from the
// clock is not stale after a slow read.
//
// HEAD requests read metadata via store.Stat without pulling object bytes.
// Conditional GET requests (If-None-Match, If-Modified-Since) and single byte
// ranges are forwarded to backends implementing blobstore.ConditionalGetter
// (such as S3) so 304s transfer 0 body bytes and ranges pull only the requested
// slice. Non-seekable full streams still serve ranges via forwardSeeker.
//
// A key that is not Servable answers NotFound before any store call or repair.
// A missing object queues a repair of its original, and answers NotFound, only
// when the key is Repairable: an upload has no source to fetch again.
func Serve(w http.ResponseWriter, r *http.Request, store blobstore.Store, repair Repairer, key string, cacheControl func() string, errs Errors) {
	if !Servable(key) {
		errs.NotFound(w, r)
		return
	}

	handleErr := func(err error) {
		if errors.Is(err, blobstore.ErrNotFound) {
			if repair != nil && artworkkey.Repairable(key) {
				_, _ = repair.EnqueueArtworkRepair(r.Context(), []string{artworkkey.OriginalOf(key)}, 1)
			}
			errs.NotFound(w, r)
			return
		}
		errs.Unavailable(w, r)
	}

	if r.Method == http.MethodHead {
		info, err := store.Stat(r.Context(), key)
		if err != nil {
			handleErr(err)
			return
		}
		setArtworkHeaders(w, key, info.ETag, cacheControl())
		http.ServeContent(w, r, path.Base(key), info.ModTime, &headOnlySeeker{size: info.Size})
		return
	}

	ctx := r.Context()
	ifNoneMatch := strings.Join(r.Header.Values(ifNoneMatchHeader), ",")
	// If-Match and If-Unmodified-Since are rare on artwork and outrank
	// If-None-Match; leave every precondition to ServeContent on a plain read.
	simple := r.Header.Get(ifMatchHeader) == "" && r.Header.Get(ifUnmodifiedHeader) == ""

	var opts blobstore.GetOptions
	if simple {
		var handled bool
		if opts, handled = forwardedOptions(w, r, store, key, ifNoneMatch, cacheControl, handleErr); handled {
			return
		}
	}

	reader, res, err := blobstore.GetWith(ctx, store, key, opts)
	if errors.Is(err, blobstore.ErrOptionsRejected) {
		// The store refused the forwarded precondition or range itself (a
		// non-compliant 412, an unsupported header). Read the whole object;
		// ServeContent evaluates both locally. A 5xx or a timeout is not read
		// again: the SDK has already spent its retries on it.
		var info blobstore.ObjectInfo
		reader, info, err = store.Get(ctx, key)
		res = blobstore.GetResult{Info: info}
	}
	if err != nil {
		handleGetWithError(w, r, store, key, ifNoneMatch, opts, res, err, cacheControl, handleErr)
		return
	}
	defer func() { _ = reader.Close() }()

	info := res.Info
	// Compare against the object this read returned. A weak or listed
	// If-None-Match was checked against an earlier Stat, and the object may
	// have been replaced since; If-None-Match outranks Range.
	if simple && noneMatch(ifNoneMatch, info.ETag) {
		writeNotModified(w, info.ETag, info.ModTime, cacheControl())
		return
	}
	if res.Partial {
		writePartialResponse(w, key, res, cacheControl(), reader)
		return
	}
	setArtworkHeaders(w, key, info.ETag, cacheControl())
	serveReq := r
	content, seekable := reader.(io.ReadSeeker)
	if !seekable {
		// Object storage streams are forward-only. ServeContent only needs the
		// size and a forward seek to a single range start, so wrap the stream
		// rather than buffer the object.
		content = &forwardSeeker{reader: reader, size: info.Size}
	}
	rangeValue := r.Header.Get(rangeHeader)
	_, rangeKind := classifyByteRange(rangeValue)
	switch {
	case rangeKind == rangeKindUnsatisfiable:
		// ServeContent answers bytes=-0 with an empty 206. A range that starts
		// at the end gets the 416 and Content-Range S3 sends, once
		// ServeContent has evaluated the preconditions.
		serveReq = r.Clone(ctx)
		serveReq.Header.Set(rangeHeader, "bytes="+strconv.FormatInt(info.Size, 10)+"-")
	case !seekable && strings.Contains(rangeValue, ","):
		// A multi-range request would seek a stream backwards; answer it with
		// the whole object, which HTTP permits.
		serveReq = r.Clone(ctx)
		serveReq.Header.Del(rangeHeader)
	}
	http.ServeContent(w, serveReq, path.Base(key), info.ModTime, content)
}

// forwardedOptions returns the preconditions and byte range that a
// conditional store evaluates itself. It answers the request and reports true
// when a metadata read already decides it: a weak or listed If-None-Match that
// matches, or a range no object satisfies.
func forwardedOptions(
	w http.ResponseWriter,
	r *http.Request,
	store blobstore.Store,
	key, ifNoneMatch string,
	cacheControl func() string,
	handleErr func(error),
) (blobstore.GetOptions, bool) {
	var opts blobstore.GetOptions
	conditional := blobstore.SupportsConditionalGet(store)
	tags, star, parseErr := httpetag.ParseList(ifNoneMatch)
	switch {
	case ifNoneMatch == "":
		if ims, err := http.ParseTime(r.Header.Get(ifModifiedSinceHeader)); err == nil {
			opts.IfModifiedSince = ims
		}
	case parseErr != nil || (!star && len(tags) == 0):
		// Matches nothing, and still overrides If-Modified-Since.
	case !star && len(tags) == 1 && !tags[0].Weak && tags[0].Opaque != "*":
		// S3 compares a single strong tag itself.
		opts.IfNoneMatch = tags[0].String()
	case conditional:
		// S3 does not evaluate weak tags, lists or * uniformly, and Garage
		// strips the quotes from the ordinary tag "*" and treats it as *.
		// Compare against HeadObject so a 304 moves no body bytes.
		info, err := store.Stat(r.Context(), key)
		if err != nil {
			handleErr(err)
			return opts, true
		}
		if noneMatch(ifNoneMatch, info.ETag) {
			writeNotModified(w, info.ETag, info.ModTime, cacheControl())
			return opts, true
		}
	}

	if r.Header.Get(ifRangeHeader) != "" {
		return opts, false
	}
	switch normalized, kind := classifyByteRange(r.Header.Get(rangeHeader)); kind {
	case rangeKindSingle:
		opts.Range = normalized
	case rangeKindUnsatisfiable:
		if !conditional || !opts.IsZero() {
			break
		}
		info, err := store.Stat(r.Context(), key)
		if err != nil {
			handleErr(err)
			return opts, true
		}
		// If-None-Match outranks Range, and the object may have been
		// replaced since a weak or listed tag was compared above.
		if noneMatch(ifNoneMatch, info.ETag) {
			writeNotModified(w, info.ETag, info.ModTime, cacheControl())
			return opts, true
		}
		writeRangeNotSatisfiable(w, fmt.Sprintf("bytes */%d", info.Size))
		return opts, true
	}
	return opts, false
}

// noneMatch reports whether an If-None-Match field matches etag, a stored
// object's ETag in wire form. A field or ETag that does not parse matches
// nothing.
func noneMatch(field, etag string) bool {
	current, err := httpetag.Parse(etag)
	if err != nil {
		return false
	}
	hit, _ := httpetag.IfNoneMatch(field, current)
	return hit
}

func handleGetWithError(
	w http.ResponseWriter,
	r *http.Request,
	store blobstore.Store,
	key, ifNoneMatch string,
	opts blobstore.GetOptions,
	res blobstore.GetResult,
	err error,
	cacheControl func() string,
	handleErr func(error),
) {
	if errors.Is(err, blobstore.ErrNotModified) {
		etag := res.Info.ETag
		if etag == "" {
			etag = opts.IfNoneMatch
		}
		writeNotModified(w, etag, res.Info.ModTime, cacheControl())
		return
	}
	if !errors.Is(err, blobstore.ErrRangeNotSatisfiable) {
		handleErr(err)
		return
	}
	contentRange := res.ContentRange
	if contentRange == "" && res.Info.Size >= 0 {
		contentRange = fmt.Sprintf("bytes */%d", res.Info.Size)
	}
	// If-None-Match outranks Range. The store compared a forwarded tag in the
	// same read, but a weak or listed one was compared against an earlier
	// Stat, and the object may since have been replaced by a shorter one
	// that matches it.
	if (ifNoneMatch == "" || opts.IfNoneMatch != "") && contentRange != "" {
		writeRangeNotSatisfiable(w, contentRange)
		return
	}
	info, statErr := store.Stat(r.Context(), key)
	if statErr == nil && noneMatch(ifNoneMatch, info.ETag) {
		writeNotModified(w, info.ETag, info.ModTime, cacheControl())
		return
	}
	// The store's own Content-Range names the size the range was refused
	// against; a replacement since may be large enough.
	if statErr == nil && contentRange == "" {
		contentRange = fmt.Sprintf("bytes */%d", info.Size)
	}
	writeRangeNotSatisfiable(w, contentRange)
}

func writePartialResponse(w http.ResponseWriter, key string, res blobstore.GetResult, cacheControl string, reader io.Reader) {
	setArtworkHeaders(w, key, res.Info.ETag, cacheControl)
	if !res.Info.ModTime.IsZero() {
		w.Header().Set("Last-Modified", res.Info.ModTime.UTC().Format(http.TimeFormat))
	}
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Range", res.ContentRange)
	if res.RangeLength >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(res.RangeLength, 10))
	}
	w.WriteHeader(http.StatusPartialContent)
	_, _ = io.Copy(w, reader)
}

func setArtworkHeaders(w http.ResponseWriter, key, etag, cacheControl string) {
	w.Header().Set("Content-Type", blobstore.MediaType(key))
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Cache-Control", cacheControl)
}

func writeNotModified(w http.ResponseWriter, etag string, modTime time.Time, cacheControl string) {
	h := w.Header()
	h.Del("Content-Type")
	h.Del("Content-Length")
	if etag != "" {
		h.Set("ETag", etag)
	}
	if !modTime.IsZero() {
		h.Set("Last-Modified", modTime.UTC().Format(http.TimeFormat))
	}
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Cache-Control", cacheControl)
	w.WriteHeader(http.StatusNotModified)
}

func writeRangeNotSatisfiable(w http.ResponseWriter, contentRange string) {
	if contentRange != "" {
		w.Header().Set("Content-Range", contentRange)
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	http.Error(w, "invalid range", http.StatusRequestedRangeNotSatisfiable)
}

type byteRangeKind uint8

const (
	rangeKindIgnore byteRangeKind = iota
	rangeKindSingle
	rangeKindUnsatisfiable
)

// classifyByteRange validates a single RFC 9110 bytes Range header for
// forwarding to S3 GetObject. Multi-range requests and non-bytes units return
// rangeKindIgnore so the caller preserves standard full-body fallback.
func classifyByteRange(raw string) (string, byteRangeKind) {
	if !strings.HasPrefix(raw, "bytes=") {
		return "", rangeKindIgnore
	}
	spec := strings.TrimSpace(strings.TrimPrefix(raw, "bytes="))
	if spec == "" || strings.Contains(spec, ",") {
		return "", rangeKindIgnore
	}
	startStr, endStr, ok := strings.Cut(spec, "-")
	if !ok {
		return "", rangeKindIgnore
	}
	startStr = strings.TrimSpace(startStr)
	endStr = strings.TrimSpace(endStr)
	switch {
	case startStr == "" && endStr == "":
		return "", rangeKindIgnore
	case startStr == "":
		suffix, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || suffix < 0 {
			return "", rangeKindIgnore
		}
		if suffix == 0 {
			return "", rangeKindUnsatisfiable
		}
		return "bytes=-" + strconv.FormatInt(suffix, 10), rangeKindSingle
	case endStr == "":
		start, err := strconv.ParseInt(startStr, 10, 64)
		if err != nil || start < 0 {
			return "", rangeKindIgnore
		}
		return "bytes=" + strconv.FormatInt(start, 10) + "-", rangeKindSingle
	default:
		start, errStart := strconv.ParseInt(startStr, 10, 64)
		end, errEnd := strconv.ParseInt(endStr, 10, 64)
		if errStart != nil || errEnd != nil || start < 0 || end < 0 {
			return "", rangeKindIgnore
		}
		if start > end {
			return "", rangeKindUnsatisfiable
		}
		return "bytes=" + strconv.FormatInt(start, 10) + "-" + strconv.FormatInt(end, 10), rangeKindSingle
	}
}

// headOnlySeeker satisfies http.ServeContent's size probe for HEAD requests
// without opening an object body. ServeContent never calls Read on HEAD when
// Content-Type is already set.
type headOnlySeeker struct {
	size int64
	pos  int64
}

func (h *headOnlySeeker) Read([]byte) (int, error) {
	return 0, io.EOF
}

func (h *headOnlySeeker) Seek(offset int64, whence int) (int64, error) {
	var target int64
	switch whence {
	case io.SeekStart:
		target = offset
	case io.SeekCurrent:
		target = h.pos + offset
	case io.SeekEnd:
		target = h.size + offset
	default:
		return 0, errors.New("artwork: invalid seek")
	}
	if target < 0 {
		return 0, errors.New("artwork: negative seek")
	}
	h.pos = target
	return target, nil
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
