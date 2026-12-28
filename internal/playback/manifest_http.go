package playback

import (
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/httpstream"
)

// hlsManifestMinEncodedBytes is the shortest playlist WriteHLSManifest encodes
// for a client that accepts identity, matching the API compressor's floor.
// Master playlists of a few hundred bytes shrink by a fifth to a half; shorter
// bodies gain too little to pay for the coding.
const hlsManifestMinEncodedBytes = 256

// ManifestRelayAcceptEncoding returns the Accept-Encoding a pass-through relay
// sends upstream for an HLS playlist: the client's own weights for the codings
// httpstream produces (httpstream.RelayAcceptEncoding). A node then answers
// in a coding the client accepts, and the relay passes the body on unchanged;
// RecodeRelayedManifest catches the answers a node from before zstd and br
// gives. Setting the field also keeps Go's http.Transport from asking for gzip
// itself and decoding the body, which drops Content-Length.
func ManifestRelayAcceptEncoding(r *http.Request) string {
	if r == nil {
		return "identity"
	}
	return httpstream.RelayAcceptEncoding(r.Header.Values("Accept-Encoding"))
}

// RecodeRelayedManifest checks a node's 200 playlist answer to a pass-through
// relay that asked with ManifestRelayAcceptEncoding. When the node's coding is
// one the client of r accepts, it reads nothing and reports recode false: the
// relay forwards resp unchanged. Otherwise it returns the decoded playlist,
// which the relay writes with WriteHLSManifest after copying the node's
// headers; WriteHLSManifest encodes it for the client, or sends identity when
// the client accepts no coding it produces. A node from before zstd and br
// needs this: it answers a client that refuses identity with identity unless
// the client takes gzip and the playlist is 1 KiB or more. A playlist larger
// than maxManifestBytes, encoded or decoded, is ErrManifestQueryTooLong.
func RecodeRelayedManifest(r *http.Request, resp *http.Response) (playlist []byte, recode bool, err error) {
	coding := resp.Header.Get("Content-Encoding")
	if httpstream.CodingAcceptable(r.Header.Values("Accept-Encoding"), coding) {
		return nil, false, nil
	}
	body, err := ReadRelayedManifest(resp)
	if err != nil {
		return nil, true, err
	}
	playlist, err = httpstream.DecodeBody(coding, body, maxManifestBytes)
	if errors.Is(err, httpstream.ErrDecodedBodyTooLarge) {
		err = ErrManifestQueryTooLong
	}
	return playlist, true, err
}

// ReadRelayedManifest reads a node's playlist answer that a relay rewrites or
// encodes again. A node from before maxManifestBytes can send a larger one:
// it is ErrManifestQueryTooLong at once when the answer states its length, and
// otherwise as soon as the read passes the limit.
func ReadRelayedManifest(resp *http.Response) ([]byte, error) {
	if resp.ContentLength > maxManifestBytes {
		return nil, ErrManifestQueryTooLong
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxManifestBytes {
		return nil, ErrManifestQueryTooLong
	}
	return data, nil
}

// SetHLSManifestHeaders sets the headers WriteHLSManifest sends with every
// playlist apart from its coding and length: Content-Type unless the caller
// set one (the default is application/vnd.apple.mpegurl), Vary:
// Accept-Encoding, and, unless the caller set its own Cache-Control (which
// then includes no-transform), no-store with no-transform and Pragma:
// no-cache.
func SetHLSManifestHeaders(h http.Header) {
	if h.Get("Content-Type") == "" {
		h.Set("Content-Type", "application/vnd.apple.mpegurl")
	}
	if h.Get("Cache-Control") == "" {
		// no-transform keeps proxies and CDNs from re-encoding the playlist,
		// which drops its Content-Length (Cloudflare does).
		h.Set("Cache-Control", "no-store, no-transform, max-age=0")
		h.Set("Pragma", "no-cache")
	}
	httpstream.AddVary(h, "Accept-Encoding")
}

// WriteHLSManifest writes an in-memory HLS playlist with an explicit
// Content-Length, encoded in the coding the request's Accept-Encoding weights
// highest (zstd, br or gzip, negotiated as the API compressor negotiates).
// A playlist shorter than 256 bytes, or one the coding does not shrink, goes
// out as identity unless the request refuses identity. It sends the headers
// SetHLSManifestHeaders sets, and replaces any Content-Encoding the caller
// copied from an upstream answer.
func WriteHLSManifest(w http.ResponseWriter, r *http.Request, manifest []byte) {
	h := w.Header()
	SetHLSManifestHeaders(h)
	h.Del("Content-Encoding")

	var acceptEncoding []string
	if r != nil {
		acceptEncoding = r.Header.Values("Accept-Encoding")
	}
	payload := manifest
	coding, identityOK := httpstream.NegotiateCoding(acceptEncoding, httpstream.Codings())
	if coding != "" && (!identityOK || len(manifest) >= hlsManifestMinEncodedBytes) {
		if encoded, err := httpstream.EncodeBody(coding, manifest); err == nil && (!identityOK || len(encoded) < len(manifest)) {
			h.Set("Content-Encoding", coding)
			payload = encoded
		}
	}

	// The playlist is complete in memory, so state its exact wire length.
	// Without it a playlist past net/http's small write buffer goes out
	// chunked, and a player that opens HLS sources with a ranged byte reader
	// takes a length-less 200 for a non-seekable stream.
	h.Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}
