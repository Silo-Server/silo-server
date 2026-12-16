package metadata_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/nfo"
)

// TestReplacedLocalSidecarRequeuesSucceededJobDB pins re-caching a sidecar
// replaced under the same name: discovery's size+mtime fingerprint changes
// the source path, so the succeeded job re-queues even though the slot's
// cached copy means the enqueue does not ask for a requeue.
func TestReplacedLocalSidecarRequeuesSucceededJobDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	contentID := fmt.Sprintf("local-art-replace-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM metadata_image_cache_jobs WHERE target_content_id = $1`, contentID)
	})

	dir := t.TempDir()
	movie := filepath.Join(dir, "Film.mkv")
	poster := filepath.Join(dir, "poster.jpg")
	writeFixtureFile(t, movie, "video")
	writeFixtureFile(t, poster, "first poster")
	firstTime := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(poster, firstTime, firstTime); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	provider := nfo.NewProvider()
	discover := func() string {
		t.Helper()
		images, err := provider.GetImages(ctx, metadata.ImageRequest{
			ContentType:               "movie",
			RepresentativeFilePath:    movie,
			PrimarySidecarSearchPaths: []string{dir},
		})
		if err != nil || len(images) != 1 {
			t.Fatalf("GetImages = %+v, %v", images, err)
		}
		return images[0].URL
	}
	repo := metadata.NewImageCacheJobRepository(pool)
	enqueue := func(source string) {
		t.Helper()
		if _, err := repo.EnqueueBatch(ctx, []metadata.EnqueueImageCacheJobInput{{
			TargetType:      metadata.ImageCacheTargetItem,
			TargetContentID: contentID,
			SeriesID:        contentID,
			SourcePath:      source,
			ContentType:     "movies",
			ImageType:       metadata.ImageCacheImagePoster,
		}}); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
	}
	jobState := func() (status, source string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `
			SELECT status, source_path FROM metadata_image_cache_jobs WHERE target_content_id = $1
		`, contentID).Scan(&status, &source); err != nil {
			t.Fatalf("read job: %v", err)
		}
		return status, source
	}

	first := discover()
	enqueue(first)
	if _, err := pool.Exec(ctx, `
		UPDATE metadata_image_cache_jobs SET status = 'succeeded', attempt_count = 1, completed_at = NOW()
		WHERE target_content_id = $1
	`, contentID); err != nil {
		t.Fatalf("mark succeeded: %v", err)
	}

	enqueue(discover())
	if status, _ := jobState(); status != metadata.ImageCacheStatusSucceeded {
		t.Fatalf("unchanged sidecar: job status = %s, want it left succeeded", status)
	}

	writeFixtureFile(t, poster, "the replacement poster")
	replacedTime := firstTime.Add(time.Hour)
	if err := os.Chtimes(poster, replacedTime, replacedTime); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	replaced := discover()
	if replaced == first {
		t.Fatalf("replaced sidecar kept source %q", first)
	}
	enqueue(replaced)
	if status, source := jobState(); status != metadata.ImageCacheStatusQueued || source != replaced {
		t.Fatalf("replaced sidecar: job = %s %q, want queued for %q", status, source, replaced)
	}
}

// replayJob is one seeded job and whether the replay must requeue it.
type replayJob struct {
	id, source, status, lastError string
	requeued                      bool
}

const (
	replayNotRegular   = "local image is not a regular file: /media/Film/poster.jpg"
	replayOutsideRoots = "local image path outside library roots: /media/Film/poster.jpg"
)

// replayFixture holds the jobs TestLocalArtworkReplayAfterDrainDB seeds and
// reads them back. Each one has used its attempts and waits a week, so only a
// replay can make it due.
type replayFixture struct {
	t    *testing.T
	pool *pgxpool.Pool
	repo *metadata.ImageCacheJobRepository
	run  string
	jobs []replayJob
}

