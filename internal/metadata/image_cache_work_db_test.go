package metadata

import (
	"context"
	"testing"
	"time"
)

// Scheduled image cache runs start only when HasDrainWork says so, so it has
// to be true for every job a drain acts on and false for the rest, or artwork
// queued by a scan would never be cached.
func TestImageCacheHasDrainWorkDB(t *testing.T) {
	ctx := context.Background()
	pool := chainBuiltinTestPool(t)
	repo := NewImageCacheJobRepository(pool)
	retention := time.Now().Add(-imageCacheSucceededRetention)
	const target = "image-cache-has-drain-work"
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM metadata_image_cache_jobs WHERE target_content_id = $1`, target)
	})
	// Jobs other tests left in this package's database would count too.
	if _, err := pool.Exec(ctx, `DELETE FROM metadata_image_cache_jobs`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO metadata_image_cache_jobs (target_type, target_content_id, series_id, source_path, provider_id, provider_content_id, image_type)
		VALUES ('item', $1, $1, 'tmdb://poster.jpg', 'tmdb', '1', 'poster')`, target); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		name, set string
		want      bool
	}{
		{"due", `status = 'queued', next_attempt_at = NOW()`, true},
		{"backed off", `status = 'queued', next_attempt_at = NOW() + interval '1 hour'`, false},
		{"running, whose lease may need recovery", `status = 'running', locked_at = NOW()`, true},
		{"finished", `status = 'succeeded', completed_at = NOW()`, false},
		{"finished before the retention period", `status = 'succeeded', completed_at = NOW() - interval '31 days'`, true},
	} {
		if _, err := pool.Exec(ctx, `UPDATE metadata_image_cache_jobs SET `+step.set+` WHERE target_content_id = $1`, target); err != nil {
			t.Fatal(err)
		}
		got, err := repo.HasDrainWork(ctx, retention)
		if err != nil {
			t.Fatal(err)
		}
		if got != step.want {
			t.Errorf("%s job: HasDrainWork = %v, want %v", step.name, got, step.want)
		}
	}
}
