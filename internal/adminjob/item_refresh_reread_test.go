package adminjob

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
)

// rereadRecordingRefresher records, for each refresh call, whether its context
// carries the explicit re-read mark and whether it refuses a library outside a
// curator's scope (a context with no curator's authorizer refuses nothing).
type rereadRecordingRefresher struct {
	*itemRefreshTestRefresher
	marked         []bool
	outsideRefused []bool
}

func (r *rereadRecordingRefresher) record(ctx context.Context) {
	r.marked = append(r.marked, metadata.ExplicitRereadRequested(ctx))
	err := access.AuthorizeMetadataCurationLibraries(ctx, []int{9999})
	r.outsideRefused = append(r.outsideRefused, errors.Is(err, access.ErrMetadataCurationScope))
}

func (r *rereadRecordingRefresher) RefreshTargetForLibrary(ctx context.Context, targetType, contentID string, folderID int) error {
	r.record(ctx)
	return r.itemRefreshTestRefresher.RefreshTargetForLibrary(ctx, targetType, contentID, folderID)
}

func (r *rereadRecordingRefresher) ResetTargetForLibrary(ctx context.Context, targetType, contentID string, folderID int) error {
	r.record(ctx)
	return r.itemRefreshTestRefresher.ResetTargetForLibrary(ctx, targetType, contentID, folderID)
}

func (r *rereadRecordingRefresher) RebuildItemForLibrary(ctx context.Context, contentID string, folderID int) error {
	r.record(ctx)
	return r.itemRefreshTestRefresher.RebuildItemForLibrary(ctx, contentID, folderID)
}

// An admin's refresh, reset or complete refresh reads the title's local
// artwork files again, so the context its metadata refresh runs in carries the
// explicit re-read mark, also for a delegated curator, whose scope the same
// context must still enforce.
func TestItemRefreshMarksTheMetadataRefreshAsAnExplicitReread(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		req   ItemRefreshRequest
		scope *access.MetadataCurationScope
	}{
		{"quick refresh", ItemRefreshRequest{
			RequestedContentID: "movie-1", RefreshContentID: "movie-1", ScanFolderID: 3, ScanPath: "/media/movie",
			Mode: ItemRefreshModeQuick,
		}, nil},
		{"reset", ItemRefreshRequest{
			RequestedContentID: "movie-1", RefreshContentID: "movie-1", ScanFolderID: 3, ScanPath: "/media/movie",
			Mode: ItemRefreshModeReset,
		}, nil},
		{"complete refresh", ItemRefreshRequest{
			RequestedContentID: "old-episode-id", RequestedType: "episode", RequestedSeasonNumber: 1, RequestedEpisodeNumber: 3,
			RefreshContentID: "old-series-id", ScanFolderID: 7, ScanPath: "/media/mixed/Show/Season 01",
			Mode: ItemRefreshModeComplete, CanonicalRootPath: "/media/mixed/Show",
		}, nil},
		{"curator quick refresh", ItemRefreshRequest{
			RequestedContentID: "movie-1", RefreshContentID: "movie-1", ScanFolderID: 3, ScanPath: "/media/movie",
			Mode: ItemRefreshModeQuick,
		}, &access.MetadataCurationScope{LibraryIDs: []int{3}}},
		{"curator complete refresh", ItemRefreshRequest{
			RequestedContentID: "old-episode-id", RequestedType: "episode", RequestedSeasonNumber: 1, RequestedEpisodeNumber: 3,
			RefreshContentID: "old-series-id", ScanFolderID: 7, ScanPath: "/media/mixed/Show/Season 01",
			Mode: ItemRefreshModeComplete, CanonicalRootPath: "/media/mixed/Show",
		}, &access.MetadataCurationScope{LibraryIDs: []int{7}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := tc.req
			req.CurationScope = tc.scope
			refresher := &rereadRecordingRefresher{itemRefreshTestRefresher: &itemRefreshTestRefresher{}}
			folder := &models.MediaFolder{ID: req.ScanFolderID, Enabled: true}
			if req.Mode == ItemRefreshModeComplete {
				folder.Paths = []string{"/media/mixed"}
			}
			executor := NewItemRefreshExecutor(
				&itemRefreshTestFolderRepo{folder: folder},
				&itemRefreshTestFileRepo{filesByPath: []*models.MediaFile{{ContentID: "new-series-id", FilePath: "/media/mixed/Show/Season 01/Show S01E03.mkv"}}},
				&itemRefreshTestRootClaimRepo{}, &itemRefreshTestGroupClaimRepo{}, newItemRefreshTestSkippedRootRepo(),
				nil,
				&itemRefreshTestEpisodeRepo{episode: &models.Episode{ContentID: "new-episode-id", SeriesID: "new-series-id", SeasonNumber: 1, EpisodeNumber: 3}},
				&itemRefreshTestIngester{}, &itemRefreshTestScanRuns{}, refresher, nil, nil,
			)
			executor.audiobookTagRereadDone = func(context.Context) bool { return true }
			if _, err := executor.Execute(context.Background(), req, nil); err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			if !slices.Equal(refresher.marked, []bool{true}) {
				t.Fatalf("metadata refresh calls marked as an explicit re-read = %v, want one call, marked", refresher.marked)
			}
			if want := []bool{tc.scope != nil}; !slices.Equal(refresher.outsideRefused, want) {
				t.Fatalf("metadata refresh calls that refuse a library outside the curator's scope = %v, want %v", refresher.outsideRefused, want)
			}
		})
	}
}
