package httpstream

import (
	"bufio"
	"bytes"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// defaultCompressibleTypes are the media types the compressor encodes when a
// listener names none. HLS playlists are absent: playback.WriteHLSManifest
// encodes them, holding the whole body to state its encoded length. SRT and
// ASS subtitles are absent too: the API and proxy listeners add them, with
// playback.KeepSubtitleLength keeping a subtitle the compressor can't hold
// (see ExceedsHeldLength) identity-encoded with its length.
var defaultCompressibleTypes = []string{
	"text/html",
	"text/css",
	"text/plain",
	"text/javascript",
	"text/markdown",
	"text/csv",
	"text/vtt",
	"application/javascript",
	"application/x-javascript",
	"application/json",
	"application/problem+json",
	"application/manifest+json",
	"application/wasm",
	"application/atom+xml",
	"application/rss+xml",
	"application/xml",
	"text/xml",
	"image/svg+xml",
}

// DefaultCompressibleTypes returns a copy of the media types the compressor
// encodes when a listener names none. A listener that encodes more appends
// to the copy, as in
// CompressExcept(skip, append(DefaultCompressibleTypes(), "text/x-extra")...).
func DefaultCompressibleTypes() []string { return slices.Clone(defaultCompressibleTypes) }

// CompressExcept mounts the compressor but leaves the ResponseWriter
// untouched when skip reports true, preserving io.ReaderFrom on bulk routes.
func CompressExcept(skip func(*http.Request) bool, types ...string) func(http.Handler) http.Handler {
	return CompressWithExclusions(skip, nil, types...)
}

// CompressWithExclusions encodes responses of the given media types (the
// default list when none are named) in the content coding the request's
// Accept-Encoding weights highest (see NegotiateCoding), and adds
// Vary: Accept-Encoding to every response whose coding it negotiates,
// including those that stay identity, so a cache keeps one per coding.
//
// It has two exclusions. skipRequest is decided before the handler runs, and
// a request it reports gets the ResponseWriter untouched, as in
// CompressExcept. skipResponse is decided when the handler writes its status,
// once the response header is known: a response it reports reaches the wire
// identity-encoded with no Content-Encoding or Vary added. Either exclusion
// may be nil. Responses that already declare a content coding or a
// Content-Range, and 204, 206 and 304 responses, are never negotiated; a
// route that negotiates adds Vary to its own 304 (see AddVary).
//
// A response whose request accepts neither an offered coding nor identity
// goes out identity-encoded with the handler's status, which RFC 9110 12.5.3
// permits: the handler has already run, so answering 406 here would discard
// the outcome of a request that took effect. Unless the client refused
// identity, a body shorter than minEncodedLength stays identity with its
// exact Content-Length, whether its handler declared that length or the body
// simply ended that short. An encoded response keeps a Content-Length, of the
// encoded body, when its handler declared one of at most maxHeldLength, did
// not flush, and declared no trailers. A response that declares trailers
// loses its declared length in either coding, because net/http sends trailers
// only after a chunked body. A HEAD response gets the header its GET would,
// without running an encoder: the declared length when it stays identity, and
// no Content-Length when it would be encoded. A HEAD handler that declares no
// length leaves the GET's coding unknown, so its response claims none.
//
// A held response is sent only when the handler returns. If it panics,
// nothing held reaches the client and the fields describing its body are
// removed from the header, so a recoverer outside the compressor can still
// answer an empty 500, and net/http can abort the connection on
// http.ErrAbortHandler. A recoverer inside the compressor needs
// AbandonOnPanic just inside it to do the same (#5240).
func CompressWithExclusions(skipRequest func(*http.Request) bool, skipResponse func(*http.Request, http.Header) bool, types ...string) func(http.Handler) http.Handler {
	if len(types) == 0 {
		types = defaultCompressibleTypes
	}
	c := &compressor{types: make(map[string]struct{}, len(types)), skipResponse: skipResponse}
	for _, t := range types {
		c.types[t] = struct{}{}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if skipRequest != nil && skipRequest(r) {
				next.ServeHTTP(w, r)
				return
			}
			coding, identityRefused := negotiate(r.Header.Values("Accept-Encoding"), serverOrder[:])
			cw := &compressWriter{ResponseWriter: w, r: r, c: c, coding: coding, identityRefused: identityRefused}
			defer cw.release()
			next.ServeHTTP(cw, r)
			if cw.committedAbandon {
				// A recoverer inside this middleware answered a panic after
				// the encoded response had gone out (AbandonOnPanic marked
				// it). Its status can't replace the one sent, so the
				// connection is broken rather than the stream ended.
				panic(http.ErrAbortHandler)
			}
			if !cw.decided {
				// net/http sends 200 for a handler that wrote nothing; deciding
				// it here gives a HEAD handler that sets only header fields the
				// Vary its GET gets.
				cw.WriteHeader(http.StatusOK)
			}
			cw.close()
		})
	}
}

