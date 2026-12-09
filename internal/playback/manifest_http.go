package playback

import (
	"bytes"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
)

const (
	// hlsManifestCompressMinBytes is the smallest uncompressed playlist size
	// that WriteHLSManifest encodes when the client admits identity. Master
	// playlists (typically 300-700 B) shrink by ~60% at 256 B+, while tiny
	// payloads under 256 B rarely shrink once framing and headers are counted.
	hlsManifestCompressMinBytes = 256

	hlsManifestGzipLevel      = 6
	hlsManifestBrotliQuality  = 4
	hlsManifestBrotliLGWin    = 18
	hlsManifestZstdWindowSize = 1 << 19 // 512 KiB bounded history, matching httpstream
)

type manifestCoding struct {
	name       string
	alias      string
	newEncoder func() manifestEncoder
	pool       sync.Pool
}

type manifestEncoder interface {
	io.WriteCloser
	Reset(dst io.Writer)
}

// manifestCodings lists the HLS manifest content codings in server preference
// order on equal client weights: zstd gives the highest compression ratio and
// lowest CPU on repetitive playlists, brotli is nearly as small with broad
// browser and URLSession support, and gzip is universally supported by
// AVPlayer, ExoPlayer, and Jellyfin clients.
var manifestCodings = [...]*manifestCoding{
	{name: "zstd", newEncoder: func() manifestEncoder { return newManifestZstdEncoder() }},
	{name: "br", newEncoder: func() manifestEncoder { return newManifestBrotliEncoder() }},
	{name: "gzip", alias: "x-gzip", newEncoder: func() manifestEncoder { return newManifestGzipEncoder() }},
}

func newManifestZstdEncoder() *zstd.Encoder {
	e, err := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedDefault),
		zstd.WithEncoderConcurrency(1),
		zstd.WithWindowSize(hlsManifestZstdWindowSize),
		zstd.WithLowerEncoderMem(true),
		zstd.WithZeroFrames(true),
	)
	if err != nil {
		panic(err)
	}
	return e
}

func newManifestBrotliEncoder() *brotli.Writer {
	return brotli.NewWriterOptions(nil, brotli.WriterOptions{
		Quality: hlsManifestBrotliQuality,
		LGWin:   hlsManifestBrotliLGWin,
	})
}

func newManifestGzipEncoder() *gzip.Writer {
	w, err := gzip.NewWriterLevel(nil, hlsManifestGzipLevel)
	if err != nil {
		panic(err)
	}
	return w
}

func (c *manifestCoding) encode(raw []byte) ([]byte, bool) {
	var buf bytes.Buffer
	if capHint := len(raw) / 8; capHint > 64 {
		buf.Grow(capHint)
	} else {
		buf.Grow(64)
	}

	enc, ok := c.pool.Get().(manifestEncoder)
	if !ok {
		enc = c.newEncoder()
	}
	enc.Reset(&buf)

	_, writeErr := enc.Write(raw)
	closeErr := enc.Close()
	if writeErr != nil || closeErr != nil {
		return nil, false
	}

	// Detach buf before returning the encoder to the pool so a large manifest's
	// output buffer cannot remain pinned by an idle pooled encoder.
	enc.Reset(io.Discard)
	c.pool.Put(enc)
	return buf.Bytes(), true
}

// ManifestRelayAcceptEncoding returns the Accept-Encoding value a pass-through
// relay hop should send upstream for an HLS playlist so Go's http.Transport
// does not strip Content-Length via transparent decompression.
//
// It advertises every supported coding the client admits over identity, ordered
// by client weight (with server preference breaking ties), so a newer transcode
// node picks zstd or br while an older gzip-only node falls back to gzip
// instead of uncompressed identity during rolling upgrades.
func ManifestRelayAcceptEncoding(r *http.Request) string {
	if r == nil {
		return "identity"
	}
	weights, star, identity := acceptManifestWeights(r.Header.Values("Accept-Encoding"))
	if identity < 0 {
		identity = star
	}
	type offered struct {
		name string
		q    float64
		rank int
	}
	var accepted []offered
	for i, q := range weights {
		if q < 0 {
			q = star
		}
		if q > 0 && q >= identity {
			accepted = append(accepted, offered{name: manifestCodings[i].name, q: q, rank: i})
		}
	}
	if len(accepted) == 0 {
		return "identity"
	}
	slices.SortStableFunc(accepted, func(a, b offered) int {
		if a.q > b.q {
			return -1
		}
		if a.q < b.q {
			return 1
		}
		return a.rank - b.rank
	})
	allEqual := true
	for _, item := range accepted[1:] {
		if item.q != accepted[0].q {
			allEqual = false
			break
		}
	}
	var b strings.Builder
	for i, item := range accepted {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(item.name)
		if !allEqual {
			q := math.Round(item.q*1000) / 1000
			if q <= 0 {
				q = 0.001
			}
			if q < 1 {
				b.WriteString(";q=")
				b.WriteString(strconv.FormatFloat(q, 'f', -1, 64))
			}
		}
	}
	if identity == 0 {
		b.WriteString(", identity;q=0")
	}
	return b.String()
}

