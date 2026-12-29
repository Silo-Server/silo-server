package apiv2

import (
	"context"

	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/downloads"
)

type fakeDownloadCreation struct {
	row                *downloads.Download
	page               downloads.CreatePage
	req                downloads.CreateRequest
	user, limit, calls int
	season             *int
	after              *catalogpkg.EpisodePagePosition
	err                error
}

func (f *fakeDownloadCreation) Create(_ context.Context, user int, req downloads.CreateRequest, _ catalogpkg.AccessFilter) (*downloads.Download, error) {
	f.calls++
	f.user = user
	f.req = req
	return f.row, f.err
}
func (f *fakeDownloadCreation) CreateSeriesPage(_ context.Context, user int, req downloads.CreateRequest, season *int, after *catalogpkg.EpisodePagePosition, limit int, _ catalogpkg.AccessFilter) (downloads.CreatePage, error) {
	f.calls++
	f.user = user
	f.req = req
	f.season = season
	f.after = after
	f.limit = limit
	return f.page, f.err
}
