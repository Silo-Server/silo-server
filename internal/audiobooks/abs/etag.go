package abs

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

// maxTaggedJSON is the largest body writeJSONTagged hashes for an ETag and
// keeps a pooled buffer for. A 100-book page is far below it; a larger body,
// such as the unpaged author list of a big library, goes out untagged.
const maxTaggedJSON = 512 << 10

var taggedJSONBuffers = sync.Pool{New: func() any { return new(bytes.Buffer) }}

// writeJSONTagged sends v as a 200 with the bytes writeJSON would, plus a
// weak ETag over them and Cache-Control: private, no-cache, and answers a
// matching If-None-Match with 304 and no body. Call it only after the
// request's access checks, and only for a body a client can read again
// unchanged: one that differs on every request, such as a random shelf, never
// revalidates and only pays for the hash.
func writeJSONTagged(w http.ResponseWriter, r *http.Request, v any) {
	buf, _ := taggedJSONBuffers.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= maxTaggedJSON {
			taggedJSONBuffers.Put(buf)
		}
	}()
	if err := json.NewEncoder(buf).Encode(v); err != nil {
		absError(w, r, http.StatusInternalServerError, "encode response", err)
		return
	}
	body := buf.Bytes()

	h := w.Header()
	if len(body) <= maxTaggedJSON {
		tag := httpetag.WeakContentTag(body)
		h.Set("ETag", tag.String())
		h.Set("Cache-Control", "private, no-cache")
		// A malformed If-None-Match counts as no match: the client gets the body.
		field := strings.Join(r.Header.Values("If-None-Match"), ", ")
		if matched, _ := httpetag.IfNoneMatch(field, tag); matched {
			// The compressor varies the 200 on Accept-Encoding but leaves a
			// 304 alone, and the 304 must carry the 200's Vary.
			httpstream.AddVary(h, "Accept-Encoding")
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