type compressor struct {
	types        map[string]struct{}
	skipResponse func(*http.Request, http.Header) bool
}

// negotiates reports whether the coding of a response with this status and
// header depends on Accept-Encoding. It runs after skipResponse, which may
// have declared one.
func (c *compressor) negotiates(status int, h http.Header) bool {
	if status == http.StatusNoContent || status == http.StatusNotModified || status == http.StatusPartialContent {
		return false
	}
	// A Content-Range names identity bytes, and a coding already declared
	// (identity included) is the handler's decision.
	if h.Get("Content-Encoding") != "" || h.Get("Content-Range") != "" {
		return false
	}
	mediaType, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	_, ok := c.types[strings.ToLower(strings.TrimSpace(mediaType))]
	return ok
}

// minEncodedLength is the shortest body the compressor encodes for a client
// that accepts identity. Playback progress replies (about 80 bytes) grew by a
// fifth under gzip before the headers were counted. A response without a
// declared length waits for this many bytes before it commits to a coding.
const minEncodedLength = 256

// maxHeldLength is the largest declared Content-Length whose encoded body the
// compressor holds until the handler returns, so it can go out in one write
// with its encoded length. Without a length, net/http sends a body that
// outgrows its 2 KiB buffer chunked, and closes the connection after it for an
// HTTP/1.0 client. A longer body, or one whose handler flushes, streams.
const maxHeldLength = 8 << 20

// ExceedsHeldLength reports whether h declares a Content-Length longer than
// the compressor holds, so that, encoded, its body would go out without a
// length. A skipResponse rule for a client that needs the length leaves such
// a response identity-encoded.
func ExceedsHeldLength(h http.Header) bool {
	n, err := strconv.ParseInt(h.Get("Content-Length"), 10, 64)
	return err == nil && n > maxHeldLength
}

// maxPooledHeld is the largest held-body buffer kept for reuse, so a
// rare large response does not pin its buffer for the small ones after it.
const maxPooledHeld = 64 << 10

var heldBodies sync.Pool

// heldBody is where a held response waits: the encoder's output for a
// declared length, or the raw bytes so far for a response without one. Once
// the response streams, what its encoder writes passes through to out.
type heldBody struct {
	buf bytes.Buffer
	out io.Writer
}

func (b *heldBody) Write(p []byte) (int, error) {
	if b.out != nil {
		return b.out.Write(p)
	}
	return b.buf.Write(p)
}

// compressWriter decides on the first final status whether the response is
// encoded, and takes an encoder from the coding's pool only once it is, so a
// response that stays identity, and every HEAD response, never touches one.
// A response with a declared length of at most maxHeldLength is held encoded,
// and one without a declared length is held raw until it reaches
// minEncodedLength: its status, header and body reach the ResponseWriter only
// at close, or when it streams.
type compressWriter struct {
	http.ResponseWriter
	r       *http.Request
	c       *compressor
	coding  *coding
	enc     encoder
	decided bool
	// identityRefused lets a short body be encoded.
	identityRefused bool
	// discard drops the body of a HEAD response that would be encoded.
	discard bool
	// held is a held response's buffer, and status and header are what it was
	// written with. sniffing marks one held raw for lack of a declared length;
	// remaining counts down its declared length, or the bytes it may hold raw.
	held      *heldBody
	sniffing  bool
	status    int
	header    http.Header
	remaining int64
	// committedAbandon is set when abandon dropped an encoded response whose
	// status had already gone out. Later writes are dropped, and the
	// compressor breaks the connection once the handler chain returns.
	committedAbandon bool
}

