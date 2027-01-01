package workmetrics

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

func insertTestImageCacheJob(t *testing.T, pool *pgxpool.Pool, targetID, status string, createdAt, nextAttemptAt time.Time) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `INSERT INTO metadata_image_cache_jobs
		(target_type, target_content_id, target_language, series_id, source_path, provider_id, provider_content_id, content_type, image_type, status, created_at, next_attempt_at)
		VALUES ('item', $1, '', $1, 'https://example.invalid/poster.jpg', 'test', $1, 'movie', 'poster', $2, $3, $4)`,
		targetID, status, createdAt, nextAttemptAt); err != nil {
		t.Fatal(err)
	}
}

// Future-deferred retries in metadata_image_cache_jobs report under
// state="deferred" (depth only), while due queued rows report under
// state="queued" with min(next_attempt_at), and running rows report under
// state="running" with min(created_at).
func TestQueueSamplerImagesSplitsDueAndDeferredDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	s := &QueueSampler{pool: pool, samples: make(map[string]queueSample)}
	registry := prometheus.NewRegistry()
	registry.MustRegister(s)
	s.sample(t.Context())
	before := s.samples[workloadImages]
	if !before.available {
		t.Fatal("images queue query failed before seeding")
	}
	if _, hasDeferred := s.samples[workloadScan].states[stateDeferred]; hasDeferred {
		t.Fatalf("non-images queue %q unexpectedly exposed deferred state", workloadScan)
	}

	prefix := fmt.Sprintf("workmetrics-images-%d-", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM metadata_image_cache_jobs WHERE target_content_id LIKE $1`, prefix+"%")
	})

	now := time.Now().UTC().Truncate(time.Microsecond)
	runningCreated := now.Add(-3 * time.Hour)
	insertTestImageCacheJob(t, pool, prefix+"deferred-short", stateQueued, now.Add(-2*time.Hour), now.Add(10*time.Minute))
	insertTestImageCacheJob(t, pool, prefix+"deferred-week", stateQueued, now.Add(-48*time.Hour), now.Add(7*24*time.Hour))
	insertTestImageCacheJob(t, pool, prefix+"running", stateRunning, runningCreated, now.Add(-2*time.Hour))
	insertTestImageCacheJob(t, pool, prefix+"succeeded", "succeeded", now.Add(-72*time.Hour), now.Add(-72*time.Hour))
	insertTestImageCacheJob(t, pool, prefix+"failed-parked", "failed", now.Add(-72*time.Hour), now.Add(100*365*24*time.Hour))
	insertTestImageCacheJob(t, pool, prefix+"failed-due", "failed", now.Add(-72*time.Hour), now.Add(-1*time.Hour))

	s.sample(t.Context())
	afterDeferred := s.samples[workloadImages]
	if !afterDeferred.available {
		t.Fatal("images queue query failed after seeding deferred rows")
	}
	if len(afterDeferred.states) != 3 {
		t.Fatalf("images queue states = %+v, want queued, deferred, and running", afterDeferred.states)
	}
	if got, ok := findQueueGauge(t, registry, "silo_queue_items", workloadImages, stateQueued); !ok || got != before.states[stateQueued].count {
		t.Errorf("deferred-only queued depth = (%v, %v), want (%v, true)", got, ok, before.states[stateQueued].count)
	}
	if got, ok := findQueueGauge(t, registry, "silo_queue_items", workloadImages, stateDeferred); !ok || got != before.states[stateDeferred].count+2 {
		t.Errorf("deferred depth = (%v, %v), want (%v, true)", got, ok, before.states[stateDeferred].count+2)
	}
	if got, ok := findQueueGauge(t, registry, "silo_queue_items", workloadImages, stateRunning); !ok || got != before.states[stateRunning].count+1 {
		t.Errorf("running depth = (%v, %v), want (%v, true)", got, ok, before.states[stateRunning].count+1)
	}
	if before.states[stateQueued].oldest == nil {
		if got, ok := findQueueGauge(t, registry, "silo_queue_oldest_requested_timestamp_seconds", workloadImages, stateQueued); ok {
			t.Errorf("deferred-only queued oldest unexpectedly exported: %v", got)
		}
	}
	if got, ok := findQueueGauge(t, registry, "silo_queue_oldest_requested_timestamp_seconds", workloadImages, stateDeferred); ok {
		t.Errorf("deferred oldest unexpectedly exported: %v", got)
	}
	wantRunning := runningCreated
	if prev := before.states[stateRunning].oldest; prev != nil && prev.Before(wantRunning) {
		wantRunning = *prev
	}
	if got, ok := findQueueGauge(t, registry, "silo_queue_oldest_requested_timestamp_seconds", workloadImages, stateRunning); !ok || got != float64(wantRunning.Unix()) {
		t.Errorf("running oldest = (%v, %v), want (%v, true)", got, ok, float64(wantRunning.Unix()))
	}

	dueRecent := now.Add(-20 * time.Minute)
	dueOldest := now.Add(-45 * time.Minute)
	insertTestImageCacheJob(t, pool, prefix+"due-recent", stateQueued, now.Add(-24*time.Hour), dueRecent)
	insertTestImageCacheJob(t, pool, prefix+"due-oldest", stateQueued, now.Add(-2*time.Hour), dueOldest)

	s.sample(t.Context())
	afterDue := s.samples[workloadImages]
	if !afterDue.available {
		t.Fatal("images queue query failed after seeding due rows")
	}
	if got, ok := findQueueGauge(t, registry, "silo_queue_items", workloadImages, stateQueued); !ok || got != before.states[stateQueued].count+2 {
		t.Errorf("due queued depth = (%v, %v), want (%v, true)", got, ok, before.states[stateQueued].count+2)
	}
	if got, ok := findQueueGauge(t, registry, "silo_queue_items", workloadImages, stateDeferred); !ok || got != before.states[stateDeferred].count+2 {
		t.Errorf("deferred depth after seeding due rows = (%v, %v), want (%v, true)", got, ok, before.states[stateDeferred].count+2)
	}
	wantDue := dueOldest
	if prev := before.states[stateQueued].oldest; prev != nil && prev.Before(wantDue) {
		wantDue = *prev
	}
	if got, ok := findQueueGauge(t, registry, "silo_queue_oldest_requested_timestamp_seconds", workloadImages, stateQueued); !ok || got != float64(wantDue.Unix()) {
		t.Errorf("due queued oldest = (%v, %v), want (%v, true)", got, ok, float64(wantDue.Unix()))
	}
	if got, ok := findQueueGauge(t, registry, "silo_queue_oldest_requested_timestamp_seconds", workloadImages, stateDeferred); ok {
		t.Errorf("deferred oldest unexpectedly exported after seeding due rows: %v", got)
	}
}
