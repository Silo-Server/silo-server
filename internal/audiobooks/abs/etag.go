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

// maxTaggedJSON is the largest body writeJSONTagged buffers and hashes for an
// ETag. A 100-book page is far below it; a larger body, such as the unpaged
// author list of a big library, streams out untagged.
const maxTaggedJSON = 512 << 10

var taggedJSONWriters = sync.Pool{New: func() any { return new(cappedJSONWriter) }}

// writeJSONTagged sends v as a 200 with the bytes writeJSON would, plus a
// weak ETag over them and Cache-Control: private, no-cache, and answers a
// matching If-None-Match with 304 and no body. Call it only after the
// request's access checks, and only for a body a client can read again
// unchanged: one that differs on every request, such as a random shelf, never
// revalidates and only pays for the hash.
func writeJSONTagged(w http.ResponseWriter, r *http.Request, v any) {
	out, _ := taggedJSONWriters.Get().(*cappedJSONWriter)
	out.w, out.spilled = w, false
	out.buf.Reset()
	defer func() {
		out.w = nil
		if out.buf.Cap() <= maxTaggedJSON {
			taggedJSONWriters.Put(out)
		}
	}()
	err := json.NewEncoder(out).Encode(v)
	if out.spilled {
		// The untagged 200 has gone out; any err is the client's write.
		return
	}
	if err != nil {
		absError(w, r, http.StatusInternalServerError, "encode response", err)
		return
	}
	body := out.buf.Bytes()

	h := w.Header()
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
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// cappedJSONWriter buffers an encoded body up to maxTaggedJSON. The write
// that would pass the cap spills: it sends writeJSON's untagged 200, then the
// buffered bytes, and from then on writes go straight to the response, so a
// large body is never copied.
type cappedJSONWriter struct {
	w       http.ResponseWriter
	buf     bytes.Buffer
	spilled bool
}

func (c *cappedJSONWriter) Write(p []byte) (int, error) {
	if c.spilled {
		return c.w.Write(p)
	}
	if c.buf.Len()+len(p) <= maxTaggedJSON {
		return c.buf.Write(p)
	}
	c.spilled = true
	c.w.Header().Set("Content-Type", "application/json")
	c.w.WriteHeader(http.StatusOK)
	if _, err := c.w.Write(c.buf.Bytes()); err != nil {
		return 0, err
	}
	return c.w.Write(p)
}

// writeSortedJSON is writeJSONTagged for a list in the given sort order,
// except that a random order goes out untagged: SQL random() makes every
// response differ, so its tag would never match.
func writeSortedJSON(w http.ResponseWriter, r *http.Request, sort string, v any) {
	if sort == SortRandom {
		writeJSON(w, http.StatusOK, v)
		return
	}
	writeJSONTagged(w, r, v)
}
