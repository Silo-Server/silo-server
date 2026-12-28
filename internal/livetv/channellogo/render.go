package channellogo

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/imageutil"
)

// Sizes are the variants a logo is stored and served at: the longest edge in
// device pixels, the logo fitted inside that square without distortion and
// never enlarged. A request asks for one with w and gets the smallest that
// is at least as large, or the largest. 64 is a small tile at twice its
// size, 256 the largest tile a client draws.
var Sizes = []int{64, 128, 256}

// DefaultSize is what a request that names no w gets.
const DefaultSize = 256

// Bounds of one logo.
const (
	// MaxLogoBytes is the largest body read. A logo is a small picture;
	// a provider's few hundred kilobytes fit many times over.
	MaxLogoBytes = 2 << 20
	// MaxLogoEdge and MaxLogoPixels bound the picture the bytes declare,
	// read from its header before anything is decoded: a small file can
	// declare a vast raster.
	MaxLogoEdge   = 4096
	MaxLogoPixels = 8_000_000
	// decodeTimeout bounds the decode and encode of one logo. A logo that
	// takes longer is refused; the work itself runs to its end in the
	// background, holding its slot, so slow ones cannot pile up.
	decodeTimeout = 5 * time.Second
	// decodeSlots is how many logos are decoded at once, on top of the
	// process's own image budget (imageutil).
	decodeSlots = 2
)

// acceptedTypes are the formats a logo may be, as its bytes say; the type a
// response declares is not read. An animated GIF or WebP gives its first
// frame. SVG is refused: the image library reads one only for sources an
// operator chose, since what it costs to draw is not bounded by its declared
// size (imageutil.Rasterize), and a provider's logo host is not that.
var acceptedTypes = []string{"image/png", "image/jpeg", "image/webp", "image/gif"}

// Failure codes: why a logo could not be had. Only these are logged.
const (
	codeNotFound    = "not_found"
	codeDenied      = "denied"
	codeBlocked     = "blocked_address"
	codeUnreachable = "unreachable"
	codeTooLarge    = "too_large"
	codeNotImage    = "not_an_image"
	codeTooBig      = "too_many_pixels"
	codeDecodeSlow  = "decode_timeout"
	codeDecodeBusy  = "decode_busy"
	codeStorage     = "cache_write_failed"
	codeStoreRead   = "store_read_failed"
	codeBusy        = "busy"
	// codeSourceOff: the logo's source is off, so it is not asked.
	codeSourceOff = "source_off"
)

// failure is why a fetch gave no logo. A permanent one is remembered for a
// day, a transient one for minutes, growing with each repeat; one that was
// busy (the queue or the server's image decoding was full, or nobody waited any
// more) is not remembered at all.
type failure struct {
	code      string
	permanent bool
}

func (f *failure) Error() string { return "channel logo: " + f.code }

// busy reports a logo that found no room, in the queue or to be decoded, which
// says nothing of the logo.
func (f *failure) busy() bool { return f.code == codeBusy || f.code == codeDecodeBusy }

func permanent(code string) error { return &failure{code: code, permanent: true} }
func transient(code string) error { return &failure{code: code} }

var errBusy = &failure{code: codeBusy}

// errSourceOff is a fetch refused because the logo's source is off: it is
// held against nothing, and the source is not asked.
var errSourceOff = &failure{code: codeSourceOff}

// failureCode is the code of err, for the log.
func failureCode(err error) string {
	var f *failure
	if errors.As(err, &f) {
		return f.code
	}
	return codeUnreachable
}

// renderer decodes and encodes logos within the bounds above.
type renderer struct {
	slots chan struct{}
	kind  Kind
}

func newRendererFor(kind Kind) *renderer {
	return &renderer{slots: make(chan struct{}, decodeSlots), kind: kind}
}

// budgetWait bounds how long a logo waits for room in the process's image
// decode budget, which a library scan can fill. A logo that does not get
// room is busy, tried again later, and never judged by it.
const budgetWait = 20 * time.Second

// render checks data and makes every variant of Sizes, as WebP with
// transparency kept and metadata stripped, from one decode of the source.
// Waiting for a decode slot and for the shared decode budget is not timed
// against the logo; only the decode is, by decodeTimeout.
func (r *renderer) render(ctx context.Context, data []byte) (map[int][]byte, error) {
	if !slices.Contains(acceptedTypes, http.DetectContentType(data)) {
		return nil, permanent(codeNotImage)
	}
	width, height, err := imageutil.Size(data)
	if err != nil {
		return nil, permanent(codeNotImage)
	}
	if width <= 0 || height <= 0 || width > r.kind.MaxEdge || height > r.kind.MaxEdge ||
		int64(width)*int64(height) > r.kind.MaxPixels {
		return nil, permanent(codeTooBig)
	}
	select {
	case r.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, transient(codeDecodeBusy)
	}
	waitCtx, cancel := context.WithTimeout(ctx, budgetWait)
	defer cancel()
	reservation, err := imageutil.Reserve(waitCtx, data)
	if err != nil {
		<-r.slots
		if errors.Is(err, imageutil.ErrBusy) {
			return nil, transient(codeDecodeBusy)
		}
		return nil, permanent(codeNotImage)
	}
	type result struct {
		variants map[int][]byte
		err      error
	}
	done := make(chan result, 1)
	go func() {
		// The slot and the reservation are held until the decode ends, even
		// one given up on below, so slow ones cannot pile up.
		defer func() { <-r.slots }()
		defer reservation.Release()
		out, err := reservation.EncodeWebPLadder(r.kind.Sizes)
		if err != nil {
			done <- result{err: err}
			return
		}
		variants := make(map[int][]byte, len(r.kind.Sizes))
		for i, edge := range r.kind.Sizes {
			variants[edge] = out[i]
		}
		done <- result{variants: variants}
	}()
	timer := time.NewTimer(decodeTimeout)
	defer timer.Stop()
	select {
	case res := <-done:
		if res.err != nil {
			return nil, permanent(codeNotImage)
		}
		return res.variants, nil
	case <-timer.C:
		// A slow decode may be the server's load as much as the logo: tried
		// again later, with the transient backoff.
		return nil, transient(codeDecodeSlow)
	}
}
