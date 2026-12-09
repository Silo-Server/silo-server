package apiv2

import (
	"bytes"
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/andybalholm/brotli"
	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
)

// IdentityEncoded is the API listener's response-time compression exclusion
// for the v2 subtree: a v2 response that carries a strong ETag is served
// identity-encoded, whatever Accept-Encoding asked for. RFC 9110 8.8.1 makes
// a strong validator name the representation data, content coding included,
// so a compressed body and an identity body may not share the strong tag
// RenderETag produces from (scope, id, version) alone. Leaving strong
// validator-bearing responses uncompressed keeps one tag per version, so a
// client echoing the tag it received in If-Match or If-None-Match names the
// same version whichever coding it accepted.
//
// Weak ETags (`W/"..."`) identify semantic equivalence regardless of content
// coding (RFC 9110 8.8.1 & 8.8.3.2) and cannot satisfy If-Match, so responses
// carrying only a weak validator — such as capability documents, openapi.json,
// settings/contract, and bundled docs assets — remain eligible for HTTP
// compression. A request that forbids identity outright on a strong-validator
// operation never reaches this point: encodingGuard answers it 406.
// Strong-validator responses also forbid intermediary transformations, which
// could otherwise compress the identity body and weaken the validator before a
// client sees it.
func IdentityEncoded(r *http.Request, h http.Header) bool {
	if !strings.HasPrefix(r.URL.Path, Prefix+"/") {
		return false
	}
	etag := strings.TrimSpace(h.Get(etagField))
	if etag == "" || strings.HasPrefix(etag, "W/") {
		return false
	}
	// Some proxy gzip filters ignore no-transform but leave an explicit
	// content coding alone. Declare identity to preserve the strong ETag.
	h.Set("Content-Encoding", codingIdentity)
	policy := strings.Join(h.Values("Cache-Control"), ", ")
	for directive := range strings.SplitSeq(policy, ",") {
		if strings.EqualFold(strings.TrimSpace(directive), "no-transform") {
			return true
		}
	}
	if policy != "" {
		policy += ", "
	}
	h.Set("Cache-Control", policy+"no-transform")
	return true
}

// encodingGuard is the request-time half of the identity rule. An operation
// whose output declares a strong ETag (guarded, create-only, or strong
// conditional reads) is identity-only, and RFC 9110 12.5.3 forbids sending a
// coding the client refused: an Accept-Encoding that excludes identity
// (`identity;q=0`, or `*;q=0` without identity listed positively) is the 406
// problem rather than an identity body the client said it cannot take.
// Operations declaring WeakValidator are compressed normally and pass through;
// on 304 Not Modified, encodingGuard adds Vary: Accept-Encoding (RFC 9110
// 15.4.5) so revalidation responses carry the same Vary as their 200 answers
// while bufferedWriter has not yet flushed headers.
func encodingGuard(ctx huma.Context, next func(huma.Context)) {
	if identityOnly, _ := ctx.Operation().Metadata[metaIdentityOnly].(bool); identityOnly {
		r, w := humachi.Unwrap(ctx)
		if values, present := r.Header["Accept-Encoding"]; present && identityForbidden(strings.Join(values, ",")) {
			writeProblem(w, r, NewProblem(TypeNotAcceptable,
				"This response carries a strong validator and is served identity-encoded; Accept-Encoding must not exclude identity."))
			return
		}
	}
	next(ctx)
	if weakValidator, _ := ctx.Operation().Metadata[metaWeakValidator].(bool); weakValidator && ctx.Status() == http.StatusNotModified {
		_, w := humachi.Unwrap(ctx)
		addVaryAcceptEncoding(w.Header())
	}
}

func addVaryAcceptEncoding(h http.Header) {
	for _, value := range h.Values("Vary") {
		for token := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "Accept-Encoding") {
				return
			}
		}
	}
	h.Add("Vary", "Accept-Encoding")
}

// Content coding names used for v2 identity enforcement and precompressed
// build-static documents.
const (
	codingIdentity = "identity"
	codingBrotli   = "br"
	codingZstd     = "zstd"
	codingGzip     = "gzip"
	// staticBrotliQuality and staticGzipLevel run at most once per process per
	// build-static asset via sync.Once, trading a one-time ~40 ms encode on
	// the largest artifact (openapi.json) for 96% smaller wire transfers and
	// zero per-request compression CPU thereafter.
	staticBrotliQuality = 6
	staticGzipLevel     = 6
	staticZstdWindow    = 1 << 19
)

// staticAsset caches lazily precompressed br, zstd, and gzip representations
// of a build-immutable response body (openapi.json, settings/contract, bundled
// docs assets). Precompressing once avoids re-encoding multi-megabyte bodies
// per request, keeps exact Content-Length even for payloads above the
// streaming middleware's hold limit (openapi.json is >8 MiB), and preserves
// accurate Content-Length on HEAD requests.
type staticAsset struct {
	load func() ([]byte, error)

	rawOnce  sync.Once
	rawBody  []byte
	rawErr   error
	brOnce   sync.Once
	brBody   []byte
	brErr    error
	zstdOnce sync.Once
	zstdBody []byte
	zstdErr  error
	gzipOnce sync.Once
	gzipBody []byte
	gzipErr  error
}

func newStaticBytes(raw []byte) *staticAsset {
	return &staticAsset{load: func() ([]byte, error) { return raw, nil }}
}

func newStaticAsset(load func() ([]byte, error)) *staticAsset {
	return &staticAsset{load: load}
}

func (a *staticAsset) rawBytes() ([]byte, error) {
	a.rawOnce.Do(func() { a.rawBody, a.rawErr = a.load() })
	return a.rawBody, a.rawErr
}

