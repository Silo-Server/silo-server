package jellycompat

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/google/uuid"
)

var compatImageProxyUserAgentSubstrings = []string{
	"infuse",
}

const compatImageRouteCacheControl = "private, no-store, no-cache, max-age=0, s-maxage=0, must-revalidate"
const compatImageProxyTagSuffix = "-p"
const compatImageProxyRoutePrefix = "__jellycompat_image_proxy__:"

// compatImageSniffLen is the most http.DetectContentType reads.
const compatImageSniffLen = 512

type compatImageProxyRouteContextKey struct{}

var compatImageProxyHeaders = []string{
	"Accept-Ranges",
	"Content-Length",
	"Content-Type",
	"ETag",
	"Last-Modified",
}

func shouldProxyCompatImageRequest(r *http.Request) bool {
	return isCompatImageProxyClientRequest(r) ||
		isCompatImageProxyRouteRequest(r) ||
		isCompatImageProxyTag(compatImageRequestTag(r))
}

// compatImageRequestTag returns the image tag an image request carries.
// Jellyfin binds query parameters case-insensitively, and clients differ:
// Jellyfin Web sends "tag", jellyfin-kodi sends "Tag".
func compatImageRequestTag(r *http.Request) string {
	return strings.TrimSpace(newCaseInsensitiveQuery(r.URL.Query()).Get("tag"))
}

func isCompatImageProxyClientRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	clientText := strings.ToLower(strings.Join([]string{
		r.UserAgent(),
		r.Header.Get("X-Emby-Authorization"),
	}, " "))
	for _, substring := range compatImageProxyUserAgentSubstrings {
		if strings.Contains(clientText, substring) {
			return true
		}
	}
	return false
}

func compatImageProxyTag(tag string) string {
	tag = strings.TrimSpace(tag)
	if tag == "" || isCompatImageProxyTag(tag) {
		return tag
	}
	return tag + compatImageProxyTagSuffix
}

func isCompatImageProxyTag(tag string) bool {
	return strings.HasSuffix(strings.TrimSpace(tag), compatImageProxyTagSuffix)
}

func canonicalCompatImageTag(tag string) string {
	tag = strings.TrimSpace(tag)
	return strings.TrimSuffix(tag, compatImageProxyTagSuffix)
}

func compatImageProxyRouteID(codec *ResourceIDCodec, routeID string) string {
	routeID = strings.TrimSpace(routeID)
	if codec == nil || routeID == "" {
		return routeID
	}
	if canonical, ok := canonicalCompatImageRouteID(codec, routeID); ok {
		return compatImageProxyRouteID(codec, canonical)
	}
	if decoded, ok := decodePackedCompatRouteID(routeID); ok {
		return encodeNumericCompatImageProxyRouteID(decoded)
	}
	return codec.EncodeStringID(EncodedIDItem, compatImageProxyRoutePrefix+routeID)
}

func canonicalCompatImageRouteID(codec *ResourceIDCodec, routeID string) (string, bool) {
	if canonical, ok := decodeNumericCompatImageProxyRouteID(routeID); ok {
		return canonical, true
	}
	if codec == nil {
		return routeID, false
	}
	value, err := codec.DecodeStringID(EncodedIDItem, strings.TrimSpace(routeID))
	if err != nil || !strings.HasPrefix(value, compatImageProxyRoutePrefix) {
		return routeID, false
	}
	canonical := strings.TrimSpace(strings.TrimPrefix(value, compatImageProxyRoutePrefix))
	if canonical == "" {
		return routeID, false
	}
	return canonical, true
}

func encodeNumericCompatImageProxyRouteID(decoded DecodedID) string {
	var raw [16]byte
	raw[0] = byte(EncodedIDImageProxy)
	raw[1] = byte(decoded.Type)
	binary.BigEndian.PutUint64(raw[8:], decoded.Value)
	return uuid.UUID(raw).String()
}

func decodeNumericCompatImageProxyRouteID(routeID string) (string, bool) {
	parsed, err := uuid.Parse(strings.TrimSpace(routeID))
	if err != nil || EncodedIDType(parsed[0]) != EncodedIDImageProxy {
		return "", false
	}
	kind := EncodedIDType(parsed[1])
	if !isPackedCompatRouteIDType(kind) || !zeroUUIDBytes(parsed[2:8]) {
		return "", false
	}
	return EncodeNumericID(kind, binary.BigEndian.Uint64(parsed[8:])).String(), true
}