func newReplayFixture(t *testing.T) *replayFixture {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	f := &replayFixture{
		t: t, pool: pool, repo: metadata.NewImageCacheJobRepository(pool),
		run: fmt.Sprintf("local-art-replay-%d", time.Now().UnixNano()),
	}

	var priorDone *time.Time
	if err := pool.QueryRow(ctx, `SELECT done_at FROM local_artwork_replay_state WHERE id = 1`).Scan(&priorDone); err != nil {
		t.Fatalf("read replay state: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE local_artwork_replay_state SET done_at = NULL WHERE id = 1`); err != nil {
		t.Fatalf("reset replay state: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM node_heartbeats WHERE node_id LIKE $1`, f.run+"-%")
		_, _ = pool.Exec(ctx, `DELETE FROM metadata_image_cache_jobs WHERE target_content_id LIKE $1`, f.run+"-%")
		_, _ = pool.Exec(ctx, `UPDATE local_artwork_replay_state SET done_at = $1 WHERE id = 1`, priorDone)
	})
	f.seed()
	return f
}

// seed queues a job per case. The refused local jobs in every unfinished
// status must be requeued; a remote source, a succeeded job and another
// failure must not.
func (f *replayFixture) seed() {
	f.t.Helper()
	ctx := context.Background()
	local, remote := "file:///media/Film/poster.jpg", "https://example.invalid/poster.jpg"
	for _, text := range []struct{ name, text string }{{"regular", replayNotRegular}, {"roots", replayOutsideRoots}} {
		for _, status := range []string{"queued", "failed", "running"} {
			f.jobs = append(f.jobs, replayJob{f.run + "-" + text.name + "-" + status, local, status, text.text, true})
		}
	}
	f.jobs = append(f.jobs,
		replayJob{f.run + "-remote", remote, "failed", replayNotRegular, false},
		replayJob{f.run + "-succeeded", local, "succeeded", replayNotRegular, false},
		replayJob{f.run + "-other-error", local, "failed", "local image missing: /media/Film/poster.jpg", false},
	)
	for _, job := range f.jobs {
		if _, err := f.repo.EnqueueBatch(ctx, []metadata.EnqueueImageCacheJobInput{{
			TargetType: metadata.ImageCacheTargetItem, TargetContentID: job.id, SeriesID: job.id,
			SourcePath: job.source, ContentType: "movies", ImageType: metadata.ImageCacheImagePoster,
		}}); err != nil {
			f.t.Fatalf("enqueue %s: %v", job.id, err)
		}
		if _, err := f.pool.Exec(ctx, `
			UPDATE metadata_image_cache_jobs
			SET status = $2, attempt_count = 8, last_error = $3,
				next_attempt_at = now() + interval '7 days',
				locked_at = CASE WHEN $2 = 'running' THEN now() END,
				locked_by = CASE WHEN $2 = 'running' THEN 'old-worker' ELSE '' END
			WHERE target_content_id = $1`, job.id, job.status, job.lastError); err != nil {
			f.t.Fatalf("shape %s: %v", job.id, err)
		}
	}
}

func (f *replayFixture) read(id string) (status string, attempts int, lastError, lockedBy string, due bool) {
	f.t.Helper()
	if err := f.pool.QueryRow(context.Background(), `
		SELECT status, attempt_count, last_error, locked_by, next_attempt_at <= now()
		FROM metadata_image_cache_jobs WHERE target_content_id = $1`, id).Scan(&status, &attempts, &lastError, &lockedBy, &due); err != nil {
		f.t.Fatalf("read %s: %v", id, err)
	}
	return status, attempts, lastError, lockedBy, due
}

func (f *replayFixture) jobID(id string) int64 {
	f.t.Helper()
	var got int64
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM metadata_image_cache_jobs WHERE target_content_id = $1`, id).Scan(&got); err != nil {
		f.t.Fatal(err)
	}
	return got
}

func (f *replayFixture) replayDone() bool {
	f.t.Helper()
	var done bool
	if err := f.pool.QueryRow(context.Background(), `SELECT done_at IS NOT NULL FROM local_artwork_replay_state WHERE id = 1`).Scan(&done); err != nil {
		f.t.Fatal(err)
	}
	return done
}

// heartbeat records a node's heartbeat as it was age ago; a nil revision is a
// node from before the column.
func (f *replayFixture) heartbeat(node string, revision *string, age string) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), `
		INSERT INTO node_heartbeats (node_id, node_type, node_url, build_revision, updated_at)
		VALUES ($1, 'integrated', '', $2, now() - $3::interval)
		ON CONFLICT (node_id) DO UPDATE SET build_revision = EXCLUDED.build_revision, updated_at = EXCLUDED.updated_at`,
		f.run+"-"+node, revision, age); err != nil {
		f.t.Fatalf("heartbeat %s: %v", node, err)
	}
}

// wantJobs checks every seeded job: when replayed, the refused local ones are
// fresh queued jobs with no lease and the rest are untouched; otherwise all
// are untouched.
func (f *replayFixture) wantJobs(replayed bool) {
	f.t.Helper()
	for _, job := range f.jobs {
		status, attempts, lastError, lockedBy, due := f.read(job.id)
		if replayed && job.requeued {
			if status != "queued" || attempts != 0 || lastError != "" || lockedBy != "" || !due {
				f.t.Errorf("%s = %s/%d/%q lease %q due=%v, want a fresh queued job", job.id, status, attempts, lastError, lockedBy, due)
			}
			continue
		}
		if status != job.status || attempts != 8 || lastError != job.lastError {
			f.t.Errorf("%s = %s/%d/%q, want it untouched", job.id, status, attempts, lastError)
		}
	}
}

// TestLocalArtworkReplayAfterDrainDB pins the one-time requeue of local
// artwork that older builds refused for an inode change: it waits for every
// live node to report its build, requeues only the refused local jobs (a
// running one with its lease cleared, so the old worker's late MarkFailed
// changes nothing), and runs once.
func TestLocalArtworkReplayAfterDrainDB(t *testing.T) {
	f := newReplayFixture(t)
	ctx := context.Background()
	runningID := f.jobID(f.run + "-regular-running")
	current := "abc123"
	f.heartbeat("new", &current, "0 seconds")
	f.heartbeat("old", nil, "0 seconds")

	// A live node that never reported its build holds the replay back.
	done, err := f.repo.ReplayRefusedLocalArtwork(ctx)
	if err != nil || done {
		t.Fatalf("replay with a live older node = (%v, %v), want (false, nil)", done, err)
	}
	if f.replayDone() {
		t.Fatal("the replay recorded itself as done while an older node was live")
	}
	f.wantJobs(false)

	// An older node that missed a few minutes of beats may still be draining.
	f.heartbeat("old", nil, "3 minutes")
	if done, err := f.repo.ReplayRefusedLocalArtwork(ctx); err != nil || done {
		t.Fatalf("replay with an older node silent for 3 minutes = (%v, %v), want (false, nil)", done, err)
	}
	f.wantJobs(false)

	// The older node's last heartbeat leaves the window.
	f.heartbeat("old", nil, "16 minutes")
	done, err = f.repo.ReplayRefusedLocalArtwork(ctx)
	if err != nil || !done {
		t.Fatalf("replay with no live older node = (%v, %v), want (true, nil)", done, err)
	}
	if !f.replayDone() {
		t.Fatal("the replay did not record itself as done")
	}
	f.wantJobs(true)

	// The old worker's late failure of its running job matches no lease.
	if err := f.repo.MarkFailed(ctx, runningID, 8, "old-worker", replayNotRegular); err != nil {
		t.Fatal(err)
	}
	if status, attempts, _, _, _ := f.read(f.run + "-regular-running"); status != "queued" || attempts != 0 {
		t.Fatalf("the old worker's late failure left its job %s/%d, want it still queued with a fresh budget", status, attempts)
	}

	// A second call changes nothing, even for a job that matches again.
	queuedID := f.run + "-regular-queued"
	if _, err := f.pool.Exec(ctx, `
		UPDATE metadata_image_cache_jobs SET status = 'failed', attempt_count = 8, last_error = $2
		WHERE target_content_id = $1`, queuedID, replayNotRegular); err != nil {
		t.Fatal(err)
	}
	if done, err := f.repo.ReplayRefusedLocalArtwork(ctx); err != nil || !done {
		t.Fatalf("second replay = (%v, %v), want (true, nil)", done, err)
	}
	if status, attempts, _, _, _ := f.read(queuedID); status != "failed" || attempts != 8 {
		t.Fatalf("second replay changed a job to %s/%d, want it left failed", status, attempts)
	}
}
