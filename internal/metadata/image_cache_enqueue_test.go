package metadata

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

type recordingImageCacheJobEnqueuer struct {
	inputs []EnqueueImageCacheJobInput
}

func (r *recordingImageCacheJobEnqueuer) Enqueue(_ context.Context, in EnqueueImageCacheJobInput) error {
	_, err := r.EnqueueBatch(context.Background(), []EnqueueImageCacheJobInput{in})
	return err
}

func (r *recordingImageCacheJobEnqueuer) EnqueueBatch(_ context.Context, inputs []EnqueueImageCacheJobInput) (int, error) {
	r.inputs = append(r.inputs, inputs...)
	return len(inputs), nil
}

// An item rebuilt under the same content ID comes back with no cached copy
// while its earlier job for the same source still reads succeeded, so that
// job has to run again. Artwork the item already holds a cached copy of must
// not be fetched again.
func TestEnqueueItemImagesRequeuesArtworkWithoutACachedCopy(t *testing.T) {
	service := &MetadataService{}
	enqueuer := &recordingImageCacheJobEnqueuer{}
	service.SetAutoCacheImages(true)
	service.SetImageCacheJobEnqueuer(enqueuer)

	item := &models.MediaItem{
		ContentID:          "local-series-rebuilt",
		Type:               "series",
		PosterPath:         "",
		PosterSourcePath:   "file:///media/Other/Show/poster.jpg",
		BackdropPath:       "local/series/local-series-rebuilt/abc123/backdrop/original.webp",
		BackdropSourcePath: "file:///media/Other/Show/fanart.jpg",
		LogoPath:           "https://image.example/logo.png",
		LogoSourcePath:     "https://image.example/logo.png",
	}
	service.enqueueItemImages(context.Background(), item, nil, nil)

	requeue := map[string]bool{}
	for _, in := range enqueuer.inputs {
		requeue[in.ImageType] = in.RequeueSucceeded
	}
	want := map[string]bool{
		ImageCacheImagePoster:   true,
		ImageCacheImageBackdrop: false,
		ImageCacheImageLogo:     true,
	}
	if len(enqueuer.inputs) != len(want) {
		t.Fatalf("queued %d jobs (%v), want one per image type in %v", len(enqueuer.inputs), requeue, want)
	}
	for imageType, wantRequeue := range want {
		if got, ok := requeue[imageType]; !ok || got != wantRequeue {
			t.Errorf("%s RequeueSucceeded = %v (queued %v), want %v", imageType, got, ok, wantRequeue)
		}
	}
}
