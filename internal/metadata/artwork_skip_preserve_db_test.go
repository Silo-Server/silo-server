package metadata

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Issue #6046: a metadata write through mergeAndPersist that skips the artwork
// pass (enrichment or a non-canonical-language write) must not restore artwork
// columns that another write replaced between the read and the upsert,
// including when conflict recovery retries the write onto a matched owner.
func TestMergeAndPersistSkippingArtworkPreservesConcurrentArtworkPostgres(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := context.Background()

	itemRepo := catalog.NewItemRepository(pool)
	providerRepo := catalog.NewProviderIDRepository(pool)
	svc := &MetadataService{
		dbPool:         pool,
		itemRepo:       itemRepo,
		providerIDRepo: providerRepo,
	}

	seedWithArtwork := func(t *testing.T, contentID, prefix string) {
		t.Helper()
		item := &models.MediaItem{
			ContentID:               contentID,
			Type:                    "movie",
			Title:                   "Initial Title",
			DefaultMetadataLanguage: "en",
			Status:                  "matched",
			PosterPath:              "art/" + prefix + "-poster.webp",
			PosterSourcePath:        "local://" + prefix + "-poster.jpg",
			PosterThumbhash:         prefix + "-p",
			BackdropPath:            "art/" + prefix + "-backdrop.webp",
			BackdropSourcePath:      "local://" + prefix + "-backdrop.jpg",
			BackdropThumbhash:       prefix + "-b",
			LogoPath:                "art/" + prefix + "-logo.webp",
			LogoSourcePath:          "local://" + prefix + "-logo.png",
			BannerPath:              "art/" + prefix + "-banner.webp",
			BannerSourcePath:        "local://" + prefix + "-banner.jpg",
			BannerThumbhash:         prefix + "-bn",
			ThumbPath:               "art/" + prefix + "-thumb.webp",
			ThumbSourcePath:         "local://" + prefix + "-thumb.jpg",
			ThumbThumbhash:          prefix + "-t",
			ClearArtPath:            "art/" + prefix + "-clearart.webp",
			ClearArtSourcePath:      "local://" + prefix + "-clearart.png",
			DiscPath:                "art/" + prefix + "-disc.webp",
			DiscSourcePath:          "local://" + prefix + "-disc.png",
		}
		if err := itemRepo.Upsert(ctx, item); err != nil {
			t.Fatalf("seed item %s: %v", contentID, err)
		}
	}

	assertAllArtworkSlots := func(t *testing.T, got *models.MediaItem, prefix, sourceScheme string) {
		t.Helper()
		wantPoster := "art/" + prefix + "-poster.webp"
		wantPosterSrc := sourceScheme + prefix + "-poster.jpg"
		if got.PosterPath != wantPoster || got.PosterSourcePath != wantPosterSrc || got.PosterThumbhash != prefix+"-p" {
			t.Errorf("poster = (%q, %q, %q), want (%q, %q, %q)",
				got.PosterPath, got.PosterSourcePath, got.PosterThumbhash,
				wantPoster, wantPosterSrc, prefix+"-p")
		}
		wantBackdrop := "art/" + prefix + "-backdrop.webp"
		wantBackdropSrc := sourceScheme + prefix + "-backdrop.jpg"
		if got.BackdropPath != wantBackdrop || got.BackdropSourcePath != wantBackdropSrc || got.BackdropThumbhash != prefix+"-b" {
			t.Errorf("backdrop = (%q, %q, %q), want (%q, %q, %q)",
				got.BackdropPath, got.BackdropSourcePath, got.BackdropThumbhash,
				wantBackdrop, wantBackdropSrc, prefix+"-b")
		}
		wantLogo := "art/" + prefix + "-logo.webp"
		wantLogoSrc := sourceScheme + prefix + "-logo.png"
		if got.LogoPath != wantLogo || got.LogoSourcePath != wantLogoSrc {
			t.Errorf("logo = (%q, %q), want (%q, %q)",
				got.LogoPath, got.LogoSourcePath, wantLogo, wantLogoSrc)
		}
		wantBanner := "art/" + prefix + "-banner.webp"
		wantBannerSrc := sourceScheme + prefix + "-banner.jpg"
		if got.BannerPath != wantBanner || got.BannerSourcePath != wantBannerSrc || got.BannerThumbhash != prefix+"-bn" {
			t.Errorf("banner = (%q, %q, %q), want (%q, %q, %q)",
				got.BannerPath, got.BannerSourcePath, got.BannerThumbhash,
				wantBanner, wantBannerSrc, prefix+"-bn")
		}
		wantThumb := "art/" + prefix + "-thumb.webp"
		wantThumbSrc := sourceScheme + prefix + "-thumb.jpg"
		if got.ThumbPath != wantThumb || got.ThumbSourcePath != wantThumbSrc || got.ThumbThumbhash != prefix+"-t" {
			t.Errorf("thumb = (%q, %q, %q), want (%q, %q, %q)",
				got.ThumbPath, got.ThumbSourcePath, got.ThumbThumbhash,
				wantThumb, wantThumbSrc, prefix+"-t")
		}
		wantClearArt := "art/" + prefix + "-clearart.webp"
		wantClearArtSrc := sourceScheme + prefix + "-clearart.png"
		if got.ClearArtPath != wantClearArt || got.ClearArtSourcePath != wantClearArtSrc {
			t.Errorf("clearart = (%q, %q), want (%q, %q)",
				got.ClearArtPath, got.ClearArtSourcePath, wantClearArt, wantClearArtSrc)
		}
		wantDisc := "art/" + prefix + "-disc.webp"
		wantDiscSrc := sourceScheme + prefix + "-disc.png"
		if got.DiscPath != wantDisc || got.DiscSourcePath != wantDiscSrc {
			t.Errorf("disc = (%q, %q), want (%q, %q)",
				got.DiscPath, got.DiscSourcePath, wantDisc, wantDiscSrc)
		}
	}

	runSynchronizedRace := func(t *testing.T, contentID string, req ProcessRequest, acc *MetadataResult) {
		t.Helper()

		// Hold an exclusive row lock on media_items so mergeAndPersist reads the
		// old artwork via MVCC SELECT, then blocks at its ON CONFLICT DO UPDATE.
		txBlocker, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin blocker tx: %v", err)
		}
		defer txBlocker.Rollback(ctx) //nolint:errcheck

		var blockerPID int32
		if err := txBlocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
			t.Fatalf("read blocker pid: %v", err)
		}
		var lockedID string
		if err := txBlocker.QueryRow(ctx, `SELECT content_id FROM media_items WHERE content_id = $1 FOR UPDATE`, contentID).Scan(&lockedID); err != nil {
			t.Fatalf("lock item row: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, mergeErr := svc.mergeAndPersist(ctx, req, acc, nil, nil, nil, "movie")
			errCh <- mergeErr
		}()

		waitForBlockedWriter(t, ctx, pool, blockerPID)

		// Replace all 7 artwork slots before releasing the lock.
		if _, err := txBlocker.Exec(ctx, `
			UPDATE media_items SET
				poster_path = 'art/new-poster.webp',
				poster_source_path = 'https://img.example/new-poster.jpg',
				poster_thumbhash = 'new-p',
				backdrop_path = 'art/new-backdrop.webp',
				backdrop_source_path = 'https://img.example/new-backdrop.jpg',
				backdrop_thumbhash = 'new-b',
				logo_path = 'art/new-logo.webp',
				logo_source_path = 'https://img.example/new-logo.png',
				banner_path = 'art/new-banner.webp',
				banner_source_path = 'https://img.example/new-banner.jpg',
				banner_thumbhash = 'new-bn',
				thumb_path = 'art/new-thumb.webp',
				thumb_source_path = 'https://img.example/new-thumb.jpg',
				thumb_thumbhash = 'new-t',
				clearart_path = 'art/new-clearart.webp',
				clearart_source_path = 'https://img.example/new-clearart.png',
				disc_path = 'art/new-disc.webp',
				disc_source_path = 'https://img.example/new-disc.png'
			WHERE content_id = $1`, contentID); err != nil {
			t.Fatalf("replace artwork in blocker tx: %v", err)
		}
		if err := txBlocker.Commit(ctx); err != nil {
			t.Fatalf("commit blocker tx: %v", err)
		}

		if err := <-errCh; err != nil {
			t.Fatalf("mergeAndPersist: %v", err)
		}
	}

	t.Run("enrichment write preserves concurrent artwork", func(t *testing.T) {
		contentID := fmt.Sprintf("movie-skip-enrich-%d", time.Now().UnixNano())
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
		})
		seedWithArtwork(t, contentID, "old")

		runSynchronizedRace(t, contentID, ProcessRequest{
			ContentID:      contentID,
			Mode:           ModeManualRefresh,
			Language:       "en",
			enrichmentOnly: true,
		}, &MetadataResult{
			HasMetadata: true,
			Title:       "Initial Title",
			Tagline:     "Enriched tagline",
		})

		got, err := itemRepo.GetByID(ctx, contentID)
		if err != nil {
			t.Fatalf("read final item: %v", err)
		}
		if got.Tagline != "Enriched tagline" {
			t.Errorf("tagline = %q, want %q", got.Tagline, "Enriched tagline")
		}
		assertAllArtworkSlots(t, got, "new", "https://img.example/")
	})

	t.Run("non-canonical language refresh preserves concurrent artwork", func(t *testing.T) {
		contentID := fmt.Sprintf("movie-skip-lang-%d", time.Now().UnixNano())
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
		})
		seedWithArtwork(t, contentID, "old")

		runSynchronizedRace(t, contentID, ProcessRequest{
			ContentID: contentID,
			Mode:      ModeManualRefresh,
			Language:  "fr",
		}, &MetadataResult{
			HasMetadata: true,
			Title:       "Titre Initial",
			Overview:    "Resume en francais",
		})

		got, err := itemRepo.GetByID(ctx, contentID)
		if err != nil {
			t.Fatalf("read final item: %v", err)
		}
		assertAllArtworkSlots(t, got, "new", "https://img.example/")
	})

	t.Run("conflict recovery retry onto matched owner retains owner artwork", func(t *testing.T) {
		nonce := time.Now().UnixNano()
		ownerID := fmt.Sprintf("movie-skip-owner-%d", nonce)
		dupID := fmt.Sprintf("movie-skip-dup-%d", nonce)
		tmdbID := fmt.Sprintf("99%d", nonce%10_000_000)
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN ($1, $2)`, ownerID, dupID)
		})

		seedWithArtwork(t, ownerID, "owner")
		if err := providerRepo.ReplaceByContentID(ctx, ownerID, map[string]string{"tmdb": tmdbID}); err != nil {
			t.Fatalf("seed owner provider id: %v", err)
		}
		seedWithArtwork(t, dupID, "dup")

		result, err := svc.mergeAndPersist(ctx, ProcessRequest{
			ContentID:      dupID,
			Mode:           ModeManualRefresh,
			Language:       "en",
			enrichmentOnly: true,
		}, &MetadataResult{
			HasMetadata: true,
			Title:       "Initial Title",
			Tagline:     "Owner enriched tagline",
			ProviderIDs: map[string]string{"tmdb": tmdbID},
		}, nil, nil, nil, "movie")
		if err != nil {
			t.Fatalf("mergeAndPersist conflict retry: %v", err)
		}
		if result == nil || result.ContentID != ownerID {
			t.Fatalf("result = %#v, want rebound onto %s", result, ownerID)
		}

		got, err := itemRepo.GetByID(ctx, ownerID)
		if err != nil {
			t.Fatalf("read owner item: %v", err)
		}
		assertAllArtworkSlots(t, got, "owner", "local://")
	})
}

func waitForBlockedWriter(t *testing.T, ctx context.Context, pool *pgxpool.Pool, blockerPID int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var blocked bool
		err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM pg_stat_activity
				WHERE $1 = ANY(pg_blocking_pids(pid))
			)`, blockerPID).Scan(&blocked)
		if err != nil {
			t.Fatalf("poll pg_blocking_pids: %v", err)
		}
		if blocked {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for mergeAndPersist upsert to block on pid %d", blockerPID)
}
