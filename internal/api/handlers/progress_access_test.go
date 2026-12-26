package handlers

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// fakeProgressLookup records the arguments it was called with and returns a
// fixed accessibility map.
type fakeProgressLookup struct {
	accessible map[string]bool

	gotContentIDs []string
	gotAllowed    []int
	gotDisabled   []int
	gotRating     string
	gotLimits     access.MaturityLimits
}

func (f *fakeProgressLookup) GetItemsInFolder(context.Context, []string, int) (map[string]bool, error) {
	return nil, nil
}

func (f *fakeProgressLookup) FilterListedContentIDs(ctx context.Context, ids []string, scope access.Scope) (map[string]bool, error) {
	return f.FilterAccessibleContentIDs(ctx, ids, scope.AllowedLibraryIDs, scope.DisabledLibraryIDs, scope.MaturityLimits)
}

func (f *fakeProgressLookup) FilterAccessibleContentIDs(
	_ context.Context, contentIDs []string, allowedFolderIDs, disabledFolderIDs []int, limits access.MaturityLimits,
) (map[string]bool, error) {
	f.gotContentIDs = contentIDs
	f.gotAllowed = allowedFolderIDs
	f.gotDisabled = disabledFolderIDs
	f.gotRating = limits.MaxContentRating
	f.gotLimits = limits
	return f.accessible, nil
}

// Retaining a movie or episode for History must not put it in the progress
// list once its last library is gone.
func TestProgressListOmitsRemovedTitlesDB(t *testing.T) {
	ctx := t.Context()
	pool := matchTestPool(t)
	id := uuid.NewString()
	series, episode, movie := id+"-series", id+"-episode", id+"-movie"
	tv, movies := seedListEpisodeCatalog(t, pool, series, episode, movie)
	h := ProgressHandler{LibraryLookup: catalog.NewLibraryItemRepository(pool)}
	entries := []userstore.WatchProgress{{MediaItemID: episode}, {MediaItemID: movie}}
	for _, step := range []struct {
		library int
		want    []string
	}{{movies, []string{episode}}, {tv, nil}} {
		if _, err := pool.Exec(ctx, `DELETE FROM media_item_libraries WHERE media_folder_id=$1`, step.library); err != nil {
			t.Fatal(err)
		}
		got, err := h.filterProgress(ctx, entries, 0, true)
		if err != nil {
			t.Fatal(err)
		}
		if ids := progressContentIDs(got); !slices.Equal(ids, step.want) {
			t.Errorf("progress after removing library %d = %v, want %v", step.library, ids, step.want)
		}
	}
}
