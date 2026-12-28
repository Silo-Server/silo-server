package jellycompat

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/Silo-Server/silo-server/internal/httpetag"
	"github.com/Silo-Server/silo-server/internal/trickplay"
)

// openedFakeSheet answers like trickplay.Reader: NotModified, with no body,
// when opts.IfNoneMatch matches etag.
func openedFakeSheet(body, etag string, opts trickplay.SheetOpenOptions) trickplay.OpenedSheet {
	tag, _ := httpetag.Parse(etag)
	if hit, _ := httpetag.IfNoneMatch(opts.IfNoneMatch, tag); hit {
		return trickplay.OpenedSheet{ETag: etag, NotModified: true}
	}
	return trickplay.OpenedSheet{Body: io.NopCloser(strings.NewReader(body)), ETag: etag}
}

func getWithToken(router http.Handler, path string, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("X-Emby-Token", "token")
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}
