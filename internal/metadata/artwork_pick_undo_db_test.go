package metadata

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// An admin picks an image over one the image cache copied, then unlocks the
// slot and refreshes. The refresh keeps serving the picked image and records
// the provider's source, so a job has to copy that source again: the one that
// copied it before the pick must not count as done. A slot nobody picked for
// keeps its finished job.
func TestUndoneArtworkPickCopiesTheProviderImageAgainDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := context.Background()
	f := newIdentifyLockFixture(pool)
	jobs := NewImageCacheJobRepository(pool)
	f.service.SetAutoCacheImages(true)
	f.service.SetImageCacheJobEnqueuer(jobs)
	seriesID := "series-pick-undo-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM metadata_image_cache_jobs WHERE series_id = $1`, seriesID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, seriesID)
		_, _ = pool.Exec(ctx, `DELETE FROM artwork_revision_gc_candidates WHERE original_path LIKE '%' || $1 || '%'`, seriesID)
	})

	provider := func(slot string) string { return "tmdb://provider-" + slot + ".jpg" }
	seedSlotLockSeries(t, pool, f, seriesID, provider, nil, nil, nil)
	folder := insertTestFolder(t, pool, "series")
	if _, err := pool.Exec(ctx, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, seriesID+"-s1e1", folder); err != nil {
		t.Fatal(err)
	}
	slots := []struct {
		name, target, targetID, image string
		season, episode               *int
		picked                        bool
	}{
		{"poster", ImageCacheTargetItem, seriesID, ImageCacheImagePoster, nil, nil, true},
		{"season1", ImageCacheTargetSeason, seriesID + "-s1", ImageCacheImagePoster, new(1), nil, true},
		{"still1", ImageCacheTargetEpisode, seriesID + "-s1e1", ImageCacheImageStill, new(1), new(1), true},
		{"backdrop", ImageCacheTargetItem, seriesID, ImageCacheImageBackdrop, nil, nil, false},
	}
	for _, slot := range slots {
		if err := jobs.Enqueue(ctx, EnqueueImageCacheJobInput{
			TargetType: slot.target, TargetContentID: slot.targetID, SeriesID: seriesID,
			SourcePath: provider(slot.name), ContentType: "series", ImageType: slot.image,
			SeasonNumber: slot.season, EpisodeNumber: slot.episode,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE metadata_image_cache_jobs SET status = 'succeeded', completed_at = NOW() WHERE series_id = $1`, seriesID); err != nil {
		t.Fatal(err)
	}

	details := catalog.NewDetailService(f.items, f.episodes, f.seasons, catalog.NewPersonRepository(pool), nil)
	for _, slot := range slots {
		if !slot.picked {
			continue
		}
		if err := details.PublishArtworkSelection(ctx, catalog.ArtworkSelection{
			TargetType: slot.target, TargetContentID: slot.targetID, ImageType: slot.image,
			StoredPath: "local/series/" + seriesID + "/" + slot.name + "/original.picked.webp",
			SourcePath: "upload://" + slot.name,
		}); err != nil {
			t.Fatalf("pick %s: %v", slot.name, err)
		}
	}
	for _, table := range []string{"media_items", "seasons", "episodes"} {
		if _, err := pool.Exec(ctx, `UPDATE `+table+` SET locked_fields = '{}' WHERE content_id LIKE $1 || '%'`, seriesID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.service.mergeAndPersist(ctx, ProcessRequest{ContentID: seriesID, Mode: ModeManualRefresh, Language: "en"},
		&MetadataResult{HasMetadata: true, Title: "Show", ProviderIDs: map[string]string{"tmdb": seriesID}},
		[]RemoteImage{
			{Type: ImagePoster, URL: provider("poster"), ProviderID: "tmdb", Rating: 5, Language: "en"},
			{Type: ImageBackdrop, URL: provider("backdrop"), ProviderID: "tmdb", Rating: 5},
		},
		[]SeasonResult{
			{SeasonNumber: 1, Title: "Season", PosterPath: provider("season1")},
			{SeasonNumber: 2, Title: "Season", PosterPath: provider("season2")},
		},
		[]EpisodeResult{
			{SeasonNumber: 1, EpisodeNumber: 1, Title: "Episode", StillPath: provider("still1")},
			{SeasonNumber: 1, EpisodeNumber: 2, Title: "Episode", StillPath: provider("still2")},
		},
		"series"); err != nil {
		t.Fatal(err)
	}

	sources := readSlotSources(t, f, seriesID)
	for _, slot := range slots {
		if sources[slot.name] != provider(slot.name) {
			t.Fatalf("%s source = %q after the refresh, want the provider's", slot.name, sources[slot.name])
		}
		want := ImageCacheStatusSucceeded
		if slot.picked {
			want = ImageCacheStatusQueued
		}
		if got := readLocalArtworkJob(t, pool, slot.target, slot.targetID, slot.image); got.status != want {
			t.Errorf("%s job is %s after the refresh, want %s", slot.name, got.status, want)
		}
	}
}

// A job whose slot shows another image by the time it runs, such as one a
// refresh queued from what it read before an admin's pick, copies nothing. It
// must not stay behind as succeeded, or its source is never copied once the
// pick is undone. A re-read requested meanwhile still runs.
func TestSupersededArtworkJobIsNotRecordedAsDoneDB(t *testing.T) {
	pool := localArtworkTestPool(t)
	ctx := context.Background()
	h := &rereadHarness{
		pool: pool, repo: NewImageCacheJobRepository(pool), items: catalog.NewItemRepository(pool),
		run: fmt.Sprintf("superseded-job-%d", time.Now().UnixNano()),
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM metadata_image_cache_jobs WHERE target_content_id LIKE $1`, h.run+"-%")
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1`, h.run+"-%")
	})
	showOther := func(t *testing.T, f *rereadCopy) {
		t.Helper()
		if err := h.items.Upsert(ctx, &models.MediaItem{
			ContentID: f.contentID, Type: "movie", Title: "Movie", Status: "matched",
			PosterPath: "local/movies/" + f.contentID + "/poster/original.webp", PosterSourcePath: "upload://picked",
		}); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(t *testing.T, f *rereadCopy) {
		t.Helper()
		if outcome := f.processor.processOne(ctx, f.job).outcome; outcome != imageCacheOutcomeSkipped {
			t.Fatalf("outcome = %q, want skipped", outcome)
		}
	}
	jobCount := func(t *testing.T, f *rereadCopy) (count int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM metadata_image_cache_jobs WHERE target_content_id = $1`, f.contentID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}

	t.Run("replaced before the source is read", func(t *testing.T) {
		f := h.start(t, "before")
		showOther(t, f)
		finish(t, f)
		if n := jobCount(t, f); n != 0 {
			t.Fatalf("%d jobs left, want the superseded one gone", n)
		}
	})
	t.Run("replaced while the source is copied", func(t *testing.T) {
		f := h.start(t, "during")
		f.cacher.during = func(int) { showOther(t, f) }
		finish(t, f)
		if n := jobCount(t, f); n != 0 {
			t.Fatalf("%d jobs left, want the superseded one gone", n)
		}
	})
	t.Run("a requested re-read still runs", func(t *testing.T) {
		f := h.start(t, "reread")
		h.enqueue(t, f, false, true)
		showOther(t, f)
		finish(t, f)
		h.wantFreshJob(t, f)
	})
}