func decodePackedCompatRouteID(routeID string) (DecodedID, bool) {
	parsed, err := uuid.Parse(strings.TrimSpace(routeID))
	if err != nil {
		return DecodedID{}, false
	}
	kind := EncodedIDType(parsed[0])
	if !isPackedCompatRouteIDType(kind) || !zeroUUIDBytes(parsed[1:8]) {
		return DecodedID{}, false
	}
	return DecodedID{Type: kind, Value: binary.BigEndian.Uint64(parsed[8:])}, true
}

func isPackedCompatRouteIDType(kind EncodedIDType) bool {
	switch kind {
	case EncodedIDLibrary,
		EncodedIDItem,
		EncodedIDMediaSource,
		EncodedIDSeason,
		EncodedIDPlaySession,
		EncodedIDGenre,
		EncodedIDStudio,
		EncodedIDPerson:
		return true
	default:
		return false
	}
}

func zeroUUIDBytes(values []byte) bool {
	for _, value := range values {
		if value != 0 {
			return false
		}
	}
	return true
}

func withCompatImageProxyRouteRequest(r *http.Request) *http.Request {
	if r == nil {
		return nil
	}
	return r.WithContext(context.WithValue(r.Context(), compatImageProxyRouteContextKey{}, true))
}

func isCompatImageProxyRouteRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	forceProxy, _ := r.Context().Value(compatImageProxyRouteContextKey{}).(bool)
	return forceProxy
}

func copyConditionalImageRequestHeaders(dst, src http.Header) {
	for _, key := range []string{"If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since"} {
		if value := src.Values(key); len(value) > 0 {
			dst[key] = append([]string(nil), value...)
		}
	}
}

func proxyImage(w http.ResponseWriter, resp *http.Response) {
	defer resp.Body.Close()

	// A stored artwork URL can point at any host, so its bytes must never
	// render as a document on this origin, as on the native artwork route.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")

	if resp.StatusCode == http.StatusNotModified {
		copyImageProxyHeaders(w.Header(), resp.Header)
		setCompatImageRouteNoStore(w.Header())
		w.WriteHeader(http.StatusNotModified)
		return
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		setCompatImageRouteNoStore(w.Header())
		writeError(w, http.StatusBadGateway, "UpstreamError", "Failed to load image")
		return
	}

	body := bufio.NewReaderSize(resp.Body, compatImageSniffLen)
	contentType, ok := proxiedImageContentType(resp.Header.Get("Content-Type"), body)
	if !ok {
		setCompatImageRouteNoStore(w.Header())
		writeError(w, http.StatusBadGateway, "UpstreamError", "Failed to load image")
		return
	}

	copyImageProxyHeaders(w.Header(), resp.Header)
	w.Header().Set("Content-Type", contentType)
	setCompatImageRouteNoStore(w.Header())
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, body)
}

// proxiedImageContentType returns the type a proxied body is served as: the
// upstream's own when it names an image, else the sniffed type when the bytes
// are an image, since some hosts label images application/octet-stream.
// Anything else is not served.
func proxiedImageContentType(declared string, body *bufio.Reader) (string, bool) {
	if mediaType, _, err := mime.ParseMediaType(declared); err == nil && strings.HasPrefix(mediaType, "image/") {
		return declared, true
	}
	head, _ := body.Peek(compatImageSniffLen)
	sniffed := http.DetectContentType(head)
	return sniffed, strings.HasPrefix(sniffed, "image/")
}

func copyImageProxyHeaders(dst, src http.Header) {
	for _, key := range compatImageProxyHeaders {
		if value := src.Values(key); len(value) > 0 {
			dst[key] = append([]string(nil), value...)
		}
	}
}

func setCompatImageRouteNoStore(header http.Header) {
	header.Set("Cache-Control", compatImageRouteCacheControl)
	header.Set("CDN-Cache-Control", "private, no-store, no-cache, max-age=0")
	header.Set("Expires", "Thu, 01 Jan 1970 00:00:00 GMT")
	header.Set("Pragma", "no-cache")
	header.Set("Surrogate-Control", "no-store")
	header.Set("X-Accel-Expires", "0")
}

// compatImageAuthVary names the request headers that decide whether a session
// sees an image, so a shared cache keys on them.
const compatImageAuthVary = "Authorization, X-Emby-Authorization, X-Emby-Token, X-Mediabrowser-Token"

// setCompatImageVary adds the image fields to the Vary header of every image
// route response, once, at route entry. Add keeps the fields the CORS
// middleware named before the route ran, such as Origin: a shared cache must
// still tell one origin's answer from another's. A redirect install also varies
// on User-Agent: the client decides between a redirect and a proxied body. A
// streaming install answers every client the same way.
func setCompatImageVary(header http.Header, streaming bool) {
	if streaming {
		header.Add("Vary", compatImageAuthVary)
		return
	}
	header.Add("Vary", compatImageAuthVary+", User-Agent")
}