func (w *compressWriter) WriteHeader(status int) {
	if w.committedAbandon {
		return
	}
	// Informational statuses precede the final header and decide nothing;
	// net/http would keep the first final status.
	if w.decided || status < http.StatusOK {
		if !w.holding() {
			w.ResponseWriter.WriteHeader(status)
		}
		return
	}
	w.decided = true
	h := w.Header()
	if (w.c.skipResponse != nil && w.c.skipResponse(w.r, h)) || !w.c.negotiates(status, h) {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	AddVary(h, "Accept-Encoding")
	n, err := strconv.ParseInt(h.Get("Content-Length"), 10, 64)
	declared := err == nil && n >= 0
	// Identity: the client prefers it or accepts nothing this package
	// produces, or the body is too short to gain.
	identity := w.coding == nil || declared && n < minEncodedLength && !w.identityRefused
	trailers := hasTrailers(h)
	if trailers {
		// net/http sends trailers only after a chunked body, so a response
		// that declares them streams without a length, in either coding.
		h.Del("Content-Length")
	}
	switch {
	case identity:
		w.ResponseWriter.WriteHeader(status)
	case trailers:
		w.startEncoding(status)
	case declared && n <= maxHeldLength && w.r.Method != http.MethodHead:
		// Encode into the hold, to send with the encoded length.
		w.hold(status, n)
		w.header.Set("Content-Encoding", w.coding.name)
		w.enc = w.coding.get(w.held)
	case !declared && !w.identityRefused:
		// Hold raw until the body proves long enough to encode.
		w.hold(status, minEncodedLength-1)
		w.sniffing = true
	default:
		w.startEncoding(status)
	}
}

// hasTrailers reports whether h declares trailer fields, by a Trailer field
// or a key carrying http.TrailerPrefix.
func hasTrailers(h http.Header) bool {
	if _, ok := h["Trailer"]; ok {
		return true
	}
	for k := range h {
		if strings.HasPrefix(k, http.TrailerPrefix) {
			return true
		}
	}
	return false
}

// startEncoding sends the status with the live header marked encoded and
// without a length, then routes later writes through a pooled encoder. A HEAD
// response gets the same header and no encoder, and its body is dropped.
func (w *compressWriter) startEncoding(status int) {
	h := w.Header()
	h.Set("Content-Encoding", w.coding.name)
	h.Del("Content-Length")
	w.ResponseWriter.WriteHeader(status)
	if w.r.Method == http.MethodHead {
		w.discard = true
		return
	}
	w.enc = w.coding.get(w.ResponseWriter)
}

// hold defers the response to close. The header is copied now so that, as
// with net/http, a change the handler makes after WriteHeader is not sent;
// what the hold adds goes in the copy, so the live header stays the
// handler's for a recoverer to answer a panic with.
func (w *compressWriter) hold(status int, limit int64) {
	b, ok := heldBodies.Get().(*heldBody)
	if !ok {
		b = new(heldBody)
	}
	w.held, w.status, w.header, w.remaining = b, status, w.Header().Clone(), limit
}

func (w *compressWriter) holding() bool { return w.held != nil && w.held.out == nil }

// restoreHeldHeader makes the live header the one the handler wrote its
// status with, keeping trailers the handler has set since under
// http.TrailerPrefix, and reports whether there are any. A held response
// never declared trailers when it was written (see hasTrailers), so the copy
// holds no such key to overwrite them.
func (w *compressWriter) restoreHeldHeader() (trailers bool) {
	h := w.Header()
	for k := range h {
		if strings.HasPrefix(k, http.TrailerPrefix) {
			trailers = true
		} else {
			delete(h, k)
		}
	}
	maps.Copy(h, w.header)
	return trailers
}

// stream ends a hold early, and the header goes out without a length. A held
// encoded body sends what its encoder has produced and passes the rest
// through; a raw one commits to the coding and feeds what it held to the
// encoder.
func (w *compressWriter) stream() error {
	b := w.held
	w.restoreHeldHeader()
	if w.sniffing {
		w.held, w.header = nil, nil
		defer releaseHeldBody(b)
		w.startEncoding(w.status)
		if w.enc == nil || b.buf.Len() == 0 {
			return nil
		}
		_, err := w.enc.Write(b.buf.Bytes())
		return err
	}
	w.Header().Del("Content-Length")
	w.ResponseWriter.WriteHeader(w.status)
	b.out = w.ResponseWriter
	if b.buf.Len() == 0 {
		return nil
	}
	_, err := w.ResponseWriter.Write(b.buf.Bytes())
	b.buf.Reset()
	return err
}

func (w *compressWriter) Write(p []byte) (int, error) {
	if w.committedAbandon {
		return len(p), nil
	}
	if !w.decided {
		w.WriteHeader(http.StatusOK)
	}
	if w.holding() && int64(len(p)) <= w.remaining {
		w.remaining -= int64(len(p))
		if w.sniffing {
			return w.held.buf.Write(p)
		}
		return w.enc.Write(p)
	}
	if w.holding() {
		// A body longer than its declared length, or one without a declared
		// length that reaches minEncodedLength, streams, so the hold stays
		// bounded.
		if err := w.stream(); err != nil {
			return 0, err
		}
	}
	switch {
	case w.discard:
		return len(p), nil
	case w.enc != nil:
		return w.enc.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

// Flush pushes what the encoder holds to the client, which ends a hold. Like
// net/http, a flush before any write commits a 200.
func (w *compressWriter) Flush() {
	if !w.decided {
		w.WriteHeader(http.StatusOK)
	}
	if w.holding() {
		_ = w.stream()
	}
	if w.enc != nil {
		_ = w.enc.Flush()
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

// Hijack is what the WebSocket upgrader asserts before it has written
// anything: gorilla answers 500 when the writer it is handed lacks it.
// io.ReaderFrom is deliberately absent: an encoded body cannot use sendfile,
// and the bulk routes that rely on it bypass the compressor through
// skipRequest.
func (w *compressWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		// The connection is the handler's now; nothing more goes through w.
		w.decided = true
	}
	return conn, rw, err
}

func (w *compressWriter) Push(target string, opts *http.PushOptions) error {
	if p, ok := w.ResponseWriter.(http.Pusher); ok {
		return p.Push(target, opts)
	}
	return http.ErrNotSupported
}

// Unwrap lets http.ResponseController reach the connection's deadlines.
func (w *compressWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// close runs when the handler returns. It ends the encoded body, returns the
// encoder to its pool, and sends a held response with its length: the encoded
// length, or for a body held raw, its own. A HEAD handler that wrote no body
// and declared no length gets no length, as from net/http, and so does a
// response that has set trailers since it was held. A client that has gone
// makes the final write fail, which nobody can act on.
func (w *compressWriter) close() {
	if w.enc != nil {
		_ = w.enc.Close()
		w.coding.put(w.enc)
		w.enc = nil
	}
	b := w.held
	if b == nil {
		return
	}
	if b.out == nil {
		trailers := w.restoreHeldHeader()
		n := b.buf.Len()
		switch {
		case trailers:
			w.Header().Del("Content-Length")
		case n > 0 || w.r.Method != http.MethodHead:
			w.Header().Set("Content-Length", strconv.Itoa(n))
		}
		w.ResponseWriter.WriteHeader(w.status)
		if n > 0 {
			_, _ = w.ResponseWriter.Write(b.buf.Bytes())
		}
	}
	w.held, w.header = nil, nil
	releaseHeldBody(b)
}

// release runs after close, or in its place when the handler panics. Then it
// sends nothing: a held response stays unsent and an encoded stream stays
// unterminated, so the panic reaches the client as net/http or a recoverer
// handles it rather than as a complete-looking truncated body. A held
// response's header is still unsent, so release removes the fields that
// describe its body, and a recoverer's 500 does not claim the abandoned
// length, coding, type, validators or freshness. The held buffer goes back to
// its pool; the encoder, which the panic may have interrupted mid-write, is
// left to the collector.
func (w *compressWriter) release() {
	w.enc = nil
	b := w.held
	if b == nil {
		return
	}
	if w.holding() {
		DropRepresentation(w.Header())
	}
	w.held, w.header = nil, nil
	releaseHeldBody(b)
}

// DropRepresentation removes the fields that describe a body from the header of
// a response a panic abandoned before any of it was sent.
func DropRepresentation(h http.Header) {
	for _, k := range abandonedFields {
		h.Del(k)
	}
	for k := range h {
		if strings.HasPrefix(k, http.TrailerPrefix) {
			delete(h, k)
		}
	}
}

// Abandoner is a response writer that holds a body, mounted between the
// compressor and the recoverer. AbandonOnPanic calls AbandonResponse, which
// drops what is held and starts over for the recoverer's response. It does
// nothing once the response has gone to the writer below.
type Abandoner interface {
	AbandonResponse()
}

// AbandonOnPanic is for a recoverer mounted inside the compressor, as both
// listeners mount theirs: mounted just inside that recoverer, it abandons the
// compressor's response while a handler's panic unwinds, before the recoverer
// answers it. A held response is dropped, so the recoverer's status and body
// are written in its place. An encoded response already streaming can't be
// replaced, so it is left without the coding's end and the compressor breaks
// the connection once the recoverer has returned. Without this the
// recoverer's 500 reaches a writer that has decided, which drops it as
// net/http drops a second status, and the handler's partial body is sent as
// finished. It does not recover the panic.
func AbandonOnPanic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		returned := false
		defer func() {
			if !returned {
				abandonResponse(w)
			}
		}()
		next.ServeHTTP(w, r)
		returned = true
	})
}

// abandonResponse abandons the writers that hold a response in w's Unwrap
// chain: each Abandoner, then the compressor's.
func abandonResponse(w http.ResponseWriter) {
	for w != nil {
		if cw, ok := w.(*compressWriter); ok {
			cw.abandon()
			return
		}
		if a, ok := w.(Abandoner); ok {
			a.AbandonResponse()
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = u.Unwrap()
	}
}

// abandon ends a response whose handler panicked, before a recoverer answers
// it. A held response is dropped as release drops it, and the writer starts
// over undecided, so the recoverer's response is negotiated like any other.
// An encoded response whose status has gone out is marked committedAbandon
// and its encoder dropped, so it never gets the coding's end. A response sent
// as identity, or a HEAD response, is left alone: its status is out and its
// body is the handler's, as without the compressor.
func (w *compressWriter) abandon() {
	if w.committedAbandon {
		return
	}
	if w.holding() {
		w.release()
		w.decided, w.sniffing, w.remaining = false, false, 0
		return
	}
	if w.enc != nil {
		// Streaming, or held and then streamed: the status has gone out.
		w.committedAbandon = true
		w.enc = nil
	}
}

// abandonedFields are the header fields DropRepresentation removes.
var abandonedFields = [...]string{
	"Cache-Control", "Content-Disposition", "Content-Encoding", "Content-Language",
	"Content-Length", "Content-Location", "Content-Type", "ETag", "Expires",
	"Last-Modified", "Trailer",
}

// releaseHeldBody returns b to its pool. The pooled encoder still points at b
// until its next Reset, so a large buffer is dropped rather than left
// reachable through it.
func releaseHeldBody(b *heldBody) {
	if b.buf.Cap() > maxPooledHeld {
		b.buf = bytes.Buffer{}
	} else {
		b.buf.Reset()
	}
	b.out = nil
	heldBodies.Put(b)
}