func acceptEncodingFrom(ctx context.Context) []string {
	if r := requestFrom(ctx); r != nil {
		return r.Header.Values("Accept-Encoding")
	}
	return nil
}

// selectEncoding picks the best accepted content coding for acceptEncoding and
// returns the body bytes and Content-Encoding value ("" when no supported
// coding was negotiated, so outer middleware stays a no-op except Vary). When
// a coding was negotiated but the encoded bytes are not smaller than raw and
// identity is acceptable, codingIdentity is returned so the handler explicitly
// declares Content-Encoding: identity + Vary: Accept-Encoding and prevents
// outer httpstream middleware from dynamically re-compressing (or corrupting
// Content-Length on HEAD).
func (a *staticAsset) selectEncoding(acceptEncoding []string) ([]byte, string, error) {
	raw, err := a.rawBytes()
	if err != nil {
		return nil, "", err
	}
	coding, identityRefused := negotiateStaticCoding(acceptEncoding)
	if coding == "" {
		return raw, "", nil
	}
	var encoded []byte
	switch coding {
	case codingBrotli:
		a.brOnce.Do(func() { a.brBody, a.brErr = compressStaticBrotli(raw) })
		encoded, err = a.brBody, a.brErr
	case codingZstd:
		a.zstdOnce.Do(func() { a.zstdBody, a.zstdErr = compressStaticZstd(raw) })
		encoded, err = a.zstdBody, a.zstdErr
	case codingGzip:
		a.gzipOnce.Do(func() { a.gzipBody, a.gzipErr = compressStaticGzip(raw) })
		encoded, err = a.gzipBody, a.gzipErr
	default:
		return raw, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	if !identityRefused && len(encoded) >= len(raw) {
		return raw, codingIdentity, nil
	}
	return encoded, coding, nil
}

func compressStaticBrotli(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	w := brotli.NewWriterLevel(&buf, staticBrotliQuality)
	if _, err := w.Write(raw); err != nil {
		_ = w.Close()
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func compressStaticZstd(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	w, err := zstd.NewWriter(&buf,
		zstd.WithEncoderLevel(zstd.SpeedBetterCompression),
		zstd.WithEncoderConcurrency(1),
		zstd.WithWindowSize(staticZstdWindow),
		zstd.WithLowerEncoderMem(true),
		zstd.WithZeroFrames(true),
	)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(raw); err != nil {
		_ = w.Close()
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func compressStaticGzip(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	w, err := gzip.NewWriterLevel(&buf, staticGzipLevel)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(raw); err != nil {
		_ = w.Close()
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// staticCodingOrder prefers brotli over zstd over gzip on equal Accept-Encoding
// weights: precompression pays encode cost once, and brotli produces the
// smallest wire payload across every build-static JSON, JS, CSS, and HTML
// asset.
var staticCodingOrder = [...]struct {
	name  string
	alias string
}{
	{name: codingBrotli},
	{name: codingZstd},
	{name: codingGzip, alias: "x-gzip"},
}

// negotiateStaticCoding implements RFC 9110 12.5.3 content-coding selection
// for precompressed static assets.
func negotiateStaticCoding(values []string) (best string, identityRefused bool) {
	weights := [len(staticCodingOrder)]float64{-1, -1, -1}
	star, identity := -1.0, -1.0
	for _, value := range values {
		for element := range strings.SplitSeq(value, ",") {
			name, params, _ := strings.Cut(element, ";")
			name = strings.TrimSpace(name)
			q, ok := parseAcceptQ(params)
			if !ok || name == "" {
				continue
			}
			if name == "*" {
				star = q
				continue
			}
			if strings.EqualFold(name, codingIdentity) {
				identity = q
				continue
			}
			for i, c := range staticCodingOrder {
				if strings.EqualFold(name, c.name) || (c.alias != "" && strings.EqualFold(name, c.alias)) {
					weights[i] = q
				}
			}
		}
	}
	bestQ := 0.0
	for i, q := range weights {
		if q < 0 {
			q = star
		}
		if q > bestQ {
			best, bestQ = staticCodingOrder[i].name, q
		}
	}
	if identity < 0 {
		identity = star
	}
	if identity > bestQ {
		best = ""
	}
	return best, identity == 0
}

func parseAcceptQ(params string) (float64, bool) {
	q := 1.0
	for param := range strings.SplitSeq(params, ";") {
		key, value, _ := strings.Cut(strings.TrimSpace(param), "=")
		if !strings.EqualFold(strings.TrimSpace(key), "q") {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || !(v >= 0 && v <= 1) {
			return 0, false
		}
		q = v
	}
	return q, true
}

// identityForbidden reports whether an Accept-Encoding field value excludes
// the identity coding under RFC 9110 12.5.3: identity is acceptable unless
// it is listed with q=0, or `*` is listed with q=0 and identity is not listed
// itself. An explicit identity entry wins over the wildcard; a missing or
// empty field, or one naming only other codings, leaves identity acceptable.
func identityForbidden(acceptEncoding string) bool {
	identityQ, starQ := -1.0, -1.0
	for _, part := range strings.Split(acceptEncoding, ",") {
		fields := strings.Split(part, ";")
		coding := strings.ToLower(strings.TrimSpace(fields[0]))
		if coding != codingIdentity && coding != "*" {
			continue
		}
		q := 1.0
		for _, param := range fields[1:] {
			param = strings.TrimSpace(param)
			if len(param) > 2 && strings.EqualFold(param[:2], "q=") {
				if v, err := strconv.ParseFloat(param[2:], 64); err == nil {
					q = v
				}
			}
		}
		if coding == codingIdentity {
			identityQ = q
		} else {
			starQ = q
		}
	}
	if identityQ >= 0 {
		return identityQ == 0
	}
	return starQ == 0
}
