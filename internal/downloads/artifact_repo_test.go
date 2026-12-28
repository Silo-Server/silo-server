package downloads

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/downloadprepare"
	"github.com/Silo-Server/silo-server/internal/idgen"
)

func newArtifactTestRepo(t *testing.T) (*ArtifactRepository, *pgxpool.Pool, int) {
	t.Helper()
	pool := newDownloadsTestPool(t)
	ctx := context.Background()
	var present *string
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.download_artifacts')::text`).Scan(&present); err != nil {
		t.Fatalf("check download_artifacts: %v", err)
	}
	if present == nil {
		t.Skip("download_artifacts migration has not been applied")
	}
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.download_artifact_orphans')::text`).Scan(&present); err != nil {
		t.Fatalf("check download_artifact_orphans: %v", err)
	}
	if present == nil {
		t.Skip("download_artifact_orphans migration has not been applied")
	}

	suffix := time.Now().UnixNano()
	var folderID int
	if err := pool.QueryRow(ctx,
		`INSERT INTO media_folders (type, name) VALUES ('movies', $1) RETURNING id`,
		fmt.Sprintf("Artifacts Test %d", suffix),
	).Scan(&folderID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	var fileID int
	if err := pool.QueryRow(ctx,
		`INSERT INTO media_files (media_folder_id, file_path, content_id) VALUES ($1, $2, $3) RETURNING id`,
		folderID, fmt.Sprintf("/tmp/artifact-%d.mkv", suffix), fmt.Sprintf("artifact-content-%d", suffix),
	).Scan(&fileID); err != nil {
		t.Fatalf("seed media file: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM download_artifacts WHERE media_file_id = $1`, fileID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE id = $1`, fileID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	return NewArtifactRepository(pool), pool, fileID
}

// fileContentID returns the title fileID is linked to, which a download of
// the file names.
func fileContentID(t *testing.T, pool *pgxpool.Pool, fileID int) string {
	t.Helper()
	var contentID string
	if err := pool.QueryRow(context.Background(), `SELECT content_id FROM media_files WHERE id = $1`, fileID).Scan(&contentID); err != nil {
		t.Fatalf("read file title: %v", err)
	}
	return contentID
}

func newArtifact(t *testing.T, fileID int, hash string) *Artifact {
	t.Helper()
	id, err := idgen.NextID()
	if err != nil {
		t.Fatalf("id: %v", err)
	}
	return &Artifact{
		ID: id, MediaFileID: fileID, Format: "transcode", ParamsHash: hash,
		Container: "mp4", CodecVideo: "h264", CodecAudio: "aac", Resolution: "1080p",
		AudioTrackIndex: -1, OutputPath: "/tmp/" + id + ".mp4", MaxAttempts: 3,
	}
}

func remoteOrphansForArtifact(orphans []RemoteArtifactOrphan, artifactID string) []RemoteArtifactOrphan {
	filtered := make([]RemoteArtifactOrphan, 0, 1)
	for _, orphan := range orphans {
		if orphan.DownloadArtifactID == artifactID {
			filtered = append(filtered, orphan)
		}
	}
	return filtered
}

func TestArtifactRecoveryDeletesWrongSizedRemoteBeforeRequeue(t *testing.T) {
	repo, pool, fileID := newArtifactTestRepo(t)
	ctx := context.Background()
	row, _, err := repo.EnsureQueued(ctx, newArtifact(t, fileID, "hash-remote-size-mismatch"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ClaimNext(ctx, "worker", time.Minute, nil); err != nil {
		t.Fatal(err)
	}
	if applied, err := repo.MarkReady(ctx, row.ID, "worker", row.OutputPath, 17, "http://transcode", "host-a", "artifact-truncated", 4242, nil); err != nil || !applied {
		t.Fatalf("MarkReady = (%v, %v)", applied, err)
	}

	preparer := &lifecycleTestPreparer{stat: downloadprepare.Result{ArtifactID: "artifact-truncated", FileSize: 42}}
	manager := &ArtifactManager{
		repo:      repo,
		downloads: NewRepository(pool),
		preparer:  preparer,
	}
	manager.recoverReadyArtifacts(ctx)

	got, err := repo.GetByID(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != ArtifactQueued || got.OriginArtifactID != "" {
		t.Fatalf("recovered artifact = %+v, want queued without remote locator", got)
	}
	orphans, err := repo.ListRemoteOrphansDue(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	orphans = remoteOrphansForArtifact(orphans, row.ID)
	if len(orphans) != 1 || orphans[0].OriginNodeID != 17 || orphans[0].OriginArtifactID != "artifact-truncated" {
		t.Fatalf("remote cleanup queue = %+v", orphans)
	}
	if preparer.deleted != "artifact-truncated" {
		t.Fatalf("deleted remote artifact = %q, want artifact-truncated", preparer.deleted)
	}
	t.Cleanup(func() { _ = repo.DeleteRemoteOrphan(ctx, orphans[0].ID) })
}
