package jellycompat

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/Silo-Server/silo-server/internal/httpetag"
	"github.com/Silo-Server/silo-server/internal/httpstream"
)

const (
	compatJSONContentType = "application/json"
	// compatJSONCacheControl lets a client keep a JSON reply but has it
	// revalidate before every reuse.
	compatJSONCacheControl = "private, no-cache"
	// maxETagBody is the longest JSON reply writeJSONWithETag holds to hash
	// for its ETag. A longer one, such as a thousand-item page, goes out
	// without a validator as writeJSON sends it: holding and hashing it costs
	// more than a revalidation saves.
	maxETagBody = 256 << 10
)

var etagBodies = sync.Pool{New: func() any { return new(bytes.Buffer) }}

// writeJSONWithETag writes v as a 200 with a weak ETag of its bytes, or a 304
// when If-None-Match names that tag. Callers on authenticated routes must
// complete auth and access checks first.
func writeJSONWithETag(w http.ResponseWriter, r *http.Request, v any) {
	buf, _ := etagBodies.Get().(*bytes.Buffer)
	defer func() {
		if buf.Cap() <= maxETagBody {
			buf.Reset()
			etagBodies.Put(buf)
		}
	}()
	body := &etagBody{w: w, buf: buf}
	err := json.NewEncoder(body).Encode(v)
	switch {
	case body.streaming:
		// Already sent, or the connection failed while sending.
	case err != nil:
		writeError(w, http.StatusInternalServerError, "InternalError", "Failed to encode response")
	default:
		writeBytesWithETag(w, r, compatJSONContentType, compatJSONCacheControl, buf.Bytes())
	}
}

// etagBody holds a JSON reply until it outgrows maxETagBody, then sends the
// status, what it held, and the rest without a validator.
type etagBody struct {
	w         http.ResponseWriter
	buf       *bytes.Buffer
	streaming bool
}

func (b *etagBody) Write(p []byte) (int, error) {
	if !b.streaming {
		if b.buf.Len()+len(p) <= maxETagBody {
			return b.buf.Write(p)
		}
		b.streaming = true
		b.w.Header().Set("Content-Type", compatJSONContentType)
		b.w.WriteHeader(http.StatusOK)
		if _, err := b.w.Write(b.buf.Bytes()); err != nil {
			return 0, err
		}
	}
	return b.w.Write(p)
}

// writeBytesWithETag sends data with a weak ETag of its bytes and the given
// Cache-Control, or a 304 when a GET or HEAD names that tag in If-None-Match.
func writeBytesWithETag(w http.ResponseWriter, r *http.Request, contentType, cacheControl string, data []byte) {
	etag := httpetag.WeakContentTag(data)
	h := w.Header()
	h.Set("ETag", etag.String())
	h.Set("Cache-Control", cacheControl)
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		// A malformed If-None-Match is ignored, so the client gets the 200.
		if match, err := httpetag.IfNoneMatch(strings.Join(r.Header.Values("If-None-Match"), ", "), etag); err == nil && match {
			// The compressor negotiated the 200 this stands for, but leaves
			// a 304 alone.
			httpstream.AddVary(h, "Accept-Encoding")
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	h.Set("Content-Type", contentType)
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}
