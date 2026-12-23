package downloads

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// fenceDownload is a download of contentID on fileID, managed on the
// fixture's device A when managed is set.
func (f managedFixture) fenceDownload(id string, fileID int, contentID string, managed bool) *Download {
	now := time.Now()
	d := &Download{
		ID: id, UserID: f.userID, MediaFileID: fileID, ContentID: contentID, Kind: KindQueued, Status: StatusReady,
		Format: FormatOriginal, Quality: QualityOriginal, EffectiveQuality: QualityOriginal,
		FileSize: 1024, Revision: 1, CreatedAt: now, UpdatedAt: now,
	}
	if managed {
		d.ProfileID, d.DeviceID = f.profileA, f.deviceA
	}
	return d
}

func downloadFileOf(t *testing.T, pool *pgxpool.Pool, id string) (fileID int, found bool) {
	t.Helper()
	err := pool.QueryRow(context.Background(), `SELECT media_file_id FROM downloads WHERE id = $1`, id).Scan(&fileID)
	if err != nil {
		return 0, false
	}
	return fileID, true
}

// TestRegistrationRefusesAFileOfAnotherTitleDB pins that each statement that
// writes a download's file, a new download, a batch, a managed batch, or a
// managed entry's replacement, writes it only while the file is present and
// linked to the title the download names, and otherwise answers the
// not-found a missing file gets.
func TestRegistrationRefusesAFileOfAnotherTitleDB(t *testing.T) {
	ctx := context.Background()
	f := seedManagedFixture(t)
	oldTitle, newTitle := f.contentID, f.contentID+"-other"
	// The file is relinked to another title after a download of the old
	// one resolved it.
	if _, err := f.pool.Exec(ctx, `UPDATE media_files SET content_id = $2 WHERE id = $1`, f.fileID, newTitle); err != nil {
		t.Fatal(err)
	}
	refused := func(t *testing.T, err error, ids ...string) {
		t.Helper()
		if !errors.Is(err, catalog.ErrItemNotFound) {
			t.Fatalf("err = %v, want the missing-file not-found", err)
		}
		for _, id := range ids {
			if _, found := downloadFileOf(t, f.pool, id); found {
				t.Fatalf("download %s was written", id)
			}
		}
	}

	t.Run("create", func(t *testing.T) {
		refused(t, f.repo.Create(ctx, f.fenceDownload("fence-create-old", f.fileID, oldTitle, false)), "fence-create-old")
		if err := f.repo.Create(ctx, f.fenceDownload("fence-create-new", f.fileID, newTitle, false)); err != nil {
			t.Fatalf("download of the file's own title: %v", err)
		}
	})
	t.Run("batch", func(t *testing.T) {
		err := f.repo.CreateBatch(ctx, []*Download{
			f.fenceDownload("fence-batch-new", f.fileID, newTitle, false),
			f.fenceDownload("fence-batch-old", f.fileID, oldTitle, false),
		})
		refused(t, err, "fence-batch-new", "fence-batch-old")
	})
	t.Run("managed batch", func(t *testing.T) {
		rows, err := f.repo.CreateManagedEntriesBatch(ctx, []*Download{
			f.fenceDownload("fence-managed-old", f.fileID, oldTitle, true),
			f.fenceDownload("fence-managed-new", f.fileID, newTitle, true),
		})
		if err != nil || len(rows) != 1 || rows[0].ID != "fence-managed-new" {
			t.Fatalf("managed batch inserted %+v (%v), want only the file's own title", rows, err)
		}
		if _, found := downloadFileOf(t, f.pool, "fence-managed-old"); found {
			t.Fatal("managed entry of the old title was written")
		}
	})
	t.Run("replace", func(t *testing.T) {
		// The old title's entry is on another file of that title; replacing
		// it with the relinked file must leave it there.
		var keptFile int
		if err := f.pool.QueryRow(ctx, `
			INSERT INTO media_files (content_id, media_folder_id, file_path, file_size)
			VALUES ($1, $2, $3, 1024) RETURNING id`, oldTitle, f.folderID, "/tmp/downloads-fence-"+oldTitle+".mkv").Scan(&keptFile); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = f.pool.Exec(ctx, `DELETE FROM media_files WHERE id = $1`, keptFile) })
		existing := f.fenceDownload("fence-replace", keptFile, oldTitle, true)
		if err := f.repo.Create(ctx, existing); err != nil {
			t.Fatal(err)
		}
		replacement := f.fenceDownload("", f.fileID, oldTitle, true)
		_, err := f.repo.ReplaceManagedEntry(ctx, existing, replacement)
		if !errors.Is(err, catalog.ErrItemNotFound) {
			t.Fatalf("replacement onto another title's file: err = %v, want not found", err)
		}
		row, err := f.repo.GetByID(ctx, existing.ID)
		if err != nil || row.MediaFileID != keptFile || row.Revision != 1 {
			t.Fatalf("refused replacement changed the entry: %+v %v", row, err)
		}
		// A missing file of the right title is refused the same way.
		if _, err := f.pool.Exec(ctx, `UPDATE media_files SET missing_since = NOW() WHERE id = $1`, keptFile); err != nil {
			t.Fatal(err)
		}
		refused(t, f.repo.Create(ctx, f.fenceDownload("fence-missing", keptFile, oldTitle, false)), "fence-missing")
	})
}

func seedGrantDevice(t *testing.T) managedFixture {
	t.Helper()
	f := seedManagedFixture(t)
	key := uuid.NewString()
	if _, err := f.pool.Exec(t.Context(), `INSERT INTO auth_device_keys
		(id,user_id,public_key,key_id,kind,name,enrolled_via)
		VALUES ($1,$2,convert_to(left($1::uuid::text,32),'UTF8'),$1::uuid::text,'app','test','grant')`, key, f.userID); err != nil {
		t.Fatal(err)
	}
	f.deviceA = "silo-app-" + key
	if err := f.repo.EnsureDevice(t.Context(), f.userID, f.profileA, f.deviceA, "Grant", "test"); err != nil {
		t.Fatal(err)
	}
	return f
}

// A replacement may arrive after both an administrator and the app owner
// have revoked the download. The first revocation keeps its original reason.
func TestReplacementCannotRestoreARevokedAppDownloadDB(t *testing.T) {
	ctx := t.Context()
	f := seedGrantDevice(t)
	existing := f.fenceDownload("grant-replace-"+f.contentID, f.fileID, f.contentID, true)
	if err := f.repo.Create(ctx, existing); err != nil {
		t.Fatal(err)
	}
	if _, err := f.repo.RevokeManaged(ctx, RevokeRequest{IDs: []string{existing.ID}, Reason: "administrator"}, newStorageBatchID()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, "UPDATE auth_device_keys SET revoked_at=now() WHERE user_id=$1", f.userID); err != nil {
		t.Fatal(err)
	}
	next := f.fenceDownload("", f.fileID, f.contentID, true)
	got, err := f.repo.ReplaceManagedEntry(ctx, existing, next)
	if err != nil || got.Status != StatusRevoked || got.Revision != existing.Revision {
		t.Fatalf("stale replacement: %+v %v", got, err)
	}
}
