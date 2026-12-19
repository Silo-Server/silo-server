package jellycompat

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/httpetag"
	"github.com/Silo-Server/silo-server/internal/trickplay"
)

var testTrickplayGrid = catalog.TrickplayGrid{Width: 300, Height: 126, TileColumns: 10, TileRows: 10, ThumbnailCount: 250, IntervalMS: 10000, Bandwidth: 1600}

// fakeTrickplaySheets holds three sheets of width 300 for each file in files.
type fakeTrickplaySheets struct {
	files  map[int]bool
	err    error
	opened []int
}

func (f *fakeTrickplaySheets) OpenSheet(_ context.Context, fileID, width, index int, opts trickplay.SheetOpenOptions) (trickplay.OpenedSheet, bool, error) {
	if f.err != nil {
		return trickplay.OpenedSheet{}, false, f.err
	}
	f.opened = append(f.opened, fileID)
	if !f.files[fileID] || width != 300 || index < 0 || index > 2 {
		return trickplay.OpenedSheet{}, false, nil
	}
	return openedFakeSheet("jpeg", `"7-`+string(rune('0'+index))+`"`, opts), true, nil
}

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
