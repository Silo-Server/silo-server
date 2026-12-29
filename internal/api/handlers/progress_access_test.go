package handlers

import (
	"context"
	"net/http"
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

func (f *fakeProgressLookup) FilterProgressWriteIDs(ctx context.Context, ids []string, scope access.Scope) (map[string]bool, error) {
	return f.FilterAccessibleContentIDs(ctx, ids, scope.AllowedLibraryIDs, scope.DisabledLibraryIDs, scope.MaturityLimits)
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
// list or let another profile update it once its last library is gone.
func TestProgressListOmitsRemovedTitlesDB(t *testing.T) {
	ctx := t.Context()
	pool := matchTestPool(t)
	id := uuid.NewString()
	series, episode, movie := id+"-series", id+"-episode", id+"-movie"
	tv, movies := seedListEpisodeCatalog(t, pool, series, episode, movie)
	store := &bulkProgressStore{}
	h := NewProgressHandler(&bulkProgressProvider{store: store})
	h.LibraryLookup = catalog.NewLibraryItemRepository(pool)
	var user int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, id).Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, user) })
	if _, err := pool.Exec(ctx, `INSERT INTO user_watch_history(id,user_id,profile_id,media_item_id) SELECT id,$2,'owner',id FROM unnest($1::text[]) id`, []string{movie, episode}, user); err != nil {
		t.Fatal(err)
	}
	upload := func(profile string, want []string) {
		t.Helper()
		store.items = nil
		scope := access.Scope{UserID: user, ProfileID: profile}
		results, err := h.SyncProgress(access.SetScope(ctx, scope), user, profile, []ProgressSyncUpdate{
			{MediaItemID: episode, Position: 30, Duration: 100, CheckAccess: true},
			{MediaItemID: movie, Position: 30, Duration: 100, CheckAccess: true, ForceOverwrite: true},
			{MediaItemID: id + "-missing", Position: 30, Duration: 100, CheckAccess: true},
		})
		if err != nil || len(results) != 3 || !slices.Equal(store.items, want) {
			t.Fatalf("%s: writes=%v, want %v, results=%+v, err=%v", profile, store.items, want, results, err)
		}
		for _, result := range results {
			if !slices.Contains(want, result.MediaItemID) && result.FailureStatus != http.StatusNotFound {
				t.Errorf("hidden item: %+v", result)
			}
		}
	}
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
		upload("other", step.want)
		upload("owner", []string{episode, movie})
	}
}
