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

	hasOtherPrecond := joinHeaderValues(r.Header, ifMatchHeader) != "" ||
		joinHeaderValues(r.Header, ifUnmodifiedHeader) != ""
	ifNoneMatch := joinHeaderValues(r.Header, ifNoneMatchHeader)

	opts, handled := prepareConditionalGet(w, r, store, key, ifNoneMatch, hasOtherPrecond, cacheControl, handleErr)
	if handled {
		return
	}

	reader, res, err := blobstore.GetWith(r.Context(), store, key, opts)
	if err != nil {
		handleGetWithError(w, r, store, key, opts, res, err, cacheControl, handleErr)
		return
	}
	defer func() { _ = reader.Close() }()

	if res.Partial {
		writePartialResponse(w, key, res, cacheControl(), reader)
		return
	}

	info := res.Info
	setArtworkHeaders(w, key, info.ETag, cacheControl())
	if !hasOtherPrecond && ifNoneMatch != "" && etagListMatches(ifNoneMatch, info.ETag) {
		writeNotModified(w, info.ETag, info.ModTime, cacheControl())
		return
	}
	serveReq := r
	content, ok := reader.(io.ReadSeeker)
	if !ok {
		// Object storage streams are forward-only. ServeContent only needs the
		// size and a forward seek to a single range start, so wrap the stream
		// rather than buffer the object. A multi-range request would seek
		// backwards; answer it with the whole object, which HTTP permits.
		if strings.Contains(r.Header.Get(rangeHeader), ",") {
			serveReq = r.Clone(r.Context())
			serveReq.Header.Del(rangeHeader)
		}
		content = &forwardSeeker{reader: reader, size: info.Size}
	}
	http.ServeContent(w, serveReq, path.Base(key), info.ModTime, content)
}

func prepareConditionalGet(
	w http.ResponseWriter,
	r *http.Request,
	store blobstore.Store,
	key, ifNoneMatch string,
	hasOtherPrecond bool,
	cacheControl func() string,
	handleErr func(error),
) (blobstore.GetOptions, bool) {
	var opts blobstore.GetOptions
	if hasOtherPrecond {
		return opts, false
	}
	if handled := populateValidators(w, r, store, key, ifNoneMatch, &opts, cacheControl, handleErr); handled {
		return opts, true
	}
	if handled := populateByteRange(w, r, store, key, &opts, handleErr); handled {
		return opts, true
	}
	return opts, false
}

func populateValidators(
	w http.ResponseWriter,
	r *http.Request,
	store blobstore.Store,
	key, ifNoneMatch string,
	opts *blobstore.GetOptions,
	cacheControl func() string,
	handleErr func(error),
) bool {
	if ifNoneMatch == "" {
		if rawIMS := strings.TrimSpace(r.Header.Get(ifModifiedSinceHeader)); rawIMS != "" {
			if ims, err := http.ParseTime(rawIMS); err == nil {
				opts.IfModifiedSince = ims
			}
		}
		return false
	}
	if single, ok := singleStrongETag(ifNoneMatch); ok {
		opts.IfNoneMatch = single
		return false
	}
	if !blobstore.SupportsConditionalGet(store) {
		return false
	}
	// Weak tags, comma-separated ETag lists, and "*" are not uniformly
	// parsed by S3 GetObject If-None-Match; check metadata via HeadObject
	// first so 304s pull 0 body bytes.
	info, err := store.Stat(r.Context(), key)
	if err != nil {
		handleErr(err)
		return true
	}
	if etagListMatches(ifNoneMatch, info.ETag) {
		writeNotModified(w, info.ETag, info.ModTime, cacheControl())
		return true
	}
	return false
}

