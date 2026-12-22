package adminjob

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalogseed"
)

// heartbeatCheckingStore uploads only once the exporting job's heartbeat has
// moved while the upload was running.
type heartbeatCheckingStore struct {
	t     *testing.T
	repo  *Repository
	jobID string
}

func (s *heartbeatCheckingStore) Bucket() string { return "exports" }

func (s *heartbeatCheckingStore) GetObjectStream(context.Context, string, string) (io.ReadCloser, error) {
	return nil, errors.New("not used")
}

func (s *heartbeatCheckingStore) DeleteObject(context.Context, string, string) error { return nil }

func (s *heartbeatCheckingStore) UploadFile(ctx context.Context, _, _, _, _ string) (int64, error) {
	if _, err := s.repo.pool.Exec(ctx, `UPDATE admin_jobs SET heartbeat_at = NOW() - INTERVAL '1 hour' WHERE id = $1`, s.jobID); err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var fresh bool
		if err := s.repo.pool.QueryRow(ctx, `SELECT heartbeat_at > NOW() - INTERVAL '1 minute' FROM admin_jobs WHERE id = $1`, s.jobID).Scan(&fresh); err != nil {
			s.t.Errorf("no heartbeat during the upload: %v", err)
			return 0, err
		}
		if fresh {
			return 1, nil
		}
		<-tick.C
	}
}

// Recovery counts a job without a heartbeat as a lost worker, so an export has
// to keep sending one while its file uploads.
func TestCatalogExportHeartbeatsDuringUploadDB(t *testing.T) {
	r := lifecycleRepo(t)
	job, err := r.Create(t.Context(), CreateJobInput{JobType: JobTypeCatalogExport, CreatedByUserID: lifecycleUser(t, r, "export-heartbeat")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = r.pool.Exec(context.Background(), "DELETE FROM admin_jobs WHERE id=$1", job.ID) })
	store := &heartbeatCheckingStore{t: t, repo: r, jobID: job.ID}
	runner := NewRunner(NewRepository(r.pool), catalogseed.NewService(r.pool, nil, nil), store, nil, nil, nil, nil, nil, nil)
	runner.heartbeatInterval = 10 * time.Millisecond
	runner.runNext()
	if done, err := r.GetByID(t.Context(), job.ID); err != nil || done.Status != StatusCompleted {
		t.Fatalf("export = %+v, %v; want completed", done, err)
	}
}
