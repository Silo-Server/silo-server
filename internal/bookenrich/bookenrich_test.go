package bookenrich

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/metadata"
)

type recordingEnqueuer struct {
	inputs []metadata.EnqueueImageCacheJobInput
}

func (r *recordingEnqueuer) Enqueue(_ context.Context, in metadata.EnqueueImageCacheJobInput) error {
	r.inputs = append(r.inputs, in)
	return nil
}

func (r *recordingEnqueuer) EnqueueBatch(_ context.Context, in []metadata.EnqueueImageCacheJobInput) (int, error) {
	r.inputs = append(r.inputs, in...)
	return len(in), nil
}

// Enrichment replaces a stored cover with the provider's URL. The finished job
// of the earlier copy is kept, so without a requeue the cover would never be
// cached again.
func TestEnqueueArtworkRequeuesFinishedJobs(t *testing.T) {
	jobs := &recordingEnqueuer{}
	Kind{ArtworkProviderID: "manga-metadata"}.EnqueueArtwork(context.Background(), jobs, "book", &metadata.MetadataResult{
		PosterPath:   "https://img.example.org/cover.jpg",
		BackdropPath: "https://img.example.org/banner.jpg",
	})
	if len(jobs.inputs) != 2 {
		t.Fatalf("queued %d images, want 2", len(jobs.inputs))
	}
	for _, in := range jobs.inputs {
		if !in.RequeueSucceeded {
			t.Errorf("%s does not requeue a finished job", in.ImageType)
		}
	}
}
