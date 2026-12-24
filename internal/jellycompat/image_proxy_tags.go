package jellycompat

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/httpstream"
)

func compatImageProxyTagVariantMiddleware(codec *ResourceIDCodec) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !rewritesImageProxyTags(r) {
				next.ServeHTTP(w, r)
				return
			}

			rw := &compatImageProxyTagResponseWriter{ResponseWriter: w, codec: codec}
			next.ServeHTTP(rw, r)
			rw.finish()
		})
	}
}

// rewritesImageProxyTags reports whether compatImageProxyTagVariantMiddleware
// rewrites the JSON answer to r.
func rewritesImageProxyTags(r *http.Request) bool {
	return r.Method == http.MethodGet && isCompatImageProxyClientRequest(r) && !isWebSocketUpgrade(r) && !isCompatUserObjectPath(r.URL.Path)
}

// isCompatUserObjectPath reports a route answering UserDto objects: /Users,
// /Users/Me and /Users/{id}. Their PrimaryImageTag names a user avatar, which
// the image-proxy rewrite would otherwise point at an item image route.
func isCompatUserObjectPath(p string) bool {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	return len(parts) <= 2 && strings.EqualFold(parts[0], "Users")
}

type compatImageProxyTagResponseWriter struct {
	http.ResponseWriter
	status      int
	body        bytes.Buffer
	passthrough bool
	codec       *ResourceIDCodec
}

func (w *compatImageProxyTagResponseWriter) WriteHeader(status int) {
	if w.passthrough {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	w.status = status
}

func (w *compatImageProxyTagResponseWriter) Write(p []byte) (int, error) {
	if w.passthrough {
		return w.ResponseWriter.Write(p)
	}
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if !isJSONResponse(w.Header().Get("Content-Type")) {
		w.passthrough = true
		w.ResponseWriter.WriteHeader(w.status)
		return w.ResponseWriter.Write(p)
	}
	return w.body.Write(p)
}

func (w *compatImageProxyTagResponseWriter) ReadFrom(src io.Reader) (int64, error) {
	if w.passthrough {
		return w.readFromPassthrough(src)
	}
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if isJSONResponse(w.Header().Get("Content-Type")) {
		return io.Copy(&w.body, src)
	}
	w.passthrough = true
	w.ResponseWriter.WriteHeader(w.status)
	return w.readFromPassthrough(src)
}

func (w *compatImageProxyTagResponseWriter) readFromPassthrough(src io.Reader) (int64, error) {
	return httpstream.ForwardReadFrom(w.ResponseWriter, w, src, 0, nil)
}

func (w *compatImageProxyTagResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *compatImageProxyTagResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("underlying ResponseWriter does not implement http.Hijacker")
	}
	return hj.Hijack()
}

