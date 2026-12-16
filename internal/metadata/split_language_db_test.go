package metadata_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/nfo"
)

type splitTranslations chan [2]string

func (queue splitTranslations) AutoEnqueue(_ context.Context, id, language string) {
	queue <- [2]string{id, language}
}

func TestSplitMovieLanguagesDB(t *testing.T) {
	t.Run("scan queues the library translation", func(t *testing.T) {
		h, folder, _, file, initial := provisionalSplitMovie(t)
		ctx := t.Context()
		if _, err := h.pool.Exec(ctx, "UPDATE media_folders SET metadata_language = 'fr', auto_translate_metadata = true WHERE id = $1", folder.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := h.pool.Exec(ctx, "UPDATE media_items SET default_metadata_language = 'en' WHERE content_id = $1", initial.contentID); err != nil {
			t.Fatal(err)
		}
		queue := make(splitTranslations, 1)
		h.service.SetAutoTranslator(queue)
		writeFixtureFile(t, filepath.Join(filepath.Dir(file), "movie.nfo"), "<movie><title>Quiet Orbit</title></movie>")
		result, err := h.service.Process(ctx, metadata.ProcessRequest{ContentID: initial.contentID, FolderID: strconv.Itoa(folder.ID), Mode: metadata.ModeScheduledRefresh})
		if err != nil || !result.Updated {
			t.Fatalf("split match: %+v, %v", result, err)
		}
		select {
		case got := <-queue:
			if got != [2]string{initial.contentID, "fr"} {
				t.Fatalf("queued translation %v", got)
			}
		case <-time.After(time.Second):
			t.Fatal("no translation queued for matched split")
		}
	})

	t.Run("item reset uses one local document for every language", func(t *testing.T) {
		h, folder, remote, file, initial := provisionalSplitMovie(t)
		ctx := t.Context()
		path := filepath.Join(filepath.Dir(file), "movie.nfo")
		writeFixtureFile(t, path, "<movie><title>Original</title></movie>")
		h.ingest(t, folder)
		// The catalog returns languages alphabetically, so German comes
		// before the movie's original English.
		other := h.movieLibrary(t, t.TempDir())
		if err := catalog.NewLibraryItemRepository(h.pool).Upsert(ctx, initial.contentID, other.ID, time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := h.pool.Exec(ctx, "UPDATE media_folders SET metadata_language = 'de' WHERE id = $1", other.ID); err != nil {
			t.Fatal(err)
		}
		repo := catalog.NewItemRepository(h.pool)
		locked := []int{int(metadata.FieldName)}
		if err := repo.UpdateMetadata(ctx, initial.contentID, &catalog.MetadataUpdate{LockedFields: &locked}); err != nil {
			t.Fatal(err)
		}
		writeNewerFile(t, path, "<movie><title>Quiet Orbit</title></movie>")
		writeFixtureFile(t, filepath.Join(filepath.Dir(file), "foreign.jpg"), "poster")
		local := &changeDuringRead{Provider: nfo.NewProvider(), change: func() {
			writeNewerFile(t, path, movieNFO("Batman", "Source", tmdbID(batman.tmdb)+`<thumb aspect="poster">foreign.jpg</thumb>`))
		}}
		metadata.SetChainForTest(h.service, folder.ID, local, remote)
		metadata.SetChainForTest(h.service, other.ID, local, remote)
		resetErr := h.service.ResetTargetForLibrary(ctx, metadata.RefreshTargetItem, initial.contentID, 0)
		if local.change != nil {
			t.Fatal("NFO did not change during reset")
		}
		item, err := repo.GetByID(ctx, initial.contentID)
		if err != nil {
			t.Fatal(err)
		}
		if item.PosterSourcePath != "" {
			t.Fatalf("conflicting poster %s", item.PosterSourcePath)
		}
		if resetErr != nil || item.Title != "Quiet Orbit" || len(item.LockedFields) != 0 {
			t.Fatalf("reset returned %v with title %q and locks %v", resetErr, item.Title, item.LockedFields)
		}
		loc, err := catalog.NewMediaItemLocalizationRepository(h.pool).Get(ctx, initial.contentID, "de")
		if err != nil || loc == nil || loc.Title != "Quiet Orbit" {
			t.Fatalf("German localization %+v, %v", loc, err)
		}
	})

	for _, scope := range []string{"item", "library"} {
		t.Run(scope+" reset rolls back when a localization fails", func(t *testing.T) {
			checkSplitResetRollback(t, scope)
		})
	}
}

func checkSplitResetRollback(t *testing.T, scope string) {
	t.Helper()
	h, folder, remote, file, initial := provisionalSplitMovie(t)
	ctx := t.Context()
	path := filepath.Join(filepath.Dir(file), "movie.nfo")
	writeFixtureFile(t, path, "<movie><title>Original</title></movie>")
	h.ingest(t, folder)
	other := h.movieLibrary(t, t.TempDir())
	if err := catalog.NewLibraryItemRepository(h.pool).Upsert(ctx, initial.contentID, other.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	metadata.SetChainForTest(h.service, other.ID, nfo.NewProvider(), remote)
	if _, err := h.pool.Exec(ctx, "UPDATE media_folders SET metadata_language = CASE WHEN id = $1 THEN 'fr' ELSE 'de' END WHERE id IN ($1,$2)", folder.ID, other.ID); err != nil {
		t.Fatal(err)
	}
	repo := catalog.NewItemRepository(h.pool)
	title := "Edited"
	locked := []int{int(metadata.FieldName)}
	if err := repo.UpdateMetadata(ctx, initial.contentID, &catalog.MetadataUpdate{Title: &title, LockedFields: &locked}); err != nil {
		t.Fatal(err)
	}
	// French follows German in an item reset and is the only language in a scoped reset.
	writeNewerFile(t, path, "<movie><title>Rejected French Title</title></movie>")
	if _, err := h.pool.Exec(ctx, `ALTER TABLE media_item_localizations ADD CONSTRAINT reject_split_french CHECK (language <> 'fr' OR title <> 'Rejected French Title') NOT VALID`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := h.pool.Exec(ctx, "ALTER TABLE media_item_localizations DROP CONSTRAINT reject_split_french"); err != nil {
			t.Error(err)
		}
	}()
	folderID := 0
	if scope == "library" {
		folderID = folder.ID
	}
	err := h.service.ResetTargetForLibrary(ctx, metadata.RefreshTargetItem, initial.contentID, folderID)
	var fault *pgconn.PgError
	if !errors.As(err, &fault) || fault.ConstraintName != "reject_split_french" {
		t.Fatalf("expected rejected French localization, got %v", err)
	}
	item, err := repo.GetByID(ctx, initial.contentID)
	if err != nil {
		t.Fatal(err)
	}
	if item.Title != title || !slices.Equal(item.LockedFields, locked) {
		t.Errorf("failed reset left title %q and locks %v", item.Title, item.LockedFields)
	}
	loc, err := catalog.NewMediaItemLocalizationRepository(h.pool).Get(ctx, initial.contentID, "de")
	if err != nil || loc != nil {
		t.Fatalf("unexpected German localization %+v, %v", loc, err)
	}
}
