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

// A write whose provider IDs another item already owns hits the unique
// constraint inside persistItemAndProviderIDsTx, and conflict recovery moves
// it onto that item. When the owner is a title several libraries hold, the
// write chooses its artwork again for the owner, under the owner's fence,
// before the retry stores it. Without that, the owner takes the art the write
// chose for the title it left, and a library's edit replaces the poster
// another library's files own.
func TestLocalArtworkConflictRebindWriteDB(t *testing.T) {
	f := newSelectionFixture(t)
	ctx := context.Background()
	owner := f.id
	moved := fmt.Sprintf("movie-tvdb-%d", 700_000_000+f.nonce)
	tvdbID := strconv.FormatInt(700_000_000+f.nonce, 10)

	// B's poster is the lower tier, so it wins whatever A offers.
	bPoster := artworkCandidate(0, f.b.file("Film (2020)-poster.jpg"))
	aPoster := artworkCandidate(1, f.a.file("poster.jpg"))
	f.seed(owner, models.MediaItem{PosterPath: cachedPath(owner, "poster"), PosterSourcePath: bPoster.Source}, f.a, f.b)
	f.storeObservation(owner, f.b, LocalArtworkView{ArtworkSlotPoster: knownSlot(bPoster)})
	providers := catalog.NewProviderIDRepository(f.pool)
	if err := providers.ReplaceByContentID(ctx, owner, map[string]string{"tmdb": f.tmdbID()}); err != nil {
		t.Fatalf("give the multi-library title its TMDB ID: %v", err)
	}

	// The written item has no file or library of its own and does not hold the
	// TMDB ID yet; the write is the one that adds it.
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

	f.a.src.set(LocalArtworkView{ArtworkSlotPoster: knownSlot(aPoster)})
	var events []string
	hookArtworkFence(t, func(event, itemID string) { events = append(events, event+" "+itemID) })

	carried := withLocalItemArtworkView(ctx, f.a.id, f.a.src, ImageRequest{})
	_, err := f.service.mergeAndPersist(carried,
		ProcessRequest{ContentID: moved, Mode: ModeScheduledRefresh, Language: "en", FolderID: strconv.Itoa(f.a.id)},
		&MetadataResult{HasMetadata: true, Title: "Film", ProviderIDs: map[string]string{"tvdb": tvdbID, "tmdb": f.tmdbID()}},
		f.a.src.images(), nil, nil, "movie")
	if err != nil {
		t.Fatalf("write that conflicts on the TMDB ID: %v", err)
	}

	if _, err := f.items.GetByID(ctx, moved); err == nil {
		t.Fatalf("%s still exists: conflict recovery did not merge it into %s", moved, owner)
	}
	if want := []string{"acquired " + owner, "released " + owner}; !slices.Equal(events, want) {
		t.Errorf("fence events = %v, want %v (the write takes the owner's fence once it moves)", events, want)
	}
	f.assertSource(f.item(owner), ArtworkSlotPoster, bPoster, "the lower tier owns the poster; the rebound write chose again for the owner")
	if got := f.observed(owner, f.a); firstOrigin(got, ArtworkSlotPoster) != aPoster.Origin {
		t.Errorf("A's row = %+v, want A's file stored as its observation of the owner", got)
	}
}
