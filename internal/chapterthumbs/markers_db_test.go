package chapterthumbs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/blobgc"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

func TestMarkerOnlyThumbnailsAndStaleEditsDB(t *testing.T) {
	pool := chapterURLTestPool(t, nil)
	id, _ := chapterURLTestFile(t, pool)
	_, err := pool.Exec(t.Context(), `UPDATE media_files SET chapters='[]',duration=36,intro_start=6,intro_end=9,credits_start=30,credits_end=33 WHERE id=$1`, id)
	if err != nil {
		t.Fatal(err)
	}
	repo := scanner.NewFileRepository(pool)
	original, err := repo.GetByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	store, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	service := NewService(repo, &testFolderRepo{folder: &models.MediaFolder{Enabled: true, ChapterThumbnailsEnabled: true}}, nil, nil, store, nil, nil, "", "", "", 1)
	queue := blobgc.NewQueue(pool)
	service.SetBlobQueue(queue)
	var captures []float64
	service.extractFrameFunc = func(_ context.Context, _ *models.MediaFile, seconds float64, _ string) ([]byte, string, error) {
		captures = append(captures, seconds)
		return testFrameJPEG(t, 320, 180), "", nil
	}
	if _, err := service.processRequest(t.Context(), ChapterThumbnailRequest{FileID: id}, false); err != nil {
		t.Fatal(err)
	}
	if len(captures) != 2 || captures[0] != 6 || captures[1] != 30 {
		t.Fatalf("captures %v", captures)
	}
	saved, err := repo.GetByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Chapters) != 0 || len(saved.MarkerThumbnails) != 2 {
		t.Fatalf("chapters=%d marker images=%d", len(saved.Chapters), len(saved.MarkerThumbnails))
	}
	for _, image := range saved.MarkerThumbnails {
		if _, ok := imageKeyGroup(image.ThumbnailPath); !ok {
			t.Fatalf("invalid key %q", image.ThumbnailPath)
		}
	}
	// Issuing a URL is protected before a range edit retires its reference.
	expiry := time.Now().Add(72 * time.Hour)
	resolver := NewURLResolver(pool, chapterTestURLs{expiry: expiry})
	key := saved.MarkerThumbnails[0].ThumbnailPath
	if resolver.ResolveURLs(t.Context(), []string{key})[key].URL == "" {
		t.Fatal("current marker URL not resolved")
	}
	if _, err := pool.Exec(t.Context(), `UPDATE media_files SET intro_start=12,intro_end=15 WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	stale, err := repo.UpdateMarkerThumbnailState(t.Context(), original, saved.MarkerThumbnails)
	if err != nil || stale != nil {
		t.Fatalf("stale persistence: %v %v", stale, err)
	}
	if resolver.ResolveURLs(t.Context(), []string{key})[key].URL != "" {
		t.Fatal("retired marker received a new URL")
	}
	var deadline time.Time
	if err := pool.QueryRow(t.Context(), `SELECT not_before FROM blob_gc_queue WHERE prefix=$1`, key).Scan(&deadline); err != nil {
		t.Fatal(err)
	}
	if deadline.Before(expiry) {
		t.Fatal("range edit shortened issued URL lifetime")
	}
	// New occurrence can fail independently without dropping navigation data.
	service.extractFrameFunc = func(context.Context, *models.MediaFile, float64, string) ([]byte, string, error) {
		return nil, "transcode_node_unavailable", errors.New("unavailable")
	}
	if _, err := service.processRequest(t.Context(), ChapterThumbnailRequest{FileID: id}, false); err != nil {
		t.Fatal(err)
	}
	failed, err := repo.GetByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if len(models.EffectiveMarkerSegments(failed)) != 2 || len(failed.MarkerThumbnails) != 2 || failed.MarkerThumbnails[0].ThumbnailRetryAfter == nil {
		t.Fatal("failure lost markers or retry state")
	}
	missing, err := repo.ListMissingChapterThumbnails(t.Context(), 100, "/w300.webp")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range missing {
		if file.ID == id {
			t.Fatal("cooldown did not prevent a hot loop")
		}
	}
}
