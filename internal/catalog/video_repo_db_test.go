package catalog

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// TestItemVideosFollowTheViewersLibrariesDB pins which stored videos a viewer
// sees when the item's libraries allow different kinds: the ones a library
// they can open allows, or the library they opened the item from. An item in no
// library keeps them all.
func TestItemVideosFollowTheViewersLibrariesDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("video-libraries-%d-", time.Now().UnixNano())
	shared, orphan := prefix+"shared", prefix+"orphan"
	folder := func(name string, kinds []string) int {
		t.Helper()
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, trailer_kinds) VALUES ('movies', $1, $2) RETURNING id`, prefix+name, kinds).Scan(&id); err != nil {
			t.Fatalf("seed folder: %v", err)
		}
		t.Cleanup(func() { batchEquivExec(t, pool, `DELETE FROM media_folders WHERE id = $1`, id) })
		return id
	}
	off, trailers, clips := folder("off", []string{}), folder("trailers", []string{"trailer"}), folder("clips", []string{"clip"})
	t.Cleanup(func() {
		batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{shared, orphan})
	})
	repo := NewVideoRepository(pool)
	for _, id := range []string{shared, orphan} {
		batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, genres) VALUES ($1, 'movie', 'Movie', '{}')`, id)
		if err := repo.ReplaceByContentID(ctx, id, []models.ItemVideo{
			{Provider: "tmdb", ProviderKey: "a", Kind: models.ExtraKindTrailer, Site: "youtube", SiteKey: "a"},
			{Provider: "tmdb", ProviderKey: "b", Kind: models.ExtraKindClip, Site: "youtube", SiteKey: "b", SortOrder: 1},
		}); err != nil {
			t.Fatalf("seed videos: %v", err)
		}
	}
	batchEquivExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2), ($1, $3), ($1, $4)`, shared, off, trailers, clips)

	for _, tc := range []struct {
		name   string
		item   string
		filter AccessFilter
		want   []string
	}{
		{"every library", shared, AccessFilter{}, []string{"a", "b"}},
		{"only a library with videos off", shared, AccessFilter{AllowedLibraryIDs: []int{off}}, nil},
		{"two of the libraries", shared, AccessFilter{AllowedLibraryIDs: []int{off, trailers}}, []string{"a"}},
		{"a disabled library", shared, AccessFilter{DisabledLibraryIDs: []int{clips}}, []string{"a"}},
		{"opened from one library", shared, AccessFilter{PresentationLibraryID: &clips}, []string{"b"}},
		{"opened from a library out of reach", shared, AccessFilter{AllowedLibraryIDs: []int{off, trailers}, PresentationLibraryID: &clips}, []string{"a"}},
		{"in no library", orphan, AccessFilter{}, []string{"a", "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keys := func(videos []models.ItemVideo) []string {
				var out []string
				for _, v := range videos {
					out = append(out, v.ProviderKey)
				}
				return out
			}
			single, err := repo.GetByContentID(ctx, tc.item, tc.filter)
			if err != nil {
				t.Fatalf("GetByContentID: %v", err)
			}
			batch, err := repo.ListByContentIDs(ctx, []string{tc.item}, tc.filter)
			if err != nil {
				t.Fatalf("ListByContentIDs: %v", err)
			}
			if got := keys(single); !slices.Equal(got, tc.want) {
				t.Errorf("GetByContentID = %v, want %v", got, tc.want)
			}
			if got := keys(batch[tc.item]); !slices.Equal(got, tc.want) {
				t.Errorf("ListByContentIDs = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestItemVideosReadOnceInDisplayOrderDB pins reads of videos that several
// providers stored: a hosted video they share is returned once per item, and
// official videos lead their kind whichever provider's refresh came first.
func TestItemVideosReadOnceInDisplayOrderDB(t *testing.T) {
	pool := newBatchEquivTestPool(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("video-order-%d-", time.Now().UnixNano())
	ids := []string{prefix + "1", prefix + "2"}
	t.Cleanup(func() { batchEquivExec(t, pool, `DELETE FROM media_items WHERE content_id = ANY($1)`, ids) })
	repo := NewVideoRepository(pool)
	for _, id := range ids {
		batchEquivExec(t, pool, `INSERT INTO media_items (content_id, type, title, genres) VALUES ($1, 'movie', 'Movie', '{}')`, id)
		for provider, videos := range map[string][]models.ItemVideo{
			"tvdb": {{ProviderKey: "fan", Kind: models.ExtraKindTrailer, Site: "youtube", SiteKey: "fan"}},
			"tmdb": {
				{ProviderKey: "teaser", Kind: models.ExtraKindTeaser, Site: "youtube", SiteKey: "teaser", IsOfficial: true},
				{ProviderKey: "official", Kind: models.ExtraKindTrailer, Site: "youtube", SiteKey: "official", IsOfficial: true},
				{ProviderKey: "copy", Kind: models.ExtraKindTrailer, Site: "YouTube", SiteKey: "fan"},
			},
		} {
			for i := range videos {
				videos[i].Provider = provider
			}
			if err := repo.ReplaceFromProviders(ctx, id, videos, []string{provider}, nil); err != nil {
				t.Fatalf("seed %s videos: %v", provider, err)
			}
		}
	}

	batch, err := repo.ListByContentIDs(ctx, ids, AccessFilter{})
	if err != nil {
		t.Fatalf("ListByContentIDs: %v", err)
	}
	want := []string{"official", "fan", "teaser"}
	for _, id := range ids {
		single, err := repo.GetByContentID(ctx, id, AccessFilter{})
		if err != nil {
			t.Fatalf("GetByContentID: %v", err)
		}
		for name, videos := range map[string][]models.ItemVideo{"GetByContentID": single, "ListByContentIDs": batch[id]} {
			var got []string
			for _, v := range videos {
				got = append(got, v.SiteKey)
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s = %v, want %v", name, got, want)
			}
		}
	}
}
