package metadata

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Issue #6046: a metadata write that skips the artwork pass (enrichment or a
// non-canonical-language write) must not restore artwork columns that another
// write replaced between the read and the upsert.
func TestPersistItemSkippingArtworkPreservesConcurrentArtworkPostgres(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := context.Background()

	itemRepo := catalog.NewItemRepository(pool)
	providerRepo := catalog.NewProviderIDRepository(pool)
	svc := &MetadataService{
		dbPool:         pool,
		itemRepo:       itemRepo,
		providerIDRepo: providerRepo,
	}

	contentID := fmt.Sprintf("movie-skip-art-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
	})

	initial := &models.MediaItem{
		ContentID:               contentID,
		Type:                    "movie",
		Title:                   "Initial Title",
		DefaultMetadataLanguage: "en",
		Status:                  "matched",
		PosterPath:              "art/old-poster.webp",
		PosterSourcePath:        "local://old-poster.jpg",
		PosterThumbhash:         "old-p",
		BackdropPath:            "art/old-backdrop.webp",
		BackdropSourcePath:      "local://old-backdrop.jpg",
		BackdropThumbhash:       "old-b",
		LogoPath:                "art/old-logo.webp",
		LogoSourcePath:          "local://old-logo.png",
		BannerPath:              "art/old-banner.webp",
		BannerSourcePath:        "local://old-banner.jpg",
		BannerThumbhash:         "old-bn",
		ThumbPath:               "art/old-thumb.webp",
		ThumbSourcePath:         "local://old-thumb.jpg",
		ThumbThumbhash:          "old-t",
		ClearArtPath:            "art/old-clearart.webp",
		ClearArtSourcePath:      "local://old-clearart.png",
		DiscPath:                "art/old-disc.webp",
		DiscSourcePath:          "local://old-disc.png",
	}
	if err := itemRepo.Upsert(ctx, initial); err != nil {
		t.Fatalf("seed item: %v", err)
	}

	// Simulate a write that skips the artwork pass reading the item first.
	staleRead, err := itemRepo.GetByID(ctx, contentID)
	if err != nil {
		t.Fatalf("read initial item: %v", err)
	}

	// Another write (e.g., a canonical-language refresh) replaces the artwork
	// before the first write upserts.
	replaced := *staleRead
	replaced.PosterPath = "art/new-poster.webp"
	replaced.PosterSourcePath = "https://img.example/new-poster.jpg"
	replaced.PosterThumbhash = "new-p"
	replaced.BackdropPath = "art/new-backdrop.webp"
	replaced.BackdropSourcePath = "https://img.example/new-backdrop.jpg"
	replaced.BackdropThumbhash = "new-b"
	replaced.LogoPath = "art/new-logo.webp"
	replaced.LogoSourcePath = "https://img.example/new-logo.png"
	replaced.BannerPath = "art/new-banner.webp"
	replaced.BannerSourcePath = "https://img.example/new-banner.jpg"
	replaced.BannerThumbhash = "new-bn"
	replaced.ThumbPath = "art/new-thumb.webp"
	replaced.ThumbSourcePath = "https://img.example/new-thumb.jpg"
	replaced.ThumbThumbhash = "new-t"
	replaced.ClearArtPath = "art/new-clearart.webp"
	replaced.ClearArtSourcePath = "https://img.example/new-clearart.png"
	replaced.DiscPath = "art/new-disc.webp"
	replaced.DiscSourcePath = "https://img.example/new-disc.png"
	if err := itemRepo.Upsert(ctx, &replaced); err != nil {
		t.Fatalf("concurrent artwork replace: %v", err)
	}

	// Now the first write (which skipped the artwork pass and copied staleRead's
	// artwork via keepStoredArtwork) commits its upsert.
	lateItem := &models.MediaItem{
		ContentID:               contentID,
		Type:                    "movie",
		Title:                   "Initial Title",
		Tagline:                 "Enriched tagline",
		DefaultMetadataLanguage: "en",
		Status:                  "matched",
	}
	keepStoredArtwork(lateItem, staleRead)

	if _, err := svc.persistItemAndProviderIDs(ctx, lateItem, nil, false, staleRead, true, "movie", itemWriteSteps{preserveArtwork: true}); err != nil {
		t.Fatalf("persistItemAndProviderIDs: %v", err)
	}

	got, err := itemRepo.GetByID(ctx, contentID)
	if err != nil {
		t.Fatalf("read final item: %v", err)
	}
	if got.Tagline != "Enriched tagline" {
		t.Errorf("tagline = %q, want %q", got.Tagline, "Enriched tagline")
	}
	if got.PosterPath != replaced.PosterPath || got.PosterSourcePath != replaced.PosterSourcePath || got.PosterThumbhash != replaced.PosterThumbhash {
		t.Errorf("poster = (%q, %q, %q), want (%q, %q, %q)",
			got.PosterPath, got.PosterSourcePath, got.PosterThumbhash,
			replaced.PosterPath, replaced.PosterSourcePath, replaced.PosterThumbhash)
	}
	if got.BackdropPath != replaced.BackdropPath || got.BackdropSourcePath != replaced.BackdropSourcePath || got.BackdropThumbhash != replaced.BackdropThumbhash {
		t.Errorf("backdrop = (%q, %q, %q), want (%q, %q, %q)",
			got.BackdropPath, got.BackdropSourcePath, got.BackdropThumbhash,
			replaced.BackdropPath, replaced.BackdropSourcePath, replaced.BackdropThumbhash)
	}
	if got.LogoPath != replaced.LogoPath || got.LogoSourcePath != replaced.LogoSourcePath {
		t.Errorf("logo = (%q, %q), want (%q, %q)",
			got.LogoPath, got.LogoSourcePath, replaced.LogoPath, replaced.LogoSourcePath)
	}
	if got.BannerPath != replaced.BannerPath || got.BannerSourcePath != replaced.BannerSourcePath || got.BannerThumbhash != replaced.BannerThumbhash {
		t.Errorf("banner = (%q, %q, %q), want (%q, %q, %q)",
			got.BannerPath, got.BannerSourcePath, got.BannerThumbhash,
			replaced.BannerPath, replaced.BannerSourcePath, replaced.BannerThumbhash)
	}
	if got.ThumbPath != replaced.ThumbPath || got.ThumbSourcePath != replaced.ThumbSourcePath || got.ThumbThumbhash != replaced.ThumbThumbhash {
		t.Errorf("thumb = (%q, %q, %q), want (%q, %q, %q)",
			got.ThumbPath, got.ThumbSourcePath, got.ThumbThumbhash,
			replaced.ThumbPath, replaced.ThumbSourcePath, replaced.ThumbThumbhash)
	}
	if got.ClearArtPath != replaced.ClearArtPath || got.ClearArtSourcePath != replaced.ClearArtSourcePath {
		t.Errorf("clearart = (%q, %q), want (%q, %q)",
			got.ClearArtPath, got.ClearArtSourcePath, replaced.ClearArtPath, replaced.ClearArtSourcePath)
	}
	if got.DiscPath != replaced.DiscPath || got.DiscSourcePath != replaced.DiscSourcePath {
		t.Errorf("disc = (%q, %q), want (%q, %q)",
			got.DiscPath, got.DiscSourcePath, replaced.DiscPath, replaced.DiscSourcePath)
	}
}

func TestItemWriteStepsForRetryPreservesArtworkFlag(t *testing.T) {
	steps := itemWriteSteps{preserveArtwork: true}
	if !steps.forRetry(true).preserveArtwork {
		t.Error("forRetry(true) cleared preserveArtwork")
	}
	if !steps.forRetry(false).preserveArtwork {
		t.Error("forRetry(false) cleared preserveArtwork")
	}
}