// WriteHLSManifest writes an in-memory HLS playlist with an explicit
// Content-Length. Playlists at or above 256 bytes are compressed in memory
// using the highest-weighted coding the client advertises (zstd, br, or gzip),
// preserving non-chunked framing and shrinking VOD playlists by ~20-100x on the
// wire.
//
// Callers may pre-set Content-Type (defaults to application/vnd.apple.mpegurl)
// and Cache-Control (defaults to "no-store, no-transform, max-age=0"); any
// caller-supplied Cache-Control has no-transform appended if absent so proxies
// and CDNs do not re-encode the playlist and strip Content-Length.
func WriteHLSManifest(w http.ResponseWriter, r *http.Request, manifest []byte) {
	h := w.Header()
	if h.Get("Content-Type") == "" {
		h.Set("Content-Type", "application/vnd.apple.mpegurl")
	}
	// no-transform keeps proxies and CDNs from re-encoding the playlist,
	// which drops the Content-Length below (Cloudflare does).
	if cc := h.Get("Cache-Control"); cc == "" {
		h.Set("Cache-Control", "no-store, no-transform, max-age=0")
	} else if !headerContainsToken(h.Values("Cache-Control"), "no-transform") {
		h.Set("Cache-Control", cc+", no-transform")
	}
	if !headerContainsToken(h.Values("Vary"), "Accept-Encoding") {
		h.Add("Vary", "Accept-Encoding")
	}

	payload := manifest
	if coding, identityRefused := negotiateManifestCoding(r); coding != nil && (identityRefused || len(manifest) >= hlsManifestCompressMinBytes) {
		if compressed, ok := coding.encode(manifest); ok && (identityRefused || len(compressed) < len(manifest)) {
			h.Set("Content-Encoding", coding.name)
			payload = compressed
		}
	}

	// The playlist is complete in memory, so state its exact wire length.
	// Without it a playlist past net/http's small write buffer goes out
	// chunked, and a player that opens HLS sources with a ranged byte reader
	// takes a length-less 200 for a non-seekable stream.
	h.Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(http.StatusOK)
	if r == nil || r.Method != http.MethodHead {
		_, _ = w.Write(payload) //nolint:gosec // G705: HLS playlist served as application/vnd.apple.mpegurl or application/x-mpegURL, never HTML
	}
}

func negotiateManifestCoding(r *http.Request) (*manifestCoding, bool) {
	if r == nil {
		return nil, false
	}
	weights, star, identity := acceptManifestWeights(r.Header.Values("Accept-Encoding"))
	var best *manifestCoding
	bestQ := 0.0
	for i, q := range weights {
		if q < 0 {
			q = star
		}
		if q > bestQ {
			best, bestQ = manifestCodings[i], q
		}
	}
	if identity < 0 {
		identity = star
	}
	if identity > bestQ {
		best = nil
	}
	return best, identity == 0
}

// acceptManifestWeights reads RFC 9110 Accept-Encoding field lines into a
// weight per offered coding, the `*` weight, and the identity weight; -1 marks
// one not named.
func acceptManifestWeights(values []string) (weights [len(manifestCodings)]float64, star, identity float64) {
	for i := range weights {
		weights[i] = -1
	}
	star, identity = -1, -1
	for _, value := range values {
		for element := range strings.SplitSeq(value, ",") {
			name, params, _ := strings.Cut(element, ";")
			name = strings.TrimSpace(name)
			q, ok := parseQValue(params)
			if !ok || name == "" {
				continue
			}
			if name == "*" {
				star = q
				continue
			}
			if strings.EqualFold(name, "identity") {
				identity = q
				continue
			}
			for i, c := range manifestCodings {
				if strings.EqualFold(name, c.name) || (c.alias != "" && strings.EqualFold(name, c.alias)) {
					weights[i] = q
				}
			}
		}
	}
	return weights, star, identity
}

func parseQValue(params string) (float64, bool) {
	q := 1.0
	for param := range strings.SplitSeq(params, ";") {
		key, value, hasEq := strings.Cut(strings.TrimSpace(param), "=")
		if !strings.EqualFold(strings.TrimSpace(key), "q") {
			continue
		}
		if !hasEq {
			return 0, false
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || !(v >= 0 && v <= 1) {
			return 0, false
		}
		q = v
	}
	return q, true
}

func headerContainsToken(values []string, token string) bool {
	for _, value := range values {
		for part := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}
