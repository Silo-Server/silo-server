package metadata

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// tmdbID is the TMDB ID the fixture's title is anchored on.
func (f *selectionFixture) tmdbID() string { return strings.TrimPrefix(f.id, "movie-tmdb-") }

// The write conflict recovery moves onto a title several libraries hold
// applies the owner's art under the owner's slot locks, the ones the selector
// read: the moved item's poster lock does not keep the owner's old poster
// from the winner, and the owner's own lock keeps its poster. Neither row's
// lock set changes.
func TestLocalArtworkConflictRebindUsesTheOwnersLocksDB(t *testing.T) {
	posterLock, ok := imageSlotLock(ImagePoster)
	if !ok {
		t.Fatal("the poster slot has no lock field")
	}
	for _, tc := range []struct {
		name                   string
		ownerLocks, movedLocks []int
		wantOwnerPosterFromB   bool
	}{
		{name: "moved item locked", movedLocks: []int{int(posterLock)}, wantOwnerPosterFromB: true},
		{name: "owner locked", ownerLocks: []int{int(posterLock)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSelectionFixture(t)
			ctx := context.Background()
			owner := f.id
			moved := fmt.Sprintf("movie-tvdb-%d", 710_000_000+f.nonce)
			tvdbID := strconv.FormatInt(710_000_000+f.nonce, 10)
			bPoster := artworkCandidate(0, f.b.file("Film (2020)-poster.jpg"))
			aPoster := artworkCandidate(1, f.a.file("poster.jpg"))
			f.seed(owner, models.MediaItem{PosterPath: cachedPath(owner, "poster"), PosterSourcePath: aPoster.Source}, f.a, f.b)
			f.storeObservation(owner, f.b, LocalArtworkView{ArtworkSlotPoster: knownSlot(bPoster)})
			providers := catalog.NewProviderIDRepository(f.pool)
			if err := providers.ReplaceByContentID(ctx, owner, map[string]string{"tmdb": f.tmdbID()}); err != nil {
				t.Fatalf("give the multi-library title its TMDB ID: %v", err)
			}
			if err := f.items.Upsert(ctx, &models.MediaItem{
				ContentID: moved, Type: "movie", Title: "Film", Status: "matched", TvdbID: tvdbID,
				DefaultMetadataLanguage: "en",
				Studios:                 []string{}, Networks: []string{}, Countries: []string{}, Genres: []string{},
			}); err != nil {
				t.Fatalf("seed the written item: %v", err)
			}
			f.seeded = append(f.seeded, moved)
			if err := providers.ReplaceByContentID(ctx, moved, map[string]string{"tvdb": tvdbID}); err != nil {
				t.Fatalf("give the written item its TVDB ID: %v", err)
			}
			for id, locks := range map[string][]int{owner: tc.ownerLocks, moved: tc.movedLocks} {
				if len(locks) == 0 {
					continue
				}
				if err := f.items.UpdateMetadata(ctx, id, &catalog.MetadataUpdate{LockedFields: &locks}); err != nil {
					t.Fatalf("lock %s: %v", id, err)
				}
			}
			f.a.src.set(LocalArtworkView{ArtworkSlotPoster: knownSlot(aPoster)})
			// The owner's row holds a title alone, as a refresh leaves it in most
			// languages, and must not cost the moved item's translation or artwork.
			localizations := catalog.NewMediaItemLocalizationRepository(f.pool)
			if err := localizations.Upsert(ctx, &models.MediaItemLocalization{ContentID: owner, Language: "fr", Title: "Le Film"}); err != nil {
				t.Fatal(err)
			}
			frenchPoster := cachedPath(moved, "poster")
			if err := localizations.Upsert(ctx, &models.MediaItemLocalization{ContentID: moved, Language: "fr", PosterPath: frenchPoster, PosterSourcePath: "https://example.org/fr.jpg"}); err != nil {
				t.Fatal(err)
			}
			translated := "Résumé."
			if err := localizations.UpsertAITranslation(ctx, moved, "fr", &translated, nil, "", "", false); err != nil {
				t.Fatal(err)
			}

			carried := withLocalItemArtworkView(ctx, f.a.id, f.a.src, ImageRequest{})
			if _, err := f.service.mergeAndPersist(carried,
				ProcessRequest{ContentID: moved, Mode: ModeScheduledRefresh, Language: "en", FolderID: strconv.Itoa(f.a.id)},
				&MetadataResult{HasMetadata: true, Title: "Film", ProviderIDs: map[string]string{"tvdb": tvdbID, "tmdb": f.tmdbID()}},
				f.a.src.images(), nil, nil, "movie"); err != nil {
				t.Fatalf("write that conflicts on the TMDB ID: %v", err)
			}
			item := f.item(owner)
			want, why := aPoster, "the owner's lock keeps its poster"
			if tc.wantOwnerPosterFromB {
				want, why = bPoster, "the owner is unlocked, so the winner applies whatever the moved item locked"
			}
			f.assertSource(item, ArtworkSlotPoster, want, why)
			if !slices.Equal(item.LockedFields, tc.ownerLocks) && (len(item.LockedFields) != 0 || len(tc.ownerLocks) != 0) {
				t.Errorf("owner locks = %v, want its own %v", item.LockedFields, tc.ownerLocks)
			}
			french, err := localizations.Get(ctx, owner, "fr")
			if err != nil {
				t.Fatal(err)
			}
			if french == nil || french.Title != "Le Film" || french.Overview != translated || french.OverviewSource != models.LocalizationSourceAI || french.PosterPath != frenchPoster || french.PosterSourcePath != "https://example.org/fr.jpg" {
				t.Errorf("French row after the merge = %+v, want the owner's title and the moved item's translation and poster", french)
			}
		})
	}
}
