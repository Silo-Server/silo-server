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

	t.Run("enrichment write preserves concurrent artwork", func(t *testing.T) {
		contentID := fmt.Sprintf("movie-skip-enrich-%d", time.Now().UnixNano())
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
		})
		seedItemWithArtwork(t, ctx, itemRepo, contentID, "old")

		runSynchronizedArtworkRace(t, ctx, pool, svc, contentID,
			ProcessRequest{ContentID: contentID, Mode: ModeManualRefresh, Language: "en", enrichmentOnly: true},
			&MetadataResult{HasMetadata: true, Title: "Initial Title", Tagline: "Enriched tagline"},
		)
		got, err := itemRepo.GetByID(ctx, contentID)
		if err != nil {
			t.Fatalf("read final item: %v", err)
		}
		if got.Tagline != "Enriched tagline" {
			t.Errorf("tagline = %q, want %q", got.Tagline, "Enriched tagline")
		}
		assertAllItemArtworkSlots(t, got, "new", "https://img.example/")
	})

	t.Run("non-canonical language refresh preserves concurrent artwork", func(t *testing.T) {
		contentID := fmt.Sprintf("movie-skip-lang-%d", time.Now().UnixNano())
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID)
		})
		seedItemWithArtwork(t, ctx, itemRepo, contentID, "old")

		runSynchronizedArtworkRace(t, ctx, pool, svc, contentID,
			ProcessRequest{ContentID: contentID, Mode: ModeManualRefresh, Language: "fr"},
			&MetadataResult{HasMetadata: true, Title: "Titre Initial", Overview: "Resume en francais"},
		)
		got, err := itemRepo.GetByID(ctx, contentID)
		if err != nil {
			t.Fatalf("read final item: %v", err)
		}
		assertAllItemArtworkSlots(t, got, "new", "https://img.example/")
	})

	t.Run("conflict recovery retry onto matched owner retains owner artwork", func(t *testing.T) {
		nonce := time.Now().UnixNano()
		ownerID := fmt.Sprintf("movie-skip-owner-%d", nonce)
		dupID := fmt.Sprintf("movie-skip-dup-%d", nonce)
		tmdbID := fmt.Sprintf("99%d", nonce%10_000_000)
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN ($1, $2)`, ownerID, dupID)
		})

		seedItemWithArtwork(t, ctx, itemRepo, ownerID, "owner")
		if err := providerRepo.ReplaceByContentID(ctx, ownerID, map[string]string{"tmdb": tmdbID}); err != nil {
			t.Fatalf("seed owner provider id: %v", err)
		}
		seedItemWithArtwork(t, ctx, itemRepo, dupID, "dup")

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
		assertAllItemArtworkSlots(t, got, "owner", "local://")
	})
}

func seedItemWithArtwork(t *testing.T, ctx context.Context, itemRepo *catalog.ItemRepository, contentID, prefix string) {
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

func assertAllItemArtworkSlots(t *testing.T, got *models.MediaItem, prefix, sourceScheme string) {
	t.Helper()
	type slotCheck struct {
		name      string
		gotPath   string
		gotSrc    string
		gotThumb  string
		wantPath  string
		wantSrc   string
		wantThumb string
	}
	checks := []slotCheck{
		{"poster", got.PosterPath, got.PosterSourcePath, got.PosterThumbhash, "art/" + prefix + "-poster.webp", sourceScheme + prefix + "-poster.jpg", prefix + "-p"},
		{"backdrop", got.BackdropPath, got.BackdropSourcePath, got.BackdropThumbhash, "art/" + prefix + "-backdrop.webp", sourceScheme + prefix + "-backdrop.jpg", prefix + "-b"},
		{"logo", got.LogoPath, got.LogoSourcePath, "", "art/" + prefix + "-logo.webp", sourceScheme + prefix + "-logo.png", ""},
		{"banner", got.BannerPath, got.BannerSourcePath, got.BannerThumbhash, "art/" + prefix + "-banner.webp", sourceScheme + prefix + "-banner.jpg", prefix + "-bn"},
		{"thumb", got.ThumbPath, got.ThumbSourcePath, got.ThumbThumbhash, "art/" + prefix + "-thumb.webp", sourceScheme + prefix + "-thumb.jpg", prefix + "-t"},
		{"clearart", got.ClearArtPath, got.ClearArtSourcePath, "", "art/" + prefix + "-clearart.webp", sourceScheme + prefix + "-clearart.png", ""},
		{"disc", got.DiscPath, got.DiscSourcePath, "", "art/" + prefix + "-disc.webp", sourceScheme + prefix + "-disc.png", ""},
	}
	for _, c := range checks {
		if c.gotPath != c.wantPath || c.gotSrc != c.wantSrc || c.gotThumb != c.wantThumb {
			t.Errorf("%s = (%q, %q, %q), want (%q, %q, %q)",
				c.name, c.gotPath, c.gotSrc, c.gotThumb, c.wantPath, c.wantSrc, c.wantThumb)
		}
	}
}

func runSynchronizedArtworkRace(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	svc *MetadataService,
	contentID string,
	req ProcessRequest,
	acc *MetadataResult,
) {
	t.Helper()

	// Hold an exclusive row lock on media_items so mergeAndPersist reads the
	// old artwork via MVCC SELECT, then blocks at its ON CONFLICT DO UPDATE.
	txBlocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin blocker tx: %v", err)
	}
	defer func() { _ = txBlocker.Rollback(ctx) }()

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

func waitForBlockedWriter(t *testing.T, ctx context.Context, pool *pgxpool.Pool, blockerPID int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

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
		<-ticker.C
	}
	t.Fatalf("timed out waiting for mergeAndPersist upsert to block on pid %d", blockerPID)
}
