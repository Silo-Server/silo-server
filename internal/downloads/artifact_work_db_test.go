package downloads

import (
	"context"
	"testing"
)

// The encode task runs only when HasQueuedWork says so, so it has to be true
// in every state the task moves along, and false once nothing is left to do.
func TestHasQueuedWorkDB(t *testing.T) {
	ctx := context.Background()
	f := seedManagedFixture(t)
	repo := NewArtifactRepository(f.pool)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.pool.Exec(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	// Rows other tests left in this package's database would count too.
	exec(`UPDATE downloads SET status = 'failed' WHERE status = 'preparing'`)
	exec(`DELETE FROM download_artifacts`)
	exec(`DELETE FROM download_artifact_orphans`)
	artifact, _, err := repo.EnsureQueued(ctx, newArtifact(t, f.fileID, "has-queued-work"))
	if err != nil {
		t.Fatal(err)
	}
	download := f.fenceDownload("has-queued-work", f.fileID, f.contentID, true)
	if err := f.repo.Create(ctx, download); err != nil {
		t.Fatal(err)
	}

	setArtifact := `UPDATE download_artifacts SET status = $1 WHERE id = $2`
	for _, step := range []struct {
		name  string
		query string
		args  []any
		want  bool
	}{
		{"queued preparation", setArtifact, []any{"queued", artifact.ID}, true},
		{"running preparation, which this server recovers", setArtifact, []any{"running", artifact.ID}, true},
		{"prepared", setArtifact, []any{"ready", artifact.ID}, false},
		{"failed", setArtifact, []any{"failed", artifact.ID}, false},
		{"download still waiting on it", `UPDATE downloads SET status = 'preparing', artifact_id = $1 WHERE id = $2`, []any{artifact.ID, download.ID}, true},
		{"download settled", `UPDATE downloads SET status = 'failed' WHERE id = $1`, []any{download.ID}, false},
		{"abandoned remote copy", `INSERT INTO download_artifact_orphans (download_artifact_id, origin_node_id, origin_node_url, origin_artifact_id) VALUES ($1, 1, 'http://node.invalid', 'copy')`, []any{artifact.ID}, true},
	} {
		exec(step.query, step.args...)
		got, err := repo.HasQueuedWork(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got != step.want {
			t.Errorf("%s: HasQueuedWork = %v, want %v", step.name, got, step.want)
		}
	}
	exec(`DELETE FROM download_artifact_orphans`)
}