func populateByteRange(
	w http.ResponseWriter,
	r *http.Request,
	store blobstore.Store,
	key string,
	opts *blobstore.GetOptions,
	handleErr func(error),
) bool {
	if joinHeaderValues(r.Header, ifRangeHeader) != "" {
		return false
	}
	rawRange := joinHeaderValues(r.Header, rangeHeader)
	if rawRange == "" {
		return false
	}
	normalized, kind := classifyByteRange(rawRange)
	if kind == rangeKindSingle {
		opts.Range = normalized
		return false
	}
	if kind == rangeKindUnsatisfiable && opts.IfNoneMatch == "" && opts.IfModifiedSince.IsZero() && blobstore.SupportsConditionalGet(store) {
		info, err := store.Stat(r.Context(), key)
		if err != nil {
			handleErr(err)
			return true
		}
		writeRangeNotSatisfiable(w, fmt.Sprintf("bytes */%d", info.Size))
		return true
	}
	return false
}

func handleGetWithError(
	w http.ResponseWriter,
	r *http.Request,
	store blobstore.Store,
	key string,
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
	if errors.Is(err, blobstore.ErrRangeNotSatisfiable) {
		writeRangeNotSatisfiable(w, resolveRangeUnsatisfiableHeader(r, store, key, res))
		return
	}
	handleErr(err)
}

func resolveRangeUnsatisfiableHeader(r *http.Request, store blobstore.Store, key string, res blobstore.GetResult) string {
	if res.ContentRange != "" {
		return res.ContentRange
	}
	if res.Info.Size >= 0 {
		return fmt.Sprintf("bytes */%d", res.Info.Size)
	}
	if info, statErr := store.Stat(r.Context(), key); statErr == nil {
		return fmt.Sprintf("bytes */%d", info.Size)
	}
	return ""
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

func joinHeaderValues(h http.Header, name string) string {
	vals := h.Values(name)
	var parts []string
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return strings.Join(parts, ", ")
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

// singleStrongETag returns the trimmed entity tag when header is a single
// strong ETag (`"..."`) safe to forward verbatim in an S3 GetObject
// If-None-Match header.
func singleStrongETag(header string) (string, bool) {
	s := strings.TrimSpace(header)
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return "", false
	}
	if strings.ContainsRune(s[1:len(s)-1], '"') {
		return "", false
	}
	return s, true
}

// etagListMatches evaluates RFC 9110 If-None-Match weak comparison against
// currentETag.
func etagListMatches(header, currentETag string) bool {
	s := strings.TrimSpace(header)
	if s == "" {
		return false
	}
	if s == "*" {
		return true
	}
	if currentETag == "" {
		return false
	}
	target := stripWeakPrefix(strings.TrimSpace(currentETag))
	if !isQuotedETag(target) {
		return false
	}
	for len(s) > 0 {
		s = strings.TrimLeft(s, " \t,")
		if s == "" {
			break
		}
		if strings.HasPrefix(s, "*") {
			rest := strings.TrimLeft(s[1:], " \t")
			if rest == "" || rest[0] == ',' {
				return true
			}
			return false
		}
		token, rest, ok := scanETagToken(s)
		if !ok {
			return false
		}
		if stripWeakPrefix(token) == target {
			return true
		}
		s = rest
	}
	return false
}

func stripWeakPrefix(tag string) string {
	return strings.TrimPrefix(tag, "W/")
}

func isQuotedETag(tag string) bool {
	return len(tag) >= 2 && tag[0] == '"' && tag[len(tag)-1] == '"'
}

func scanETagToken(s string) (token, rest string, ok bool) {
	start := 0
	if strings.HasPrefix(s, "W/") {
		start = 2
	}
	if start >= len(s) || s[start] != '"' {
		return "", "", false
	}
	end := strings.IndexByte(s[start+1:], '"')
	if end < 0 {
		return "", "", false
	}
	closeIdx := start + 1 + end
	rest = strings.TrimLeft(s[closeIdx+1:], " \t")
	if rest != "" && rest[0] != ',' {
		return "", "", false
	}
	return s[:closeIdx+1], rest, true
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