// Flush implements http.Flusher for the passthrough (non-JSON) path only.
// While buffering a JSON body for tag rewriting there is nothing downstream
// to flush, and flushing the inner writer would commit headers before
// finish() has rewritten the response.
func (w *compatImageProxyTagResponseWriter) Flush() {
	if !w.passthrough {
		contentType := w.Header().Get("Content-Type")
		if contentType == "" || isJSONResponse(contentType) {
			return
		}
		w.passthrough = true
		status := w.status
		if status == 0 {
			status = http.StatusOK
		}
		w.ResponseWriter.WriteHeader(status)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// AbandonResponse implements httpstream.Abandoner: a handler that panics after
// writing part of a JSON body is answered with the recoverer's own response,
// not with that part under its status (#5674).
func (w *compatImageProxyTagResponseWriter) AbandonResponse() {
	if w.passthrough {
		return
	}
	w.status = 0
	w.body.Reset()
	httpstream.DropRepresentation(w.Header())
}

func (w *compatImageProxyTagResponseWriter) finish() {
	if w.passthrough {
		return
	}
	if w.status == 0 && w.body.Len() == 0 {
		return
	}
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	body := w.body.Bytes()
	if isJSONResponse(w.Header().Get("Content-Type")) && len(body) > 0 {
		body = rewriteCompatImageProxyTags(w.codec, body)
		// A Content-Length the handler stated counts the body before the
		// rewrite.
		if w.Header().Get("Content-Length") != "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		}
	}
	w.ResponseWriter.WriteHeader(status)
	if len(body) > 0 {
		_, _ = w.ResponseWriter.Write(body)
	}
}

func isJSONResponse(contentType string) bool {
	contentType = strings.ToLower(strings.TrimSpace(contentType))
	return contentType == "application/json" || strings.HasPrefix(contentType, "application/json;")
}

func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

func rewriteCompatImageProxyTags(codec *ResourceIDCodec, body []byte) []byte {
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		return body
	}
	if !appendCompatImageProxyTags(codec, value) {
		return body
	}
	rewritten, err := json.Marshal(value)
	if err != nil {
		return body
	}
	return append(rewritten, '\n')
}

func appendCompatImageProxyTags(codec *ResourceIDCodec, value any) bool {
	switch typed := value.(type) {
	case map[string]any:
		changed := false
		hasPrimaryImageTag := compatMapHasPrimaryImageTag(typed)
		for key, child := range typed {
			switch key {
			case "ImageTags":
				changed = appendCompatImageProxyTagsInMap(child) || changed
			case "ImageBlurHashes":
				changed = appendCompatImageProxyTagsInBlurHashes(child) || changed
			case "BackdropImageTags", "ParentBackdropImageTags":
				changed = appendCompatImageProxyTagsInSlice(child) || changed
			case "PrimaryImageTag", "SeriesPrimaryImageTag", "ParentPrimaryImageTag", "ParentThumbImageTag", "ParentLogoImageTag", "BackdropImageTag", "ImageTag":
				if tag, ok := child.(string); ok && tag != "" {
					typed[key] = compatImageProxyTag(tag)
					changed = true
				}
			default:
				changed = appendCompatImageProxyTags(codec, child) || changed
			}
		}
		if hasPrimaryImageTag {
			changed = appendCompatPrimaryImageItemID(codec, typed) || changed
		}
		return changed
	case []any:
		changed := false
		for _, child := range typed {
			changed = appendCompatImageProxyTags(codec, child) || changed
		}
		return changed
	default:
		return false
	}
}

func compatMapHasPrimaryImageTag(value map[string]any) bool {
	if tags, ok := value["ImageTags"].(map[string]any); ok {
		if tag, ok := tags["Primary"].(string); ok && strings.TrimSpace(tag) != "" {
			return true
		}
	}
	for _, key := range []string{"PrimaryImageTag", "ImageTag"} {
		if tag, ok := value[key].(string); ok && strings.TrimSpace(tag) != "" {
			return true
		}
	}
	return false
}

func appendCompatPrimaryImageItemID(codec *ResourceIDCodec, value map[string]any) bool {
	if codec == nil {
		return false
	}
	routeID := compatStringMapValue(value, "PrimaryImageItemId")
	if routeID == "" {
		routeID = compatStringMapValue(value, "Id")
	}
	if routeID == "" {
		routeID = compatStringMapValue(value, "ItemId")
	}
	if routeID == "" {
		return false
	}
	proxyRouteID := compatImageProxyRouteID(codec, routeID)
	if proxyRouteID == "" || proxyRouteID == routeID {
		return false
	}
	if compatStringMapValue(value, "PrimaryImageItemId") == proxyRouteID {
		return false
	}
	value["PrimaryImageItemId"] = proxyRouteID
	return true
}

func compatStringMapValue(value map[string]any, key string) string {
	if raw, ok := value[key].(string); ok {
		return strings.TrimSpace(raw)
	}
	return ""
}

func appendCompatImageProxyTagsInMap(value any) bool {
	tags, ok := value.(map[string]any)
	if !ok {
		return false
	}
	changed := false
	for key, raw := range tags {
		if tag, ok := raw.(string); ok && tag != "" {
			tags[key] = compatImageProxyTag(tag)
			changed = true
		}
	}
	return changed
}

func appendCompatImageProxyTagsInSlice(value any) bool {
	tags, ok := value.([]any)
	if !ok {
		return false
	}
	changed := false
	for idx, raw := range tags {
		if tag, ok := raw.(string); ok && tag != "" {
			tags[idx] = compatImageProxyTag(tag)
			changed = true
		}
	}
	return changed
}

func appendCompatImageProxyTagsInBlurHashes(value any) bool {
	byImageType, ok := value.(map[string]any)
	if !ok {
		return false
	}
	changed := false
	for imageType, rawTags := range byImageType {
		tags, ok := rawTags.(map[string]any)
		if !ok {
			continue
		}
		next := make(map[string]any, len(tags))
		for tag, hash := range tags {
			next[compatImageProxyTag(tag)] = hash
			changed = true
		}
		byImageType[imageType] = next
	}
	return changed
}
