package playback

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/httpstream"
)

const hlsManifestGzipMinBytes = 1024

// ManifestRelayAcceptEncoding returns the Accept-Encoding value a relay hop
// should send upstream for an HLS playlist so Go's http.Transport does not
// strip Content-Length via transparent decompression.
func ManifestRelayAcceptEncoding(r *http.Request) string {
	if acceptsGzipEncoding(r) {
		return "gzip"
	}
	return "identity"
}

// WriteHLSManifest writes an in-memory HLS playlist with an explicit
// Content-Length. Playlists at or above 1 KiB are gzip-compressed in memory
// when the client advertises gzip support, preserving non-chunked framing and
// shrinking multi-thousand-segment VOD playlists by ~20x on the wire.
func WriteHLSManifest(w http.ResponseWriter, r *http.Request, manifest []byte) {
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	// no-transform keeps proxies and CDNs from re-encoding the playlist,
	// which drops the Content-Length below (Cloudflare does).
	w.Header().Set("Cache-Control", "no-store, no-transform, max-age=0")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Add("Vary", "Accept-Encoding")

	payload := manifest
	if len(manifest) >= hlsManifestGzipMinBytes && acceptsGzipEncoding(r) {
		if compressed, ok := gzipManifestBytes(manifest); ok && len(compressed) < len(manifest) {
			w.Header().Set("Content-Encoding", "gzip")
			payload = compressed
		}
	}

	// The playlist is complete in memory, so state its exact wire length.
	// Without it a playlist past net/http's small write buffer goes out
	// chunked, and a player that opens HLS sources with a ranged byte reader
	// takes a length-less 200 for a non-seekable stream.
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

func gzipManifestBytes(raw []byte) ([]byte, bool) {
	var buf bytes.Buffer
	buf.Grow(len(raw) / 8)
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return nil, false
	}
	if _, err := gz.Write(raw); err != nil {
		_ = gz.Close()
		return nil, false
	}
	if err := gz.Close(); err != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

// acceptsGzipEncoding reports whether the request's Accept-Encoding admits a
// gzip playlist, negotiated as the API's response compressor negotiates.
func acceptsGzipEncoding(r *http.Request) bool {
	return r != nil && httpstream.AcceptsGzip(r.Header.Values("Accept-Encoding"))
}
